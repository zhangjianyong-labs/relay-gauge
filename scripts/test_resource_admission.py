"""只在临时 Git 仓库和合成容量下验证本机重型任务准入。"""

from contextlib import redirect_stderr
import fcntl
import io
import multiprocessing
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from resource_admission import admit


GIB = 1024**3


def capacity(memory=8 * GIB, disk=8 * GIB, tmpfs=None, failure=None):
    storage = {"workspace": dict(kind="disk", free_bytes=disk, writable=True)}
    if tmpfs is not None:
        storage["temp"] = dict(kind="tmpfs", free_bytes=tmpfs, writable=True)
    return dict(storage=storage, ok=not failure, reason=failure, memory_available_bytes=memory,
                swap_free_bytes=8 * GIB, disk_free_bytes=disk, tmpfs_free_bytes=tmpfs)


class AdmissionTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.repo = Path(temp.name) / "main"
        self.repo.mkdir()
        env = patch.dict(os.environ, dict(PATH=os.environ["PATH"], HOME=temp.name,
                                          GIT_CONFIG_NOSYSTEM="1", GIT_ALLOW_PROTOCOL=""), clear=True)
        env.start()
        self.addCleanup(env.stop)
        self.git("init", "-q", "--template=")
        self.available = capacity()
        probe = patch("resource_capacity.probe", side_effect=self.measure)
        probe.start()
        self.addCleanup(probe.stop)
        self.output = io.StringIO()
        capture = redirect_stderr(self.output)
        capture.__enter__()
        self.addCleanup(capture.__exit__, None, None, None)

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.repo, check=True, stderr=subprocess.DEVNULL)

    def measure(self, *, heavy):
        self.assertIs(heavy, True)
        return self.available

    def test_reclaim_can_restore_requested_parallelism(self):
        self.available = capacity(failure="配额不足")

        def reclaim():
            self.available = capacity()

        with admit(self.repo, 8, reclaim) as actual:
            self.assertIs(self.available["ok"], True)
            self.assertEqual(actual, 8)
        self.assertNotIn("延后", self.output.getvalue())

    def test_reduce_only_new_load_after_reclaim(self):
        self.available = capacity(memory=GIB)

        def reclaim():
            self.available = capacity(memory=GIB + GIB // 4)

        with admit(self.repo, 8, reclaim) as actual:
            self.assertEqual(actual, 2)
        self.assertIn("降低", self.output.getvalue())
        self.assertNotIn("延后", self.output.getvalue())

    def test_storage_targets_limit_load_without_adding_tmpfs_or_swap(self):
        for sample, requested, expected in [(capacity(disk=GIB), 8, 1), (capacity(tmpfs=2 * GIB), 8, 4),
                                            (capacity(), 2, 2)]:
            self.available = sample
            with admit(self.repo, requested, lambda: None) as actual:
                self.assertEqual(actual, expected)

    def test_defer_then_pause_without_starting_and_allow_retry(self):
        self.available = capacity(failure="写入配额已耗尽")
        with patch("time.sleep") as wait:
            with self.assertRaisesRegex(RuntimeError, "暂停.*配额.*重试"):
                with admit(self.repo, 4, lambda: None):
                    self.fail("暂停期间不得启动")
            wait.assert_called_once()
        log = self.output.getvalue()
        self.assertLess(log.index("回收"), log.index("降低"))
        self.assertLess(log.index("降低"), log.index("延后"))
        self.available = capacity()
        with admit(self.repo, 4, lambda: self.fail("容量已恢复")) as actual:
            self.assertEqual(actual, 4)

    def test_recovery_during_delay_uses_full_request(self):
        self.available = capacity(failure="配额不足")

        def recover(seconds):
            self.assertTrue(0 < seconds < 2)
            self.available = capacity()

        with patch("time.sleep", side_effect=recover):
            with admit(self.repo, 8, lambda: None) as actual:
                self.assertEqual(actual, 8)

    def test_linked_worktree_can_only_claim_unreserved_headroom(self):
        other = self.repo.parent / "linked"
        self.git("worktree", "add", "-q", "--orphan", "-b", "linked", str(other))
        self.available = capacity(disk=2 * GIB)
        with admit(self.repo, 1, lambda: None):
            with admit(other, 8, lambda: None) as actual:
                self.assertEqual(actual, 1)
                with self.assertRaisesRegex(RuntimeError, "暂停.*重试"):
                    with admit(self.repo, 1, lambda: None):
                        self.fail("重复分配余量")
        with admit(other, 4, lambda: None) as restored:
            self.assertEqual(restored, 4)

    def test_optional_shm_does_not_block_disk_fallback(self):
        self.available = capacity(tmpfs=64 * 1024**2)
        self.available["storage"] = {
            "shm": dict(kind="tmpfs", free_bytes=64 * 1024**2, writable=None),
            "temp": dict(kind="disk", free_bytes=8 * GIB, writable=True),
        }
        with admit(self.repo, 8, lambda: self.fail("可回退磁盘")) as actual:
            self.assertEqual(actual, 8)
        self.available["storage"]["temp"] = dict(kind="tmpfs", free_bytes=GIB, writable=True)
        with admit(self.repo, 8, lambda: None) as actual:
            self.assertEqual(actual, 1)

    def test_busy_registry_does_not_wait_indefinitely_or_disclose_path(self):
        registry = self.repo / ".git" / "relay-gauge-admission"
        registry.mkdir(mode=0o700)
        fd = os.open(registry, os.O_DIRECTORY)
        self.addCleanup(os.close, fd)
        fcntl.flock(fd, fcntl.LOCK_EX)

        with patch("time.sleep"), self.assertRaisesRegex(RuntimeError, "暂停.*重试") as error:
            with admit(self.repo, 1, lambda: None):
                self.fail("不得绕过登记锁")
        self.assertNotIn(str(self.repo), str(error.exception))

    def test_abrupt_exit_frees_budget_without_claiming_cleanup_success(self):
        self.available = capacity(memory=GIB)
        context = multiprocessing.get_context("fork")
        ready = context.Event()
        release = context.Event()

        def run():
            with admit(self.repo, 1, lambda: None):
                ready.set()
                release.wait(5)
                os._exit(7)

        holder = context.Process(target=run)
        holder.start()
        try:
            self.assertTrue(ready.wait(5))
            with patch("time.sleep"), self.assertRaisesRegex(RuntimeError, "暂停"):
                with admit(self.repo, 1, lambda: None):
                    self.fail("进程仍在运行")
        finally:
            release.set()
            holder.join(6)
        self.assertEqual(holder.exitcode, 7)
        with admit(self.repo, 1, lambda: self.fail("中断后应可重试")) as actual:
            self.assertEqual(actual, 1)

    def test_paths_apply_to_every_recheck_and_only_write_targets_count(self):
        targets = {"workspace": self.repo}
        self.available = capacity(tmpfs=0)
        self.available["storage"] = {
            "workspace": dict(kind="disk", free_bytes=8 * GIB, writable=True),
            "shm": dict(kind="tmpfs", free_bytes=0, writable=None),
        }

        def measure(*, heavy, paths):
            self.assertTrue(heavy)
            self.assertEqual(paths, targets)
            return self.available

        def reclaim():
            self.available["storage"]["workspace"]["free_bytes"] = 8 * GIB

        self.available["storage"]["workspace"]["free_bytes"] = GIB
        with patch("resource_capacity.probe", side_effect=measure):
            with admit(self.repo, 8, reclaim, paths=targets) as actual:
                self.assertEqual(actual, 8)

    def test_no_confirmed_write_target_cannot_use_aggregate_space(self):
        self.available["storage"] = {}
        with patch("time.sleep"), self.assertRaisesRegex(RuntimeError, "暂停.*存储.*重试"):
            with admit(self.repo, 1, lambda: None):
                self.fail("无写入目标，不能依赖汇总余量")

    def test_reclaim_failure_pauses_without_exposing_raw_error(self):
        self.available = capacity(failure="配额不足")

        def failed():
            raise OSError("private detail")

        with self.assertRaisesRegex(RuntimeError, "暂停.*回收.*重试") as error:
            with admit(self.repo, 8, failed):
                self.fail("回收异常后不得启动")
        self.assertNotIn("private detail", str(error.exception))


if __name__ == "__main__":
    unittest.main()
