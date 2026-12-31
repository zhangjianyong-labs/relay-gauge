"""任务 CI 的平台入口、候选证据和选测，使用合成事件及隔离 Git 对象。"""

import base64
from dataclasses import asdict, replace
from pathlib import Path
import json
import os
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from types import SimpleNamespace
from unittest.mock import patch

import task_ci
import delivery_check
from task_evidence import Identity, verify_attempt


ROOT = Path(__file__).resolve().parents[1]
WORKFLOW = ".github/workflows/task-ci.yml"
HEAD, BASE, CANDIDATE = "a" * 40, "b" * 40, "c" * 40
PR = Identity("example/project", 42, "task/9", "main", HEAD, BASE, CANDIDATE,
              "task", "pull_request", WORKFLOW, 101, 2)
QUEUE = "gh-readonly-queue/main/pr-42"
MARKER = f"task-v1 42 task/9 {HEAD} {BASE} {CANDIDATE} 101 2"
SUCCESS = dict(status="completed", conclusion="success")


def jobs(branch=PR.head_ref):
    result = []
    for number, name in enumerate(("Task identity", "Task security", "Task delivery", "Task regression"), 1):
        result.append(dict(id=number, run_id=101, run_attempt=2, head_branch=branch, name=name,
                           url=f"https://api.github.com/repos/example/project/actions/jobs/{number}",
                           head_sha=HEAD if branch == PR.head_ref else CANDIDATE, **SUCCESS))
    result[0]["steps"] = [dict(name=MARKER, number=2, **SUCCESS)]
    return result


class BindingTests(unittest.TestCase):
    def test_pr_merge_and_queue_use_recorded_candidate_not_run_head(self):
        repo = dict(full_name=PR.repository, id=100)
        pull = dict(number=42, head=dict(ref="task/9", sha=HEAD, repo=dict(id=100)),
                    base=dict(ref="main", sha=BASE, repo=dict(id=100)))
        for event, branch in (("pull_request", PR.head_ref), ("merge_group", QUEUE)):
            expected = replace(PR, event=event)
            rows = jobs(branch)
            run = dict(repository=repo, head_repository=repo, event=event, id=101, run_attempt=2,
                       head_sha=rows[0]["head_sha"], head_branch=branch, path=WORKFLOW,
                       pull_requests=[pull] if event == "pull_request" else [], **SUCCESS)
            binding = task_ci.binding_from_jobs(rows)
            self.assertEqual(binding, asdict(expected))
            evidence = verify_attempt(expected, task_ci.REQUIRED_JOBS, binding=binding, run=run, jobs=rows)
            self.assertEqual(evidence.state, "passed")
            self.assertEqual(len(evidence.job_states), 4)

    def test_binding_requires_unique_successful_platform_step_for_this_attempt(self):
        row, *rest = jobs()
        step, = row["steps"]
        for bad in (dict(row, steps=[]), dict(row, steps=[step, step]), dict(row, url=""),
                    dict(row, id=5), dict(row, head_branch="task/8"), dict(row, run_id=1),
                    dict(row, run_attempt=1), dict(row, conclusion="skipped"),
                    dict(row, steps=[dict(step, conclusion="skipped")]),
                    dict(row, steps=[dict(step, name=MARKER.replace("task/9", "task/0"))])):
            with self.subTest(bad=bad):
                self.assertIsNone(task_ci.binding_from_jobs([bad, *rest]))
        self.assertIsNone(task_ci.binding_from_jobs([row, row]))

    def test_queue_binding_accepts_documented_ref_and_optional_suffix(self):
        for branch in (QUEUE, QUEUE + "-group-xyz"):
            with self.subTest(branch=branch):
                self.assertEqual(task_ci.binding_from_jobs(jobs(branch)), asdict(replace(PR, event="merge_group")))

    def test_main_push_reader_does_not_reclassify_a_task_candidate(self):
        binding = task_ci.binding_from_jobs(jobs("main"))
        self.assertEqual(binding, asdict(replace(PR, kind="main", event="push")))
        self.assertIsNone(task_ci.binding_from_jobs(jobs("reg")))

    def test_loader_checks_candidate_workflow_against_trusted_copy(self):
        data = (ROOT / WORKFLOW).read_bytes()
        rows = jobs()
        workflow = dict(type="file", path=WORKFLOW, encoding="base64", content=base64.encodebytes(data).decode())

        def get(endpoint, *options):
            if endpoint == "repos/example/project/actions/runs/101/attempts/2/jobs?per_page=100":
                self.assertEqual(options, ("--paginate", "--slurp"))
                return [dict(total_count=4, jobs=rows[:2]), dict(total_count=4, jobs=rows[2:])]
            self.assertEqual(endpoint, f"repos/example/project/contents/{WORKFLOW}?ref={CANDIDATE}")
            return workflow

        self.assertEqual(task_ci.load_binding(PR.repository, 101, 2, get=get), asdict(PR))
        workflow["content"] = base64.b64encode(b"changed").decode()
        self.assertIsNone(task_ci.load_binding(PR.repository, 101, 2, get=get))


