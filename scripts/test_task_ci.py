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
import threading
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

    def test_previous_main_uses_its_own_workflow_only_for_verified_push(self):
        version = b"previous workflow"
        rows = jobs("main")

        def get(path, *options):
            if "/jobs?" in path:
                return [dict(total_count=len(rows), jobs=rows)]
            self.assertEqual(path, f"repos/{PR.repository}/contents/{WORKFLOW}?ref={CANDIDATE}")
            return dict(type="file", path=WORKFLOW, encoding="base64", content=base64.b64encode(version).decode())

        def load(commit):
            return task_ci.load_binding(PR.repository, 101, 2, get=get, merged_sha=commit)

        with patch.object(subprocess, "check_output", return_value=version) as read:
            self.assertIsNone(load(None))
            self.assertIsNone(load(HEAD))
            self.assertEqual(load(CANDIDATE), asdict(replace(PR, kind="main", event="push")))
            self.assertEqual(read.call_args.args[0][-1], f"{CANDIDATE}:{WORKFLOW}")
            read.return_value = b"unrelated"
            self.assertIsNone(load(CANDIDATE))
            read.side_effect = subprocess.CalledProcessError(1, "git")
            self.assertIsNone(load(CANDIDATE))
            read.reset_mock()
            for branch in (QUEUE, PR.head_ref):
                rows = jobs(branch)
                self.assertIsNone(load(CANDIDATE))
            read.assert_not_called()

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
        # The scan walks the entire range. Each task worker needs the
        # candidate and both direct parents to verify the frozen identity.
        before, workers = text.split("\n  delivery:\n", 1)
        self.assertIn("fetch-depth: 0", before.split("\n  security:\n", 1)[1])
        delivery, rest = workers.split("\n  affected:\n", 1)
        affected, regression = rest.split("\n  regression-shard:\n", 1)
        # Formal documentation checks also scan the complete commit range.
        self.assertIn("fetch-depth: 0", affected)
        for group in (delivery, regression):
            self.assertEqual(group.count("uses: actions/checkout@"), 2)
            self.assertEqual(group.count("fetch-depth: 2"), 2)
        for file in ("ci.yml", "integration-ci.yml"):
            workflow = (ROOT / ".github/workflows" / file).read_text()
            self.assertIn("fetch-depth: 0", workflow.split("\n  security:\n", 1)[1].split("\n  delivery:\n", 1)[0])
            for job in ("delivery", "delivery-shard"):
                self.assertNotIn("fetch-depth: 0", workflow.split(f"\n  {job}:\n", 1)[1].split("\n\n  ", 1)[0])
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
        workflow_script = textwrap.dedent(scan_step.split("        run: |\n", 1)[1].split("\n      - name:", 1)[0])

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
                   workflow_id=32, created_at="2026-01-01T00:00:00Z",
                   event="push", head_branch="main", head_sha=CANDIDATE, **SUCCESS)
        pr = dict(number=42, head=dict(ref=PR.head_ref, sha=HEAD, repo=repo), base=dict(ref="main", repo=repo),
                  merged=True, state="closed", draft=False, merge_commit_sha=CANDIDATE)
        report = delivery_check.CIReport(42, "main")
        root = delivery_check.ROOT
        exact = f"{root}/actions/workflows/task-ci.yml/runs?branch=main&event=push&head_sha={CANDIDATE}&per_page=100"
        data = {root: repo, root + "/pulls/42": pr, root + "/branches/main": dict(name="main", commit=dict(sha=CANDIDATE)),
                exact: [dict(total_count=1, workflow_runs=[run])],
                root + "/actions/runs/101/attempts/1": dict(run, run_attempt=1, conclusion="cancelled"),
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

    def freeze(self, queue=False, *, push=False, head_ref="task/9", repository=PR.repository, parents=(BASE, HEAD),
               pr_base=BASE, main=BASE, body="Refs #9\r\nRefs #12"):
        # 在只有合成事件和只读 gh 替身的空目录中执行 Actions 入口。
        text = (ROOT / WORKFLOW).read_text()
        script = textwrap.dedent(text.split("id: freeze", 1)[1].split("run: |\n", 1)[1].split("\n      - ", 1)[0])
        pull = dict(number=42, state="open", body=body, head=dict(ref=head_ref, sha=HEAD, repo=dict(full_name=repository)),
                    base=dict(ref="main", sha=pr_base, repo=dict(full_name=PR.repository)))
        if push:
            pull.update(state="closed", merged_at="2026-01-01T00:00:00Z", merge_commit_sha=CANDIDATE)
        group = dict(head_ref="refs/heads/" + QUEUE, base_ref="refs/heads/main",
                     head_sha=CANDIDATE, base_sha=BASE)
        event = dict(merge_group=group) if queue else dict(number=42, pull_request=pull)
        commit = dict(sha=CANDIDATE, parents=[dict(sha=sha) for sha in parents])
        tip = dict(ref="refs/heads/main", object=dict(type="commit", sha=main))
        with tempfile.TemporaryDirectory() as folder:
            root = Path(folder)
            (root / "event").write_text(json.dumps(event))
            gh = root / "gh"
            gh.write_text(f"#!{sys.executable} -I\nimport sys,json\n"
                          f"data = {{'repos/example/project/pulls/42': {pull!r}, "
                          f"'repos/example/project/git/ref/heads/main': {tip!r}, "
                          f"'repos/example/project/commits/{CANDIDATE}/pulls': [{pull!r}], "
                          f"'repos/example/project/git/commits/{CANDIDATE}': {commit!r}}}\n"
                          "if '/git/commits/' in sys.argv[2]: open('commit-read', 'x').close()\n"
                          "assert sys.argv[1] == 'api'\nprint(json.dumps(data[sys.argv[2]]))\n")
            gh.chmod(0o700)
            env = dict(PATH=folder, GITHUB_REPOSITORY=PR.repository, GITHUB_SHA=CANDIDATE,
                       GITHUB_RUN_ID="101", GITHUB_RUN_ATTEMPT="2", GITHUB_OUTPUT="outputs",
                       GITHUB_EVENT_PATH="event",
                       GITHUB_EVENT_NAME="push" if push else "merge_group" if queue else "pull_request",
                       GITHUB_REF="refs/heads/main" if push else group["head_ref"] if queue else "refs/pull/42/merge")
            (root / "python3").symlink_to(sys.executable)
            result = subprocess.run(["/bin/bash", "-e", "-c", script], cwd=root, env=env, capture_output=True, timeout=5)
            if result.returncode:
                return None
            return dict(line.split("=", 1) for line in (root / "outputs").read_text().splitlines())

    def test_initial_scope_is_limited_to_plain_declarations(self):
        self.assertIsNone(self.freeze(body="Refs #42\n\n变更说明\n\nRefs #43"))
        self.assertIsNotNone(self.freeze(body="Refs #42\n\n变更说明")["scope"])
        for sample in ("<!--\nRefs #12\n-->", "```\nRefs #12\n```", "> Refs #12", "    Refs #12"):
            with self.subTest(sample=sample):
                self.assertIsNone(self.freeze(body="Refs #9\n\n" + sample))
        self.assertEqual(self.freeze(body="Refs #12\n\nRefs #9\n\n说明")["scope"], self.freeze()["scope"])
        self.assertNotIn("scope", self.freeze(push=True))
        self.assertEqual(self.freeze(queue=True)["scope"], self.freeze()["scope"])

    def test_queue_freezes_live_event_base_even_when_pull_snapshot_lags(self):
        old = "e" * 40
        self.assertEqual(self.freeze(queue=True, pr_base=old)["binding"], MARKER)
        self.assertIsNone(self.freeze(queue=True, main=old))
        self.assertIsNone(self.freeze(queue=True, pr_base=old, parents=(old, HEAD)))
        self.assertIsNone(self.freeze(pr_base=old))

    def test_main_freezes_first_parent_from_one_verified_commit_read(self):
        self.assertEqual(self.freeze(push=True, parents=[BASE])["binding"], MARKER)
        self.assertIsNone(self.freeze(push=True, parents=[]))
        self.assertEqual(self.freeze(push=True, repository="fork/project"), {"eligible": "false"})

    def test_pr_and_queue_require_single_task_parents(self):
        import hashlib
        self.assertEqual(self.freeze()["scope"], hashlib.sha256(b"[9, 12]").hexdigest())
        for queue in (False, True):
            self.assertEqual(self.freeze(queue)["binding"], MARKER)
            self.assertIsNone(self.freeze(queue, repository="fork/project"))
            self.assertIsNone(self.freeze(queue, head_ref="task/01"))
        self.assertIsNone(self.freeze(True, parents=[BASE, "d" * 40]))
        self.assertIsNone(self.freeze(False, parents=[BASE, "d" * 40]))
        self.assertIsNone(self.freeze(True, parents=["d" * 40, HEAD]))


class ScopeTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name) / "repo"
        self.root.mkdir()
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
        self.env["GITHUB_JOB"] = "regression-summary"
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

    def test_filters_ignore_testdata_and_testmain_but_mount_the_race_overlay(self):
        self.prepare({
            "testdata/unmounted_test.go": "package example\nfunc TestUncompiledMySQL(t *testing.T) {}\n",
            "internal/relaygauge/main_test.go": 'package relaygauge\nimport "testing"\nfunc TestMain(m *testing.M) {}\n',
            "testdata/db_traffic_views_test.go": "package relaygauge\nfunc TestTrafficPageEvidence(t *testing.T) {}\n",
        })
        units = json.loads(self.cli("plan"))["units"]
        cases = [(unit["role"], package, name) for unit in units
                 for package, names in unit["ci"].get("test_filters", {}).items() for name in names]
        self.assertFalse(any(name in ("TestMain", "TestUncompiledMySQL") for _, _, name in cases))
        self.assertEqual([case for case in cases if case[2] == "TestTrafficPageEvidence"],
                         [("race", "./internal/relaygauge", "TestTrafficPageEvidence")])

    def test_database_only_change_runs_all_full_shards_and_disconnect_once(self):
        self.prepare({"internal/relaygauge/db_traffic_test.go":
                      'package relaygauge\nimport "testing"\nfunc TestDBTrafficDisconnectMySQL(t *testing.T) {}\n'
                      'func TestDBTrafficMySQL(t *testing.T) {}\n'})
        plan = json.loads(self.cli("plan"))
        self.assertTrue(plan["selection"]["needs_mysql"])
        self.assertFalse(plan["selection"]["gaps"])
        self.assertIn("accept", plan["roles"])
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
        self.assertIn("full-0", plan["roles"])
        path = self.root / "result.json"
        run = subprocess.run
        simultaneous = threading.Barrier(2, timeout=5)

        def invoke(command, **kwargs):
            simultaneous.wait()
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

    def test_shared_quick_publishes_deployment_proof_only_after_both_succeed(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            quick = root / "scripts/test.sh"
            deploy = root / "deploy/test-deploy-local.sh"
            proof = root / "output"
            for script in (quick, deploy):
                script.parent.mkdir()
            for code, body, success in [(0, "echo 本机部署回归通过", True), (1, "echo 本机部署回归通过", False),
                                        (0, "exit 0", False), (0, "echo 本机部署回归通过; exit 1", False)]:
                quick.write_text("#!/bin/sh\n" + f"exit {code}\n")
                quick.chmod(0o700)
                deploy.write_text(body)
                proof.write_text("")
                run = subprocess.run([sys.executable, "-I", "-B", ROOT / "scripts/ci_quick.py", "./scripts/test.sh",
                                      "quick", "--ci-role", "quick", "--report", root / "report.json"],
                                     cwd=root, capture_output=True, env=dict(os.environ, GITHUB_OUTPUT=str(proof)))
                self.assertEqual(run.returncode == 0, success)
                self.assertEqual(proof.read_text(), "deploy=success\n" if success else "")
        for name in ("ci", "integration-ci"):
            workflow = (ROOT / f".github/workflows/{name}.yml").read_text()
            self.assertIn("scripts/ci_quick.py ./scripts/test.sh quick --ci-role quick", workflow)
            self.assertIn("steps.tests.outputs.deploy", workflow)
            self.assertNotIn("run: bash deploy/test-deploy-local.sh", workflow)

    def test_only_drafts_can_select_docs_and_cannot_reuse_another_attempt_or_checkout(self):
        self.prepare({"README.md": "new\n"})
        plan = json.loads(self.cli("plan"))
        self.assertEqual(len(plan["roles"]), 13)
        self.env.update(GITHUB_JOB="security", DRAFT="true")
        self.assertEqual(self.cli("schedule").splitlines(), ["route=affected", "go=false", "node=false", "accept=false"])
        for value in ("false", ""):
            self.env["DRAFT"] = value
            route, matrix = self.cli("schedule").splitlines()
            self.assertEqual(route, "route=matrix")
            self.assertEqual([unit["key"] for unit in json.loads(matrix.split("=", 1)[1])], plan["roles"])
        self.env["GITHUB_JOB"] = "regression-shard"
        for field, value in (("GITHUB_RUN_ATTEMPT", "3"), ("GITHUB_SHA", HEAD),
                             ("GITHUB_REF", "refs/pull/43/merge"), ("GITHUB_WORKFLOW_REF", "unknown")):
            old = self.env[field]
            self.env[field] = value
            self.cli("plan", code=1)
            self.env[field] = old
        (self.root / "README.md").write_text("dirty")
        self.cli("plan", code=1)

    def test_retry_matrix_uses_frozen_push_without_actions_env_or_current_head(self):
        from test_manifest import python_suites_for

        (self.root / "scripts").mkdir()
        for name in delivery_check.PUSH_SELECTORS:
            self.assertIn("scripts/test_task_ci.py", python_suites_for(f"scripts/{name}"), name)
            shutil.copy(ROOT / "scripts" / name, self.root / "scripts")
        self.base = self.snapshot()
        self.git("branch", "-f", "base", self.base)
        self.prepare({"README.md": "new\n"})
        docs = replace(self.identity, event="push", kind="main")
        (self.root / "internal/relaygauge/store.go").write_text("package relaygauge\n")
        changed = replace(docs, base_sha=docs.candidate_sha, candidate_sha=self.snapshot())
        env = dict(PATH=self.env["PATH"], HOME=self.env["HOME"], GIT_CONFIG_NOSYSTEM="1",
                   GIT_DIR=str(self.root / ".git"), GIT_WORK_TREE=str(self.root))
        minimal = [dict(name=name, **SUCCESS) for name in task_ci.candidate_jobs()
                   if not name.startswith("Task regression shard") or name.endswith("(quick)")]
        minimal.append(dict(name="Task affected", status="completed", conclusion="skipped"))
        with patch.dict(os.environ, env, clear=True):
            self.assertEqual(task_ci.plan(docs, matrix_only=True)["roles"], ["quick"])
            delivery_check.verify_retry_matrix(docs, minimal)
            with self.assertRaisesRegex(delivery_check.IncompleteMatrix, "选测规则或基线不符"):
                delivery_check.verify_retry_matrix(replace(docs, base_sha=HEAD), minimal)
            units = task_ci.plan(changed, matrix_only=True)["roles"]
            self.assertIn("traffic", units)
            self.assertIn("race-0", units)
            # 即使其余分片都在，整组缺失也不能解释成精简计划。
            others = [dict(name=f"Task regression shard ({key})", **SUCCESS)
                      for key in units if key != "quick" and not key.startswith("race-")]
            with self.assertRaisesRegex(delivery_check.IncompleteMatrix, "分片计划不符"):
                delivery_check.verify_retry_matrix(changed, minimal + others)

    def test_unknown_scope_keeps_full_database_and_browser_checks(self):
        self.prepare({"unknown.input": "data"})
        self.env.update(GITHUB_JOB="security", DRAFT="true")
        self.assertTrue(self.cli("schedule").startswith("route=matrix\n"))
        self.env["GITHUB_JOB"] = "regression-shard"
        self.assertEqual(json.loads(self.cli("plan"))["roles"],
                         ["quick", *(f"full-{index}" for index in range(5)), "accept", "traffic",
                          *(f"race-{index}" for index in range(5))])

    def test_shard_pending_references_must_match_actual_delivery_and_quick_reports(self):
        from task_ci import verify_pending_references

        case_ids = ["test_module.Test.test_a", "test_module.Test.test_b"]
        files = {"web/a.test.cjs": [["a test"]]}
        reports = {
            "delivery": {"orchestrator_passed": case_ids},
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
                report, {"orchestrator_passed": ["test_case.Required.test_required_traffic_case", "other_case"]})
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
        import ci_delivery
        with patch.dict(os.environ, self.env), patch.object(ci_delivery, "verify") as verify:
            task_ci.verify_delivery({"shards": []}, self.identity)
            ctx = verify.call_args.args[1]
            self.assertEqual(ctx["task_identity"], asdict(self.identity))
            self.assertEqual(ctx["attempt"], "2")
            self.assertEqual(ctx["sha"], self.identity.candidate_sha)
        self.env["GITHUB_JOB"] = "other"
        self.cli("plan", code=1)


class JobTests(unittest.TestCase):
    def test_required_jobs_scan_and_publish_separate_reports_from_the_merge_checkout(self):
        workflow = (ROOT / WORKFLOW).read_text()
        for name in task_ci.REQUIRED_JOBS:
            self.assertEqual(workflow.count("    name: " + name + "\n"), 1)
        self.assertIn('"$trusted_root/scripts/check_sensitive.py" range "$BASE_SHA" "$GITHUB_SHA"', workflow)
        self.assertIn("steps.freeze.outputs.binding }}\n        run:", workflow)
        self.assertIn("needs: [identity, delivery-shard]", workflow)
        self.assertIn('ci_delivery.py collect "$RUNNER_TEMP/parts" "$RUNNER_TEMP/delivery.json"', workflow)
        self.assertIn("ready_for_review, converted_to_draft", workflow)
        self.assertIn("name: Task affected", workflow)
        self.assertIn("verify-report --mode affected", workflow)
        self.assertIn("github.event.pull_request.draft", workflow)
        self.assertIn("name: Task regression\n", workflow)
        self.assertIn("name: Task regression shard (${{ matrix.key }})", workflow)
        security = workflow.split("  security:\n", 1)[1].split("  delivery:\n", 1)[0]
        self.assertIn("scripts/task_ci.py schedule", security)
        self.assertNotIn("actions/setup-go", security)
        self.assertEqual(workflow.count("if: needs.security.outputs.route == 'matrix'"), 2)
        self.assertIn("uses: actions/setup-node@v6\n        if: matrix.role == 'quick' || matrix.role == 'full'\n", workflow)
        self.assertIn("matrix.role == 'full' || matrix.role == 'traffic' || matrix.role == 'race' || matrix.role == 'accept'", workflow)
        self.assertIn("timeout-minutes: 10", workflow.split("  regression-shard:", 1)[1].split("  regression-summary:", 1)[0])
        self.assertIn("timeout-minutes: 5", workflow.split("  regression-summary:", 1)[1])
        self.assertIn("matrix:\n        include: ${{ fromJSON(needs.security.outputs.units) }}", workflow)
        summary = workflow.split("  regression-summary:\n", 1)[1]
        self.assertIn("needs: [identity, security, delivery, regression-shard]", summary)
        self.assertIn("DELIVERY_RESULT: ${{ needs.delivery.result }}", summary)
        self.assertIn("relaygauge-delivery-${{ needs.identity.outputs.pr }}-${{ github.sha }}-${{ github.run_id }}-${{ github.run_attempt }}", summary)
        self.assertIn("scripts/task_ci.py verify \"$RUNNER_TEMP/regression-shards\" \"$RUNNER_TEMP/task-delivery/delivery.json\"", workflow)
        self.assertNotIn("timeout-minutes: 240", workflow)
        self.assertGreaterEqual(workflow.count("persist-credentials: false"), 3)
        self.assertGreaterEqual(workflow.count("if-no-files-found: error"), 2)
