import subprocess
import tempfile
from pathlib import Path
import unittest

import release_source


class ReleaseSourceTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.root = Path(self.tmp.name)
        subprocess.run(["git", "init", "-q", "-b", "main", str(self.root)], check=True)
        subprocess.run(["git", "-C", str(self.root), "config", "user.email", "test@example.invalid"], check=True)
        subprocess.run(["git", "-C", str(self.root), "config", "user.name", "Test"], check=True)
        (self.root / "file").write_text("release\n")
        subprocess.run(["git", "-C", str(self.root), "add", "file"], check=True)
        subprocess.run(["git", "-C", str(self.root), "commit", "-qm", "发布测试"], check=True)
        self.sha = subprocess.check_output(["git", "-C", str(self.root), "rev-parse", "HEAD"], text=True).strip()
        self.remote = self.root.parent / (self.root.name + "-remote.git")
        subprocess.run(["git", "init", "-q", "--bare", str(self.remote)], check=True)
        subprocess.run(["git", "-C", str(self.root), "remote", "add", "origin", str(self.remote)], check=True)
        subprocess.run(["git", "-C", str(self.root), "push", "-q", "origin", "main:main"], check=True)

    def tearDown(self):
        self.tmp.cleanup()

    def test_only_clean_main_at_exact_sha_is_accepted(self):
        self.assertEqual(release_source.verify(self.root, self.sha), self.sha)
        subprocess.run(["git", "-C", str(self.root), "checkout", "-qb", "reg"], check=True)
        with self.assertRaisesRegex(ValueError, "main"):
            release_source.verify(self.root, self.sha)

    def test_dirty_or_different_commit_is_rejected(self):
        (self.root / "file").write_text("dirty\n")
        with self.assertRaisesRegex(ValueError, "不干净"):
            release_source.verify(self.root, self.sha)

    def test_unpushed_local_main_commit_is_rejected(self):
        (self.root / "file").write_text("local only\n")
        subprocess.run(["git", "-C", str(self.root), "commit", "-qam", "本地未推送"], check=True)
        unpushed = subprocess.check_output(["git", "-C", str(self.root), "rev-parse", "HEAD"], text=True).strip()
        with self.assertRaisesRegex(ValueError, "远端 main"):
            release_source.verify(self.root, unpushed)

    def test_sha_missing_from_remote_main_is_rejected(self):
        subprocess.run(["git", "-C", str(self.root), "checkout", "--orphan", "other-history"], check=True, stdout=subprocess.DEVNULL)
        (self.root / "file").write_text("unrelated\n")
        subprocess.run(["git", "-C", str(self.root), "add", "file"], check=True)
        subprocess.run(["git", "-C", str(self.root), "commit", "-qm", "独立远端历史"], check=True)
        subprocess.run(["git", "-C", str(self.root), "push", "-q", "--force", "origin", "HEAD:refs/heads/main"], check=True)
        subprocess.run(["git", "-C", str(self.root), "checkout", "-q", "main"], check=True)
        with self.assertRaisesRegex(ValueError, "远端 main"):
            release_source.verify(self.root, self.sha)

    def test_valid_merged_ancestor_of_remote_main_is_accepted(self):
        (self.root / "file").write_text("remote descendant\n")
        subprocess.run(["git", "-C", str(self.root), "commit", "-qam", "远端后续提交"], check=True)
        subprocess.run(["git", "-C", str(self.root), "push", "-q", "origin", "main:main"], check=True)
        subprocess.run(["git", "-C", str(self.root), "reset", "-q", "--hard", self.sha], check=True)
        self.assertEqual(release_source.verify(self.root, self.sha), self.sha)


if __name__ == "__main__":
    unittest.main()