class WorkflowTests(unittest.TestCase):
    def test_database_shards_use_hosted_mysql_without_apt_network_update(self):
        text = (ROOT / WORKFLOW).read_text()
        database_setup = text.split("      - name: Prepare isolated database tools", 1)[1].split("      - name:", 1)[0]
        self.assertIn("command -v mysql", database_setup)
        self.assertIn("command -v mysqld", database_setup)
        self.assertNotIn("apt-get", database_setup)
        self.assertNotIn("systemctl", database_setup)

    def test_task_workflow_is_read_only_and_isolates_pr_updates(self):
        text = (ROOT / WORKFLOW).read_text()
        self.assertIn("  pull_request:\n    branches: [main]", text)
        self.assertIn("  merge_group:\n    types: [checks_requested]", text)
        self.assertIn("  push:\n    branches: [main]", text)
        self.assertIn("group: task-ci/${{ github.event.pull_request.number || github.event.merge_group.head_ref || github.sha }}", text)
        self.assertIn("github.event_name == 'merge_group'", text)
        self.assertIn("github.event.action == 'synchronize'", text)
        for forbidden in ("pull_request_target", "secrets", ": write", "persist-credentials: true"):
            self.assertNotIn(forbidden, text)
        self.assertIn("permissions:\n  contents: read", text)
        self.assertNotIn("github.token", text.split("  security:")[1].split("  release_gate:")[0])
        self.assertNotIn("actions/checkout", text.split("  security:")[0])

    def test_security_scan_uses_base_scanner_and_rules_but_scans_candidate_range(self):
        workflow = (ROOT / WORKFLOW).read_text()
        security = workflow.split("  security:\n", 1)[1].split("\n  delivery:\n", 1)[0]
        self.assertIn('git archive --format=tar "$BASE_SHA"', security)
        self.assertIn("scripts/check_sensitive.py scripts/install-security-hooks.sh", security)
        self.assertIn(".gitleaks.toml scripts/reviewed-lines.json", security)
        self.assertIn('"$trusted_root/scripts/check_sensitive.py" range "$BASE_SHA" "$GITHUB_SHA"', security)
        self.assertNotIn("./scripts/check-sensitive.sh", security)
        self.assertNotIn("pull_request_target", workflow)
        self.assertNotIn(": write", workflow)
        scan_step = security.split("      - name: Scan candidate history with trusted base rules\n", 1)[1]
        workflow_script = textwrap.dedent(scan_step.split("        run: |\n", 1)[1])

        for candidate_has_marker in (False, True):
            with self.subTest(candidate_has_marker=candidate_has_marker), tempfile.TemporaryDirectory() as folder:
                root = Path(folder)
                repo, bin_dir = root / "repo", root / ".local/bin"
                repo.mkdir()
                bin_dir.mkdir(parents=True)
                env = dict(os.environ, HOME=folder, GIT_CONFIG_NOSYSTEM="1",
                           GIT_AUTHOR_NAME="fixture", GIT_AUTHOR_EMAIL="fixture@example.org",
                           GIT_COMMITTER_NAME="fixture", GIT_COMMITTER_EMAIL="fixture@example.org")

                def git(*args):
                    return subprocess.check_output(["git", *args], cwd=repo, env=env, text=True).strip()

                git("init", "-q")
                source_files = ("scripts/check_sensitive.py", "scripts/install-security-hooks.sh",
                                ".gitleaks.toml", "scripts/reviewed-lines.json")
                for name in source_files:
                    source = ROOT / name
                    destination = repo / name
                    destination.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copyfile(source, destination)
                git("add", ".")
                git("commit", "-qm", "trusted base")
                base = git("rev-parse", "HEAD")

                (repo / "scripts/check_sensitive.py").write_text(
                    "raise SystemExit('candidate scanner must not execute')\n")
                (repo / ".gitleaks.toml").write_text("candidate rules must not execute\n")
                (repo / "scripts/reviewed-lines.json").write_text("{}\n")
                if candidate_has_marker:
                    (repo / "candidate.txt").write_text("SYNTHETIC_PRIVATE_MARKER\n")
                git("add", ".")
                git("commit", "-qm", "candidate changes scanner and rules")
                candidate = git("rev-parse", "HEAD")

                private_rules = root / "private-rules.json"
                private_rules.write_text('["SYNTHETIC_PRIVATE_MARKER"]\n')
                private_rules.chmod(0o600)
                git("config", "relaygauge.sensitivePatterns", str(private_rules))
                fake = bin_dir / "gitleaks"
                fake.write_text("#!/bin/sh\nif [ \"$1\" = version ]; then echo 8.30.1; else echo '[]'; fi\n")
                fake.chmod(0o700)
                runner_temp = root / "runner-temp"
                runner_temp.mkdir()
                scan_env = dict(env, PATH=os.defpath, GITHUB_SHA=candidate,
                                BASE_SHA=base, RUNNER_TEMP=str(runner_temp), GITHUB_WORKSPACE=str(repo))
                result = subprocess.run(["bash", "-euo", "pipefail", "-c", workflow_script], cwd=repo,
                                        env=scan_env, text=True, capture_output=True, timeout=5)
                trusted_root = runner_temp / "trusted-security-base"
                for name in source_files:
                    expected = subprocess.check_output(["git", "show", f"{base}:{name}"], cwd=repo, env=env)
                    self.assertEqual((trusted_root / name).read_bytes(), expected)
                if candidate_has_marker:
                    self.assertEqual(result.returncode, 1, result.stderr)
                    self.assertIn("[private-1]", result.stderr)
                else:
                    self.assertEqual(result.returncode, 0, result.stderr)

    def test_main_push_identity_is_a_task_candidate_and_allows_squash_parent_shape(self):
        identity = replace(PR, kind="main", event="push", base_ref="main")
        self.assertTrue(identity.valid())
        self.assertIn("len(parents) >= 1 and parents[0] == base", (ROOT / "scripts/task_ci.py").read_text())

    def test_delivery_check_tracks_the_actual_main_merge_sha_with_task_push_evidence(self):
        repo = dict(full_name=PR.repository)
        run = dict(id=101, run_attempt=2, path=WORKFLOW, repository=repo, head_repository=repo,
                   event="push", head_branch="main", head_sha=CANDIDATE, **SUCCESS)
        pr = dict(number=42, head=dict(ref=PR.head_ref, sha=HEAD, repo=repo), base=dict(ref="main", repo=repo),
                  merged=True, state="closed", draft=False, merge_commit_sha=CANDIDATE)
        report = delivery_check.CIReport(42, "main")
        root = delivery_check.ROOT
        exact = f"{root}/actions/workflows/task-ci.yml/runs?branch=main&event=push&head_sha={CANDIDATE}&per_page=100"
        data = {root: repo, root + "/pulls/42": pr, root + "/branches/main": dict(name="main", commit=dict(sha=CANDIDATE)),
                exact: [dict(total_count=1, workflow_runs=[run])],
                root + "/actions/runs/101/attempts/2/jobs?per_page=100": [dict(total_count=4, jobs=jobs("main"))],
                f"repos/{PR.repository}/contents/{WORKFLOW}?ref={CANDIDATE}": dict(
                    path=WORKFLOW, type="file", encoding="base64",
                    content=base64.b64encode((ROOT / WORKFLOW).read_bytes()).decode())}
        args = SimpleNamespace(pr=42, branch="main", ci_only=True, wait=False, push_repository=None,
                               pre_push=False, pre_merge=False, authorized=False, local_verified=False)
        with patch.object(delivery_check, "read_api", side_effect=lambda url, *a, **kw: data[url]) as get:
            delivery_check.inspect_ci(args, report, delivery_check.CIQuery(None))
        self.assertEqual(sum(call.args[0] == exact for call in get.call_args_list), 2)
        self.assertEqual((report.result, report.decision, report.run.run_id), ("passed", "ci_accepted", 101))
        self.assertEqual(report.jobs, dict.fromkeys(task_ci.REQUIRED_JOBS, "success"))
        for state in ("blocked", "unverified"):
            rejected = delivery_check.CIReport(42, "main")
            with self.subTest(state=state), patch.object(delivery_check, "read_api", side_effect=lambda url, *a, **kw: data[url]), \
                    patch("task_evidence.verify_attempt", return_value=SimpleNamespace(state=state)), \
                    self.assertRaises(delivery_check.VerificationError):
                delivery_check.inspect_ci(args, rejected, delivery_check.CIQuery(None))
            self.assertEqual(rejected.decision, "stop")

    def freeze(self, queue=False, *, head_ref="task/9", repository=PR.repository, parents=(BASE, HEAD)):
        # 在只有合成事件和只读 gh 替身的空目录中执行 Actions 入口。
        text = (ROOT / WORKFLOW).read_text()
        script = textwrap.dedent(text.split("id: freeze", 1)[1].split("run: |\n", 1)[1].split("\n      - ", 1)[0])
        pull = dict(number=42, state="open", head=dict(ref=head_ref, sha=HEAD, repo=dict(full_name=repository)),
                    base=dict(ref="main", sha=BASE, repo=dict(full_name=PR.repository)))
        group = dict(head_ref="refs/heads/" + QUEUE, base_ref="refs/heads/main",
                     head_sha=CANDIDATE, base_sha=BASE)
        event = dict(merge_group=group) if queue else dict(number=42, pull_request=pull)
        commit = dict(sha=CANDIDATE, parents=[dict(sha=sha) for sha in parents])
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            (root / "event").write_text(json.dumps(event))
            gh = root / "gh"
            gh.write_text(f"#!{sys.executable} -I\nimport sys,json\n"
                          f"data = {{'repos/example/project/pulls/42': {pull!r}, "
                          f"'repos/example/project/git/commits/{CANDIDATE}': {commit!r}}}\n"
                          "assert sys.argv[1] == 'api'\nprint(json.dumps(data[sys.argv[2]]))\n")
            gh.chmod(0o700)
            env = dict(PATH=folder, GITHUB_REPOSITORY=PR.repository, GITHUB_SHA=CANDIDATE,
                       GITHUB_RUN_ID="101", GITHUB_RUN_ATTEMPT="2", GITHUB_OUTPUT="outputs",
                       GITHUB_EVENT_PATH="event", GITHUB_EVENT_NAME="merge_group" if queue else "pull_request",
                       GITHUB_REF=group["head_ref"] if queue else "refs/pull/42/merge")
            (root / "python3").symlink_to(sys.executable)
            result = subprocess.run(["/bin/bash", "-e", "-c", script], cwd=root, env=env, capture_output=True, timeout=5)
            if result.returncode:
                return None
            return dict(line.split("=", 1) for line in (root / "outputs").read_text().splitlines())

    def test_pr_and_queue_candidates_are_bound_without_rejecting_grouped_queue_commits(self):
        for queue in (False, True):
            self.assertEqual(self.freeze(queue)["binding"], MARKER)
            self.assertIsNone(self.freeze(queue, repository="fork/project"))
            self.assertIsNone(self.freeze(queue, head_ref="task/01"))
        # The documented queue ref has no suffix, and grouped candidates may
        # use an accumulated queue head as their second parent.
        self.assertEqual(self.freeze(True, parents=[BASE, "d" * 40])["binding"], MARKER)
        self.assertIsNone(self.freeze(False, parents=[BASE, "d" * 40]))
        self.assertIsNone(self.freeze(True, parents=["d" * 40, HEAD]))


class ScopeTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.env = dict(PATH=os.environ["PATH"], HOME=directory.name, GIT_CONFIG_NOSYSTEM="1",
                        GIT_AUTHOR_NAME="fixture", GIT_AUTHOR_EMAIL="fixture@example.org",
                        GIT_COMMITTER_NAME="fixture", GIT_COMMITTER_EMAIL="fixture@example.org")
        self.git("init", "-q")
        (self.root / "go.mod").write_text("module relaygauge\n\ngo 1.25\n")
        (self.root / "internal/relaygauge").mkdir(parents=True)
        (self.root / "internal/relaygauge/roles_test.go").write_text(
            "package relaygauge\nimport \"testing\"\n"
            "func TestOrdinary(t *testing.T) {}\n"
            "func TestSyntheticMySQL0MySQL(t *testing.T) {}\n"
            "func TestSyntheticMySQL1MySQL(t *testing.T) {}\n"
            "func TestSyntheticMySQL2MySQL(t *testing.T) {}\n"
            "func TestSyntheticMySQL5MySQL(t *testing.T) {}\n"
            "func TestSyntheticMySQL6MySQL(t *testing.T) {}\n"
            "func TestAutoPelicanSettingsSharedMySQL(t *testing.T) {}\n"
            "func TestBackgroundBusinessDeadlineSurvivesFailures(t *testing.T) {}\n"
            "func TestBackgroundRecoveryMySQL(t *testing.T) {}\n"
            "func TestBackgroundDispatch(t *testing.T) {}\n"
            "func TestHistoryDetailConcurrentMySQL(t *testing.T) {}\n")
        (self.root / "internal/relaygauge/roles.go").write_text("package relaygauge\n")
        (self.root / "README.md").write_text("base\n")
        self.base = self.snapshot()
        self.git("branch", "base", self.base)

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.root, env=self.env, text=True).strip()

    def snapshot(self):
        self.git("add", ".")
        self.git("commit", "-qm", "fixture")
        return self.git("rev-parse", "HEAD")

    def prepare(self, files):
        for name, text in files.items():
            path = self.root / name
            path.parent.mkdir(exist_ok=True, parents=True)
            path.write_text(text)
        head = self.snapshot()
        self.git("checkout", "-q", "base")
        self.git("merge", "--no-ff", "-qm", "fixture merge", head)
        self.identity = replace(PR, head_sha=head, base_sha=self.base, candidate_sha=self.git("rev-parse", "HEAD"))
        self.env.update(GITHUB_REPOSITORY=PR.repository, GITHUB_EVENT_NAME="pull_request",
                        GITHUB_SHA=self.identity.candidate_sha, GITHUB_REF="refs/pull/42/merge",
                        GITHUB_WORKFLOW_REF=f"{PR.repository}/{WORKFLOW}@refs/pull/42/merge",
                        GITHUB_RUN_ID="101", GITHUB_RUN_ATTEMPT="2", GITHUB_JOB="regression-shard",
                        TASK_BINDING=task_ci.marker(self.identity))

    def cli(self, *args, code=0):
        result = subprocess.run([sys.executable, "-I", "-B", ROOT / "scripts/task_ci.py", *args],
                                cwd=self.root, env=self.env, text=True, capture_output=True, timeout=10)
        self.assertEqual(result.returncode, code, result.stderr)
        return result.stdout

    def test_cumulative_changes_select_browser_node_go_mysql_traffic_and_race(self):
        self.prepare({"internal/relaygauge/store.go": "package relaygauge",
                      "web/probe-budget.js": "", "web/probe-budget.test.cjs":
                      'const { test } = require("node:test");\ntest("fixture", () => {});\n'})
        self.env["GITHUB_JOB"] = "regression-plan"
        plan = json.loads(self.cli("plan"))
        self.assertEqual(plan["identity"], asdict(self.identity))
        self.assertEqual(plan["roles"], ["quick", *(f"full-{index}" for index in range(5)), "accept", "traffic",
                                         *(f"race-{index}" for index in range(5))])
        self.assertEqual([unit["key"] for unit in plan["units"]], plan["roles"])
        full = [unit for unit in plan["units"] if unit["role"] == "full"]
        self.assertEqual([unit["executor"] for unit in full], [0, 1, 2, 3, 4])
        names = [{name for values in unit["ci"]["test_filters"].values() for name in values} for unit in full]
        self.assertTrue(all(names))
        self.assertEqual(sum(map(len, names)), len(set.union(*names)))
        self.assertEqual(set.union(*names), {
            "TestSyntheticMySQL0MySQL",
            "TestSyntheticMySQL1MySQL",
            "TestSyntheticMySQL6MySQL",
            "TestSyntheticMySQL2MySQL",
            "TestSyntheticMySQL5MySQL",
        })
        race = [unit for unit in plan["units"] if unit["role"] == "race"]
        race_names = [{name for values in unit["ci"]["test_filters"].values() for name in values} for unit in race]
        self.assertEqual([unit["executor"] for unit in race], [0, 1, 2, 3, 4])
        self.assertTrue(all(race_names))
        self.assertEqual(sum(map(len, race_names)), len(set.union(*race_names)))
        self.assertEqual(set.union(*race_names), {
            "TestAutoPelicanSettingsSharedMySQL",
            "TestBackgroundBusinessDeadlineSurvivesFailures",
            "TestBackgroundDispatch",
            "TestBackgroundRecoveryMySQL",
            "TestHistoryDetailConcurrentMySQL",
        })
        from test_manifest import ci_plan
        self.assertEqual(ci_plan("race", executor=1)["executor"], 1)
        with self.assertRaises(ValueError):
            ci_plan("race", executor=5)
        with self.assertRaises(ValueError):
            ci_plan("quick", executor=0)
        self.assertEqual(plan["selection"]["browser_scenarios"], ["route"])
        self.assertEqual(plan["selection"]["node_files"], ["web/probe-budget.test.cjs"])
        self.assertTrue(plan["selection"]["needs_mysql"])
        self.assertIn("./internal/relaygauge", plan["selection"]["go_packages"])

    def test_database_only_change_runs_all_full_shards_and_disconnect_once(self):
        self.prepare({"internal/relaygauge/db_traffic_test.go":
                      'package relaygauge\nimport "testing"\nfunc TestDBTrafficDisconnectMySQL(t *testing.T) {}\n'
                      'func TestDBTrafficMySQL(t *testing.T) {}\n'})
        plan = json.loads(self.cli("plan"))
        self.assertTrue(plan["selection"]["needs_mysql"])
        self.assertFalse(plan["selection"]["gaps"])
        self.assertNotIn("accept", plan["roles"])
        self.assertIn("traffic", plan["roles"])
        full = [unit for unit in plan["units"] if unit["role"] == "full"]
        self.assertEqual([unit["executor"] for unit in full], list(range(5)))
        tests = [name for unit in full for name in unit["ci"]["test_filters"]["./internal/relaygauge"]]
        self.assertEqual(tests.count("TestDBTrafficDisconnectMySQL"), 1)
        self.assertNotIn("TestDBTrafficMySQL", tests)

    def test_deployment_runs_once_on_quick_and_requires_success_marker(self):
        script = "deploy/test-deploy-local.sh"
        self.prepare({script: 'echo 本机部署回归通过\n'})
        plan = json.loads(self.cli("plan"))
        self.assertEqual([key for key in plan["roles"] if task_ci.deployment_script(plan, key)], ["quick"])
        self.assertFalse(any(key.startswith("full-") or key == "accept" for key in plan["roles"]))
        path = self.root / "result.json"
        run = subprocess.run

        def invoke(command, **kwargs):
            if command[0] == "bash":
                self.assertEqual(command, ["bash", script])
                return run(command, cwd=self.root, **kwargs)
            path.write_text("{}")

        with patch("task_ci.subprocess.run", side_effect=invoke) as calls:
            task_ci.execute(plan, path, "quick")
            self.assertEqual(calls.call_count, 2)
            report = json.loads(path.read_text())
            self.assertEqual(report.pop("task_deploy_local"), script)
            quick = dict(plan, roles=["quick"])
            with self.assertRaisesRegex(ValueError, "模拟部署"):
                task_ci.verify_bundle(dict(quick, reports={"quick": report}), quick, {})
            for body in ("exit 0", "echo 本机部署回归通过; exit 1"):
                (self.root / script).write_text(body)
                with self.assertRaisesRegex(ValueError, "模拟部署"):
                    task_ci.execute(plan, path, "quick")

    def test_docs_stay_light_but_cannot_reuse_another_attempt_or_checkout(self):
        self.prepare({"README.md": "new\n"})
        self.assertEqual(json.loads(self.cli("plan"))["roles"], ["quick"])
        for field, value in (("GITHUB_RUN_ATTEMPT", "3"), ("GITHUB_SHA", HEAD),
                             ("GITHUB_REF", "refs/pull/43/merge"), ("GITHUB_WORKFLOW_REF", "unknown")):
            old = self.env[field]
            self.env[field] = value
            self.cli("plan", code=1)
            self.env[field] = old
        (self.root / "README.md").write_text("dirty")
        self.cli("plan", code=1)

    def test_unknown_scope_keeps_full_database_and_browser_checks(self):
        self.prepare({"unknown.input": "data"})
        self.assertEqual(json.loads(self.cli("plan"))["roles"],
                         ["quick", *(f"full-{index}" for index in range(5)), "accept",
                          *(f"race-{index}" for index in range(5))])

    def test_shard_pending_references_must_match_actual_delivery_and_quick_reports(self):
        from task_ci import verify_pending_references

        cases = ["test_a", "test_b"]
        case_ids = ["test_module.Test.test_a", "test_module.Test.test_b"]
        files = {"web/a.test.cjs": [["a test"]]}
        reports = {
            "delivery": {"orchestrator_passed": cases},
            "quick": {"node_results": [{"file": "web/a.test.cjs", "outcomes": [
                {"path": ["a test"], "status": "pass"}]}]},
        }
        units = [
            {"key": "quick", "role": "quick", "ci": {"pending": {
                "orchestrator_tests": {"source": "delivery", "cases": case_ids}}}},
            {"key": "full-0", "role": "full", "ci": {"pending": {
                "orchestrator_tests": {"source": "delivery", "cases": case_ids},
                "node_tests": {"source": "quick", "files": files}}}},
            {"key": "delivery", "role": "delivery", "ci": {"pending": {}}},
        ]
        with patch("test_manifest.self_test_cases", return_value=case_ids):
            verify_pending_references(reports, units)
        units[1]["ci"]["pending"]["node_tests"]["files"] = {}
        from runner_evidence import Rejected
        with self.assertRaises(Rejected):
            with patch("test_manifest.self_test_cases", return_value=case_ids):
                verify_pending_references(reports, units)

    def test_traffic_source_tests_are_checked_against_delivery_evidence(self):
        from runner_evidence import Rejected

        report = {"traffic": {"synthetic": True}}
        with patch("check_db_traffic.required_ci_tests", return_value={"test_case.Required.test_required_traffic_case"}):
            task_ci.verify_traffic_source_tests(
                report, {"orchestrator_passed": ["test_required_traffic_case", "other_case"]})
            with self.assertRaises(Rejected):
                task_ci.verify_traffic_source_tests(report, {"orchestrator_passed": ["test_other_case"]})

    def test_traffic_paired_builds_are_not_duplicate_test_owners(self):
        reports = {"traffic": {"go_runs": [{"test": "TestTraffic"}, {"test": "TestTraffic"}]},
                   "full-0": {"go_started": ["relaygauge/internal/relaygauge/TestOther"]}}
        units = [{"key": "traffic", "role": "traffic"}, {"key": "full-0", "role": "full"}]
        task_ci.verify_unique_role_tests(reports, units)
        reports["full-0"]["go_started"].append("relaygauge/internal/relaygauge/TestTraffic")
        with self.assertRaisesRegex(ValueError, "Go 用例跨分片重复执行"):
            task_ci.verify_unique_role_tests(reports, units)

    def test_real_lightweight_report_is_bound_and_not_replayable(self):
        from test_manifest import PYTHON_SUITES

        # 只跑静态 CSS。清单核对需要专项文件存在，但本例不选择任何 Python 专项。
        for name in PYTHON_SUITES:
            (self.root / name).parent.mkdir(parents=True, exist_ok=True)
            (self.root / name).touch()
        self.base = self.snapshot()
        self.git("branch", "-f", "base", self.base)
        self.prepare({"web/main.css": "body { color: blue; }\n"})
        with tempfile.TemporaryDirectory() as folder:
            path = Path(folder) / "result.json"
            # Summary requires exactly every frozen role report; no suite is
            # rerun by this job, and an incomplete artifact set is rejected.
            self.env["GITHUB_JOB"] = "regression-summary"
            self.cli("verify", path, code=1)

    def test_delivery_has_a_fixed_plan_independent_of_changed_paths(self):
        self.prepare({"README.md": "docs\n"})
        self.env["GITHUB_JOB"] = "delivery"
        self.assertEqual(json.loads(self.cli("plan"))["modes"], ["delivery"])
        self.env["GITHUB_JOB"] = "other"
        self.cli("plan", code=1)


