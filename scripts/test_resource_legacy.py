"""仅在隔离的合成仓库中验证历史资源的预览和执行。"""

import fcntl
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import resource_legacy as legacy


class LegacyTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.home = Path(temp.name).resolve()
        env = patch.dict(os.environ, PATH=os.environ["PATH"], HOME=str(self.home),
                         GIT_CONFIG_NOSYSTEM="1", clear=True)
        env.start()
        self.addCleanup(env.stop)
        self.repo = self.home / "project"
        self.repo.mkdir()
        self.root = self.home / "private-tasks"
        self.root.mkdir(0o700)
        self.tree = self.root / "private-label"
        self.git("init", "-q")
        self.git("-c", "user.name=Test", "-c", "user.email=test@example.org",
                 "commit", "-qm", "base", "--allow-empty")
        self.git("worktree", "add", "-q", "--detach", str(self.tree))
        self.cache = self.tree / ".gocache"
        self.data = self.make_cache(self.cache)

        admin = Path((self.tree / ".git").read_text().strip().removeprefix("gitdir: "))
        self.release = admin / "exclusive-disposable-gocache"
        self.authorize()

    def authorize(self):
        info = self.cache.stat()
        self.release.write_bytes(f"{info.st_dev}:{info.st_ino}:{info.st_ctime_ns} ".encode()
                                 + os.fsencode(self.cache.name) + b"\n")
        self.release.chmod(0o600)

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.repo, check=True, capture_output=True)

    def make_cache(self, cache):
        cache.mkdir(0o700)
        (cache / "README").write_text(
            'This directory holds cached build artifacts from the Go build system.\n'
            'Run "go clean -cache" if the directory is getting too large.\n'
            'Run "go clean -fuzzcache" to delete the fuzz cache.\n'
            'See go.dev to learn more about Go.\n')
        (cache / "trim.txt").write_text("1700000000")
        data = b"synthetic build output"
        digest = hashlib.sha256(data).hexdigest()
        action = "ab" * 32
        output = cache / digest[:2] / (digest + "-d")
        output.parent.mkdir()
        output.write_bytes(data)
        index = cache / "ab" / (action + "-a")
        index.parent.mkdir()
        index.write_text(f"v1 {action} {digest} {len(data):20d} {1700000000000000000:20d}\n")
        for path in cache.rglob("*"):
            path.chmod(0o700 if path.is_dir() else 0o600)
        return output

    def preview(self):
        rows = legacy.preview(self.repo, self.root)
        self.assertNotIn("private-label", json.dumps(rows))
        self.assertNotIn(str(self.home), json.dumps(rows))
        return rows

    def test_preview_requires_registered_project_worktree_not_just_cache_shape(self):
        unrelated = self.make_cache(self.root / "gocache")
        rows = self.preview()
        self.assertCountEqual([row["status"] for row in rows], ["eligible", "unknown"])
        item, = [row for row in rows if row["status"] == "eligible"]
        self.assertGreaterEqual(item["estimated_bytes"], self.data.stat().st_size)
        self.assertTrue(item["reason"])
        self.assertEqual(self.preview(), rows)
        self.assertTrue(self.data.exists() and unrelated.exists())

    def test_only_matching_go_index_and_data_without_extra_content_qualify(self):
        for extra in ("report.json", ".keep", "ff", "README", "trim.txt", "ab/" + "cd" * 32 + "-d"):
            with self.subTest(extra=extra):
                path = self.cache / extra
                old = path.read_bytes() if path.exists() else None
                path.write_bytes(b"valuable")
                self.authorize()
                self.assertIn(self.preview()[0]["status"], ("protected", "unknown"))
                if old is None:
                    path.unlink()
                else:
                    path.write_bytes(old)
        self.data.write_bytes(b"x" * self.data.stat().st_size)
        self.assertNotEqual(self.preview()[0]["status"], "eligible")

    def test_private_scope_only_and_unproven_kinds_reported(self):
        (self.tree / ".venv").mkdir()
        (self.tree / "build").mkdir()
        (self.tree / "relaygauge").write_text("important")
        rows = self.preview()
        self.assertEqual(len(rows), 4)
        self.assertEqual(sum(r["status"] == "eligible" for r in rows), 1)
        self.root.chmod(0o755)
        self.assertFalse(any(r["status"] == "eligible" for r in self.preview()))
        self.root.chmod(0o700)
        alias = self.home / "alias"
        alias.symlink_to(self.root, target_is_directory=True)
        self.assertFalse(any(r["status"] == "eligible" for r in legacy.preview(self.repo, alias)))

    def test_tracked_locked_or_disconnected_tree_is_not_exclusive(self):
        self.git("worktree", "lock", str(self.tree))
        self.assertEqual(self.preview()[0]["status"], "protected")
        self.git("worktree", "unlock", str(self.tree))
        self.git("-C", str(self.tree), "add", "-f", ".gocache")
        self.assertEqual(self.preview()[0]["status"], "protected")
        self.git("-C", str(self.tree), "reset", "-q")
        (self.tree / ".git").unlink()
        self.assertNotEqual(self.preview()[0]["status"], "eligible")

    def test_lock_open_file_and_configured_global_cache_veto_preview(self):
        fd = os.open(self.cache, os.O_RDONLY | os.O_DIRECTORY)
        try:
            fcntl.flock(fd, fcntl.LOCK_SH)
            self.assertEqual(self.preview()[0]["status"], "busy")
        finally:
            os.close(fd)
        with self.data.open("rb"):
            self.assertEqual(self.preview()[0]["status"], "busy")
        with patch.dict(os.environ, GOCACHE=str(self.cache)):
            self.assertEqual(self.preview()[0]["status"], "protected")

    def test_git_and_valid_cache_are_not_a_release_authorization(self):
        self.release.unlink()
        self.assertEqual(self.preview()[0]["status"], "unknown")
        self.authorize()
        self.cache.rename(self.tree / "saved")
        self.data = self.make_cache(self.cache)
        self.assertNotEqual(self.preview()[0]["status"], "eligible")

    def test_cleanup_is_selected_redacted_and_never_counts_twice(self):
        unrelated = self.make_cache(self.root / "gocache")
        (self.tree / ".venv").mkdir()
        rows = self.preview()
        item, = [r for r in rows if r["status"] == "eligible"]
        self.assertEqual(legacy.cleanup(self.repo, self.root, []), [])
        self.assertTrue(self.cache.exists())
        result = legacy.cleanup(self.repo, self.root, rows)
        self.assertNotIn(str(self.home), json.dumps(result))
        self.assertCountEqual([r["status"] for r in result], ["removed", "retained", "retained"])
        self.assertFalse(self.cache.exists())
        self.assertTrue(unrelated.exists() and (self.tree / ".venv").is_dir())
        again, = legacy.cleanup(self.repo, self.root, [item])
        self.assertEqual((again["status"], again["actual_bytes"]), ("retained", 0))

    def test_stale_preview_denies_changes_even_with_new_valid_release(self):
        rows = self.preview()
        self.cache.rename(self.tree / "old")
        self.data = self.make_cache(self.cache)
        self.authorize()
        self.assertEqual(self.preview()[0]["status"], "eligible")
        self.assertEqual(legacy.cleanup(self.repo, self.root, rows)[0]["status"], "retained")
        self.assertTrue(self.data.exists())
        rows = self.preview()
        self.data.write_bytes(self.data.read_bytes())
        self.assertEqual(legacy.cleanup(self.repo, self.root, rows)[0]["status"], "retained")
        self.assertTrue(self.data.exists())

    def test_execution_rechecks_use_links_keep_and_revocation(self):
        rows = self.preview()
        with self.data.open("rb"):
            self.assertEqual(legacy.cleanup(self.repo, self.root, rows)[0]["status"], "retained")
        for path in (self.root / ".keep", self.cache / ".keep"):
            path.touch()
            self.assertEqual(legacy.cleanup(self.repo, self.root, rows)[0]["status"], "retained")
            path.unlink()
        self.authorize()
        rows = self.preview()
        self.release.unlink()
        self.assertEqual(legacy.cleanup(self.repo, self.root, rows)[0]["status"], "retained")
        self.authorize()
        rows = self.preview()
        saved = self.cache.rename(self.home / "saved")
        self.cache.symlink_to(saved)
        self.assertEqual(legacy.cleanup(self.repo, self.root, rows)[0]["status"], "retained")
        self.assertTrue(self.data.exists())

    def test_no_hardlink_or_nested_symlink_and_no_shared_cache_alias(self):
        copy = self.home / "evidence"
        os.link(self.data, copy)
        self.assertNotEqual(self.preview()[0]["status"], "eligible")
        self.data.unlink()
        self.data.symlink_to(copy)
        self.assertNotEqual(self.preview()[0]["status"], "eligible")
        self.data.unlink()
        copy.rename(self.data)
        alias = self.home / "global"
        alias.symlink_to(self.cache)
        with patch.dict(os.environ, GOCACHE=str(alias)):
            self.assertEqual(self.preview()[0]["status"], "protected")
        self.cache.chmod(0o755)
        self.authorize()
        self.assertNotEqual(self.preview()[0]["status"], "eligible")

    def test_parallel_cleaners_remove_at_most_once(self):
        from concurrent.futures import ThreadPoolExecutor

        rows = self.preview()
        with ThreadPoolExecutor(max_workers=2) as pool:
            results = list(pool.map(lambda _: legacy.cleanup(self.repo, self.root, rows)[0], range(2)))
        self.assertCountEqual([r["status"] for r in results], ["removed", "retained"])

    def test_restarted_process_using_cache_without_open_files_is_busy(self):
        rows = self.preview()
        with subprocess.Popen([sys.executable, "-B", "-c", "import sys; print(1, flush=True); input()"],
                              env=dict(os.environ, GOCACHE=str(self.cache)),
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as child:
            try:
                self.assertEqual(child.stdout.readline(), b"1\n")
                self.assertEqual(self.preview()[0]["status"], "busy")
                self.assertEqual(legacy.cleanup(self.repo, self.root, rows)[0]["status"], "retained")
            finally:
                child.communicate(b"\n")
        self.assertTrue(self.data.exists())

    def test_failed_and_partial_deletions_are_not_counted_as_success(self):
        rows = self.preview()
        with patch("os.unlink", side_effect=PermissionError):
            result, = legacy.cleanup(self.repo, self.root, rows)
        self.assertEqual(result["status"], "failed")
        with patch("os.rmdir", side_effect=PermissionError):
            result, = legacy.cleanup(self.repo, self.root, rows)
        self.assertEqual(result["status"], "partial")
        self.assertIsNone(result["actual_bytes"])
        self.assertEqual(legacy.cleanup(self.repo, self.root, rows)[0]["status"], "retained")

    def test_revocation_during_content_check_prevents_first_unlink(self):
        rows = self.preview()
        original = os.readlink

        def revoke(path, *args, **kwargs):
            if self.release.exists() and str(path).startswith("/proc/"):
                self.release.unlink(missing_ok=True)
            return original(path, *args, **kwargs)

        with patch("os.readlink", side_effect=revoke):
            result, = legacy.cleanup(self.repo, self.root, rows)
        self.assertEqual(result["status"], "retained")
        self.assertTrue(self.data.exists())

    def test_trailing_data_and_shared_parent_veto_release(self):
        with patch.dict(os.environ, GOCACHE=str(self.tree)):
            self.assertNotEqual(self.preview()[0]["status"], "eligible")
        index, = self.cache.glob("*/*-a")
        with index.open("ab") as stream:
            stream.write(b"private")
        self.assertNotEqual(self.preview()[0]["status"], "eligible")
