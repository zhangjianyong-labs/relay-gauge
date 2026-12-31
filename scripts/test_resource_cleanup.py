"""本机资源回收：只使用隔离临时仓库及合成资源。"""

from concurrent.futures import ThreadPoolExecutor
from contextlib import redirect_stderr
import io
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import threading
import tempfile
import unittest
from unittest.mock import patch

import resource_inventory as inv
import resource_cleanup as rc


class CleanupTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.repo = Path(temp.name).resolve()
        env = patch.dict(os.environ, {
            "PATH": os.environ["PATH"], "HOME": str(self.repo), "GIT_CONFIG_NOSYSTEM": "1",
        }, clear=True)
        env.start()
        self.addCleanup(env.stop)
        subprocess.run(["git", "init", "-q"], cwd=self.repo, check=True)

    def scratch(self):
        with inv.managed_run(self.repo) as lease:
            folder = lease.path / "nested"
            folder.mkdir()
            (folder / "data").write_bytes(b"x" * 8192)
        return lease.path

    def test_remove_preview_once_and_report_without_paths(self):
        path = self.scratch()
        preview = inv.inventory(self.repo)
        self.assertEqual(preview[0]["status"], "eligible", preview[0]["reason"])
        removed, = rc.cleanup(self.repo, preview)
        self.assertFalse(path.exists())
        self.assertEqual(removed["status"], "removed")
        self.assertEqual(removed["estimated_bytes"], preview[0]["estimated_bytes"])
        self.assertIsNone(removed["actual_bytes"])
        self.assertTrue(removed["actual_reason"])
        self.assertNotIn(str(self.repo), json.dumps(removed))
        again, = rc.cleanup(self.repo, preview)
        self.assertEqual((again["status"], again["actual_bytes"]), ("retained", 0))
        self.assertEqual(rc.cleanup(self.repo, inv.inventory(self.repo)), [])

    def test_partial_failure_preserves_identity_for_new_preview(self):
        path = self.scratch()
        preview = inv.inventory(self.repo)
        self.assertEqual(preview[0]["status"], "eligible", preview[0]["reason"])
        rmdir = os.rmdir

        def fail_last(name, **kwargs):
            if name == path.name:
                raise PermissionError(str(path))
            return rmdir(name, **kwargs)

        with patch("os.rmdir", fail_last):
            result, = rc.cleanup(self.repo, preview)
        self.assertEqual(result["status"], "partial")
        self.assertIsNone(result["actual_bytes"])
        self.assertNotIn(str(self.repo), json.dumps(result))
        self.assertFalse((path / "nested").exists())
        self.assertEqual(rc.cleanup(self.repo, preview)[0]["status"], "retained")
        retry, = rc.cleanup(self.repo, inv.inventory(self.repo))
        self.assertEqual(retry["status"], "removed")
        self.assertFalse(path.exists())

    def test_scope_collects_abandoned_on_entry_and_only_its_run_on_exit(self):
        abandoned = self.scratch()
        with inv.managed_run(self.repo) as busy:
            with rc.run_scope(self.repo, "a" * 32) as lease:
                self.assertFalse(abandoned.exists())
                self.assertTrue(lease.path.is_dir())
                self.assertEqual(lease.run_id, "a" * 32)
                with inv.managed_run(self.repo, run_id=lease.run_id, kind="log") as log:
                    pass
                other = self.scratch()
            self.assertTrue(other.exists())
            self.assertTrue(busy.path.exists())
            self.assertFalse(log.path.exists())
            self.assertFalse(lease.path.exists())

    def test_task_error_or_interrupt_is_propagated_after_reclaim(self):
        for error in (ValueError("task"), KeyboardInterrupt(), SystemExit(7)):
            with self.subTest(error=type(error).__name__):
                with self.assertRaises(type(error)) as raised:
                    with rc.run_scope(self.repo, "b" * 32) as lease:
                        raise error
                self.assertIs(raised.exception, error)
                self.assertFalse(lease.path.exists())

    def test_scope_reports_failure_and_does_not_mask_task_error(self):
        for error in (None, ValueError("task")):
            output = io.StringIO()
            with redirect_stderr(output), patch("os.unlink", side_effect=PermissionError(str(self.repo))):
                with self.assertRaises(type(error) if error else RuntimeError) as raised:
                    with rc.run_scope(self.repo, "c" * 32) as lease:
                        (lease.path / "data").touch()
                        if error:
                            raise error
            if error:
                self.assertIs(raised.exception, error)
            self.assertIn("failed", output.getvalue())
            self.assertNotIn(str(self.repo), output.getvalue())
            self.assertTrue(lease.path.exists())
            self.assertEqual(rc.cleanup(self.repo, inv.inventory(self.repo))[0]["status"], "removed")

    def test_protected_unknown_and_busy_have_distinct_reasons(self):
        protected = self.scratch()
        (protected / ".keep").touch()
        unknown = self.scratch()
        (unknown / "link").symlink_to(self.repo)
        with inv.managed_run(self.repo) as busy:
            rows = rc.cleanup(self.repo, inv.inventory(self.repo))
            self.assertEqual([r["status"] for r in rows], ["retained"] * 3)
            self.assertEqual(len({r["reason"] for r in rows}), 3)
            self.assertTrue(all(path.exists() for path in (protected, unknown, busy.path)))

    def test_stale_preview_cannot_cross_protection_or_ownership_boundary(self):
        protected, replaced, linked, occupied = (self.scratch() for _ in range(4))
        preview = inv.inventory(self.repo)
        self.assertEqual([r["status"] for r in preview], ["eligible"] * 4)
        (protected / ".keep").touch()
        saved = replaced.rename(self.repo / "saved")
        replaced.mkdir(mode=0o700)
        (replaced / "new").touch()
        (linked / "jump").symlink_to(saved)
        with (occupied / "nested/data").open("rb"):
            results = rc.cleanup(self.repo, preview)
        self.assertEqual([r["status"] for r in results], ["retained"] * 4)
        self.assertTrue((replaced / "new").exists())
        for root in (protected, saved, linked, occupied):
            self.assertTrue((root / "nested/data").exists())

    def test_two_cleaners_can_only_count_one_removal(self):
        path = self.scratch()
        preview = inv.inventory(self.repo)
        deleting = threading.Event()
        resume = threading.Event()
        unlink = os.unlink

        def pause(name, **kwargs):
            if name == "data":
                deleting.set()
                if not resume.wait(10):
                    raise TimeoutError
            unlink(name, **kwargs)

        with ThreadPoolExecutor(1) as pool, patch("os.unlink", pause):
            first = pool.submit(rc.cleanup, self.repo, preview)
            try:
                self.assertTrue(deleting.wait(10))
                second, = rc.cleanup(self.repo, preview)
                self.assertEqual((second["status"], second["actual_bytes"]), ("retained", 0))
            finally:
                resume.set()
            self.assertEqual(first.result()[0]["status"], "removed")
        self.assertFalse(path.exists())

    def test_killed_run_is_rechecked_next_time(self):
        code = """
import os, signal
from pathlib import Path
from resource_cleanup import run_scope
with run_scope(Path.cwd(), "d" * 32) as lease:
    (lease.path / "data").touch()
    os.kill(os.getpid(), signal.SIGKILL)
"""
        paths = [str(Path(module.__file__).resolve().parent) for module in (rc, inv)]
        result = subprocess.run([sys.executable, "-B", "-c", code], cwd=self.repo,
                                env=dict(os.environ, PYTHONPATH=os.pathsep.join(paths)))
        self.assertEqual(result.returncode, -signal.SIGKILL)
        abandoned, = inv.inventory(self.repo)
        self.assertEqual(abandoned["status"], "eligible")
        with rc.run_scope(self.repo, "e" * 32) as lease:
            self.assertEqual([r["resource_id"] for r in inv.inventory(self.repo)], [lease.resource_id])
        self.assertEqual(inv.inventory(self.repo), [])

    def test_scope_registers_shared_dependency_but_never_reclaims_it(self):
        dependency = self.repo / "private-dependency"
        dependency.mkdir()
        with redirect_stderr(io.StringIO()) as output:
            with rc.run_scope(self.repo, "f" * 32, references={"dependency": dependency}) as lease:
                shared, = [r for r in inv.inventory(self.repo) if r["kind"] == "dependency"]
                self.assertEqual(shared["ownership"], "shared")
                self.assertIn(lease.run_id, shared["run_ids"])
        self.assertFalse(lease.path.exists())
        self.assertTrue(dependency.exists())
        self.assertNotIn(str(dependency), output.getvalue())

    def test_admission_sweep_reclaims_only_idle_resources_and_signals_failure(self):
        idle = self.scratch()
        with inv.managed_run(self.repo) as busy, redirect_stderr(io.StringIO()) as output:
            with patch("os.unlink", side_effect=PermissionError), self.assertRaises(RuntimeError):
                rc.sweep(self.repo)
            self.assertIn("failed", output.getvalue())
            self.assertTrue(idle.exists())
            rc.sweep(self.repo)
            self.assertFalse(idle.exists())
            self.assertTrue(busy.path.exists())

    def test_cleanup_failure_stops_later_writes(self):
        self.scratch()
        self.scratch()
        preview = inv.inventory(self.repo)
        unlink = os.unlink
        failed_once = False

        def fail_first(name, **kwargs):
            nonlocal failed_once
            if name == "data" and not failed_once:
                failed_once = True
                raise PermissionError
            unlink(name, **kwargs)

        with patch("os.unlink", fail_first):
            failed, skipped = rc.cleanup(self.repo, preview)
        self.assertEqual([failed["status"], skipped["status"]], ["failed", "retained"])
        self.assertEqual(inv.inventory(self.repo), preview)

    def test_changes_during_removal_stop_at_verified_snapshot(self):
        for change in ("replace", "add", "protect"):
            with self.subTest(change=change):
                with inv.managed_run(self.repo) as lease:
                    first = lease.path / "a"
                    first.touch()
                    second = lease.path / "b"
                    second.touch()
                preview = [r for r in inv.inventory(self.repo) if r["resource_id"] == lease.resource_id]
                unlink = os.unlink

                def mutate(name, **kwargs):
                    unlink(name, **kwargs)
                    if name == "a":
                        if change == "replace":
                            second.rename(self.repo / "old")
                            second.write_bytes(b"new")
                        elif change == "add":
                            (lease.path / "new").touch()
                        else:
                            (lease.path.parent / ".keep").touch()

                with patch("os.unlink", mutate):
                    row, = rc.cleanup(self.repo, preview)
                self.assertEqual(row["status"], "partial")
                self.assertTrue(second.exists())
                if change == "replace":
                    self.assertEqual(second.read_bytes(), b"new")
                if change == "add":
                    self.assertTrue((lease.path / "new").exists())
                self.assertTrue((lease.path / inv.OWNER_FILE).exists())

    def test_kill_during_marker_retirement_is_retryable(self):
        code = """
import os, signal, sys
from pathlib import Path
import resource_cleanup as rc
import resource_inventory as inv
def interrupt(event, args):
    if (sys.argv[1] == "linked" and event == "os.remove" and args[0] == inv.OWNER_FILE
            or sys.argv[1] == "unlinked" and event == "os.rmdir"
            or sys.argv[1] == "empty" and event == "os.remove" and args[0].startswith(".retiring-")):
        os.kill(os.getpid(), signal.SIGKILL)
sys.addaudithook(interrupt)
rc.sweep(Path.cwd())
"""
        for stage in ("linked", "unlinked", "empty"):
            with self.subTest(stage=stage):
                with inv.managed_run(self.repo) as lease:
                    pass
                result = subprocess.run([sys.executable, "-B", "-c", code, stage], cwd=self.repo,
                                        env=dict(os.environ, PYTHONPATH=str(Path(rc.__file__).parent)))
                self.assertEqual(result.returncode, -signal.SIGKILL)
                before = list(lease.path.parent.rglob("*"))
                preview = inv.inventory(self.repo)
                self.assertEqual(list(lease.path.parent.rglob("*")), before)
                self.assertEqual([r["status"] for r in rc.cleanup(self.repo, preview)], ["removed"])
                self.assertEqual(list(lease.path.parent.iterdir()), [])

    def test_moved_subdirectory_is_not_cleared_through_open_descriptor(self):
        path = self.scratch()
        nested = path / "nested"
        (nested / "next").touch()
        saved = self.repo / "saved"
        unlink = os.unlink

        def move(name, **kwargs):
            unlink(name, **kwargs)
            if name == "data":
                nested.rename(saved)
                nested.mkdir()

        with patch("os.unlink", move):
            row, = rc.cleanup(self.repo, inv.inventory(self.repo))
        self.assertEqual(row["status"], "partial")
        self.assertTrue((saved / "next").exists())
        self.assertTrue(nested.exists())

    def test_new_protection_in_ancestor_stops_nested_removal(self):
        path = self.scratch()
        nested = path / "nested"
        (nested / "next").touch()
        unlink = os.unlink

        def protect(name, **kwargs):
            unlink(name, **kwargs)
            if name == "data":
                (path / "evidence.json").touch()

        with patch("os.unlink", protect):
            row, = rc.cleanup(self.repo, inv.inventory(self.repo))
        self.assertEqual(row["status"], "partial")
        self.assertTrue((nested / "next").exists())
        self.assertEqual(inv.inventory(self.repo)[0]["status"], "protected")
