"""用合成 Git 对象和只读 GitHub 响应验证集成 PR，不请求实际仓库。"""

import json
import os
import shutil
import sys
from copy import deepcopy
from pathlib import Path
from types import SimpleNamespace
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import integration_ci as ci
import ci_evidence as evidence_ci
from test_manifest import CI_SHARD_COUNT, ci_plan


def body(manifest):
    return "组合回归\n```integration\n" + json.dumps(manifest) + "\n```"


class ManifestTests(unittest.TestCase):
    def test_unique_manifest_pins_purpose_baseline_and_independent_rounds(self):
        task = dict(pr=11, head="b" * 40, run_id=101, run_attempt=1)
        batch = dict(main="a" * 40, purpose="兼容性", tasks=[task])
        self.assertEqual(ci.parse_manifest(body(batch)), batch)
        for value in (body(batch) * 2, "无清单", body(dict(batch, purpose=" ")),
                      body(dict(batch, main="abc")), body(dict(batch, tasks=[])),
                      body(dict(batch, tasks=[task, task])),
                      body(dict(batch, bootstrap="yes")),
                      body(batch).replace('"pr":', '"pr": 12, "pr":'),
                      body(dict(batch, tasks=[dict(task, run_attempt=True)]))):
            with self.subTest(value=value), self.assertRaises(ValueError):
                ci.parse_manifest(value)


class GitFixture(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)
        env = dict(HOME=folder.name, PATH=os.defpath, GIT_CONFIG_NOSYSTEM="1",
                   GIT_AUTHOR_NAME="Test", GIT_AUTHOR_EMAIL="test@example.com",
                   GIT_COMMITTER_NAME="Test", GIT_COMMITTER_EMAIL="test@example.com")
        isolated = patch.dict(os.environ, env, clear=True)
        isolated.start()
        self.addCleanup(isolated.stop)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(folder.name)
        self.git("init", "-q")
        self.base = self.make("base", [])
        self.a = self.make("a", [self.base])
        self.b = self.make("b", [self.base])
        self.head = self.make("ab", [self.a, self.b])
        self.candidate = self.make("ab", [self.base, self.head])
        self.tasks = [dict(pr=11, head=self.a, run_id=101, run_attempt=1),
                      dict(pr=12, head=self.b, run_id=102, run_attempt=1)]

    def git(self, *args, data=""):
        return subprocess.check_output(["git", *args], text=True, input=data).strip()

    def make(self, files, parents):
        self.git("read-tree", "--empty")
        for path in (".github/workflows/task-ci.yml", "scripts/task_ci.py", "a", "b", "extra"):
            if "/" in path or (path in files and files != "base"):
                blob = self.git("hash-object", "-w", "--stdin", data=path)
                self.git("update-index", "--add", "--cacheinfo", f"100644,{blob},{path}")
        tree = self.git("write-tree")
        return self.git("commit-tree", tree, "-m", files, *(x for p in parents for x in ("-p", p)))


