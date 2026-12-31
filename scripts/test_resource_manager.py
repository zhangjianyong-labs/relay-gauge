"""在私有合成仓库验证统一入口，不操作当前项目的登记目录。"""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

from types import SimpleNamespace
from unittest.mock import patch

import resource_manager as manager
import resource_inventory as inv


class ManagerTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name).resolve()
        self.env = dict(HOME=str(self.root), PATH=os.environ["PATH"], GIT_CONFIG_NOSYSTEM="1",
                        GIT_ALLOW_PROTOCOL="")
        subprocess.run(["git", "init", "-q", "--template="], cwd=self.root, env=self.env, check=True)
        scripts = self.root / "scripts"
        scripts.mkdir()
        for source in [Path("scripts/test.sh"), *Path("scripts").glob("resource_*.py")]:
            shutil.copy2(source, scripts)

    def invoke(self, *args, success=True):
        result = subprocess.run(["./scripts/test.sh", "resources", *args], cwd=self.root, env=self.env,
                                capture_output=True, text=True, timeout=15)
        self.assertEqual(result.returncode == 0, success, result.stderr)
        self.assertNotIn(str(self.root), result.stdout + result.stderr)
        return json.loads(result.stdout)

    def test_targets_follow_mysql_selection_and_goenv_overrides(self):
        config = self.root / "go.env"
        config.write_text("GOCACHE=/ignored\nGOMODCACHE=/modules\nGOTMPDIR=/build\n")
        env = dict(self.env, GOENV=str(config), GOCACHE="/preferred")
        plan = dict(accept=False, go=True, needs_mysql=True)
        for mode in ("disk", "full"):
            args = SimpleNamespace(report=None, mode=mode)
            with patch("exec_test_mysql.storage_root", return_value=(self.root, "磁盘")) as select:
                paths, refs = manager._targets(self.root, args, plan, env)
            select.assert_called_once_with(mode == "disk")
            self.assertEqual(paths["mysql"], self.root)
            self.assertEqual(str(paths["go_cache"]), "/preferred")
            self.assertEqual(str(refs["module-cache"]), "/modules")
            self.assertEqual(str(paths["go_temp"]), "/build")

    def test_mysql_storage_is_selected_again_after_reclaim(self):
        import resource_admission
        plan = dict(go=False, accept=False, needs_mysql=True)
        args = SimpleNamespace(report=None, preflight=False, mode="full")
        events = []

        def select(disk):
            if not events:
                events.append("missing")
                raise RuntimeError
            events.append("available")
            return self.root, "磁盘"

        def targets():
            return manager._targets(self.root, args, plan, self.env)[0]

        with patch("exec_test_mysql.storage_root", side_effect=select), \
                patch("resource_capacity._memory", return_value=(4 * 1024**3, 0)), \
                patch("resource_capacity.shutil.disk_usage", return_value=SimpleNamespace(free=4 * 1024**3)):
            with resource_admission.admit(self.root, 2, lambda: events.append("sweep"), paths=targets) as limit:
                self.assertEqual(limit, 2)
        self.assertEqual(events, ["missing", "sweep", "available"])

    def test_no_database_selection_for_light_work(self):
        plan = dict(go=False, accept=False, needs_mysql=False)
        with patch("exec_test_mysql.storage_root", side_effect=AssertionError):
            paths, _ = manager._targets(self.root, SimpleNamespace(report=None), plan, self.env)
        self.assertNotIn("mysql", paths)
        self.assertNotIn("go_cache", paths)

    def test_approval_binds_snapshot_and_scope(self):
        with inv.managed_run(self.root) as lease:
            self.assertIn("busy", {r["status"] for r in self.invoke("list")["items"]})
        preview = self.invoke("preview")
        self.assertTrue(lease.path.exists())
        (lease.path / "more").write_text("new")
        self.invoke("apply", "--confirm", preview["digest"], success=False)
        self.assertTrue((lease.path / "more").exists())
        valid = self.invoke("preview")
        result = self.invoke("apply", "--confirm", valid["digest"])
        self.assertIn("removed", {r["status"] for r in result["items"]})
        self.assertFalse(lease.path.exists())
        self.invoke("apply", "--confirm", valid["digest"], success=False)


if __name__ == "__main__":
    unittest.main()
