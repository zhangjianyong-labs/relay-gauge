"""统一入口的跨工作树进程验收：依赖和业务负载均为合成替身。"""

import ctypes
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest

from db_traffic import VIEW_SOURCE
from test_manifest import PYTHON_SUITES
from test_mysql_repeat import synthetic_storage


class CoordinationTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        tools = self.root / "bin"
        tools.mkdir()
        for name in ("bash", "dirname", "git", "python3"):
            (tools / name).symlink_to(sys.executable if name == 'python3' else shutil.which(name))
        self.env = dict(PATH=str(tools), HOME=str(self.root), GIT_CONFIG_NOSYSTEM="1", GIT_ALLOW_PROTOCOL="",
                        PYTHONDONTWRITEBYTECODE="1", LANG="C.UTF-8")
        for name, version in (("node", "v24.0.0"), ("go", "go version go1.25.7 linux/amd64"),
                              ("mysql", "mysql Ver 8.4.0"), ("mysqld", "mysqld Ver 8.4.0"), ("stat", "ext4")):
            tool = tools / name
            tool.write_text(f'#!/bin/sh\necho "{version}"\n')
            tool.chmod(0o700)
        self.repo = self.root / "main"
        self.repo.mkdir()
        self.git(self.repo, "init", "-q")
        scripts = self.repo / "scripts"
        scripts.mkdir()
        for name in PYTHON_SUITES:
            if not name.startswith("scripts/"):
                (self.repo / name).parent.mkdir(parents=True, exist_ok=True)
                (self.repo / name).touch()
        for source in Path("scripts").glob("*.py"):
            shutil.copy2(source, scripts)
        shutil.copy2("scripts/test.sh", scripts)
        synthetic_storage(scripts)
        (self.repo / "go.mod").write_text("module example\n\ngo 1.25.7\n")
        (scripts / "test_run_tests.py").write_text('''import os, time
from pathlib import Path
events = Path(os.environ["EVENTS"])
(events / "child").write_text(str(os.getpid()))
(events / "entered").touch()
# 由用例显式释放。最长场景串行探测二十余次，每个进程可等 8 秒。
deadline = time.monotonic() + 180
while events.is_dir() and not (events / "release").exists() and time.monotonic() < deadline:
    time.sleep(0.02)
(events / "finished").touch()
raise SystemExit(1)
''')
        self.git(self.repo, "add", ".")
        self.git(self.repo, "-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "base")
        self.trees = []
        for index in range(5):
            tree = self.root / f"tree-{index}"
            self.git(self.repo, "worktree", "add", "-qd", str(tree))
            self.trees.append(tree)

    def git(self, tree, *args):
        return subprocess.check_output(["git", *args], cwd=tree, env=self.env, stderr=subprocess.DEVNULL)

    def start(self, tree, *args):
        events = Path(tempfile.mkdtemp(dir=self.root))
        output = (events / "output").open("wb")
        with output:
            process = subprocess.Popen(["./scripts/test.sh", *args, "--report", events / "report"], cwd=tree,
                                       env=dict(self.env, EVENTS=str(events)), stdout=output, stderr=subprocess.STDOUT)
        process.events = events
        self.addCleanup(self.release, process)
        return process

    def release(self, process):
        (process.events / "release").touch()
        try:
            process.wait(timeout=8)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
            self.fail("受控任务超时")

    def until(self, condition):
        deadline = time.monotonic() + 8
        while not condition():
            if time.monotonic() >= deadline:
                self.fail("没有观察到预期进程事件")
            time.sleep(0.02)

    def report(self, process):
        process.wait(timeout=8)
        return json.loads((process.events / "report").read_text())

    def hold(self, tree, *args):
        process = self.start(tree, *args)
        self.until(lambda: process.poll() is not None or (process.events / "entered").exists())
        self.assertIsNone(process.poll())
        return process

    def run_once(self, tree, *args):
        process = self.start(tree, *args)
        self.release(process)
        return self.report(process)

    def waiting(self, tree, *args):
        process = self.start(tree, *args, "--wait-seconds", "8")
        self.until(lambda: process.poll() is not None or "等待" in (process.events / "output").read_text())
        self.assertIsNone(process.poll())
        return process

    def test_wait_timeout_then_new_attempt_runs_again(self):
        owner = self.hold(self.trees[0], "full")
        tree = self.trees[1]
        timeout = self.start(tree, "disk", "--wait-seconds", "1")
        self.assertNotEqual(timeout.wait(timeout=5), 0)
        report = self.report(timeout)
        self.assertEqual(report["coordination"]["status"], "timeout")
        self.assertGreaterEqual(report["coordination"]["wait_seconds"], 1)
        self.assertIn("重新发起", (timeout.events / "output").read_text())
        self.assertFalse((timeout.events / "entered").exists())
        second = self.waiting(tree, "disk")
        self.release(owner)
        self.release(second)
        self.assertTrue((second.events / "entered").exists())
        self.assertNotEqual(self.report(owner)["run_id"], self.report(second)["run_id"])
        self.assertEqual(self.report(second)["coordination"]["status"], "acquired")

    def test_wait_reports_progress_and_holder_changes(self):
        tree = self.trees[2]
        with (tree / "scripts/runner_coordination.py").open("a") as stream:
            stream.write('''
class WaitClock:
    sleep = staticmethod(time.sleep)

    @staticmethod
    def monotonic():
        if (Path(os.environ["EVENTS"]) / "expire").exists():
            return 90
        return 30 if (Path(os.environ["EVENTS"]) / "advance").exists() else 0

time = WaitClock
''')
        first = self.hold(self.trees[0], "full", "--parallel-verification")
        waiter = self.start(tree, "race", "--wait-seconds", "90")
        self.addCleanup(waiter.terminate)
        output = waiter.events / "output"
        self.until(lambda: waiter.poll() is not None or "等待重型回归" in output.read_text())
        self.assertIn("已等待 0 秒，剩余等待预算 90 秒", output.read_text())
        # 先在单个等待者下核对精确的周期提示。另一个等待者抢占登记锁时，
        # 同一时刻可能先提示持锁者未知，随后再报告恢复可见的持锁者。
        (waiter.events / "advance").touch()
        self.until(lambda: waiter.poll() is not None or "已等待 30 秒" in output.read_text())
        self.assertIn("已等待 30 秒，剩余等待预算 60 秒", output.read_text())
        exhausted = self.start(tree, "race", "--wait-seconds", "90")
        self.addCleanup(exhausted.terminate)
        trace = exhausted.events / "output"
        self.until(lambda: "等待重型回归：full" in trace.read_text())
        (exhausted.events / "advance").touch()
        self.until(lambda: "已等待 30 秒" in trace.read_text())
        second = self.hold(self.trees[1], "disk", "--parallel-verification")
        self.release(first)
        self.until(lambda: waiter.poll() is not None or "等待重型回归：disk" in output.read_text())
        self.until(lambda: "等待重型回归：disk" in trace.read_text())
        (exhausted.events / "expire").touch()
        self.assertEqual(self.report(exhausted)["coordination"]["status"], "timeout")
        self.assertFalse((exhausted.events / "entered").exists())
        self.assertFalse((waiter.events / "entered").exists())
        self.release(second)
        self.release(waiter)
        progress = [line for line in output.read_text().splitlines() if "等待重型回归：" in line]
        self.assertEqual(len(progress), 3)
        self.assertIn(self.report(first)["run_id"], progress[0])
        self.assertIn(self.report(first)["run_id"], progress[1])
        self.assertIn(self.report(second)["run_id"], progress[2])
        self.assertIn("剩余等待预算 60 秒", progress[2])
        self.assertEqual(self.report(waiter)["coordination"]["status"], "acquired")

    def test_wait_reports_unknown_holder_without_entering(self):
        owner = self.hold(self.trees[0], "full")
        directory = self.repo / ".git/relaygauge-heavy"
        description, = directory.glob("*.lock")
        moved = description.rename(self.root / "moved")
        try:
            waiter = self.start(self.trees[1], "disk", "--wait-seconds", "1")
            self.assertEqual(self.report(waiter)["coordination"]["status"], "timeout")
            self.assertFalse((waiter.events / "entered").exists())
            self.assertIn("持锁任务暂无法核实；已等待 0 秒，剩余等待预算 1 秒", (waiter.events / "output").read_text())
            self.assertIsNone(owner.poll())
        finally:
            moved.rename(description)

    def test_wait_deadline_includes_lock_registration(self):
        tree = self.trees[0]
        with (tree / "scripts/runner_coordination.py").open("a") as stream:
            stream.write('''
lock = fcntl.lockf
def delayed_lock(*args):
    lock(*args)
    time.sleep(0.55)
fcntl.lockf = delayed_lock
''')
        attempt = self.start(tree, "full", "--wait-seconds", "1")
        self.release(attempt)
        report = self.report(attempt)
        self.assertNotEqual(attempt.returncode, 0)
        self.assertEqual(report["coordination"]["status"], "timeout")
        self.assertFalse(report["preflight"])
        self.assertFalse((attempt.events / "entered").exists())
        following = self.run_once(self.trees[1], "disk", "--wait-seconds", "0")
        self.assertEqual(following["coordination"]["status"], "acquired")
        self.assertFalse(following["coordination"]["previous_cleanup_unverified"])

    def test_interrupted_wait_and_unknown_revision_do_not_affect_holder(self):
        owner = self.hold(self.trees[0], "full")
        waiter = self.waiting(self.trees[1], "disk")
        waiter.terminate()
        self.assertEqual(waiter.wait(timeout=5), 130)
        self.assertEqual(self.report(waiter)["coordination"]["status"], "interrupted")
        tree = self.trees[2]
        changed = self.waiting(tree, "disk")
        self.git(tree, "symbolic-ref", "HEAD", "refs/heads/unborn")
        self.assertNotEqual(changed.wait(timeout=5), 0)
        self.assertEqual(self.report(changed)["coordination"]["status"], "changed")
        self.assertIn("重新发起", (changed.events / "output").read_text())
        self.assertIsNone(owner.poll())
        self.assertEqual(self.run_once(self.trees[3], "disk", "--wait-seconds", "0")["coordination"]["status"], "busy")
        self.release(owner)
        unknown = self.run_once(tree, "full")
        self.assertFalse(unknown["preflight"])

    def test_kill_releases_lock_but_never_claims_child_cleanup(self):
        prctl = ctypes.CDLL(None).prctl
        previous = ctypes.c_int()
        get_subreaper, set_subreaper = 37, 36
        self.assertEqual(prctl(get_subreaper, ctypes.byref(previous), 0, 0, 0), 0)
        self.assertEqual(prctl(set_subreaper, 1, 0, 0, 0), 0)
        self.addCleanup(prctl, set_subreaper, previous.value, 0, 0, 0)
        owner = self.hold(self.trees[0], "full")
        owner.kill()
        self.assertEqual(owner.wait(timeout=5), -signal.SIGKILL)
        self.assertFalse((owner.events / "report").exists())
        recovered = self.hold(self.trees[1], "disk")
        self.assertFalse((owner.events / "finished").exists())
        self.release(owner)
        self.until(lambda: (owner.events / "finished").exists())
        child = int((owner.events / "child").read_text())
        self.assertEqual(os.waitpid(child, 0)[0], child)
        self.release(recovered)
        report = self.report(recovered)
        self.assertTrue(report["coordination"]["previous_cleanup_unverified"])
        self.assertIn("复核", (recovered.events / "output").read_text())

    def test_unsafe_lock_fails_closed_and_stale_description_does_not_block(self):
        directory = self.repo / ".git/relaygauge-heavy"
        directory.mkdir(mode=0o700)
        lock = directory / ("a" * 32 + ".lock")
        unrelated = self.root / "unrelated"
        unrelated.write_text("private-marker")
        os.link(unrelated, lock)
        blocked = self.start(self.trees[0], "disk")
        self.release(blocked)
        self.assertNotEqual(blocked.returncode, 0)
        self.assertEqual(self.report(blocked)["coordination"]["status"], "error")
        self.assertFalse((blocked.events / "entered").exists())
        self.assertEqual(unrelated.read_text(), "private-marker")
        output = (blocked.events / "output").read_text()
        self.assertNotIn(str(self.root), output)
        lock.unlink()
        lock.write_text("private-marker")
        recovered = self.hold(self.trees[0], "disk")
        self.release(recovered)
        self.assertIn("复核", (recovered.events / "output").read_text())
        self.assertNotIn("private-marker", (recovered.events / "output").read_text())

    def test_lost_description_cannot_unlock_live_holder(self):
        owner = self.hold(self.trees[0], "disk")
        directory = self.repo / ".git/relaygauge-heavy"
        description, = directory.glob("*.lock")
        description.rename(self.root / "moved")
        attempt = self.run_once(self.trees[1], "full", "--wait-seconds", "0")
        self.assertEqual(attempt["coordination"]["status"], "error")
        self.assertFalse(attempt["preflight"])
        self.release(owner)
        self.assertIn("复核", (owner.events / "output").read_text())
        self.hold(self.trees[1], "full")

    def test_parallel_verification_is_separate_from_normal_runs(self):
        flag = "--parallel-verification"
        first = self.hold(self.trees[0], "full", flag)
        second = self.hold(self.trees[1], "disk", flag)
        self.release(first)
        normal = self.start(self.trees[2], "full", "--wait-seconds", "0")
        self.assertEqual(self.report(normal)["coordination"]["status"], "busy")
        self.release(second)
        self.assertIn(self.report(second)["run_id"], (normal.events / "output").read_text())
        for run in (first, second):
            report = self.report(run)
            self.assertTrue(report["coordination"]["parallel_verification"])
            self.assertFalse(report["evidence"]["valid"])
        self.hold(self.trees[2], "full")
        self.assertEqual(self.run_once(self.trees[3], "full", flag, "--wait-seconds", "0")["coordination"]["status"], "busy")
        for args in (("full", flag, "--formal"), ("quick", flag), ("full", flag, "--preflight")):
            process = self.start(self.trees[4], *args)
            self.assertNotEqual(process.wait(timeout=5), 0)
            self.assertFalse((process.events / "entered").exists())
        self.assertNotEqual(subprocess.call(["./scripts/test.sh", "full", flag], cwd=self.trees[4], env=self.env,
                                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=5), 0)

    def race_fixture(self):
        def tool(name, body):
            path = self.root / "bin" / name
            path.write_text(f"#!{sys.executable}\n" + body)
            path.chmod(0o700)

        tool("cc", "import sys\nsys.stdin.read()\n")
        tool("go", '''import json, os, sys, time
from pathlib import Path
if sys.argv[1] == "version": print("go version go1.25.7 linux/amd64")
elif sys.argv[1] == "env": print("cc" if sys.argv[2] == "CC" else "1")
else:
    events = Path(os.environ["EVENTS"])
    (events / "testing").touch()
    deadline = time.monotonic() + 15
    while not (events / "release").exists() and time.monotonic() < deadline:
        time.sleep(0.02)
    package = "relaygauge/internal/relaygauge"
    test = dict(Package=package, Test="TestSynthetic")
    print(json.dumps(dict(test, Action="run")))
    for phase in ("create_database", "drop_database", "drop_user"):
        print(json.dumps(dict(test, Action="output", Output="test_phase " + phase + " 1000")))
    print(json.dumps(dict(test, Action="pass")))
    print(json.dumps(dict(Package=package, Action="pass")))
''')
        tool("mysql", '''import os, socket, sys
from pathlib import Path
if "--version" in sys.argv: print("mysql Ver 8.4.0")
elif "@@hostname" in sys.stdin.read():
    path = Path(os.environ["PELICAN_TEST_MYSQL_SOCKET"])
    print(socket.gethostname(), path, "fixture", "relaygauge_test_admin@localhost", path.parent / "data", 1, sep="\\t")
''')
        tool("mysqld", '''import os, signal, socket, sys, time
from pathlib import Path
if "--version" in sys.argv: print("mysqld Ver 8.4.0")
elif "--initialize-insecure" not in sys.argv:
    events = Path(os.environ["EVENTS"])
    def stop(*args):
        (events / "stopping").touch()
        deadline = time.monotonic() + 10
        while not (events / "release").exists() and time.monotonic() < deadline:
            time.sleep(0.02)
        raise SystemExit(0)
    signal.signal(signal.SIGTERM, stop)
    server = socket.socket(socket.AF_UNIX)
    (events / "runtime").symlink_to(Path(os.environ["PELICAN_TEST_MYSQL_SOCKET"]).parent)
    # 入口以 socket 文件出现为就绪事件，监听成功后再原子发布。
    path = Path(os.environ["PELICAN_TEST_MYSQL_SOCKET"])
    pending = path.with_name("pending")
    server.bind(str(pending))
    server.listen()
    pending.rename(path)
    while True: server.accept()[0].close()
''')
        tree = self.trees[0]
        package = tree / "internal/relaygauge"
        package.mkdir(parents=True)
        (package / "fixture_test.go").write_text("func TestSynthetic(t *testing.T) {}\n")
        # race 在启动 Go 替身前构建页面 overlay；合成仓库也要提供完整的读取契约。
        (package / "db_traffic_test.go").write_text("package relaygauge\n")
        (package / "db_traffic_workload_test.go").write_text('trafficWork{Contract: "workbench"}')
        views = tree / VIEW_SOURCE
        views.parent.mkdir()
        views.write_text("package relaygauge\n")
        app = "/api/state /api/group-rankings"
        overview = ("/api/codex/overview/period /api/codex/requests /api/codex/channel-stats "
                    "/api/codex/overview/live /api/codex/overview/trend")
        (tree / "web").mkdir()
        (tree / "web/app.js").write_text(app)
        (tree / "web/relay-overview.js").write_text(overview)
        (package / "http.go").write_text(app + " " + overview)
        (package / "codex_channel_stats_http.go").touch()
        (package / "group_rankings.go").touch()
        (tree / "scripts/test_run_tests.py").write_text('''import json
from check_mysql_faults import REQUIRED_SELF_TESTS
print(json.dumps(sorted(REQUIRED_SELF_TESTS)))
''')
        self.git(tree, "add", ".")
        self.git(tree, "-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "fixture")
        return tree

    def wait_for_race_event(self, process, event):
        expected = process.events / event
        stopping = process.events / "stopping"
        self.until(lambda: expected.exists() or stopping.exists() or process.poll() is not None)
        self.assertIsNone(process.poll(), f"等待 {event} 时任务已退出")
        self.assertTrue(expected.exists(), f"尚未进入 {event} 就开始停机")

    def test_interrupted_holder_retains_lock_until_cleanup_then_reruns(self):
        self.env["RELAYGAUGE_RANKING_ROWS"] = "1000"
        with (self.trees[0] / "scripts/runner_coordination.py").open("a") as stream:
            stream.write("\ndef cpu_pressure(): return 1000 if (Path(os.environ['EVENTS']) / 'testing').exists() else 10\n")
        tree = self.race_fixture()
        owner = self.start(tree, "race", "--formal")
        self.wait_for_race_event(owner, "testing")
        owner.terminate()
        self.wait_for_race_event(owner, "stopping")
        self.assertEqual(self.run_once(self.trees[1], "full", "--wait-seconds", "0")["coordination"]["status"], "busy")
        self.release(owner)
        self.assertEqual(owner.returncode, 130)
        self.assertEqual(self.report(owner)["status"], "interrupted")
        failed = (owner.events / "report").read_bytes()
        self.assertEqual(self.report(owner)["coordination"]["cpu_pressure_us"], 990)
        self.assertEqual(self.report(owner)["cleanup"], "pass")
        self.assertTrue((owner.events / "runtime").is_symlink())
        self.assertFalse((owner.events / "runtime").exists())
        passed = self.start(tree, "race", "--formal")
        self.wait_for_race_event(passed, "testing")
        waiting = self.waiting(tree, "race", "--formal")
        self.release(passed)
        self.release(waiting)
        for run in (passed, waiting):
            self.assertTrue((run.events / "testing").exists())
            self.assertFalse((run.events / "runtime").exists())
            self.assertEqual(run.returncode, 0)
            self.assertTrue(self.report(run)["evidence"]["valid"])
            self.assertFalse(self.report(run)["coordination"]["previous_cleanup_unverified"])
        self.assertNotEqual(self.report(passed)["run_id"], self.report(waiting)["run_id"])
        self.assertEqual((owner.events / "report").read_bytes(), failed)

    def test_detached_nested_cleanup_precedes_unlock(self):
        tree = self.trees[0]
        (tree / "scripts/test_run_tests.py").write_text('''import os, subprocess, sys
from pathlib import Path
child = subprocess.Popen([sys.executable, "-c", """
import os, signal, time
from pathlib import Path
events = Path(os.environ['EVENTS'])
def finish(*args):
    (events / 'stopping').touch()
    deadline = time.monotonic() + 4
    while not (events / 'release').exists() and time.monotonic() < deadline:
        time.sleep(0.02)
    raise SystemExit(0)
signal.signal(signal.SIGTERM, finish)
(events / 'detached').write_text(str(os.getpid()))
(events / 'entered').touch()
time.sleep(6)
"""], start_new_session=True, stdout=subprocess.DEVNULL)
child.wait()
''')
        owner = self.hold(tree, "full")
        detached = Path("/proc", (owner.events / "detached").read_text())
        owner.terminate()
        self.until(lambda: owner.poll() is not None or (owner.events / "stopping").exists())
        self.assertIsNone(owner.poll())
        self.assertEqual(self.run_once(self.trees[1], "disk", "--wait-seconds", "0")["coordination"]["status"], "busy")
        self.release(owner)
        self.assertEqual(owner.returncode, 130)
        self.assertFalse(detached.exists())
        self.assertEqual(self.report(owner)["process_cleanup"], "pass")
        self.assertFalse(self.run_once(self.trees[1], "disk", "--wait-seconds", "0")["coordination"]["previous_cleanup_unverified"])

    def test_completed_self_test_with_live_descendant_stops_before_node(self):
        tree = self.trees[0]
        (tree / 'scripts/test_run_tests.py').write_text('''import json, os, subprocess, sys
from pathlib import Path
from check_mysql_faults import REQUIRED_SELF_TESTS
child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(5)'], start_new_session=True)
Path(os.environ['EVENTS'], 'detached').write_text(str(child.pid))
print(json.dumps(sorted(REQUIRED_SELF_TESTS)))
''')
        owner = self.start(tree, 'full')
        report = self.report(owner)
        self.assertEqual(owner.returncode, 1)
        self.assertNotIn('node_tests', [stage['name'] for stage in report['stages']])
        self.assertEqual(report['process_cleanup'], 'pass')
        self.assertFalse(Path('/proc', (owner.events / 'detached').read_text()).exists())

    def test_unverified_process_cleanup_leaves_warning_without_database(self):
        tree = self.trees[0]
        with (tree / 'scripts/exec_test_mysql.py').open('a') as stream:
            stream.write('''
read_children = child_ids
def child_ids():
    if Path(os.environ['EVENTS'], 'finished').exists():
        raise OSError('private-marker')
    return read_children()
''')
        owner = self.start(tree, 'full')
        self.release(owner)
        report = self.report(owner)
        self.assertEqual(owner.returncode, 1)
        self.assertEqual(report['process_cleanup'], 'unverified')
        self.assertEqual(report['cleanup'], 'not_started')
        self.assertNotIn('private-marker', (owner.events / 'output').read_text() + json.dumps(report))
        self.assertTrue(self.run_once(self.trees[1], 'disk')['coordination']['previous_cleanup_unverified'])

    def test_wait_detects_same_tree_commit_and_rechecks_plan_and_tools(self):
        owner = self.hold(self.trees[0], "full")
        changed, affected, tools, dirty = self.trees[1:]
        (affected / "requirements.txt").touch()
        (dirty / "local.md").write_text("before")
        revision = self.waiting(changed, "disk")
        plan = self.waiting(affected, "affected")
        conditions = self.waiting(tools, "full")
        edits = self.waiting(dirty, "disk")
        self.git(changed, "-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "new", "--allow-empty")
        (affected / "requirements.txt").unlink()
        (affected / "other.md").touch()
        (dirty / "local.md").write_text("after")
        (self.root / "bin/go").unlink()
        self.release(owner)
        for run in (revision, plan, edits):
            report = self.report(run)
            self.assertNotEqual(run.returncode, 0)
            self.assertEqual(report["coordination"]["status"], "changed")
            self.assertIn("重新发起", (run.events / "output").read_text())
            self.assertFalse(report["preflight"])
        self.assertEqual(self.report(conditions)["preflight"]["go"]["status"], "fail")
        self.assertFalse((conditions.events / "entered").exists())

    def test_browser_scenario_can_start_while_heavy_slot_is_held(self):
        owner = self.hold(self.trees[0], "full")
        tree = self.trees[1]
        self.assertEqual(self.run_once(tree, "accept", "--wait-seconds", "0")["coordination"]["status"], "busy")
        report = self.run_once(tree, "accept", "--scenario", "route")
        self.assertEqual(report["coordination"]["status"], "acquired")
        self.assertFalse(report["coordination"]["heavy"])
        self.assertIn("chromium", report["preflight"])
        self.assertIsNone(owner.poll())

    def test_traffic_measurement_blocks_heavy_work_but_allows_style_checks(self):
        owner = self.hold(self.trees[0], "db-traffic")
        waiting = self.waiting(self.trees[1], "full")
        tree = self.trees[2]
        (tree / "web").mkdir()
        (tree / "web/login.css").write_text("body { color: black }")
        report = self.run_once(tree, "affected")
        self.assertEqual(report["status"], "pass")
        self.assertEqual(report["coordination"]["status"], "not_required")
        self.assertEqual(report["frontend_static"], ["web/login.css"])
        self.assertIsNone(owner.poll())
        self.assertFalse((waiting.events / "entered").exists())
        with (tree / "scripts/runner_coordination.py").open("a") as stream:
            stream.write("\n")
        tests = self.run_once(tree, "affected", "--wait-seconds", "0")
        self.assertTrue(tests["selection"]["framework_tests"])
        self.assertEqual(tests["coordination"]["status"], "busy")
        experiment = self.start(tree, "db-traffic", "--parallel-verification", "--wait-seconds", "0")
        self.assertNotEqual(experiment.wait(timeout=5), 0)
        self.assertIn("实验", (experiment.events / "output").read_text())
        self.release(owner)
        self.release(waiting)
        self.assertTrue((waiting.events / "entered").exists())
        self.assertEqual(self.report(waiting)["coordination"]["status"], "acquired")

    def test_actual_heavy_selection_and_repository_boundary(self):
        owner = self.hold(self.trees[0], "full")
        tree = self.trees[1]
        for mode in ("race", "accept", "db-traffic"):
            self.assertEqual(self.run_once(tree, mode, "--wait-seconds", "0")["coordination"]["status"], "busy")
        diagnostic = self.run_once(tree, "mysql-repeat", "TestFixtureMySQL")
        self.assertEqual(diagnostic["coordination"]["status"], "acquired")
        self.assertFalse(diagnostic["coordination"]["heavy"])
        self.assertIn("go_build", [stage["name"] for stage in diagnostic["stages"]])
        for options in (("--formal",), ("--wait-seconds", "-1"), ("--parallel-verification",)):
            invalid = self.start(tree, "mysql-repeat", "TestFixtureMySQL", *options)
            self.assertEqual(invalid.wait(timeout=5), 2)
            self.assertFalse((invalid.events / "report").exists())
        self.assertIsNone(owner.poll())
        for mode in ("billing", "relay", "route", "serve", "quick", "delivery"):
            report = self.run_once(tree, mode)
            self.assertTrue(report["preflight"])
            self.assertEqual(report["coordination"]["status"], "acquired")
            self.assertFalse(report["coordination"]["heavy"])
        self.assertEqual(self.run_once(tree, "full", "--preflight")["status"], "preflight_only")
        (tree / "deploy").mkdir()
        (tree / "deploy/ranking.sql").touch()
        local = self.run_once(tree, "affected")
        self.assertTrue(local["selection"]["needs_mysql"])
        self.assertEqual(local["coordination"]["status"], "acquired")
        self.assertFalse(local["coordination"]["heavy"])
        (tree / "requirements.txt").touch()
        (tree / "private-marker.md").touch()
        conflict = self.start(tree, "affected", "--wait-seconds", "0")
        browser = self.report(conflict)
        self.assertIsNone(owner.poll(), "冲突检查完成前模拟任务已退出")
        self.assertNotIn("private-marker", (conflict.events / "output").read_text())
        self.assertTrue(browser["selection"]["accept"])
        self.assertFalse(browser["selection"]["full"])
        self.assertEqual(browser["coordination"]["status"], "busy")
        for name in ("runner_coordination.py", "test_runner_coordination.py", "mysql_repeat.py", "test_mysql_repeat.py"):
            source = tree / "scripts" / name
            source.write_text(source.read_text() + "\n")
            mixed = self.run_once(tree, "affected", "--wait-seconds", "0")
            self.assertFalse(mixed["selection"]["full"])
            self.assertTrue(mixed["selection"]["framework_tests"])
            self.assertEqual(mixed["coordination"]["status"], "busy")
            self.git(tree, "restore", str(source))
        preview = self.start(tree, "affected", "--dry-run")
        self.assertEqual(preview.wait(timeout=5), 0)
        self.assertFalse((preview.events / "report").exists())
        other = self.root / "independent"
        shutil.copytree(self.repo, other, ignore=shutil.ignore_patterns(".git"))
        self.git(other, "init", "-q")
        self.git(other, "add", ".")
        self.git(other, "-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "base")
        self.hold(other, "disk")

    def test_five_linked_worktrees_admit_one_heavy_run(self):
        runs = [self.start(tree, "full" if index % 2 else "disk", "--wait-seconds", "0") for index, tree in enumerate(self.trees)]
        self.until(lambda: all(run.poll() is not None or (run.events / "entered").exists() for run in runs))
        holders = [run for run in runs if (run.events / "entered").exists()]
        self.assertEqual(len(holders), 1)
        holder, = holders
        self.release(holder)
        owner = self.report(holder)
        self.assertNotEqual(holder.returncode, 0)
        self.assertEqual(owner["status"], "fail")
        for run in runs:
            if run is holder:
                continue
            report = self.report(run)
            self.assertNotEqual(run.returncode, 0)
            self.assertEqual(report["preflight"], {})
            self.assertEqual(report["coordination"]["status"], "busy")
            output = (run.events / "output").read_text()
            for field in ("run_id", "mode", "started_at"):
                self.assertIn(owner[field], output)
            self.assertIn("已运行", output)
            self.assertNotIn(str(self.root), output + json.dumps(report))

    def test_default_queue_resumes_after_release(self):
        owner = self.hold(self.trees[0], "full")
        nested = self.trees[2] / "nested"
        self.git(self.repo, "worktree", "add", "-qd", str(nested))
        waiter = self.start(nested, "disk")
        self.until(lambda: waiter.poll() is not None or "等待重型回归" in (waiter.events / "output").read_text())
        self.assertIsNone(waiter.poll())
        self.assertIn("剩余等待预算 1800 秒", (waiter.events / "output").read_text())
        self.assertFalse((waiter.events / "entered").exists())
        self.release(owner)
        self.release(waiter)
        self.assertTrue((waiter.events / "entered").exists())
        self.assertEqual(self.report(waiter)["coordination"]["status"], "acquired")

    def test_measurements_and_compile_never_overlap_in_either_order(self):
        self.env.update(RELAYGAUGE_RANKING_WRITES="1", RELAYGAUGE_TEST_SSE_TIMINGS="1")
        for tree in self.trees[:2]:
            with (tree / "scripts/runner_preflight.py").open("a") as stream:
                stream.write("\ndef chromium(root): return dict(channel='chromium', version='1', playwright_version='1')\n")
        for mode, expected in (("billing", "ranking-writes"), ("accept", "sse"), ("db-traffic", "db-traffic")):
            for first, second in ((mode, "quick"), ("quick", mode)):
                with self.subTest(first=first, second=second):
                    self.check_exclusion(first, second, expected)

    def check_exclusion(self, first, second, experiment):
        owner = self.hold(self.trees[0], first)
        waiter = self.start(self.trees[1], second)
        output = waiter.events / "output"
        self.until(lambda: "等待" in output.read_text() or (waiter.events / "entered").exists())
        self.assertFalse((waiter.events / "entered").exists())
        self.release(owner)
        self.release(waiter)
        self.assertTrue((waiter.events / "entered").exists())
        for run in owner, waiter:
            report = self.report(run)
            expected = [] if report["mode"] == "quick" else [experiment]
            self.assertEqual(report["coordination"]["experiments"], expected)
            self.assertEqual(report["coordination"]["status"], "acquired")
        timing = self.report(waiter)["timing"]
        self.assertGreater(timing["wait_seconds"], 0)
        self.assertAlmostEqual(timing["wait_seconds"] + timing["execution_seconds"],
                               self.report(waiter)["seconds"], places=3)

    def test_selected_experiments_and_ordinary_go(self):
        self.env.update(RELAYGAUGE_RANKING_WRITES="0", RELAYGAUGE_RANKING_ROWS="1000")
        tree = self.trees[1]
        package = tree / "internal/relaygauge"
        package.mkdir(parents=True)
        target = package / "example_test.go"
        owner = self.hold(self.trees[0], "quick")
        for case in ("TestGroupRankingsIncrementalMySQL", "TestGroupRankingsWriteGateMySQL",
                     "TestGroupRankingsScaleMySQL"):
            target.write_text(f"func {case}(t *testing.T) {{}}\n")
            state = self.run_once(tree, "affected", "--wait-seconds", "0")["coordination"]
            expected = ["ranking-scale"] if case == "TestGroupRankingsScaleMySQL" else []
            self.assertEqual(state["experiments"], expected)
            self.assertEqual(state["status"], "busy" if expected else "acquired")
        self.env.update(RELAYGAUGE_RANKING_WRITES="1", RELAYGAUGE_TEST_SSE_TIMINGS="1")
        for args, expected in (
                (("billing",), ["ranking-scale", "ranking-writes"]),
                (("relay",), ["ranking-scale", "ranking-writes"]),
                (("route",), []), (("quick",), []), (("affected",), ["ranking-scale"]),
                (("db-traffic", "--smoke"), ["db-traffic"]),
                (("db-traffic", "--reads", "--smoke"), ["db-traffic"]),
                (("accept", "--scenario", "route"), []),
                (("accept", "--scenario", "service-nodes"), ["sse"]),
                (("accept",), ["sse"])):
            with self.subTest(args=args):
                report = self.run_once(tree, *args, "--wait-seconds", "0")
                self.assertEqual(report["coordination"]["experiments"], expected)
                self.assertEqual(report["coordination"]["status"], "busy" if expected else "acquired")
                if expected:
                    self.assertFalse(report["preflight"])
        self.env.update(RELAYGAUGE_RANKING_WRITES="0", RELAYGAUGE_RANKING_ROWS="999",
                        RELAYGAUGE_TEST_SSE_TIMINGS="0")
        for args in (("billing",), ("accept", "--scenario", "service-nodes")):
            self.assertEqual(self.run_once(tree, *args, "--wait-seconds", "0")["coordination"]["experiments"], [])
        self.assertIsNone(owner.poll())

    def test_experiment_blocks_diagnostic_builds_but_not_preflight(self):
        owner = self.hold(self.trees[0], "db-traffic")
        tree = self.trees[1]
        args = ("mysql-repeat", "TestFixtureMySQL", "--wait-seconds", "0")
        diagnostic = self.run_once(tree, *args)
        self.assertEqual(diagnostic["coordination"]["status"], "busy")
        self.assertFalse(diagnostic["preflight"])
        self.assertEqual(self.run_once(tree, "serve", "--wait-seconds", "0")["coordination"]["status"], "busy")
        self.assertEqual(self.run_once(tree, *args, "--preflight")["status"], "preflight_only")
        self.assertEqual(self.run_once(tree, "full", "--preflight")["status"], "preflight_only")
        cli = self.root / "bin" / "client"
        cli.write_text("#!/bin/sh\necho codex-cli 0.179.0\n")
        cli.chmod(0o700)
        self.env["RELAYGAUGE_TEST_CODEX"] = str(cli)
        probe = self.run_once(tree, "full", "--preflight", "--wait-seconds", "30")
        self.assertEqual(probe["coordination"]["status"], "busy")
        self.assertFalse(probe["preflight"])
        smoke = subprocess.run(["./scripts/test.sh", "cli-smoke", "--wait-seconds", "0"], cwd=tree,
                               env=self.env, text=True, capture_output=True, timeout=5)
        self.assertEqual(smoke.returncode, 1)
        self.assertIn("冲突", smoke.stderr)
        self.assertIsNone(owner.poll())
        self.release(owner)
        self.hold(tree, "serve")
        self.assertEqual(self.run_once(self.trees[0], "db-traffic", "--wait-seconds", "0")["coordination"]["status"],
                         "busy")

    def test_standalone_sampling_wait_and_read_only_verification(self):
        from db_traffic_routes import FIXTURE
        from db_traffic_527_a import FILES
        from db_traffic_527_common import SHARED

        tree = self.trees[1]
        for name in [*FIXTURE[:-1], FILES[1], SHARED, VIEW_SOURCE, "testdata/db_traffic_527_check.py"]:
            source = Path(name).resolve()
            target = tree / source.relative_to(Path.cwd())
            target.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(source, target)
        self.git(tree, "add", ".")
        self.git(tree, "-c", "user.name=Fixture", "-c", "user.email=test@example.org", "commit", "-qm", "fixture")
        owner = self.hold(self.trees[0], "quick")
        for name in ("routes", "527"):
            with self.subTest(name=name):
                cmd = [sys.executable, "-I", "-B", f"scripts/db_traffic_{name}.py"]
                report = self.root / name
                def run(*args):
                    return subprocess.run([*cmd, *args], cwd=tree, env=self.env, text=True,
                                          capture_output=True, timeout=5)
                attempt = run("--scenario", "relay", "--report", report, "--wait-seconds", "0")
                self.assertEqual(attempt.returncode, 1, attempt.stderr)
                saved = report.read_bytes()
                failure = json.loads(saved)
                self.assertEqual(failure["coordination"]["status"], "busy")
                self.assertEqual(failure["coordination"]["experiments"], ["db-traffic"])
                self.assertIn("execution_seconds", failure["timing"])
                self.assertNotIn("等待", run("--verify", report).stderr)
                self.assertIn("采样参数", run("--verify", report, "--wait-seconds", "0").stderr)
                self.assertNotEqual(run("--scenario", "relay", "--report", report).returncode, 0)
                self.assertEqual(report.read_bytes(), saved)

                interrupted = report.with_suffix(".interrupted")
                output = report.with_suffix(".log")
                with output.open("wb") as log:
                    waiter = subprocess.Popen([*cmd, "--scenario", "relay", "--report", interrupted],
                                              cwd=tree, env=self.env, stderr=log)
                self.addCleanup(waiter.terminate)
                self.until(lambda: waiter.poll() is not None or "等待" in output.read_text())
                self.assertIn("剩余等待预算 1800 秒", output.read_text())
                waiter.terminate()
                self.assertEqual(waiter.wait(timeout=5), 130)
                self.assertEqual(json.loads(interrupted.read_bytes())["coordination"]["status"], "interrupted")
                self.assertIsNone(owner.poll())

        # 工作树内生成冻结原件，持锁期间只读复核。即使树未变，也不能跨提交核验。
        original = self.root / "original"
        with original.open("wb") as out:
            subprocess.run([sys.executable, "-I", "-B", "-c", """
import sys
sys.path.insert(0, "testdata")
import db_traffic_527_check as fixture
sample = fixture.report("quiet")
sample["summary"] = fixture.replay.validate(sample)
sample["checksum"] = fixture.replay.db.checksum(sample)
print(fixture.json.dumps(sample))
"""], cwd=tree, env=self.env, stdout=out, timeout=5, check=True)
        saved = original.read_bytes()
        verify = [sys.executable, "-I", "-B", "scripts/db_traffic_527.py", "--verify", original]
        result = subprocess.run(verify, cwd=tree, env=self.env, capture_output=True, text=True, timeout=5)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.git(tree, "-c", "user.name=Fixture", "-c", "user.email=test@example.org",
                 "commit", "--allow-empty", "-qm", "next")
        result = subprocess.run(verify, cwd=tree, env=self.env, capture_output=True, text=True, timeout=5)
        self.assertEqual(result.returncode, 1)
        self.assertIn("冻结提交", result.stderr)
        self.assertEqual(original.read_bytes(), saved)
        self.assertIsNone(owner.poll())
