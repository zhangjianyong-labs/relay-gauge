"""用合成 Git 和只读 gh 检查主线并发提示。"""

from pathlib import Path
import shutil
import subprocess
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from gh_fixture import GitHubFixture

SCRIPT = Path(__file__).with_name("pr_overlap.py").resolve()
ROOT = "repos/{owner}/{repo}"
BRANCH = ROOT + "/branches/main"
PULLS = ROOT + "/pulls"
OPEN = PULLS + "?state=open&base=main&per_page=100"
FILES = "/files?per_page=100"
REPO = {"full_name": "example/private-project"}


def pull(number, changes=1):
    return dict(number=number, state="open", changed_files=changes, title="private-title",
                base=dict(repo=REPO, ref="main", sha="a" * 40),
                head=dict(repo=REPO, ref=f"task/{number}", sha=f"{number:040x}"))


def change(name, **fields):
    return dict({"status": "modified", "filename": "private-" + name}, **fields)


class OverlapTests(GitHubFixture):
    def setUp(self):
        super().setUp()
        self.own = pull(17, 2)
        self.peer = pull(21)
        self.data = {
            ROOT: REPO,
            BRANCH: dict(name="main", commit={"sha": "a" * 40}),
            OPEN: [[self.own], [self.peer]],
            PULLS + "/17": self.own,
            PULLS + "/17" + FILES: [[change("one")], [change("old")]],
            PULLS + "/21": self.peer,
            PULLS + "/21" + FILES: [[change("new", status="renamed", previous_filename="private-old")]],
        }

    def check(self, expected=0, *args):
        env = self.prepare_gh(self.data)
        env["GIT_CONFIG_NOSYSTEM"] = "1"
        report = self.run_check(expected, env, SCRIPT, *(args or ("--pr", "17")))
        self.assertTrue(all(row.startswith("GET ") for row in self.requests()))
        return report

    def test_missing_rename_source_or_incomplete_pagination_is_unknown(self):
        for rows in ([[change("new", status="renamed")]], [[]], [[change("new"), change("new")]]):
            with self.subTest():
                self.data[PULLS + "/21" + FILES] = rows
                self.assertIn("未知", self.check(2))

    def test_drift_reported_before_any_counts(self):
        changed = pull(21)
        changed["head"]["sha"] = "7" * 40
        for key, replacement in (
            (OPEN, {"sequence": [self.data[OPEN], [[self.own, changed]]]}),
            (OPEN, {"sequence": [self.data[OPEN], [[self.own]]]}),
            (BRANCH, {"sequence": [self.data[BRANCH], dict(name="main", commit={"sha": "f" * 40})]}),
            (PULLS + "/21", changed),
            (OPEN, [[self.own, self.peer, self.peer]]),
        ):
            with self.subTest(key=key):
                saved, self.data[key] = self.data[key], replacement
                report = self.check(2)
                self.assertIn("未知", report)
                self.assertNotIn("#21 重叠", report)
                self.data[key] = saved

    def test_ignore_fork_but_require_same_repository_subject(self):
        self.peer["head"]["repo"] = {"full_name": "example/private-other"}
        self.assertNotIn("#21", self.check())
        self.assertFalse(any("/21" in row for row in self.requests()))
        self.assertIn("未知", self.check(2, "--pr", "21"))

    def test_local_commit_counts_both_rename_ends_and_ignores_dirty_files(self):
        binary = shutil.which("git")
        (self.root / "git").symlink_to(binary)

        def git(*args):
            env = dict(HOME=str(self.root), GIT_CONFIG_NOSYSTEM="1")
            return subprocess.check_output([binary, "-c", "user.name=test", "-c", "user.email=test@example.org",
                                            *args], env=env, cwd=self.root, text=True).strip()

        git("init", "--quiet", "--template=", "--initial-branch=main")
        (self.root / "private-old").write_text("old")
        git("add", "private-old")
        git("commit", "-qm", "base")
        tip = git("rev-parse", "HEAD")
        self.data[BRANCH]["commit"]["sha"] = tip
        self.peer["base"]["sha"] = tip
        self.data[OPEN] = [[self.peer]]
        git("mv", "private-old", "private-new")
        git("commit", "-qm", "rename")
        (self.root / "private-new").write_text("dirty")
        index = self.root / ".git/index"
        before = index.read_bytes()
        report = self.check(0, "--head", "HEAD")
        self.assertIn("#21 重叠 2", report)
        self.assertIn("仅含提交", report)
        self.assertEqual(index.read_bytes(), before)
        self.assertEqual((self.root / "private-new").read_text(), "dirty")
        self.assertIn("未知", self.check(2, "--head", "b" * 40))

    def test_no_shared_path_and_file_becoming_directory(self):
        for name, count in (("unrelated", 0), ("one/child", 1)):
            self.data[PULLS + "/21" + FILES] = [[change(name)]]
            self.assertIn(f"#21 重叠 {count}", self.check())

    def test_invalid_argument_and_denied_query_do_not_leak_details(self):
        self.check(2, "--head", "private-bad-ref")
        self.assertFalse(self.requests())
        self.data[OPEN] = "denied"
        self.assertIn("未知", self.check(2))
        self.assertEqual(self.requests()[-1], "GET " + OPEN)

    def test_paged_pull_and_file_lists_count_rename_without_veto(self):
        report = self.check()
        self.assertIn("#21 重叠 1", report)
        self.assertNotIn("#17 重叠", report)
        self.assertIn("仅供提示", report)
        self.assertIn("GET " + OPEN + "&page=2", self.requests())
        self.assertIn("GET " + PULLS + "/17" + FILES + "&page=2", self.requests())


if __name__ == "__main__":
    unittest.main()
