"""受管临时资源入口：只在隔离的合成仓库登记和预览。"""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import resource_inventory as inv


class InventoryTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.repo = Path(temp.name).resolve()
        self.env = dict(PATH=os.environ["PATH"], HOME=str(self.repo), GIT_CONFIG_NOSYSTEM="1")
        self.git("init", "-q")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.repo, env=self.env, check=True)

    def preview(self, action="preview"):
        result = subprocess.run([sys.executable, "-B", inv.__file__, action], cwd=self.repo,
                                env=self.env, check=True, capture_output=True, text=True)
        self.assertNotIn(str(self.repo), result.stdout + result.stderr)
        self.assertNotIn("private-label", result.stdout + result.stderr)
        return json.loads(result.stdout)

    def test_view_and_preview_do_not_create_storage(self):
        before = list(self.repo.rglob("*"))
        self.assertEqual(self.preview("list"), [])
        self.assertEqual(self.preview(), [])
        self.assertEqual(list(self.repo.rglob("*")), before)

    def test_distinct_runs_remain_busy_until_release(self):
        with inv.managed_run(self.repo, "private-label", kind="test-instance") as first:
            with inv.managed_run(self.repo, "second", kind="script") as second:
                self.assertEqual(first.path.parent.stat().st_mode & 0o777, 0o700)
                self.assertEqual(first.path.stat().st_mode & 0o777, 0o700)
                rows = self.preview()
                self.assertEqual({r["resource_id"] for r in rows}, {first.resource_id, second.resource_id})
                self.assertEqual({r["kind"] for r in rows}, {"test-instance", "script"})
                for key in ("task_id", "run_id"):
                    self.assertEqual(len({r[key] for r in rows}), 2)
                self.assertTrue(all(r["ownership"] == "exclusive" and r["status"] == "busy" for r in rows))
            self.assertEqual({r["resource_id"]: r["status"] for r in inv.inventory(self.repo)},
                             {first.resource_id: "busy", second.resource_id: "eligible"})
        self.assertTrue(all(r["status"] == "eligible" for r in self.preview()))

    def test_claim_rechecks_contents_identity_and_lease(self):
        with inv.managed_run(self.repo, kind="log") as lease:
            log = lease.path / "private-label"
            log.write_bytes(b"log")
        original = self.preview()[0]
        self.assertGreaterEqual(original["estimated_bytes"], log.stat().st_blocks * 512)
        with inv.claim(self.repo, original) as held:
            self.assertEqual(held.path, lease.path)
            self.assertEqual(self.preview()[0]["status"], "busy")
            with inv.claim(self.repo, original) as other:
                self.assertIsNone(other)
        log.write_bytes(b"new")
        with inv.claim(self.repo, original) as changed:
            self.assertIsNone(changed)
        updated = self.preview()[0]
        self.assertNotEqual(original["fingerprint"], updated["fingerprint"])
        old = lease.path.rename(self.repo / "saved")
        lease.path.mkdir(mode=0o700)
        (old / inv.OWNER_FILE).rename(lease.path / inv.OWNER_FILE)
        self.assertEqual(self.preview()[0]["status"], "unknown")
        with inv.claim(self.repo, updated) as changed:
            self.assertIsNone(changed)

    def test_protection_and_unsafe_entries_override_a_previous_preview(self):
        with inv.managed_run(self.repo) as lease:
            nested = lease.path / "tmp"
            nested.mkdir()
        original = self.preview()[0]
        outside = self.repo / "private-label"
        outside.write_bytes(b"keep")
        for name, status in ((".keep", "protected"), ("evidence.json", "protected"),
                             ("backup.sql", "protected"), ("user-data", "protected"),
                             ("link", "unknown"), ("alias", "unknown")):
            with self.subTest(name=name):
                added = nested / name
                if name == "link":
                    added.symlink_to(outside)
                elif name == "alias":
                    os.link(outside, added)
                else:
                    added.touch()
                row = inv.inventory(self.repo)[0]
                self.assertEqual(row["status"], status)
                self.assertNotIn("fingerprint", row)
                with inv.claim(self.repo, original) as target:
                    self.assertIsNone(target)
                added.unlink()
        self.assertEqual(outside.read_bytes(), b"keep")

    def test_open_file_and_process_working_directory_prevent_reclaim(self):
        with inv.managed_run(self.repo) as lease:
            log = lease.path / "test.log"
            log.touch()
        before = inv.inventory(self.repo)[0]
        with log.open("rb"):
            self.assertEqual(inv.inventory(self.repo)[0]["status"], "busy")
            with inv.claim(self.repo, before) as target:
                self.assertIsNone(target)
        with subprocess.Popen([sys.executable, "-c", "input()"], cwd=lease.path,
                              stdin=subprocess.PIPE, env=self.env) as child:
            try:
                self.assertEqual(self.preview()[0]["status"], "busy")
            finally:
                child.communicate(b"done\n", timeout=5)
        self.assertEqual(inv.inventory(self.repo), [before])

    def test_shared_references_are_counted_once_and_never_claimed(self):
        shared = {"build-cache": "private-label", "dependency": "toolchain"}
        with inv.managed_run(self.repo, references=dict(shared, worktree="first", process="child",
                                                       report="formal", **{"user-data": "user",
                                                                           "backup": "archive"})) as first:
            with inv.managed_run(self.repo, references=dict(shared, worktree="second")) as second:
                rows = self.preview()
                self.assertEqual(len(rows), 10)
                self.assertEqual(sum(row["kind"] == "worktree" for row in rows), 2)
                for kind in shared:
                    row, = (r for r in rows if r["kind"] == kind)
                    self.assertEqual(row["ownership"], "shared")
                    self.assertEqual(set(row["run_ids"]), {first.run_id, second.run_id})
                for row in rows:
                    if row["kind"] != "scratch":
                        self.assertEqual(row["status"], "protected")
                        self.assertTrue(row["reason"])
                        self.assertIsNone(row["estimated_bytes"])
                        with inv.claim(self.repo, dict(row, status="eligible")) as target:
                            self.assertIsNone(target)

    def test_invalid_kind_external_directory_and_linked_root_cannot_be_authorized(self):
        for kind in ("report", "backup", "worktree", "user-data", "private-label"):
            with self.assertRaises(RuntimeError):
                with inv.managed_run(self.repo, kind=kind):
                    self.fail("不可登记为可再生目录")
        with inv.managed_run(self.repo) as lease:
            parent = lease.path.parent
        item = inv.inventory(self.repo)[0]
        for name in (str(self.repo), "..", "../" + lease.resource_id):
            with inv.claim(self.repo, dict(item, resource_id=name)) as target:
                self.assertIsNone(target)
        saved = parent.rename(self.repo / "private-label")
        parent.symlink_to(saved, target_is_directory=True)
        self.assertEqual(self.preview()[0]["status"], "unknown")
        with inv.claim(self.repo, item) as target:
            self.assertIsNone(target)
        with self.assertRaises(RuntimeError):
            with inv.managed_run(self.repo):
                self.fail("不能写入链接根目录")
        self.assertEqual(list(saved.iterdir()), [saved / lease.resource_id])

    def test_permissive_or_replaced_marker_never_authorizes_claim(self):
        with inv.managed_run(self.repo) as lease:
            marker = lease.path / inv.OWNER_FILE
        original = inv.inventory(self.repo)[0]
        marker.chmod(0o644)
        self.assertEqual(inv.inventory(self.repo)[0]["status"], "unknown")
        marker.chmod(0o600)
        previous = marker.rename(self.repo / "old")
        marker.write_bytes(previous.read_bytes())
        marker.chmod(0o600)
        self.assertEqual(self.preview()[0]["status"], "unknown")
        with inv.claim(self.repo, original) as held:
            self.assertIsNone(held)

    def test_linked_worktrees_share_inventory_and_distinguish_tasks(self):
        self.git("-c", "user.name=fixture", "-c", "user.email=dev@example.com",
                 "commit", "--allow-empty", "-qm", "fixture")
        other = self.repo / "linked"
        self.git("worktree", "add", "--detach", "-q", str(other))
        with inv.managed_run(self.repo) as a, inv.managed_run(other) as b:
            self.assertNotEqual(a.task_id, b.task_id)
            self.assertEqual(inv.inventory(self.repo), inv.inventory(other))
        self.assertEqual(len(inv.inventory(other)), 2)

    def test_child_inheriting_lease_prevents_early_reclaim(self):
        with inv.managed_run(self.repo) as lease:
            child = subprocess.Popen([sys.executable, "-c", "input()"], cwd=self.repo, env=self.env,
                                     pass_fds=(lease.fd,), stdin=subprocess.PIPE)
        with child:
            try:
                self.assertEqual(self.preview()[0]["status"], "busy")
            finally:
                child.communicate(b"done\n", timeout=5)
        self.assertEqual(self.preview()[0]["status"], "eligible")

    def test_rewritten_registration_cannot_change_task_ownership(self):
        with inv.managed_run(self.repo) as lease:
            marker = lease.path / inv.OWNER_FILE
        data = json.loads(marker.read_bytes())
        data["task_id"] = "b" * 32
        marker.write_text(json.dumps(data))
        self.assertEqual(self.preview()[0]["status"], "unknown")

    def test_retention_on_private_root_blocks_all_claims(self):
        with inv.managed_run(self.repo) as lease:
            pass
        old = inv.inventory(self.repo)[0]
        (lease.path.parent / ".keep").touch()
        row, = inv.inventory(self.repo)
        self.assertEqual(row["status"], "protected")
        with inv.claim(self.repo, old) as target:
            self.assertIsNone(target)

    def test_retiring_marker_does_not_authorize_new_contents_or_another_directory(self):
        with inv.managed_run(self.repo) as lease:
            marker = lease.path / inv.OWNER_FILE
        staged = lease.path.parent / (".retiring-" + "a" * 32)
        os.link(marker, staged)
        original, = self.preview()
        self.assertEqual(original["status"], "eligible")
        marker.unlink()
        self.assertEqual(self.preview()[0]["status"], "eligible")
        with inv.claim(self.repo, original) as held:
            self.assertIsNone(held)
        (lease.path / "new").touch()
        self.assertEqual(self.preview()[0]["status"], "unknown")
        lease.path.rename(self.repo / "old")
        lease.path.mkdir(mode=0o700)
        self.assertEqual(self.preview()[0]["status"], "unknown")
        self.assertTrue(staged.exists())