class JobTests(unittest.TestCase):
    def test_required_jobs_scan_and_publish_separate_reports_from_the_merge_checkout(self):
        workflow = (ROOT / WORKFLOW).read_text()
        for name in task_ci.REQUIRED_JOBS:
            self.assertEqual(workflow.count("    name: " + name + "\n"), 1)
        self.assertIn('"$trusted_root/scripts/check_sensitive.py" range "$BASE_SHA" "$GITHUB_SHA"', workflow)
        self.assertIn("steps.freeze.outputs.binding }}\n        run:", workflow)
        for role in ("delivery",):
            section = workflow.split(f"\n  {role}:\n")[1]
            self.assertIn(f"relaygauge-{role}-", section)
            self.assertIn(f'task_ci.py run "$RUNNER_TEMP/{role}.json"', section)
            self.assertIn(f'task_ci.py verify "$RUNNER_TEMP/{role}.json"', section)
        self.assertIn("name: Task regression\n", workflow)
        self.assertIn("name: Task regression shard (${{ matrix.key }})", workflow)
        plan_job = workflow.split("  regression-plan:\n", 1)[1].split("  regression-shard:\n", 1)[0]
        self.assertIn("actions/setup-go@v6", plan_job)
        self.assertIn("go-version: '1.25.7'", plan_job)
        self.assertIn("[.units[] | {key, role, executor, job, mode, suite}]", plan_job)
        self.assertIn("matrix.role == 'quick' || matrix.role == 'full' || matrix.role == 'accept'", workflow)
        self.assertIn("matrix.role == 'full' || matrix.role == 'traffic' || matrix.role == 'race' || matrix.role == 'accept'", workflow)
        self.assertIn("timeout-minutes: 10", workflow.split("  regression-shard:", 1)[1].split("  regression-summary:", 1)[0])
        self.assertIn("timeout-minutes: 5", workflow.split("  regression-summary:", 1)[1])
        self.assertIn("matrix:\n        include: ${{ fromJSON(needs.regression-plan.outputs.units) }}", workflow)
        summary = workflow.split("  regression-summary:\n", 1)[1]
        self.assertIn("needs: [identity, delivery, regression-plan, regression-shard]", summary)
        self.assertIn("DELIVERY_RESULT: ${{ needs.delivery.result }}", summary)
        self.assertIn("relaygauge-delivery-${{ needs.identity.outputs.pr }}-${{ github.sha }}-${{ github.run_id }}-${{ github.run_attempt }}", summary)
        self.assertIn("scripts/task_ci.py verify \"$RUNNER_TEMP/regression-shards\" \"$RUNNER_TEMP/task-delivery/delivery.json\"", workflow)
        self.assertNotIn("timeout-minutes: 240", workflow)
        self.assertGreaterEqual(workflow.count("persist-credentials: false"), 3)
        self.assertGreaterEqual(workflow.count("if-no-files-found: error"), 2)
