"""在临时 Git 仓库验证 Go 缓存边界。"""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

ENTRY = [sys.executable, "-I", "-B", str(Path(__file__).resolve().with_name("resource_go.py"))]


class GoCacheTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.repo = self.root / "repo"
        self.other = self.root / "other"
        self.tree = self.root / "linked"
        self.env = dict(HOME=str(self.root), PATH=str(self.root) + os.pathsep + os.defpath,
                        GOCACHE=str(self.root / "global"), GOMODCACHE=str(self.root / "modules"),
                        GOTOOLCHAIN="auto", GIT_CONFIG_NOSYSTEM="1", GIT_ALLOW_PROTOCOL="")
        for folder in (self.repo, self.other):
            subprocess.run(["git", "init", "-q", "--template=", folder], env=self.env, check=True)
        for command in (["-c", "user.name=Test", "-c", "user.email=test@example.org", "commit",
                         "--allow-empty", "-qm", "fixture"], ["worktree", "add", "-q", "--detach", self.tree]):
            subprocess.run(["git", *command], cwd=self.repo, env=self.env, check=True)
        go = self.root / "go"
        go.write_text('#!/bin/sh\nprintf "%s\\n" "$GOCACHE" "$GOMODCACHE" "$GOTOOLCHAIN" "$*"\n')
        go.chmod(0o700)

    def invoke(self, *args, cwd=None, ok=True):
        p = subprocess.run([*ENTRY, *args], cwd=cwd or self.repo, env=self.env,
                           text=True, capture_output=True, timeout=10)
        self.assertEqual(p.returncode == 0, ok, p.stderr)
        return p

    def test_shared_worktrees_separate_repositories_and_unchanged_ci(self):
        def probe(folder):
            cache, modules, toolchain, command = self.invoke("go", "build", "./...", cwd=folder).stdout.splitlines()
            self.assertEqual(modules, self.env["GOMODCACHE"])
            self.assertEqual(toolchain, "auto")
            self.assertEqual(command, "build -trimpath ./...")
            return cache

        cache = probe(self.repo)
        self.assertNotEqual(cache, self.env["GOCACHE"])
        self.assertEqual(cache, probe(self.tree))
        self.assertNotEqual(cache, probe(self.other))
        self.env["GITHUB_ACTIONS"] = "true"
        self.assertEqual(probe(self.repo), self.env["GOCACHE"])

    def test_snapshot_and_busy_reclaim(self):
        snapshot = json.loads(self.invoke("status").stdout)
        cache = Path(snapshot["path"])
        self.assertFalse(cache.parent.exists())
        self.assertEqual(snapshot["bytes"], 0)
        self.assertEqual(snapshot["kind"], "snapshot")
        (self.root / "go").write_text('#!/bin/sh\necho ready\nread unused\n')
        with subprocess.Popen([*ENTRY, "go", "test"], cwd=self.repo, env=self.env, text=True,
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE) as process:
            try:
                self.assertEqual(process.stdout.readline().strip(), "ready")
                self.assertGreater(json.loads(self.invoke("status", cwd=self.tree).stdout)["bytes"], 0)
                self.assertIn("正在使用", self.invoke("clean", cwd=self.tree, ok=False).stderr)
                self.assertTrue(cache.exists())
            finally:
                process.communicate("\n", timeout=5)
        self.assertIn("直接", self.invoke("clean").stderr)
        self.assertFalse(cache.exists())

    def test_refuses_unowned_links_overlaps_and_retention(self):
        cache = Path(self.invoke("go", "test").stdout.splitlines()[0])
        original = cache / "README"
        original.write_text("test")
        for name in (".keep", "link"):
            guard = cache / name
            if name == ".keep":
                guard.touch()
            else:
                guard.symlink_to(self.other)
            self.invoke("clean", ok=False)
            self.assertEqual(original.read_text(), "test")
            guard.unlink()
        self.env["GOMODCACHE"] = str(cache / "modules")
        self.invoke("clean", ok=False)
        self.env.pop("GOMODCACHE")
        saved = cache.rename(cache.with_name("saved"))
        cache.symlink_to(saved)
        self.invoke("clean", ok=False)
        self.assertEqual(original.read_text(), "test")
        cache.unlink()
        cache.mkdir(mode=0o700)
        self.invoke("clean", ok=False)

    def test_interrupted_delete_restores_data(self):
        import resource_go
        from unittest.mock import patch
        import shutil

        cache = Path(self.invoke("go", "test").stdout.splitlines()[0])
        data = cache / "README"
        data.write_text("test")
        remove = shutil.rmtree

        def interrupted(path, **kwargs):
            if path == cache:
                data.unlink()
                raise OSError
            remove(path, **kwargs)

        with patch("shutil.rmtree", interrupted), self.assertRaises(OSError):
            resource_go.reclaim(cache)
        self.assertEqual(data.read_text(), "test")
        self.invoke("clean")

    def test_baseline_distinguishes_growth_and_failures(self):
        from resource_go_baseline import trend, failure
        self.assertEqual(trend([42]), "snapshot")
        self.assertEqual(trend([42, 42, 42]), "stable")
        self.assertEqual(trend([42, 43, 44]), "increasing")
        self.assertEqual(trend([42, 43, 42]), "mixed")
        self.assertEqual(failure("clean", ""), "reclaim_refused")
        self.assertEqual(failure("build", "module lookup disabled by GOPROXY=off"), "offline_missing")
        self.assertEqual(failure("build", "syntax error"), "build_failed")
        self.assertEqual(failure("download", ""), "download_failed")

    def test_incomplete_recovery_and_go_config_writes_blocked(self):
        cache = Path(self.invoke("go", "test").stdout.splitlines()[0])
        for name in ("partial", "recovery"):
            guard = cache.parent / name
            guard.mkdir()
            self.invoke("go", "test", ok=False)
            self.invoke("clean", ok=False)
            guard.rmdir()
        self.invoke("go", "env", "-w", "GOCACHE=off", ok=False)
        self.invoke("go", "env", "-u", "GOCACHE", ok=False)

    def test_compiler_retains_lock_after_parent_exit(self):
        import select
        (self.root / "go").write_text('#!/bin/sh\necho "$GOCACHE"\nread unused\n')
        driver = """import sys
sys.path.insert(0, sys.argv[1])
import db_traffic, os
db_traffic.compile_test('test.bin', os.environ.copy())
"""
        with subprocess.Popen([sys.executable, "-I", "-B", "-c", driver, str(Path(ENTRY[-1]).parent)],
                              cwd=self.repo, env=self.env, text=True, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE) as parent:
            try:
                self.assertTrue(select.select([parent.stdout], [], [], 10)[0])
                cache = parent.stdout.readline().strip()
                parent.kill()
                parent.wait(timeout=5)
                self.assertEqual(cache, json.loads(self.invoke("status").stdout)["path"])
                self.invoke("clean", ok=False)
            finally:
                parent.stdin.close()
                self.assertEqual(parent.stdout.read(), "")
        self.invoke("clean")

    def test_backup_and_release_failure_have_distinct_outcomes(self):
        import resource_go
        from unittest.mock import patch
        import shutil

        cache = Path(self.invoke("go", "test").stdout.splitlines()[0])
        data = cache / "README"
        data.write_text("test")
        with patch("os.link", side_effect=OSError), self.assertRaises(OSError):
            resource_go.reclaim(cache)
        self.assertEqual(data.read_text(), "test")
        remove = shutil.rmtree

        def interrupted(path):
            if path.name == "recovery":
                raise OSError
            remove(path)

        with patch("shutil.rmtree", interrupted):
            self.assertFalse(resource_go.reclaim(cache))
        self.assertEqual((cache.parent / "recovery/README").read_text(), "test")
        self.invoke("go", "test", ok=False)
