"""用离线 Git 仓库核对实际补丁。每个合成函数均应原样返回 value。"""

import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest


TOOL = Path(__file__).with_name("scope.py").resolve()


class ScopeTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.root = Path(directory.name)
        self.addCleanup(lambda: self.assertFalse(self.root.exists()))
        self.addCleanup(directory.cleanup)
        self.env = {
            "GIT_NO_REPLACE_OBJECTS": "1",
            "PATH": os.environ["PATH"], "HOME": directory.name,
            "GIT_CONFIG_NOSYSTEM": "1", "GIT_ATTR_NOSYSTEM": "1",
            "GIT_AUTHOR_DATE": "2000-01-01T00:00:00Z",
            "GIT_COMMITTER_DATE": "2000-01-01T00:00:00Z",
        }
        self.git("init", "--template=", "--initial-branch=main")
        self.git("config", "user.name", "Fixture")
        self.git("config", "user.email", "fixture@example.invalid")
        self.write("local.py", 0)
        self.write("user.py", 0)
        self.base = self.commit()

    def git(self, *args, expected=0):
        proc = subprocess.run(["git", *args], env=self.env, cwd=self.root, capture_output=True)
        self.assertEqual(proc.returncode, expected, args[0])
        return proc.stdout

    def write(self, path, defect):
        code = "def identity(value):\n    return value"
        (self.root / path).write_text(code + (f" + {defect}" if defect else "") + "\n")

    def commit(self):
        self.git("add", ".")
        self.git("commit", "-m", "合成样例")
        return self.git("rev-parse", "HEAD").decode().strip()

    def snapshot(self):
        return (
            self.git("rev-parse", "HEAD"),
            (self.root / ".git/index").read_bytes(),
            {p.name: os.readlink(p) if p.is_symlink() else p.read_bytes()
             for p in self.root.iterdir() if p.name != ".git"},
        )

    def scan(self, *args, gap=False):
        before = self.snapshot()
        proc = subprocess.run([sys.executable, "-I", "-B", TOOL, *args],
                              cwd=self.root, env={k: v for k, v in self.env.items() if k != "GIT_NO_REPLACE_OBJECTS"},
                              input=b"", capture_output=True)
        self.assertEqual(before, self.snapshot())
        self.assertEqual(proc.returncode, 2 if gap else 0, proc.stderr)
        if not proc.stdout:
            self.assertIn("归属", proc.stderr.decode())
            return
        report = json.loads(proc.stdout)
        self.assertEqual(bool(report["gaps"]), gap, report)
        return report

    def verify(self, report, expected, base=None, target=None):
        """独立用期望的端点取补丁，校验工具读到的字节，再识别新增错误。"""
        actual = {}
        for layer, group in report["layers"].items():
            for row in group["files"]:
                name = row["path"]
                args = {"committed": (base, target), "staged": ("--cached", "HEAD"),
                        "unstaged": (), "untracked": ("--no-index",)}[layer]
                if layer == "untracked":
                    data = self.git("diff", "--full-index", *args, "--", os.devnull, "./-" if name == "-" else name, expected=1)
                else:
                    data = self.git("diff", "--full-index", *args, "--", name)
                self.assertEqual(row["sha256"], hashlib.sha256(data).hexdigest())
                actual[layer, name] = re.findall(rb"^\+    return value \+ (\d+)$", data, re.M)
        self.assertEqual(actual, expected)

    def test_uncommitted_only_and_clean_control(self):
        self.write("user.py", 9)
        args = ("implementation", "--base", "HEAD", "--path", "local.py")
        self.assertEqual(self.git("diff", "HEAD...HEAD"), b"")
        self.verify(self.scan(*args, gap=True), {})
        self.write("local.py", 3)
        self.assertEqual(self.git("diff", "HEAD...HEAD"), b"")
        self.verify(self.scan(*args), {("unstaged", "local.py"): [b"3"]})

    def test_empty_range(self):
        self.verify(self.scan("implementation", "--base", "HEAD", "--all"), {})

    def test_mixed_and_staged_isolation(self):
        self.write("task.py", 1)
        head = self.commit()
        self.write("local.py", 2)
        self.write("user.py", 8)
        self.git("add", ".")
        self.write("local.py", 3)
        self.write("user.py", 9)
        self.write("[new] file.py", 4)
        self.write("unrelated.py", 7)
        report = self.scan("implementation", "--base", self.base, "--path", "task.py",
                           "--path", "local.py", "--path", "[new] file.py")
        self.verify(report, {("committed", "task.py"): [b"1"], ("staged", "local.py"): [b"2"],
                             ("unstaged", "local.py"): [b"3"], ("untracked", "[new] file.py"): [b"4"]},
                    self.base, head)
        for layer in ("staged", "unstaged", "untracked"):
            self.assertEqual(report["layers"][layer]["excluded"], 1)
        staged = self.scan("staged", "--path", "local.py")
        self.assertEqual(list(staged["layers"]), ["staged"])
        self.verify(staged, {("staged", "local.py"): [b"2"]})

    def test_frozen_branch_pr_and_candidate(self):
        self.git("checkout", "-b", "topic")
        self.write("task.py", 1)
        head = self.commit()
        self.git("checkout", "main")
        self.write("upstream.py", 9)
        base = self.commit()
        self.git("merge", "--no-edit", "topic")
        self.write("combined.py", 5)
        candidate = self.commit()
        self.write("local.py", 3)
        self.git("add", ".")
        self.write("extra.py", 4)
        for mode in ("branch", "pr"):
            with self.subTest(mode=mode):
                report = self.scan(mode, "--base", base, "--target", head)
                self.assertEqual((report["base"], report["from"], report["target"]), (base, self.base, head))
                self.verify(report, {("committed", "task.py"): [b"1"]}, self.base, head)
        args = ("candidate", "--base", base, "--target")
        self.scan(*args, head, gap=True)
        report = self.scan(*args, candidate)
        self.assertEqual((report["from"], report["target"]), (base, candidate))
        self.verify(report, {("committed", "task.py"): [b"1"], ("committed", "combined.py"): [b"5"]},
                    base, candidate)

    def test_missing_blob_is_not_a_clean_review(self):
        self.write("gone.py", 6)
        target = self.commit()
        blob = self.git("rev-parse", "HEAD:gone.py").decode().strip()
        (self.root / ".git/objects" / blob[:2] / blob[2:]).unlink()
        report = self.scan("pr", "--base", self.base, "--target", target, gap=True)
        self.assertIn("gone.py", report["gaps"][0])
        self.verify(report, {})

    def test_no_external_filters(self):
        self.write("local.py", 3)
        self.write("extra.py", 4)
        (self.root / ".gitattributes").write_text("*.py filter=fixture\n")
        for kind in ("clean", "process"):
            with self.subTest(kind=kind):
                key = "filter.fixture." + kind
                self.git("config", key, "touch ran-filter && exit 1")
                report = self.scan("implementation", "--base", "HEAD", "--path", "local.py",
                                   "--path", "extra.py", gap=True)
                self.assertIn("过滤器", str(report["gaps"]))
                self.assertFalse((self.root / "ran-filter").exists())
                self.git("config", "--unset", key)

    def test_literal_dash(self):
        self.write("-", 4)
        report = self.scan("implementation", "--base", "HEAD", "--all")
        self.verify(report, {("untracked", "-"): [b"4"]})

    def test_replacement_cannot_mask_commit(self):
        self.write("local.py", 1)
        target = self.commit()
        self.git("replace", target, self.base)
        report = self.scan("pr", "--base", self.base, "--target", target)
        self.verify(report, {("committed", "local.py"): [b"1"]}, self.base, target)

    def test_hidden_worktree_edit(self):
        self.write("local.py", 1)
        target = self.commit()
        for flag in ("assume-unchanged", "skip-worktree"):
            with self.subTest(flag=flag):
                self.git("update-index", "--" + flag, "local.py")
                self.write("local.py", 3)
                args = ("implementation", "--base", self.base)
                report = self.scan(*args, "--path", "local.py", gap=True)
                self.verify(report, {("committed", "local.py"): [b"1"]}, self.base, target)
                self.assertIn("unstaged local.py", str(report["gaps"]))
                self.write("user.py", 9)
                self.verify(self.scan(*args, "--path", "user.py"), {("unstaged", "user.py"): [b"9"]})
                self.write("local.py", 1)
                self.git("update-index", "--no-" + flag, "local.py")

    def test_gaps(self):
        self.write("local.py", 3)
        self.scan("implementation", "--base", "HEAD", gap=True)
        partial = self.scan("implementation", "--base", "missing", "--all", gap=True)
        self.verify(partial, {("unstaged", "local.py"): [b"3"]})
        self.scan("pr", "--base", "HEAD", "--target", "missing", gap=True)
        self.git("branch", "topic")
        self.git("tag", "topic")
        self.scan("branch", "--base", "topic", "--target", "HEAD", gap=True)
        (self.root / "broken").symlink_to("missing")
        partial = self.scan("implementation", "--base", "HEAD", "--all", gap=True)
        self.assertIn("broken", partial["gaps"][0])
        self.verify(partial, {("unstaged", "local.py"): [b"3"]})
        self.commit()
        self.git("checkout", "-b", "conflict", self.base)
        self.write("local.py", 8)
        self.commit()
        self.git("merge", "main", expected=1)
        report = self.scan("implementation", "--base", "HEAD", "--path", "local.py", gap=True)
        for layer in ("staged", "unstaged"):
            self.assertTrue(any(layer in gap and "冲突" in gap for gap in report["gaps"]))


if __name__ == "__main__":
    unittest.main()
