"""只在隔离仓库验证工作树预览和执行，不使用外部仓库配置或远端。"""

import fcntl
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
from resource_worktrees import cleanup, preview


class WorktreeTests(unittest.TestCase):
    def setUp(self):
        # 模拟隔离的 procfs 进程集合；cwd、fd、映射仍读取测试进程的真实状态。
        self.pids = [str(os.getpid())]
        listdir = os.listdir

        def isolated(path):
            return list(self.pids) if path == "/proc" else listdir(path)

        proc = patch("os.listdir", isolated)
        proc.start()
        self.addCleanup(proc.stop)
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve()
        self.repo = self.root / "project"
        self.repo.mkdir()
        self.tree = self.root / "private copy"
        self.git("init", "-q", "-b", "main", "--template=")
        (self.repo / "source").write_text("original")
        (self.repo / ".gitignore").write_text("*.ignored\n")
        self.git("add", ".")
        self.git("commit", "-qm", "base")
        self.git("worktree", "add", "-qb", "task/123", self.tree)

    def git(self, *args, cwd=None):
        env = dict(PATH=os.environ["PATH"], HOME=str(self.root), GIT_CONFIG_NOSYSTEM="1",
                   GIT_ALLOW_PROTOCOL="")
        return subprocess.check_output(
            ["git", "-c", "user.name=Test", "-c", "user.email=test@example.org", *args],
            cwd=cwd or self.repo, env=env, text=True, stderr=subprocess.DEVNULL).strip()

    def candidate(self, base="main"):
        primary, item = preview(self.repo, base)
        self.assertEqual(primary["status"], "protected")
        return item

    def managed_task(self):
        import resource_tasks
        env = patch.dict(os.environ, HOME=str(self.root), XDG_CONFIG_HOME=str(self.root / ".config"),
                         GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, GIT_ALLOW_PROTOCOL="file")
        env.start()
        self.addCleanup(env.stop)
        url = "https://github.com/example/project.git"
        self.git("remote", "add", "origin", url)
        self.git("config", "url." + self.repo.as_uri() + ".insteadOf", url)
        with patch("resource_capacity.probe", return_value={"ok": True}), patch("sys.stderr") as warning:
            root = resource_tasks.start(self.repo, "321")
        self.assertIn("仅创建开发工作树", str(warning.write.call_args_list))
        (root / "source").write_text("delivered")
        self.git("commit", "-qam", "task", cwd=root)
        self.git("merge", "--squash", "task/321")
        self.git("commit", "-qm", "squash")
        self.receipt = dict(repository="example/project", parent=321, pr=456, branch="task/321",
                            head=self.git("rev-parse", "task/321"), merge=self.git("rev-parse", "main"))
        return root

    def finish(self):
        import resource_tasks
        # 仅隔离交付检查进程，真实执行 Git、登记、复核与回收。
        scripts = self.repo / "scripts"
        scripts.mkdir(exist_ok=True)
        report = dict(decision="accepted_closed", phase="after", result="passed", task=self.receipt)
        (scripts / "delivery_check.py").write_text("print(" + repr(json.dumps(report)) + ")")
        return resource_tasks.finish(self.repo, "321", "456", "321")

    def install_settings(self, root, private=False):
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=root))
        settings = admin / "relaygauge-security.config"
        self.git("config", "--file", settings, "core.hooksPath", ".githooks")
        if private:
            self.git("config", "--file", settings, "relaygauge.sensitivePatterns",
                     self.root / ".config/relaygauge/sensitive-patterns.json")
        settings.chmod(0o600)
        key = f"includeIf.gitdir:{admin}.path"
        self.git("config", "--local", "--add", key, settings)
        return key, settings

    def test_task_finish_releases_standard_settings_and_only_their_reference(self):
        root = self.managed_task()
        key, settings = self.install_settings(root)
        other, file = self.install_settings(self.tree)
        self.assertEqual(self.finish()["status"], "removed")
        self.assertFalse(settings.exists())
        self.assertNotIn(key.lower(), self.git("config", "--local", "--list").lower())
        self.assertEqual(self.git("config", "--local", "--get", other), str(file))
        self.assertEqual(self.finish()["status"], "absent")

    def test_task_finish_preserves_changed_shared_or_locked_settings(self):
        root = self.managed_task()
        key, settings = self.install_settings(root)
        original = settings.read_bytes()
        settings.write_bytes(original + b"# user note\n")
        self.assertEqual(self.finish()["reason"], "hook_config_unverified")
        self.assertTrue(settings.read_bytes().endswith(b"# user note\n"))
        settings.write_bytes(original)
        shared = f"includeIf.gitdir:{self.repo / '.git'}.path"
        self.git("config", "--local", "--add", shared, settings)
        self.assertEqual(self.finish()["reason"], "hook_config_unverified")
        self.git("config", "--local", "--unset", shared)
        lock = self.repo / ".git/config.lock"
        lock.touch()
        self.assertEqual(self.finish()["status"], "retained")
        self.assertEqual(self.git("config", "--get", key), str(settings))
        self.assertTrue(root.exists())
        lock.unlink()
        self.assertEqual(self.finish()["status"], "removed")

    def test_task_finish_preserves_extended_include_section(self):
        root = self.managed_task()
        key, settings = self.install_settings(root)
        self.git("config", "--local", key.removesuffix("path") + "note", "keep")
        config = self.repo / ".git/config"
        original = config.read_bytes()
        self.assertEqual(self.finish()["reason"], "hook_config_unverified")
        self.assertEqual(config.read_bytes(), original)
        self.assertTrue(settings.exists())

    def test_task_finish_keeps_hooks_on_removal_error_and_reports_leftover_on_retry(self):
        import resource_worktrees as trees
        root = self.managed_task()
        key, settings = self.install_settings(root)
        git = trees._git
        def interrupt(repo, *args):
            if args[:2] == ("worktree", "remove"):
                raise OSError
            return git(repo, *args)
        with patch("resource_worktrees._git", interrupt):
            self.assertEqual(self.finish()["reason"], "removal_unconfirmed")
        self.assertTrue(settings.exists())
        self.assertEqual(self.git("config", "--get", key), str(settings))
        with patch("repair_security_hooks.publish", side_effect=OSError):
            self.assertEqual(self.finish()["reason"], "hook_reference_remaining")
        self.assertFalse(root.exists())
        self.assertEqual(self.finish()["reason"], "hook_reference_remaining")
        self.assertEqual(self.git("config", "--get", key), str(settings))

    def test_task_hooks_refuse_dangling_reference_before_install(self):
        import resource_tasks
        root = self.managed_task()
        settings = Path(self.git("rev-parse", "--absolute-git-dir", cwd=root)) / "relaygauge-security.config"
        shared = f"includeIf.gitdir:{self.repo / '.git'}.path"
        self.git("config", "--local", "--add", shared, settings)
        with self.assertRaises(ValueError):
            resource_tasks._attach_hooks(self.repo, root, "public")
        self.assertFalse(settings.exists())
        self.git("config", "--local", "--unset", shared)
        resource_tasks._attach_hooks(self.repo, root, "public")
        self.assertEqual(self.git("config", "--get", "core.hooksPath", cwd=root), ".githooks")
        self.assertEqual(self.finish()["status"], "removed")

    def test_task_finish_preserves_readonly_and_extended_permissions(self):
        root = self.managed_task()
        _, settings = self.install_settings(root)
        config = self.repo / ".git/config"
        mode = config.stat().st_mode
        config.chmod(0o444)
        self.assertEqual(self.finish()["reason"], "hook_config_unverified")
        config.chmod(mode)
        with patch("os.listxattr", return_value=["system.posix_acl_access"]):
            self.assertEqual(self.finish()["reason"], "hook_config_unverified")
        root.chmod(0o500)
        try:
            self.assertEqual(self.finish()["status"], "retained")
            self.assertTrue(settings.exists())
        finally:
            root.chmod(0o700)

    def test_task_finish_rechecks_references_before_remove(self):
        import resource_worktrees as trees
        root = self.managed_task()
        _, settings = self.install_settings(root)
        extra = self.root / "extra"
        extra.touch()
        self.git("config", "--local", "include.path", extra)
        snapshot = trees._snapshot
        def change(*args):
            if len(args) == 3:
                extra.write_text(f"[include]\n    path = {settings}\n")
            return snapshot(*args)
        with patch("resource_worktrees._snapshot", change):
            self.assertEqual(self.finish()["status"], "retained")
        self.assertTrue(settings.exists())

    def test_task_finish_rechecks_external_config_after_scan(self):
        import repair_security_hooks as hooks
        root = self.managed_task()
        _, settings = self.install_settings(root)
        extra = self.root / "external"
        extra.touch()
        self.git("config", "--local", f"includeIf.gitdir:{self.repo / '.git'}.path", extra)
        scan = hooks.worktree_state
        def change(*args, **kwargs):
            result = scan(*args, **kwargs)
            extra.write_text(f"[include]\n    path = {settings}\n")
            return result
        with patch("repair_security_hooks.worktree_state", change):
            self.assertEqual(self.finish()["status"], "retained")
        self.assertTrue(settings.exists())

    def test_task_finish_checks_admin_directory_before_removal(self):
        root = self.managed_task()
        _, settings = self.install_settings(root)
        settings.parent.chmod(0o500)
        try:
            self.assertEqual(self.finish()["status"], "retained")
            self.assertTrue(root.exists())
            self.assertTrue(settings.exists())
        finally:
            settings.parent.chmod(0o700)

    def test_task_finish_rechecks_contents_after_cross_tree_scan(self):
        import repair_security_hooks as hooks
        root = self.managed_task()
        _, settings = self.install_settings(root)
        scan = hooks.worktree_state
        def change(*args, **kwargs):
            result = scan(*args, **kwargs)
            (root / "source").write_text("unsaved")
            return result
        with patch("repair_security_hooks.worktree_state", change):
            self.assertEqual(self.finish()["status"], "retained")
        self.assertTrue(settings.exists())
        self.assertEqual((root / "source").read_text(), "unsaved")

    def test_task_finish_reports_lost_lock_after_publish(self):
        import repair_security_hooks as hooks
        root = self.managed_task()
        self.install_settings(root)
        publish = hooks.publish
        def lost(*args, **kwargs):
            result = publish(*args, **kwargs)
            (self.repo / ".git/config.lock").unlink()
            return result
        with patch("repair_security_hooks.publish", lost), patch("sys.stderr") as warning:
            self.assertEqual(self.finish()["status"], "failed")
        self.assertIn("锁已丢失", str(warning.write.call_args_list))

    def test_task_finish_rechecks_transient_visibility_before_removal(self):
        root = self.managed_task()
        original = os.listdir
        def recover(path):
            if path == "/proc" and not self.pids:
                self.pids.append(str(os.getpid()))
                return []
            return original(path)
        self.pids.clear()
        with patch("os.listdir", recover):
            self.assertEqual(self.finish()["status"], "removed")
        self.assertFalse(root.exists())

    def test_unreadable_process_keeps_hooks_but_not_expired_lease(self):
        import resource_inventory as inv
        root = self.managed_task()
        key, settings = self.install_settings(root, private=True)
        with inv.managed_run(root) as lease:
            pass
        original = os.readlink
        def deny(path, *args, **kwargs):
            if path == Path("/proc") / str(os.getpid()) / "cwd":
                raise PermissionError("private detail")
            return original(path, *args, **kwargs)
        with patch("os.readlink", deny):
            result = self.finish()
        self.assertEqual(result["reason"], "usage_unverified")
        self.assertEqual(result["usage_detail"], "permission_denied")
        self.assertNotIn("private detail", json.dumps(result))
        self.assertFalse(lease.path.exists())
        self.assertEqual(self.git("config", "--get", key), str(settings))
        self.assertTrue(settings.exists())
        self.assertEqual(self.finish()["status"], "removed")

    def test_returned_tree_with_unobservable_external_user_stays_protected(self):
        root = self.managed_task()
        # 外部进程不持有受管租约，也不改动文件。权限恢复后才能看出它正在使用工作树。
        with subprocess.Popen([sys.executable, "-I", "-c", "import sys; sys.stdin.read()"],
                              stdin=subprocess.PIPE, cwd=root) as child:
            self.pids.append(str(child.pid))
            original = os.readlink

            def deny(path, *args, **kwargs):
                if path == Path("/proc") / str(child.pid) / "cwd":
                    raise PermissionError("private detail")
                return original(path, *args, **kwargs)

            with patch("os.readlink", deny):
                for _ in range(2):
                    result = self.finish()
                    self.assertEqual(result["status"], "retained")
                    self.assertEqual(result["usage_detail"], "permission_denied")
                    self.assertEqual(result["usage_denied"], {"cwd": 1})
                    self.assertNotIn("private detail", json.dumps(result))
            self.assertEqual(self.finish()["reason"], "active")
        self.pids.remove(str(child.pid))
        self.assertEqual(self.finish()["status"], "removed")

    def test_finish_keeps_delivery_and_reports_process_changes_even_during_cleanup(self):
        import resource_tasks as tasks
        root = self.managed_task()
        original = os.readlink
        scans = 0

        def change(path, *args, **kwargs):
            nonlocal scans
            if path == Path("/proc") / str(os.getpid()) / "cwd":
                scans += 1
                if scans >= first_change:
                    raise ProcessLookupError("private detail")
            return original(path, *args, **kwargs)

        with patch.dict(os.environ, GITHUB_ACTIONS="false"), patch.object(Path, "cwd", return_value=self.repo), \
                patch("sys.argv", ["resource_tasks.py", "finish", "321", "456"]), \
                patch("resource_tasks._audit", return_value=self.receipt):
            for first_change in (1, 2, 3, 4):
                scans = 0
                with self.subTest(first_change=first_change), patch("os.readlink", change), \
                        patch("sys.stdout", new_callable=io.StringIO) as out:
                    self.assertEqual(tasks.main(), 0)
                    data = json.loads(out.getvalue())
                    self.assertEqual(data["delivery"], "accepted_closed")
                    self.assertEqual(data["worktree"]["status"], "retained")
                    self.assertEqual(data["worktree"]["reason"], "usage_unverified")
                    self.assertEqual(data["worktree"].get("usage_detail"), "process_changed")
                    self.assertNotIn("private detail", out.getvalue())
                    self.assertTrue(root.exists())
        self.assertEqual(self.finish()["status"], "removed")

    def test_child_return_requires_direct_membership_and_separate_proof(self):
        import resource_tasks
        root = self.managed_task()
        with patch.object(resource_tasks, "_audit", return_value=self.receipt), \
                patch("issue_check.check_issues", return_value=[]):
            with self.assertRaises(RuntimeError):
                resource_tasks.finish(self.repo, "321", "456", "320", independent=True)
            self.assertTrue(root.exists())

    def test_independent_and_group_proof(self):
        from issue_check import Issue
        import resource_tasks as tasks
        root = self.managed_task()
        parent = Issue("example/project", 320, "open", None, 0, ["pending"])
        child = Issue("example/project", 321, "closed", "completed", 1, [])
        with patch("issue_check.check_issues", return_value=[parent, child]), \
                patch.object(tasks, "_audit", return_value=self.receipt) as audit:
            with patch("resource_worktrees._usage", return_value="busy"):
                self.assertEqual(tasks.finish(self.repo, "321", "456", "320", independent=True)["status"], "retained")
            audit.assert_called_once_with(self.repo, "321", "456")
            parent.state = "closed"
            with self.assertRaises(RuntimeError):
                tasks.finish(self.repo, "321", "456", "320", independent=True)
            self.assertTrue(root.exists())
            tasks.recheck_returns(self.repo, "123")
            self.assertTrue(root.exists())
            audit.return_value = dict(self.receipt, parent=320, pr=789, child=self.receipt)
            with patch("resource_worktrees._usage", return_value="busy"):
                self.assertEqual(tasks.finish(self.repo, "321", "456", "320", group_pr="789")["status"], "retained")
            tasks.recheck_returns(self.repo, "123")
            self.assertFalse(root.exists())
            self.assertEqual(tasks.finish(self.repo, "321", "456", "320", group_pr="789")["status"], "absent")

    def test_retention_thresholds(self):
        from resource_tasks import retention_notice
        rows = [("a", "unregistered", 5_000_000_000, 7 * 86400)]
        self.assertIsNone(retention_notice(rows, True))
        for record in [("b", "busy", 1, 0), ("b", "busy", 0, 604801)]:
            self.assertEqual(retention_notice(rows + [record], True)["count"], 2)
        self.assertIn("capacity", retention_notice(rows, False)["triggers"])

    def test_managed_task_retires_only_its_own_copy_after_squash(self):
        root = self.managed_task()
        self.assertNotEqual(self.receipt["merge"], self.receipt["head"])
        self.assertEqual(self.finish()["status"], "removed")
        self.assertFalse(root.exists())
        self.assertTrue(self.tree.exists())
        self.assertEqual(self.git("rev-parse", "task/321"), self.receipt["head"])
        self.assertEqual(self.finish()["status"], "absent")

    def test_task_finish_recovers_only_matching_leases_and_retains_active_work(self):
        import resource_inventory as inv
        root = self.managed_task()
        with inv.managed_run(self.tree) as other, inv.managed_run(root) as stale:
            (stale.path / "scratch").touch()
        with inv.managed_run(root) as busy:
            result = self.finish()
            self.assertEqual(result["status"], "retained")
            self.assertTrue(stale.path.exists())
            self.assertTrue(busy.path.exists())
            self.assertTrue(other.path.exists())
            self.assertTrue(root.exists())
        self.assertEqual(self.finish()["status"], "removed")
        self.assertFalse(busy.path.exists())
        self.assertFalse(stale.path.exists())
        self.assertTrue(other.path.exists())

    def test_later_start_rechecks_explicit_return_only(self):
        import resource_tasks
        root = self.managed_task()
        with patch("resource_capacity.probe", return_value={"ok": True}):
            resource_tasks.start(self.repo, "322")
            self.assertTrue(root.exists())
            with (root / "source").open():
                self.assertEqual(self.finish()["reason"], "active")
            keep = root / ".relay-gauge-keep"
            keep.touch()
            resource_tasks.start(self.repo, "323")
            self.assertTrue(keep.exists())
            keep.unlink()
            resource_tasks.start(self.repo, "324")
            self.assertFalse(root.exists())

    def test_automatic_cleanup_cannot_reuse_changed_return(self):
        import resource_tasks
        import resource_worktrees as trees
        root = self.managed_task()
        with (root / "source").open():
            self.assertEqual(self.finish()["reason"], "active")
        receipt = Path(self.git("rev-parse", "--absolute-git-dir", cwd=root)) / trees.RETURN_MARKER
        original = receipt.read_text()
        receipt.write_text(original.replace(self.receipt["head"], "e" * 40))
        resource_tasks.recheck_returns(self.repo, "300")
        self.assertTrue(root.exists())
        receipt.write_text(original)
        (root / "notes.ignored").write_text("keep")
        resource_tasks.recheck_returns(self.repo, "300")
        self.assertEqual((root / "notes.ignored").read_text(), "keep")
        receipt.unlink()
        (root / "notes.ignored").unlink()
        resource_tasks.recheck_returns(self.repo, "300")
        self.assertTrue(root.exists())

    def test_return_must_match_registration_and_delivery_even_on_manual_retry(self):
        import resource_tasks as tasks
        import resource_worktrees as trees
        root = self.managed_task()
        args = (self.repo, root, "321", "321", "456", self.receipt["head"], self.receipt["merge"])
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=root))
        record = admin / trees.RETURN_MARKER
        self.assertFalse(tasks.valid_return(*args))
        with (root / "source").open():
            self.assertEqual(self.finish()["reason"], "active")
        self.assertTrue(tasks.valid_return(*args))
        for index, replacement in ((2, "322"), (3, "322"), (4, "457"), (5, "a" * 40), (6, "b" * 40)):
            self.assertFalse(tasks.valid_return(*args[:index], replacement, *args[index+1:]))
        original = record.read_bytes()
        for data in (b"", b"{", b"{}", b"x" * 1025, original + b"\n"):
            record.write_bytes(data)
            self.assertFalse(tasks.valid_return(*args))
            with patch("resource_tasks._audit") as audit:
                tasks.recheck_returns(self.repo, "300")
                audit.assert_not_called()
            self.assertEqual(self.finish()["reason"], "return_changed")
            self.assertEqual(record.read_bytes(), data)
        record.write_bytes(original)
        record.chmod(0o644)
        self.assertFalse(tasks.valid_return(*args))
        self.assertEqual(self.finish()["reason"], "return_changed")
        record.chmod(0o600)
        (admin / trees.TASK_MARKER).write_text("changed")
        self.assertFalse(tasks.valid_return(*args))
        self.assertEqual(self.finish()["status"], "retained")
        self.assertTrue(root.exists())

    def test_return_publication_sync_and_exclusive_link_failures(self):
        import resource_worktrees as trees
        root = self.managed_task()
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=root))
        record = admin / trees.RETURN_MARKER

        def compete(temporary, target):
            self.assertEqual(target, record)
            self.assertEqual(json.loads(temporary.read_bytes())["head"], self.receipt["head"])
            record.write_bytes(b"keep")
            raise FileExistsError

        with (root / "source").open():
            with patch("os.fsync", side_effect=OSError):
                self.assertEqual(self.finish()["reason"], "return_unconfirmed")
            self.assertFalse(record.exists())
            with patch("os.link", compete):
                self.assertEqual(self.finish()["reason"], "return_unconfirmed")
            self.assertEqual(record.read_bytes(), b"keep")
            record.unlink()
            self.assertEqual(self.finish()["reason"], "active")
        self.assertEqual(self.finish()["status"], "removed")

    def test_finish_reports_post_delivery_errors_separately(self):
        import resource_tasks as tasks
        root = self.managed_task()
        with patch("sys.argv", ["resource_tasks.py", "finish", "321", "456"]), \
                patch("resource_tasks._audit", return_value=self.receipt), patch.object(Path, "cwd", return_value=self.repo):
            with patch.dict(os.environ, GITHUB_ACTIONS="true"), patch.object(tasks, "finish") as finish, \
                    patch("sys.stderr", new_callable=io.StringIO), self.assertRaises(SystemExit) as refused:
                tasks.main()
            self.assertEqual(refused.exception.code, 2)
            finish.assert_not_called()
            # 只有临时仓库的本机收尾场景使用本机环境。
            with patch.dict(os.environ, GITHUB_ACTIONS="false"):
                for target, reason in (("resource_tasks._fetch", "fetch_failed"),
                                       ("resource_worktrees._admin", "cleanup_unverified"),
                                       ("repair_security_hooks.publish", "return_unconfirmed")):
                    with self.subTest(target=target), (root / "source").open(), \
                            patch(target, side_effect=PermissionError("private detail")), \
                            patch("sys.stdout", new_callable=io.StringIO) as out:
                        self.assertEqual(tasks.main(), 1)
                        self.assertEqual(json.loads(out.getvalue()), dict(delivery="accepted_closed",
                                                                         worktree=dict(status="failed", reason=reason)))
                        self.assertTrue(root.exists())

    def test_task_finish_retains_unverified_history_and_drift(self):
        root = self.managed_task()
        for key, value in (("head", self.receipt["merge"]), ("merge", self.git("rev-parse", "main~")),
                           ("merge", "a" * 40)):
            with self.subTest(key=key), patch.dict(self.receipt, {key: value}):
                self.assertEqual(self.finish()["status"], "retained")
                self.assertTrue(root.exists())
        self.git("commit", "--allow-empty", "-qm", "later", cwd=root)
        self.assertEqual(self.finish()["reason"], "task_changed")

    def test_task_finish_protects_lock_unsaved_files_and_unknown_usage(self):
        root = self.managed_task()
        self.git("worktree", "lock", root)
        self.assertEqual(self.finish()["reason"], "locked_or_keep")
        self.git("worktree", "unlock", root)
        for name in ("notes.ignored", ".relay-gauge-keep", "source"):
            with self.subTest(name=name):
                path = root / name
                path.write_text("important")
                self.assertEqual(self.finish()["status"], "retained")
                self.assertEqual(path.read_text(), "important")
                path.unlink()
        self.git("restore", "source", cwd=root)
        with (root / "source").open():
            self.assertEqual(self.finish()["reason"], "active")
        self.pids.clear()
        self.assertEqual(self.finish()["reason"], "usage_unverified")
        self.assertTrue(root.is_dir())

    def test_task_registration_is_required_and_not_a_manual_release(self):
        root = self.managed_task()
        self.assertEqual([r["reason"] for r in preview(self.repo, "main")], ["primary", "no_release", "no_release"])
        marker = Path(self.git("rev-parse", "--absolute-git-dir", cwd=root)) / "relay-gauge-task.json"
        marker.chmod(0o644)
        self.assertEqual(self.finish()["reason"], "unsafe_release")
        marker.chmod(0o600)
        marker.write_text("wrong")
        self.assertEqual(self.finish()["reason"], "task_changed")
        marker.unlink()
        self.assertEqual(self.finish()["reason"], "no_release")
        self.assertTrue(root.is_dir())

    def test_task_finish_blocks_new_lease_and_rechecks_late_reader(self):
        import resource_inventory as inv
        root = self.managed_task()
        original = Path.iterdir
        visits = 0
        readers = []

        def resume(path):
            nonlocal visits
            if path == root:
                visits += 1
                if visits == 3:
                    with self.assertRaises(RuntimeError):
                        with inv.managed_run(root):
                            pass
                    readers.append((root / "source").open())
            return original(path)

        try:
            with patch.object(Path, "iterdir", resume):
                self.assertEqual(self.finish()["status"], "retained")
            self.assertTrue(readers)
        finally:
            for reader in readers:
                reader.close()
        self.assertEqual(self.finish()["status"], "removed")

    def test_task_finish_does_not_follow_redirected_cache_owner(self):
        import resource_inventory as inv
        root = self.managed_task()
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=root))
        with inv.managed_run(self.tree) as other:
            (other.path / "scratch").touch()
        original = os.listdir
        replaced = self.root / "original"
        self.pids.clear()

        def redirect(path):
            if path == "/proc" and not replaced.exists():
                root.rename(replaced)
                root.symlink_to(self.tree)
            return original(path)

        with patch("os.listdir", redirect):
            self.assertEqual(self.finish()["status"], "retained")
        self.assertTrue(other.path.is_dir())
        self.assertTrue(replaced.is_dir())
        self.assertFalse((admin / "relay-gauge-return.json").exists())

    def test_task_finish_retains_missing_tree_with_admin_record(self):
        root = self.managed_task()
        root.rename(self.root / "relocated")
        self.assertEqual(self.finish()["status"], "retained")

    def test_task_finish_retains_partial_admin_missing_gitdir(self):
        root = self.managed_task()
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=root))
        root.rename(self.root / "relocated")
        (admin / "gitdir").unlink()
        self.assertEqual(self.finish()["reason"], "registration_remaining")
        self.assertTrue((admin / "HEAD").exists())

    def test_task_finish_retains_unreadable_run_inventory(self):
        import resource_inventory as inv
        root = self.managed_task()
        with inv.managed_run(root) as lease:
            pass
        store = lease.path.parent
        store.chmod(0o755)
        self.assertEqual(self.finish()["reason"], "inventory_unverified")
        self.assertTrue(lease.path.is_dir())
        store.chmod(0o700)
        self.assertEqual(self.finish()["status"], "removed")

    def test_task_finish_rechecks_inventory_before_removal(self):
        import resource_inventory as inv
        root = self.managed_task()
        with patch.object(inv, "_root", side_effect=[None, PermissionError()]):
            self.assertEqual(self.finish()["reason"], "inventory_unverified")
        self.assertTrue(root.exists())

    def test_nested_bind_mount_is_not_disposable(self):
        self.release()
        original = Path.read_bytes

        def mounted(path):
            data = original(path)
            if str(path) == "/proc/self/mountinfo":
                mount = os.fsencode(self.tree / "source").replace(b" ", b"\\040")
                data += b"1 2 0:1 / " + mount + b" rw - ext4 example rw\n"
            return data

        with patch.object(Path, "read_bytes", mounted):
            self.assertNotEqual(self.candidate()["status"], "eligible")

    def test_clean_history_is_not_authorization(self):
        self.git("branch", "private-other")
        item = self.candidate()
        self.assertEqual(item["status"], "unknown")
        self.assertIsNone(item["estimated_bytes"])
        self.assertEqual(item["local_branches"], 3)
        self.assertNotIn("private", json.dumps(item))
        self.assertNotIn(str(self.root), json.dumps(item))
        result = cleanup(self.repo, "main", [item])
        self.assertEqual(result[0]["status"], "retained")
        self.assertTrue(self.tree.is_dir())

    def release(self, state="integrated", base="main"):
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=self.tree))
        marker = admin / "relay-gauge-release.json"
        marker.write_text(json.dumps(dict(resource_id=self.candidate(base)["resource_id"], state=state)))
        marker.chmod(0o600)
        return admin

    def test_snapshot_rejects_intent_to_add_even_for_empty_file(self):
        import resource_worktrees as trees
        head = self.git("rev-parse", "HEAD")
        (self.tree / "empty").touch()
        self.git("add", "-N", "empty", cwd=self.tree)
        with self.assertRaises(ValueError):
            trees.change_snapshot(self.tree, head)
        self.git("add", "empty", cwd=self.tree)
        changes, _ = trees.change_snapshot(self.tree, head)
        self.assertEqual(changes, dict(staged=1, unstaged=0, untracked=0))

    def test_adoption_transaction_rejects_switch_to_branch_at_same_commit(self):
        import resource_tasks as tasks
        ref = "refs/heads/task/321"
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=self.tree))
        head = self.git("rev-parse", "HEAD")
        self.git("update-ref", tasks.MAIN, head)
        self.git("switch", "--detach", cwd=self.tree)
        tasks._attach_branch(self.tree, admin, ref, head, preview=True)
        self.assertEqual((admin / "HEAD").read_text(), head + "\n")
        self.assertFalse(self.git("branch", "--list", "task/321"))
        self.git("switch", "task/123", cwd=self.tree)
        with self.assertRaises(tasks.AdoptionBlocked):
            tasks._attach_branch(self.tree, admin, ref, head)
        self.assertEqual(self.git("symbolic-ref", "HEAD", cwd=self.tree), "refs/heads/task/123")
        self.assertFalse(self.git("branch", "--list", "task/321"))
        self.assertFalse((admin / "HEAD.lock").exists())
        self.assertFalse((admin / tasks.trees.EXTERNAL_MARKER).exists())
        self.git("switch", "--detach", cwd=self.tree)
        self.git("branch", "task/321")
        with self.assertRaises(ValueError):
            tasks._attach_branch(self.tree, admin, ref, head)
        self.assertFalse((admin / tasks.trees.EXTERNAL_MARKER).exists())

    def test_external_tree_cannot_be_released_even_with_manual_marker(self):
        import resource_worktrees as trees
        admin = self.release()
        (admin / trees.EXTERNAL_MARKER).write_text("unverified")
        item = self.candidate()
        self.assertEqual(item["reason"], "external_worktree")
        self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "retained")
        self.assertTrue(self.tree.is_dir())

    def test_only_explicitly_released_merged_copy_is_removed_once(self):
        self.git("commit", "--allow-empty", "-qm", "work", cwd=self.tree)
        self.git("merge", "--ff-only", "task/123")
        self.release()
        item = self.candidate()
        self.assertEqual(item["status"], "eligible", item["reason"])
        self.assertGreater(item["estimated_bytes"], 0)
        self.assertTrue(self.tree.exists())
        result = cleanup(self.repo, "main", json.loads(json.dumps([item, item])))
        self.assertEqual([r["status"] for r in result], ["removed", "retained"])
        self.assertIsNone(result[0]["released_bytes"])
        self.assertFalse(self.tree.exists())
        self.assertEqual(len(preview(self.repo, "main")), 1)
        self.assertEqual(self.git("rev-parse", "task/123"), self.git("rev-parse", "main"))
        self.assertEqual(cleanup(self.repo, "main", [item])[0]["released_bytes"], 0)

    def test_only_independent_trusted_baseline_can_prove_integration(self):
        self.git("commit", "--allow-empty", "-qm", "outstanding", cwd=self.tree)
        self.release()
        self.assertEqual(self.candidate()["status"], "protected")
        for base in ("task/123", "main..task/123", "missing", "HEAD"):
            self.assertNotEqual(self.candidate(base)["status"], "eligible")
        self.git("branch", "integration/456", "task/123")
        self.assertEqual(self.candidate("integration/456")["status"], "eligible")

    def test_integration_needs_final_delivery_and_release_of_this_head(self):
        self.git("branch", "-m", "integration/123", cwd=self.tree)
        self.release()
        self.assertEqual(self.candidate()["status"], "protected")
        self.assertEqual(self.candidate()["role"], "integration")
        self.release("delivered")
        item = self.candidate()
        self.assertEqual(item["status"], "eligible")
        self.git("branch", "integration/456")
        self.assertNotEqual(self.candidate("integration/456")["status"], "eligible")
        self.git("commit", "--allow-empty", "-qm", "more", cwd=self.tree)
        self.git("merge", "--ff-only", "integration/123")
        self.assertNotEqual(self.candidate()["status"], "eligible")
        self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "retained")
        self.assertTrue(self.tree.exists())

    def test_new_or_hidden_work_and_retention_override_release(self):
        admin = self.release()
        item = self.candidate()
        for name in ("new", "result.ignored", "source", ".relay-gauge-keep"):
            with self.subTest(name=name):
                path = self.tree / name
                path.write_text("valuable")
                self.assertEqual(self.candidate()["status"], "protected")
                self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "retained")
                self.assertEqual(path.read_text(), "valuable")
                path.unlink()
                if name == "source":
                    self.git("restore", "source", cwd=self.tree)
        self.git("worktree", "lock", self.tree)
        self.assertEqual(self.candidate()["status"], "protected")
        self.git("worktree", "unlock", self.tree)
        for name in ("relay-gauge-keep", "MERGE_HEAD", "index.lock"):
            (admin / name).touch()
            self.assertEqual(self.candidate()["status"], "protected")
            (admin / name).unlink()
        self.git("update-index", "--assume-unchanged", "source", cwd=self.tree)
        (self.tree / "source").write_text("hidden")
        self.assertNotEqual(self.candidate()["status"], "eligible")

    def test_replaced_tree_and_redirected_admin_do_not_inherit_permission(self):
        admin = self.release()
        item = self.candidate()
        moved = self.root / "moved"
        self.tree.rename(moved)
        self.tree.symlink_to(moved)
        self.assertNotEqual(self.candidate()["status"], "eligible")
        self.tree.unlink()
        shutil.copytree(moved, self.tree)
        self.assertNotEqual(self.candidate()["status"], "eligible")
        shutil.rmtree(self.tree)
        moved.rename(self.tree)
        marker = admin / "relay-gauge-release.json"
        marker.rename(self.root / "external")
        marker.symlink_to(self.root / "external")
        self.assertNotEqual(self.candidate()["status"], "eligible")
        marker.unlink()
        (self.root / "external").rename(marker)
        admin.rename(moved)
        admin.symlink_to(moved)
        self.assertNotEqual(self.candidate()["status"], "eligible")
        self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "retained")
        self.assertTrue((moved / "HEAD").is_file())

    def test_process_in_tree_or_reading_a_file_blocks_old_preview(self):
        self.release()
        item = self.candidate()
        with (self.tree / "source").open():
            self.assertEqual(self.candidate()["status"], "busy")
            self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "retained")
        with subprocess.Popen([sys.executable, "-I", "-c", "import time; time.sleep(15)"],
                              cwd=self.tree) as child:
            self.pids.append(str(child.pid))
            try:
                self.assertEqual(self.candidate()["status"], "busy")
                self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "retained")
            finally:
                child.terminate()
        self.assertTrue(self.tree.is_dir())

    def test_missing_process_visibility_is_not_idle(self):
        self.release()
        item = self.candidate()
        self.pids.clear()
        self.assertEqual(self.candidate()["status"], "unknown")
        self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "retained")
        self.assertTrue(self.tree.exists())

    def test_stale_preview_cannot_delete_a_replaced_file_even_with_same_bytes(self):
        self.release()
        item = self.candidate()
        source = self.tree / "source"
        copy = self.root / "copy"
        copy.write_bytes(source.read_bytes())
        copy.replace(source)
        self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "retained")
        self.assertTrue(source.exists())

    def test_unauthorized_tree_not_scanned_and_empty_ignored_directory_preserved(self):
        empty = self.tree / "nested" / "data.ignored"
        empty.mkdir(parents=True)
        (self.tree / "unsaved").touch()
        item = self.candidate()
        self.assertEqual(item["reason"], "no_release")
        self.assertIsNone(item["estimated_bytes"])
        (self.tree / "unsaved").unlink()
        self.release()
        self.assertEqual(self.candidate()["status"], "protected")
        self.assertTrue(empty.is_dir())

    def test_changed_admin_and_ignored_git_file_mode_are_protected(self):
        admin = self.release()
        (admin / "private-artifact").touch()
        self.assertNotEqual(self.candidate()["status"], "eligible")
        (admin / "private-artifact").unlink()
        self.git("config", "core.filemode", "false")
        (self.tree / "source").chmod(0o755)
        self.assertNotEqual(self.candidate()["status"], "eligible")
        (self.tree / "source").chmod(0o644)
        (self.tree / "another").symlink_to(self.root)
        self.assertNotEqual(self.candidate()["status"], "eligible")

    def test_cleanup_conflicts_and_current_repository_are_retained(self):
        self.release()
        item = self.candidate()
        self.assertNotEqual(preview(self.tree, "main")[1]["status"], "eligible")
        fd = os.open(self.repo / ".git", os.O_RDONLY | os.O_DIRECTORY)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            result = cleanup(self.repo, "main", [item])
            self.assertEqual(result[0]["status"], "retained")
        finally:
            os.close(fd)
        self.assertTrue(self.tree.exists())

    def test_filtered_content_not_equivalent_to_saved_blob(self):
        (self.tree / ".gitattributes").write_text("source ident\n")
        (self.tree / "source").write_bytes(b"$Id$\n")
        self.git("add", ".", cwd=self.tree)
        self.git("commit", "-qm", "ident", cwd=self.tree)
        self.git("merge", "--ff-only", "task/123")
        self.release()
        (self.tree / "source").write_bytes(b"$Id: unsaved $\n")
        self.git("add", "source", cwd=self.tree)
        self.assertEqual(self.git("status", "--porcelain", cwd=self.tree), "")
        self.assertNotEqual(self.candidate()["status"], "eligible")

    def test_release_from_current_view_and_revocation_during_recheck(self):
        admin = self.release()
        current = preview(self.tree, "main")[1]
        self.assertEqual(current["reason"], "current")
        item = self.candidate()
        self.assertEqual(item["resource_id"], current["resource_id"])
        listdir = os.listdir

        def resume(path):
            if path == "/proc":
                (self.tree / "late.ignored").mkdir(exist_ok=True)
                (admin / "relay-gauge-release.json").unlink(missing_ok=True)
            return listdir(path)

        with patch("os.listdir", resume):
            result = cleanup(self.repo, "main", [item])
        self.assertEqual(result[0]["status"], "retained")
        self.assertTrue((self.tree / "late.ignored").is_dir())

    def test_unconfirmed_removal_is_not_reported_as_success(self):
        self.release()
        item = self.candidate()
        run = subprocess.check_output

        def fail_remove(cmd, **kwargs):
            if "remove" in cmd:
                raise subprocess.CalledProcessError(1, cmd)
            return run(cmd, **kwargs)

        with patch("subprocess.check_output", fail_remove):
            result = cleanup(self.repo, "main", [item])
        self.assertEqual(result[0]["status"], "failed")
        self.assertEqual(result[0]["estimated_bytes"], item["estimated_bytes"])
        self.assertIsNone(result[0]["released_bytes"])
        self.assertTrue(self.tree.exists())
        self.assertEqual(cleanup(self.repo, "main", [item])[0]["status"], "removed")

    def released_nested_tree(self):
        nested = self.tree / "nested"
        nested.mkdir()
        self.git("mv", "source", "nested/source", cwd=self.tree)
        self.git("commit", "-qm", "move source", cwd=self.tree)
        self.git("merge", "--ff-only", "task/123")
        self.release()
        item = self.candidate()
        return nested, item

    def test_ignored_file_created_in_subdirectory_during_last_usage_check(self):
        nested, item = self.released_nested_tree()
        self.assertEqual(item["status"], "eligible")
        late = nested / "result.ignored"
        original = self.tree.stat().st_ctime_ns
        listdir = os.listdir
        scans = 0

        def resume(path):
            nonlocal scans
            if path == "/proc":
                scans += 1
                if scans == 2:
                    late.write_text("unsaved")
                    self.assertEqual(self.tree.stat().st_ctime_ns, original)
            return listdir(path)

        with patch("os.listdir", resume):
            result = cleanup(self.repo, "main", [item])
        self.assertEqual(result[0]["status"], "retained")
        self.assertEqual(late.read_text(), "unsaved")

    def test_failure_stops_remaining_removals_in_batch(self):
        self.release()
        other = self.root / "second"
        self.git("worktree", "add", "-qb", "task/456", other)
        current = next(item for item in preview(other, "main") if item["reason"] == "current")
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=other))
        marker = admin / "relay-gauge-release.json"
        marker.write_text(json.dumps(dict(resource_id=current["resource_id"], state="integrated")))
        marker.chmod(0o600)
        items = [item for item in preview(self.repo, "main") if item["status"] == "eligible"]
        self.assertEqual(len(items), 2)
        run = subprocess.check_output
        failed = False

        def fail_once(cmd, **kwargs):
            nonlocal failed
            if "remove" in cmd and not failed:
                failed = True
                raise subprocess.CalledProcessError(1, cmd)
            return run(cmd, **kwargs)

        with patch("subprocess.check_output", fail_once):
            result = cleanup(self.repo, "main", items)
        self.assertEqual([r["status"] for r in result], ["failed", "retained"])
        self.assertEqual(result[1]["reason"], "previous_failure")
        self.assertEqual(result[1]["released_bytes"], 0)
        self.assertTrue(self.tree.is_dir() and other.is_dir())

    def test_late_release_revocation_alone_prevents_removal(self):
        marker = self.release() / "relay-gauge-release.json"
        item = self.candidate()
        self.assertEqual(item["status"], "eligible")
        listdir = os.listdir
        scans = 0

        def revoke(path):
            nonlocal scans
            if path == "/proc":
                scans += 1
                if scans == 2:
                    marker.unlink()
            return listdir(path)

        with patch("os.listdir", revoke):
            result = cleanup(self.repo, "main", [item])
        self.assertFalse(marker.exists())
        self.assertEqual(result[0]["status"], "retained")
        self.assertTrue(self.tree.exists())

    def test_new_ignored_file_after_nested_directory_listing(self):
        nested, item = self.released_nested_tree()
        late = nested / "late.ignored"
        iterdir = Path.iterdir
        listings = 0

        def resume(directory):
            nonlocal listings
            yield from iterdir(directory)
            if directory == nested:
                listings += 1
                if listings == 2:
                    late.write_text("unsaved")

        with patch.object(Path, "iterdir", resume):
            result = cleanup(self.repo, "main", [item])
        self.assertEqual(result[0]["status"], "retained")
        self.assertEqual(late.read_text(), "unsaved")


class InventoryTests(unittest.TestCase):
    def test_repeat_capacity_notice(self):
        import resource_tasks
        with tempfile.TemporaryDirectory() as tmp, patch.dict(os.environ, HOME=tmp):
            repo = Path(tmp)
            subprocess.run(["git", "init", "-q", "--template=", str(repo)], check=True)
            with patch("sys.stderr", new_callable=io.StringIO) as messages:
                resource_tasks.notify_retained(repo, "", False)
                resource_tasks.notify_retained(repo, "", False)
                self.assertEqual(messages.getvalue().count("capacity"), 1)


if __name__ == "__main__":
    unittest.main()