class CombinationTests(GitFixture):
    def test_only_exact_merge_chain_and_recomputed_combination_tree_are_accepted(self):
        ci.verify_history(self.base, self.base, self.head, self.candidate, self.tasks)
        wrong_tree = self.make("a", [self.a, self.b])
        undeclared = self.make("base", [self.a])
        extra_history = self.make("ab", [undeclared, self.b])
        for head, candidate, tasks in (
            (wrong_tree, self.make("a", [self.base, wrong_tree]), self.tasks),
            (extra_history, self.make("ab", [self.base, extra_history]), self.tasks),
            (self.head, self.make("abextra", [self.base, self.head]), self.tasks),
            (self.head, self.make("ab", [self.b, self.head]), self.tasks),
            (self.head, self.candidate, self.tasks[:1]),
            (self.head, self.candidate, self.tasks[::-1]),
        ):
            with self.subTest(head=head, candidate=candidate), self.assertRaises(ValueError):
                ci.verify_history(self.base, self.base, head, candidate, tasks)

    def test_reg_can_keep_legacy_history_when_candidate_is_its_exact_merge(self):
        reg = self.make("reg-only extra", [self.base])
        tree = self.git("merge-tree", "--write-tree", reg, self.head)
        candidate = self.git("commit-tree", tree, "-m", "merge", "-p", reg, "-p", self.head)

        ci.verify_history(self.base, reg, self.head, candidate, self.tasks)

    def test_candidate_cannot_drop_legacy_reg_history(self):
        reg = self.make("reg-only extra", [self.base])
        candidate = self.git("commit-tree", self.git("rev-parse", self.head + "^{tree}"),
                            "-m", "merge", "-p", reg, "-p", self.head)

        with self.assertRaises(ValueError):
            ci.verify_history(self.base, reg, self.head, candidate, self.tasks)

    def prepare(self):
        repo = dict(full_name="example/project")
        self.api = {}
        self.bindings = {}
        self.policy = SimpleNamespace(WORKFLOW=".github/workflows/task-ci.yml",
                                      REQUIRED_JOBS=("Identity", "Tests"),
                                      binding_from_jobs=lambda jobs: self.bindings[jobs[0]["run_id"]])

        def pull(number, branch, head, base, merge):
            return dict(number=number, state="open", merged=False, mergeable=True, draft=False,
                        head=dict(ref=branch, sha=head, repo=repo), base=dict(ref=base, sha=self.base, repo=repo),
                        merge_commit_sha=merge)

        for branch in ("main", "reg"):
            self.api["branches/" + branch] = dict(name=branch, commit=dict(sha=self.base))
        pr = pull(99, "integration/combined", self.head, "reg", self.candidate)
        pr["body"] = body(dict(main=self.base, purpose="联调", tasks=self.tasks))
        self.event = dict(repository=repo, number=99, pull_request=deepcopy(pr))
        self.api["pulls/99"] = pr
        for task in self.tasks:
            number, head, run = task["pr"], task["head"], task["run_id"]
            branch, merge = f"task/{number}", str(number)[-1] * 40
            self.api[f"pulls/{number}"] = item = pull(number, branch, head, "main", merge)
            self.bindings[run] = dict(repository=repo["full_name"], pr=number, head_ref=branch, base_ref="main",
                                      head_sha=head, base_sha=self.base, candidate_sha=merge, kind="task",
                                      event="pull_request", workflow=self.policy.WORKFLOW, run_id=run, run_attempt=1)
            path = f"actions/runs/{run}"
            common = dict(head_branch=branch, head_sha=head, status="completed", conclusion="success", run_attempt=1)
            self.api[path] = dict(common, id=run, event="pull_request", path=self.policy.WORKFLOW,
                                  repository=repo, head_repository=repo, pull_requests=[deepcopy(item)])
            jobs = [dict(common, id=run * 10 + i, run_id=run, name=name)
                    for i, name in enumerate(("Identity", "Tests"))]
            self.api[path + "/attempts/1/jobs?per_page=100"] = [dict(total_count=2, jobs=jobs)]
        self.git("update-ref", "HEAD", self.candidate)

    def check(self):
        def get(path, *options):
            self.assertTrue(path.startswith("repos/example/project/"))
            return self.api[path.removeprefix("repos/example/project/")]

        return ci.verify(self.event, self.candidate, repository="example/project", get=get, policy=self.policy)

    def test_reg_behind_main_is_rejected(self):
        with self.assertRaises(ValueError):
            ci.verify_history(self.a, self.base, self.head, self.candidate, self.tasks)

    def test_task_workflow_and_identity_producer_must_match_main(self):
        for path in (".github/workflows/task-ci.yml", "scripts/task_ci.py"):
            with self.subTest(path=path):
                self.git("read-tree", self.tasks[1]["head"])
                blob = self.git("hash-object", "-w", "--stdin", data="changed policy")
                self.git("update-index", "--cacheinfo", f"100644,{blob},{path}")
                changed = self.git("commit-tree", self.git("write-tree"), "-m", "changed", "-p", self.base)
                self.tasks[1]["head"] = changed
                tree = self.git("merge-tree", "--write-tree", self.a, changed)
                self.head = self.git("commit-tree", tree, "-m", "combine", "-p", self.a, "-p", changed)
                self.candidate = self.git("commit-tree", tree, "-m", "merge", "-p", self.base, "-p", self.head)
                self.prepare()
                with self.assertRaises(ValueError):
                    self.check()
                self.tasks[1]["head"] = self.b

    def test_combination_requires_current_task_pr_and_complete_success_for_every_member(self):
        self.prepare()
        self.assertEqual(self.check(), self.base)
        for target, changes in (
            (self.api["branches/main"]["commit"], dict(sha=self.a)),
            (self.api["branches/reg"]["commit"], dict(sha=self.b)),
            (self.api["pulls/99"], dict(body="改动后")),
            (self.api["pulls/11"]["head"], dict(sha=self.b)),
            (self.api["pulls/12"]["head"], dict(ref="task/0")),
            (self.api["pulls/12"]["base"], dict(sha=self.b)),
            (self.api["pulls/12"], dict(merge_commit_sha="d" * 40)),
            (self.api["pulls/12"], dict(state="closed")),
            (self.api["actions/runs/102"], dict(run_attempt=2)),
            (self.api["actions/runs/102"], dict(event="push", path=".github/workflows/ci.yml")),
            (self.bindings[101], dict(kind="integration")),
            (self.bindings[102], dict(candidate_sha="c" * 40)),
            (self.api["actions/runs/102/attempts/1/jobs?per_page=100"][0]["jobs"][1], dict(conclusion="cancelled")),
        ):
            with self.subTest(changes=changes), patch.dict(target, changes), self.assertRaises(ValueError):
                self.check()


