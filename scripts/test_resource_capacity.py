"""本机预检的公开容量判定；仅在隔离目录模拟系统资源。"""

import errno
import json
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from resource_capacity import probe


class CapacityTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.paths = {"workspace": self.root}
        disk = patch("shutil.disk_usage", return_value=SimpleNamespace(free=8 * 1024**3))
        self.disk = disk.start()
        self.addCleanup(disk.stop)
        device = self.root.stat().st_dev
        self.mount = f"1 2 {os.major(device)}:{os.minor(device)} / / rw - "
        self.files = {
            "/proc/self/cgroup": "0::/",
            "/proc/meminfo": "MemAvailable: 8388608 kB\nSwapFree: 0 kB\n",
            "/proc/self/mountinfo": self.mount + "ext4 example rw",
        }
        memory = patch.object(Path, "read_text", autospec=True, side_effect=self.read_system)
        memory.start()
        self.addCleanup(memory.stop)

    def read_system(self, path, **kwargs):
        if str(path) not in self.files:
            raise FileNotFoundError
        return self.files[str(path)]

    def test_quota_at_sync_overrides_free_space_without_leaks(self):
        fault = OSError(errno.EDQUOT, "private detail", str(self.root))
        with patch("os.fsync", side_effect=fault):
            report = probe(heavy=True, paths=self.paths)
        self.assertIs(report["ok"], False)
        self.assertIn("配额", report["reason"])
        self.assertIn("重型", report["reason"])
        self.assertIn("重试", report["reason"])
        self.assertNotIn(str(self.root), json.dumps(report))
        self.assertNotIn("private detail", json.dumps(report))
        self.assertEqual(list(self.root.iterdir()), [])

    def test_available_memory_swap_and_shared_storage(self):
        self.paths["temp"] = self.root
        report = probe(heavy=True, paths=self.paths)
        self.assertIs(report["ok"], True, report)
        self.assertEqual(report["memory_available_bytes"], 8589934592)
        self.assertEqual(report["swap_free_bytes"], 0)
        self.assertEqual(report["disk_free_bytes"], 8589934592)
        self.assertEqual(report["storage"]["temp"]["free_bytes"], 8589934592)
        self.assertNotIn(str(self.root), json.dumps(report))
        self.assertEqual(list(self.root.iterdir()), [])

    def test_tmpfs_and_swap_cannot_cover_memory_shortfall(self):
        self.files["/proc/meminfo"] = "MemAvailable: 65536 kB\nSwapFree: 8388608 kB\n"
        self.files["/proc/self/mountinfo"] = self.mount + "tmpfs tmpfs rw"
        self.paths["temp"] = self.root
        report = probe(heavy=True, paths=self.paths)
        self.assertIs(report["ok"], False)
        self.assertIn("内存", report["reason"])
        self.assertEqual(report["tmpfs_free_bytes"], 8589934592)
        self.assertIsNone(report["disk_free_bytes"])
        self.assertEqual(report["memory_available_bytes"], 67108864)

    def test_unknown_memory_only_blocks_heavy_work(self):
        del self.files["/proc/meminfo"]
        heavy = probe(heavy=True, paths=self.paths)
        self.assertIs(heavy["ok"], False)
        self.assertIn("内存", heavy["reason"])
        with patch("os.fsync", side_effect=AssertionError("light probe attempted a write")):
            light = probe(paths=self.paths)
        self.assertIs(light["ok"], True)
        self.assertIsNone(light["memory_available_bytes"])
        self.assertIsNone(light["storage"]["workspace"]["writable"])
        self.assertIn("轻量", light["reason"])

    def test_nested_memory_limit_caps_host_and_swap(self):
        self.files.update({
            "/proc/self/cgroup": "0::/jobs/test",
            "/proc/meminfo": "MemAvailable: 4194304 kB\nSwapFree: 8388608 kB\n",
            "/sys/fs/cgroup/jobs/memory.swap.max": "0",
            "/sys/fs/cgroup/jobs/memory.swap.current": "0",
            "/sys/fs/cgroup/jobs/memory.max": "1073741824",
            "/sys/fs/cgroup/jobs/memory.current": "805306368",
            "/sys/fs/cgroup/jobs/test/memory.max": "max",
        })
        report = probe(heavy=True, paths=self.paths)
        self.assertIs(report["ok"], False)
        self.assertEqual(report["memory_available_bytes"], 268435456)
        self.assertEqual(report["swap_free_bytes"], 0)

    def test_unavailable_target_is_unknown_and_private(self):
        self.paths[str(self.root)] = self.root / "missing"
        report = probe(heavy=True, paths=self.paths)
        self.assertIs(report["ok"], False)
        self.assertNotIn(str(self.root), json.dumps(report))
        self.assertIn("无法核实", report["reason"])
        self.assertIs(probe(paths=self.paths)["ok"], True)

    def test_default_targets_include_uncreated_python_cache_without_creating_it(self):
        cache = self.root / "new" / "python"
        with patch.dict(os.environ, {"TMPDIR": str(self.root), "PYTHONPYCACHEPREFIX": str(cache)}), \
                patch.object(Path, "cwd", return_value=self.root):
            report = probe(heavy=True)
        self.assertIs(report["ok"], True, report)
        for name in ("workspace", "temp", "python_cache"):
            self.assertIs(report["storage"][name]["writable"], True)
        self.assertTrue(report["storage"]["python_cache"]["ancestor"])
        self.assertEqual(list(self.root.iterdir()), [])

    def test_low_capacity_stops_heavy_load(self):
        self.disk.return_value.free = 65536
        report = probe(heavy=True, paths=self.paths)
        self.assertIs(report["ok"], False)
        self.assertIn("workspace", report["reason"])
        self.assertIn("空间", report["reason"])
        self.assertIs(probe(paths=self.paths)["ok"], True)

    def test_default_tmpfs_is_observed_but_not_required(self):
        self.files["/proc/self/mountinfo"] += "\n3 2 0:88 / /dev/shm rw - tmpfs tmpfs rw"
        self.disk.side_effect = lambda path: SimpleNamespace(free=4096 if str(path) == "/dev/shm" else 8589934592)
        with patch.dict(os.environ, {"TMPDIR": str(self.root), "PYTHONPYCACHEPREFIX": str(self.root)}), \
                patch.object(Path, "cwd", return_value=self.root):
            report = probe(heavy=True)
        self.assertIs(report["ok"], True)
        self.assertEqual(report["tmpfs_free_bytes"], 4096)
        self.assertEqual(report["disk_free_bytes"], 8589934592)

    def test_empty_targets_do_not_pass_heavy_check(self):
        self.assertIs(probe(heavy=True, paths={})["ok"], False)

    def test_unwritable_cache_blocks_only_heavy_requests(self):
        cache = self.root / "cache"
        cache.touch()
        self.paths["python_cache"] = cache
        report = probe(heavy=True, paths=self.paths)
        self.assertIs(report["ok"], False)
        self.assertIn("python_cache", report["reason"])
        self.assertIn("不可写", report["reason"])
        self.assertIsNone(report["storage"]["python_cache"]["free_bytes"])
        self.assertIs(probe(paths=self.paths)["ok"], True)
        self.assertEqual(list(self.root.iterdir()), [cache])

    def test_unknown_default_cache_does_not_crash_or_claim_capacity(self):
        with patch.dict(os.environ, {"TMPDIR": str(self.root)}, clear=True), \
                patch("sys.pycache_prefix", None), patch.object(Path, "cwd", return_value=self.root), \
                patch.object(Path, "home", side_effect=RuntimeError("private")):
            self.assertIs(probe()["ok"], True)
            report = probe(heavy=True)
        self.assertIs(report["ok"], False)
        self.assertIn("python_cache", report["reason"])
        self.assertNotIn("private", json.dumps(report))


if __name__ == "__main__":
    unittest.main()
