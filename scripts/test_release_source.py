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


if __name__ == "__main__":
    unittest.main()