class WorkflowTests(unittest.TestCase):
    def test_phase_and_round_rules_for_reg_pr(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/integration-ci.yml").read_text()
        gate = workflow.split("  gate:\n", 1)[1].split("run: |\n", 1)[1].split("\n      - ", 1)[0]
        for phase, ref, failed, allowed in (
                ("shadow", "feature/a", "", False),
                ("dual", "task/1", "", False),
                ("task", "legacy", "", False),
                ("task-only", "integration/one", "", True),
                ("dual", "integration/one", "MYSQL_TRAFFIC", False),
                ("shadow", "integration/one", "EVIDENCE", False),
                ("other", "integration/one", "", False)):
            env = dict(PHASE=phase, HEAD_REF=ref, FIRST="1", GITHUB_RUN_ATTEMPT="1",
                       MANIFEST="success" if ref.startswith("integration/") else "skipped",
                       SECURITY="success", DELIVERY="success", QUICK="success",
                       MYSQL_TRAFFIC="success", MYSQL_RACE="success", MYSQL_FULL="success",
                       BROWSER="success", EVIDENCE="success")
            if failed:
                env[failed] = "failure"
            with self.subTest(phase=phase, ref=ref, failed=failed):
                self.assertEqual(subprocess.run(["bash", "-e", "-c", gate], env=env).returncode == 0, allowed)

    def test_reg_pr_uses_unique_parallel_ci_ownership_for_combination_regression(self):
        workflow = (Path(__file__).resolve().parents[1] / ".github/workflows/integration-ci.yml").read_text()
        for value in ("pull_request:", "branches: [reg]", "edited", "integration-ci/${{ github.event.number }}",
                      "vars.RELAYGAUGE_RELEASE_PHASE", "actions: read", "pull-requests: read",
                      "RELAYGAUGE_POLICY_ROOT: ${{ github.workspace }}/policy",
                      "if: ${{ always() && startsWith(github.head_ref, 'integration/') }}",
                      "./scripts/check-sensitive.sh range", "$GITHUB_WORKSPACE/policy/scripts/integration_ci.py",
                      "Select the trusted integration verifier", "candidate-bootstrap",
                      "./scripts/test.sh delivery --ci-role delivery",
                      "./scripts/test.sh quick --ci-role quick",
                      "executor: [0, 1, 2, 3, 4]", "CI_EXECUTOR: ${{ matrix.executor }}", "timeout-minutes: 10",
                      "./scripts/test.sh full --parallel 4 --ci-role full",
                      "./scripts/test.sh db-traffic --smoke --baseline HEAD --ci-role traffic",
                      "./scripts/test.sh race --parallel 4 --ci-role race",
                      "./scripts/test.sh accept --ci-role accept", "Integration gate", "always()"):
            self.assertIn(value, workflow)
        for value in ("pull_request_target", "secrets.", "persist-credentials: true", "permissions: write-all"):
            self.assertNotIn(value, workflow)
        self.assertEqual(workflow.count('${{ steps.policy.outputs.script }}'), 2)
        full = workflow.split("  mysql_full:\n", 1)[1].split("\n  browser_accept:\n", 1)[0]
        for value in ("uses: actions/setup-node@v6", "node-version: '24'",
                      "pattern: relaygauge-full-${{ github.run_id }}-${{ github.run_attempt }}-*",
                      "merge-multiple: false"):
            self.assertIn(value, workflow if value.startswith("pattern:") or value.startswith("merge-") else full)
        self.assertIn("path: ${{ runner.temp }}/evidence/full-shards", workflow)
        self.assertIn("path: ${{ runner.temp }}/evidence/race-shards", workflow)
        traffic = workflow.split("  mysql_traffic:\n", 1)[1].split("\n  mysql_race:\n", 1)[0]
        for value in ("uses: actions/setup-go@v6", "apt-get install -y mysql-server mysql-client",
                      "if: env.RUN_SUITE == 'true'"):
            self.assertIn(value, traffic)


class FullShardEvidenceTests(unittest.TestCase):
    def setUp(self):
        self.ctx = dict(repository="example/project", workflow=".github/workflows/integration-ci.yml",
                        ref="refs/pull/99/merge", sha="a" * 40, actions_run_id="101", attempt="2")

    def reports(self):
        reports = {}
        for executor in range(CI_SHARD_COUNT):
            report = {"ci": dict(self.ctx, **ci_plan("full", executor=executor)),
                      "planned_stages": ["go_tests"],
                      "go_started": [f"relaygauge/pkg/TestShard{executor}"]}
            if executor == 0:
                report["planned_stages"].append("mysql_fault_tests")
                report.update(mysql_faults=["phase-a"], mysql_fault_cleanup="pass",
                              mysql_fault_evidence=[{"phase": "phase-a"}])
            reports[executor] = report
        return reports

    def verify(self, reports):
        def check(report, _selection, *, ci):
            if report.get("ci") != ci:
                raise ci_module_error("CI shard identity mismatch")
        names = {f"relaygauge/pkg/TestShard{executor}" for executor in reports}
        with patch.object(evidence_ci.evidence, "verify", side_effect=check), \
                patch.object(evidence_ci.evidence, "expected_go", return_value=names):
            return evidence_ci.verify_full_shards(self.ctx, reports)

    def test_complete_five_shards_and_single_fault_owner(self):
        reports = self.reports()
        self.assertEqual(set(self.verify(reports)), set(range(CI_SHARD_COUNT)))
        self.assertEqual(["mysql_fault_tests" in reports[n]["planned_stages"] for n in range(CI_SHARD_COUNT)],
                         [True, False, False, False, False])

    def test_missing_or_extra_shards_are_rejected(self):
        reports = self.reports()
        for malformed in ({0: reports[0], 1: reports[1]},
                          {**reports, CI_SHARD_COUNT: reports[0]}):
            with self.subTest(keys=malformed), self.assertRaises(evidence_ci.evidence.Rejected):
                self.verify(malformed)

    def test_wrong_executor_and_source_are_rejected(self):
        reports = self.reports()
        reports[1]["ci"]["executor"] = 0
        with self.assertRaises(evidence_ci.evidence.Rejected):
            self.verify(reports)
        reports = self.reports()
        reports[2]["ci"]["sha"] = "b" * 40
        with self.assertRaises(evidence_ci.evidence.Rejected):
            self.verify(reports)

    def test_fault_evidence_is_required_only_on_executor_zero(self):
        reports = self.reports()
        reports[0].pop("mysql_fault_evidence")
        with self.assertRaises(evidence_ci.evidence.Rejected):
            self.verify(reports)
        reports = self.reports()
        reports[2].update(mysql_faults=["phase-a"], mysql_fault_cleanup="pass")
        with self.assertRaises(evidence_ci.evidence.Rejected):
            self.verify(reports)

    def test_artifact_loader_rejects_missing_or_extra_names(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            prefix = "relaygauge-full-101-2-"
            for executor in range(CI_SHARD_COUNT):
                folder = root / f"{prefix}{executor}"
                folder.mkdir()
                (folder / f"relaygauge-full-{executor}.json").write_text("{}")
            with patch.object(evidence_ci, "verify_full_shards", return_value=self.reports()):
                self.assertEqual(set(evidence_ci.load_full_shards(self.ctx, root)), set(range(CI_SHARD_COUNT)))
            (root / f"{prefix}1").rename(root / "missing")
            with self.assertRaises(evidence_ci.evidence.Rejected):
                evidence_ci.load_full_shards(self.ctx, root)


class RaceShardEvidenceTests(unittest.TestCase):
    def setUp(self):
        self.ctx = dict(repository="example/project", workflow=".github/workflows/integration-ci.yml",
                        ref="refs/pull/99/merge", sha="a" * 40, actions_run_id="101", attempt="2")

    def reports(self):
        reports = {}
        for executor in range(CI_SHARD_COUNT):
            name = f"relaygauge/pkg/TestRace{executor}"
            reports[executor] = {"ci": dict(self.ctx, **ci_plan("race", executor=executor)),
                                 "race_started": [name]}
        return reports

    def verify(self, reports):
        def check(report, _selection, *, ci):
            if report.get("ci") != ci:
                raise ci_module_error("CI shard identity mismatch")
        expected = {f"relaygauge/pkg/TestRace{executor}" for executor in range(CI_SHARD_COUNT)}
        with patch.object(evidence_ci.evidence, "verify", side_effect=check), \
                patch.object(evidence_ci.evidence, "expected_go", return_value=expected):
            return evidence_ci.verify_race_shards(self.ctx, reports)

    def test_complete_five_shards_are_disjoint_and_complete(self):
        self.assertEqual(set(self.verify(self.reports())), set(range(CI_SHARD_COUNT)))

    def test_missing_extra_duplicate_and_wrong_executor_or_source_fail_closed(self):
        reports = self.reports()
        for malformed in ({0: reports[0], 1: reports[1]},
                          {**reports, 3: reports[2]}):
            with self.assertRaises(evidence_ci.evidence.Rejected):
                self.verify(malformed)
        reports = self.reports()
        reports[1]["race_started"] = reports[0]["race_started"]
        with self.assertRaises(evidence_ci.evidence.Rejected):
            self.verify(reports)
        reports = self.reports()
        reports[2]["ci"]["executor"] = 1
        with self.assertRaises(evidence_ci.evidence.Rejected):
            self.verify(reports)
        reports = self.reports()
        reports[1]["ci"]["workflow"] = "wrong"
        with self.assertRaises(evidence_ci.evidence.Rejected):
            self.verify(reports)

    def test_exemption_requires_no_race_artifacts(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            self.assertEqual(evidence_ci.load_race_shards(self.ctx, root, exempt=True), {})
            (root / "relaygauge-race-101-2-0").mkdir()
            with self.assertRaises(evidence_ci.evidence.Rejected):
                evidence_ci.load_race_shards(self.ctx, root, exempt=True)

    def test_single_shard_cli_passes_executor_to_verifier(self):
        with tempfile.TemporaryDirectory() as temporary:
            report_path = Path(temporary) / "race.json"
            report_path.write_text("{}")
            observed = []
            old_argv = sys.argv
            try:
                sys.argv = ["ci_evidence.py", "race", str(report_path)]
                with (patch.dict(os.environ, {"CI_EXECUTOR": "2", "CI_MATRIX_SUITE": "race"}),
                      patch.object(evidence_ci, "context", return_value=self.ctx),
                      patch.object(evidence_ci, "ci_plan", return_value={"role": "race", "executor": 2}),
                      patch.object(evidence_ci.evidence, "verify",
                                   side_effect=lambda _report, _selection, *, ci: observed.append(ci))):
                    evidence_ci.main()
            finally:
                sys.argv = old_argv
        self.assertEqual(observed, [dict(**self.ctx, role="race", executor=2)])


def ci_module_error(message):
    return evidence_ci.evidence.Rejected(message)


class PushTests(GitFixture):
    def test_reg_push_requires_recorded_emergency_in_every_phase(self):
        scripts = self.root / "scripts"
        scripts.mkdir()
        scripts.joinpath("reg_push.py").symlink_to(Path(__file__).resolve().with_name("reg_push.py"))
        scanner = scripts / "check-sensitive.sh"
        scanner.write_text('#!/bin/sh\necho "$@" > scanned\n')
        scanner.chmod(0o700)
        repo = "https://github.com/example/project"
        git = self.root / "git"
        git.write_text(f'#!/bin/sh\nif [ "$*" = "remote get-url --push origin" ]; then echo {repo}; '
                       f'else exec {shutil.which("git")} "$@"; fi\n')
        git.chmod(0o700)
        env = dict(os.environ, PATH=str(self.root) + os.pathsep + os.defpath)

        def push(phase, source="HEAD", authorization=""):
            result = subprocess.run([sys.executable, "-I", "-B", "scripts/reg_push.py", repo],
                                    env=dict(env, RELAYGAUGE_RELEASE_PHASE=phase,
                                             RELAYGAUGE_REG_EMERGENCY_COMMENT=authorization),
                                    input=f"{source} {self.a} refs/heads/reg {self.base}\n",
                                    capture_output=True, text=True)
            return result.returncode

        for phase in ("shadow", "dual", "task", "task-only", "unknown"):
            self.assertNotEqual(push(phase), 0)
        self.assertNotEqual(push("shadow", authorization="123"), 0)
        self.assertNotEqual(push("dual", "refs/heads/task/11"), 0)
        self.assertFalse(Path("scanned").exists())
        self.assertNotEqual(push("dual", "refs/heads/legacy"), 0)
        self.assertNotEqual(push("dual"), 0)
        gh = self.root / "gh"
        gh.write_text('#!/bin/sh\ntest "$*" = "api repos/example/project/issues/comments/123" || exit 1\ncat approval\n')
        gh.chmod(0o700)
        approval = dict(id=123, author_association="OWNER",
                        body=f"reg-emergency example/project {self.base} {self.a}\n紧急修复")
        for record in (dict(approval, author_association="NONE"), dict(approval, body="同意"),
                       dict(approval, body=approval["body"].replace(self.a, self.b))):
            Path("approval").write_text(json.dumps(record))
            self.assertNotEqual(push("shadow", authorization="123"), 0)
        Path("approval").write_text(json.dumps(approval))
        Path("scanned").unlink(missing_ok=True)
        self.assertEqual(push("shadow", authorization="123"), 0)
        self.assertEqual(Path("scanned").read_text().strip(), f"range {self.base} {self.a}")
