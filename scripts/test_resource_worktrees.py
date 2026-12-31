"""只在隔离仓库验证工作树预览和执行，不使用外部仓库配置或远端。"""

import fcntl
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


if __name__ == "__main__":
    unittest.main()
