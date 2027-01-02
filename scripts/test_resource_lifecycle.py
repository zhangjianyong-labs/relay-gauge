"""只在临时 Git 仓库通过测试入口验证资源生命周期。"""

import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
import unittest

SCRIPTS = Path(__file__).resolve().parent
sys.path.insert(0, str(SCRIPTS))
from test_manifest import PYTHON_SUITES


class ResourceLifecycleTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name).resolve()
        self.repo = self.root / "project"
        self.repo.mkdir()
        tools = self.root / "tools"
        tools.mkdir()
        (tools / "python3").symlink_to(sys.executable)
        self.env = dict(PATH=str(tools) + os.pathsep + os.defpath, HOME=str(self.root),
                        TMPDIR=str(self.root), GIT_CONFIG_NOSYSTEM="1", GIT_ALLOW_PROTOCOL="",
                        LANG="C.UTF-8")
        self.git("init", "-q", "--template=", "-b", "main")
        scripts = self.repo / "scripts"
        scripts.mkdir()
        for name in PYTHON_SUITES:
            if not name.startswith("scripts/"):
                (self.repo / name).parent.mkdir(parents=True, exist_ok=True)
                (self.repo / name).touch()
        # affected 核验整个专项清单，但只运行合成改动选中的语法检查。
        for source in [*SCRIPTS.glob("*.py"), SCRIPTS / "test.sh"]:
            shutil.copy2(source, scripts)
        self.git("add", ".")
        self.git("-c", "user.name=Fixture", "-c", "user.email=test@example.org",
                 "commit", "-qm", "fixture")

    def git(self, *args):
        subprocess.run(["git", *args], cwd=self.repo, env=self.env, capture_output=True,
                       check=True, timeout=15)

    def cli(self, *args, success=True):
        result = subprocess.run(["./scripts/test.sh", *args], cwd=self.repo, env=self.env,
                                text=True, capture_output=True, timeout=20)
        self.assertEqual(result.returncode == 0, success, result.stderr.replace(str(self.root), "<fixture>"))
        return result.stdout

    def resources(self, *args, success=True):
        output = self.cli("resources", *args, success=success)
        self.assertFalse(str(self.root) in output, "盘点输出包含本机路径")
        return json.loads(output)

    def leftover(self):
        # 用登记接口模拟任务退出但尚未回收，不伪造身份文件。
        program = """import sys
sys.path.insert(0, 'scripts')
from resource_inventory import managed_run
with managed_run() as lease:
    (lease.path / 'scratch').write_text('original')
    print(lease.resource_id)
"""
        key = subprocess.check_output([sys.executable, "-I", "-B", "-c", program],
                                      cwd=self.repo, env=self.env, text=True, timeout=10).strip()
        return self.repo / ".git" / "relay-gauge-runs" / key

    def test_resource_commands_reject_worktree_cleanup(self):
        tree = self.root / "candidate"
        self.git("worktree", "add", "-qd", tree)
        (tree / "notes").write_text("keep")
        run = self.leftover()
        digest = self.resources("preview")["digest"]
        for action in ("list", "preview", "apply"):
            self.cli("resources", action, "--worktrees", "main", "--confirm", digest, success=False)
            self.assertEqual((tree / "notes").read_text(), "keep")
            self.assertEqual((run / "scratch").read_text(), "original")

    def test_task_inspect_rejects_redirected_tracking_ref_and_ci(self):
        self.env["GITHUB_ACTIONS"] = "true"
        self.cli("task", "inspect", "123", success=False)
        del self.env["GITHUB_ACTIONS"]
        self.git("symbolic-ref", "refs/remotes/origin/main", "refs/heads/main")
        tree = self.root / "candidate"
        self.git("worktree", "add", "-qd", tree)
        self.repo = tree
        self.assertEqual(json.loads(self.cli("task", "inspect", "123", success=False))["status"], "unverified")

    def test_verify_requires_matching_evidence_and_leaves_task_and_runs_untouched(self):
        self.git("remote", "add", "origin", "https://github.com/example/project.git")
        tree = self.root / "candidate"
        self.git("worktree", "add", "-qb", "task/123", tree)
        run = self.leftover()
        head = subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=tree, env=self.env, text=True).strip()
        receipt = dict(repository="example/project", parent=120, pr=234, branch="task/123",
                       head=head, merge=head)
        checker = self.repo / "scripts/delivery_check.py"
        args = ["120", "234", "--phase", "after", "--branch", "main", "--json"]
        command = ["task", "verify", "123", "234", "--parent", "120"]
        prefix = "import sys\nassert sys.argv[1:] == " + repr(args) + "\n"
        valid = dict(decision="accepted_closed", phase="after", result="passed", task=receipt)
        for report in ({}, dict(valid, decision="ci_accepted"), dict(valid, task=None),
                       *(dict(valid, task=dict(receipt, **change)) for change in (
                           dict(pr=999), dict(parent=999), dict(head=""), dict(merge=None),
                           dict(branch="task/999"), dict(repository="other/repo")))):
            checker.write_text(prefix + "print(" + repr(json.dumps(report)) + ")")
            self.cli(*command, success=False)
            self.assertTrue(tree.exists())
        checker.write_text(prefix + "print(" + repr(json.dumps(valid)) + ")\nsys.exit('private-error')")
        blocked = subprocess.run(["./scripts/test.sh", *command], cwd=self.repo, env=self.env,
                                 capture_output=True, text=True, timeout=20)
        self.assertNotEqual(blocked.returncode, 0)
        self.assertIn("关单后联合检查", blocked.stderr)
        self.assertNotIn("private-error", blocked.stderr)
        self.assertTrue(tree.exists())
        (tree / "notes").write_text("keep")
        admin = self.repo / ".git/worktrees/candidate"
        (admin / "relay-gauge-task.json").write_text("legacy")
        before = {item.name: item.read_bytes() for item in admin.iterdir() if item.is_file()}
        checker.write_text(prefix + "print(" + repr(json.dumps(valid)) + ")")
        output = self.cli(*command)
        self.assertNotIn(str(self.root), output)
        self.assertEqual(json.loads(output), dict(delivery="accepted_closed"))
        self.assertEqual((tree / "notes").read_text(), "keep")
        self.assertEqual((run / "scratch").read_text(), "original")
        self.assertEqual(before, {item.name: item.read_bytes() for item in admin.iterdir() if item.is_file()})
        for flags in (["--independent"], ["--group-pr", "456"], ["--parent", "120", "--independent", "--group-pr", "456"]):
            self.cli(*command[:4], *flags, success=False)

    def test_apply_requires_current_preview_and_respects_new_protection(self):
        self.assertEqual(self.resources("list")["items"], [])
        target = self.leftover()
        preview = self.resources("preview")
        item, = preview["items"]
        self.assertEqual((item["resource_id"], item["status"]), (target.name, "eligible"))
        self.assertGreater(item["estimated_bytes"], 0)
        self.resources("apply", success=False)
        (target / ".keep").touch()
        self.resources("apply", "--confirm", preview["digest"], success=False)
        protected = self.resources("preview")
        self.assertEqual(protected["items"][0]["status"], "protected")
        result = self.resources("apply", "--confirm", protected["digest"])
        self.assertEqual(result["items"][0]["status"], "retained")
        self.assertEqual((target / "scratch").read_text(), "original")
        (target / ".keep").unlink()
        current = self.resources("preview")
        result = self.resources("apply", "--confirm", current["digest"])
        self.assertEqual(result["items"][0]["status"], "removed")
        self.assertFalse(target.exists())
        self.resources("apply", "--confirm", current["digest"], success=False)
        self.assertEqual(self.resources("list")["items"], [])

    def test_only_local_execution_recovers_interrupted_run(self):
        target = self.leftover()
        script = self.repo / "scripts" / "sample.py"
        script.write_text("value = 1\n")
        for option in ("--dry-run", "--preflight"):
            self.cli("affected", option)
            self.assertTrue(target.is_dir())
        self.env["GITHUB_ACTIONS"] = "true"
        self.cli("affected")
        del self.env["GITHUB_ACTIONS"]
        self.assertTrue(target.is_dir())
        script.write_text("invalid =\n")
        self.cli("affected", success=False)
        self.assertFalse(target.exists())
        self.assertEqual(self.resources("list")["items"], [])

    def test_parallel_rounds_share_tools_not_caches_or_reports(self):
        trees = [self.root / name for name in ("first", "second")]
        for tree in trees:
            self.git("worktree", "add", "-qd", tree)
        # 两个真实编译都完成后，让下一项 bash -n 等待放行，避免靠耗时猜测并发。
        gate = self.root / "tools" / "bash"
        gate.write_text("""#!/bin/sh
if [ "$1" = -n ] && [ "$2" = scripts/z_gate.sh ]; then
    : > "$SIGNAL.ready"
    n=0
    while [ ! -f "$SIGNAL.go" ]; do
        n=$((n + 1))
        [ "$n" -lt 600 ] || exit 1
        sleep 0.05
    done
fi
exec /bin/bash "$@"
""")
        gate.chmod(0o700)
        kept = self.leftover()
        (kept / ".keep").touch()
        reports = {}
        for number in range(3):
            jobs = []
            try:
                for tree in trees:
                    label = f"{tree.name}_{number}"
                    script = f"scripts/probe_{label}.py"
                    (tree / script).write_text(f"value = '{label}'\n")
                    (tree / "scripts/z_gate.sh").write_text(":\n")
                    signal = self.root / label
                    report = signal.with_suffix(".json")
                    proc = subprocess.Popen(
                        ["./scripts/test.sh", "affected", "--report", report], cwd=tree,
                        env=dict(self.env, SIGNAL=str(signal)), stdout=subprocess.DEVNULL,
                        stderr=subprocess.DEVNULL)
                    jobs.append((proc, signal, report, tree, script))
                deadline = time.monotonic() + 20
                for proc, signal, *_ in jobs:
                    while not signal.with_suffix(".ready").exists():
                        self.assertLess(time.monotonic(), deadline, "等待并发脚本检查超时")
                        try:
                            proc.wait(timeout=0.05)
                        except subprocess.TimeoutExpired:
                            continue
                        self.fail(f"未到达脚本检查同步点，退出码 {proc.returncode}")

                rows = self.resources("preview")["items"]
                busy = [row for row in rows if row["status"] == "busy"]
                self.assertEqual(len(busy), 2)
                self.assertEqual(len({row["task_id"] for row in busy}), 2)
                runs = {row["run_id"] for row in busy}
                self.assertEqual(len(runs), 2)
                shared, = [row for row in rows if row["kind"] == "dependency"]
                self.assertEqual(shared["ownership"], "shared")
                self.assertEqual(set(shared["run_ids"]), runs)
                caches = {row["run_id"]: kept.parent / row["resource_id"] for row in busy}
                for cache in caches.values():
                    self.assertTrue(any(cache.rglob("*.pyc")))
                for proc, signal, report, tree, script in jobs:
                    signal.with_suffix(".go").touch()
                    self.assertEqual(proc.wait(timeout=20), 0)
                    data = json.loads(report.read_bytes())
                    self.assertEqual(data["status"], "pass")
                    self.assertEqual(data["checked_scripts"], [script, "scripts/z_gate.sh"])
                    self.assertNotIn(data["run_id"], reports)
                    runs.remove(data["run_id"])
                    self.assertFalse(caches[data["run_id"]].exists())
                    for active in runs:
                        self.assertTrue(any(caches[active].rglob("*.pyc")))
                    reports[data["run_id"]] = (report, report.read_bytes())
                    self.assertFalse(any(tree.rglob("*.pyc")))
                    (tree / script).unlink()
                    remaining = self.resources("list")["items"]
                    self.assertEqual({row["run_id"] for row in remaining if row["status"] == "busy"}, runs)
            finally:
                for proc, signal, *_ in jobs:
                    signal.with_suffix(".go").touch()
                for proc, *_ in jobs:
                    try:
                        proc.wait(timeout=20)
                    except subprocess.TimeoutExpired:
                        proc.kill()
                        proc.wait()
            retained, = remaining
            self.assertEqual((retained["resource_id"], retained["status"]), (kept.name, "protected"))
            self.assertTrue(retained["reason"])
            self.assertEqual((kept / "scratch").read_text(), "original")
            self.assertEqual(list(kept.parent.iterdir()), [kept])
            for path, contents in reports.values():
                self.assertTrue(path.read_bytes() == contents, "既有报告被修改")


if __name__ == "__main__":
    unittest.main()
