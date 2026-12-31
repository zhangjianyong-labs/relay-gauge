"""在私有合成仓库验证统一入口，不操作当前项目的登记目录。"""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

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
