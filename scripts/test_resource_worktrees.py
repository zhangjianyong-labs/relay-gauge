"""在临时 Git 仓库验证任务分支、钩子和独立交付核验。"""

import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.dont_write_bytecode = True
sys.path.insert(0, str(Path(__file__).resolve().parent))
import resource_tasks as tasks
from issue_check import Issue


class WorktreeTests(unittest.TestCase):
    def setUp(self):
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

        self.git("remote", "add", "origin", "https://github.com/example/project.git")
        env = patch.dict(os.environ, HOME=str(self.root), XDG_CONFIG_HOME=str(self.root / ".config"),
                         GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull, GIT_ALLOW_PROTOCOL="")
        env.start()
        self.addCleanup(env.stop)

    def git(self, *args, cwd=None):
        env = dict(PATH=os.environ["PATH"], HOME=str(self.root), GIT_CONFIG_NOSYSTEM="1",
                   GIT_ALLOW_PROTOCOL="")
        return subprocess.check_output(
            ["git", "-c", "user.name=Test", "-c", "user.email=test@example.org", *args],
            cwd=cwd or self.repo, env=env, text=True, stderr=subprocess.DEVNULL).strip()

    def test_task_hooks_refuse_dangling_reference_before_install(self):
        settings = Path(self.git("rev-parse", "--absolute-git-dir", cwd=self.tree)) / "relaygauge-security.config"
        shared = f"includeIf.gitdir:{self.repo / '.git'}.path"
        self.git("config", "--local", "--add", shared, settings)
        with self.assertRaises(ValueError):
            tasks._attach_hooks(self.repo, self.tree, "public")
        self.assertFalse(settings.exists())
        self.git("config", "--local", "--unset", shared)
        tasks._attach_hooks(self.repo, self.tree, "public")
        self.assertEqual(self.git("config", "--get", "core.hooksPath", cwd=self.tree), ".githooks")

    def test_scoped_hook_install_does_not_replace_locked_or_shared_config(self):
        self.git("config", "extensions.worktreeConfig", "true")
        admin = Path(self.git("rev-parse", "--absolute-git-dir", cwd=self.tree))
        config = self.repo / ".git/config"
        local = admin / "config.worktree"
        original = config.read_bytes()
        for path in (local, admin / "config.worktree.lock"):
            with self.subTest(name=path.name):
                path.symlink_to(config)
                with self.assertRaises((ValueError, tasks.hooks.Refused)):
                    tasks._attach_hooks(self.repo, self.tree, "public")
                self.assertTrue(path.is_symlink())
                self.assertEqual(config.read_bytes(), original)
                self.assertFalse((admin / "relaygauge-security.config").exists())
                path.unlink()

    def test_independent_and_group_proof_do_not_require_a_local_task_tree(self):
        parent = Issue("example/project", 320, "open", None, 0, ["pending"])
        child = Issue("example/project", 321, "closed", "completed", 1, [])
        receipt = dict(repository="example/project", parent=321, pr=456, branch="task/321",
                       head="a" * 40, merge="b" * 40)
        args = self.repo, "321", "456", "320"
        with patch("issue_check.check_issues", return_value=[parent, child]) as issues, \
                patch.object(tasks, "_audit", return_value=receipt) as audit, \
                patch("resource_worktrees._records", side_effect=AssertionError("不应查询工作树")), \
                patch("os.listdir", side_effect=AssertionError("不应扫描进程")):
            self.assertEqual(tasks.verify(*args, independent=True), dict(delivery="child_accepted_closed"))
            audit.assert_called_once_with(self.repo, "321", "456")
            parent.state = "closed"
            with self.assertRaises(RuntimeError):
                tasks.verify(*args, independent=True)
            group = dict(receipt, parent=320, pr=789, branch="task/320", child=receipt)
            audit.return_value = group
            self.assertEqual(tasks.verify(*args, group_pr="789"), dict(delivery="accepted_closed"))
            audit.assert_called_with(self.repo, "320", "789", "--child-pr", "321", "456")
            for data in (dict(group, child=None), dict(group, pr=456), dict(group, child=dict(receipt, parent=320)),
                         dict(group, child=dict(receipt, pr=789)), dict(group, repository="other/project")):
                audit.return_value = data
                with self.assertRaises(RuntimeError):
                    tasks.verify(*args, group_pr="789")
            parent.state = "open"
            audit.reset_mock()
            for rows in ([parent], [parent, Issue("other/project", 321, "closed", "completed", 1, [])],
                         [parent, Issue("example/project", 321, "closed", "completed", 0, ["pending"])]):
                issues.return_value = rows
                with self.assertRaises(RuntimeError):
                    tasks.verify(*args, independent=True)
            audit.assert_not_called()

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

if __name__ == "__main__":
    unittest.main()
