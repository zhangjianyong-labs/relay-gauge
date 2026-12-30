"""main 发布门禁的阶段策略和候选选择测试。"""

from types import SimpleNamespace
import unittest
from unittest.mock import patch

import main_release_gate as gate
from task_evidence import Identity


REPO = "example/project"
HEAD, BASE, CANDIDATE = "a" * 40, "b" * 40, "c" * 40


def event(branch="task/42"):
    return dict(repository=dict(full_name=REPO), number=42, pull_request=dict(
        head=dict(repo=dict(full_name=REPO), ref=branch, sha=HEAD),
        base=dict(repo=dict(full_name=REPO), ref="main", sha=BASE)))


def current_pr():
    value = event()["pull_request"]
    return dict(state="open", head=value["head"], base=value["base"])


def run(number):
    return dict(id=number, run_attempt=1, event="pull_request", head_branch="task/42",
                head_sha=CANDIDATE, repository=dict(full_name=REPO), head_repository=dict(full_name=REPO),
                pull_requests=[dict(number=42, head=dict(ref="task/42", sha=HEAD),
                                    base=dict(ref="main", sha=BASE))])


class MainReleaseGateTests(unittest.TestCase):
    def test_phase_policy_keeps_shadow_and_legacy_reg_compatibility_separate(self):
        legacy = event("reg")
        with patch.object(gate, "verify_reg") as verify_reg, patch.object(gate, "verify_task") as verify_task:
            for phase in ("shadow", "dual", "task"):
                self.assertEqual(gate.verify(legacy, phase, REPO), "passed")
            verify_reg.assert_called()
            verify_task.assert_not_called()
            with self.assertRaises(ValueError):
                gate.verify(legacy, "task-only", REPO)
            with self.assertRaises(ValueError):
                gate.verify(event(), "shadow", REPO)
            gate.verify(event(), "dual", REPO)
            gate.verify(event(), "task", REPO)
            gate.verify(event(), "task-only", REPO)
            self.assertEqual(verify_task.call_count, 3)

    def test_task_gate_uses_latest_exact_head_base_run_and_attempt(self):
        rows = [run(101), run(102)]
        identity = Identity(REPO, 42, "task/42", "main", HEAD, BASE, CANDIDATE,
                            "task", "pull_request", gate.task_ci.WORKFLOW, 102, 1)
        job_rows = [dict(id=i, run_id=102, run_attempt=1, head_branch="task/42", head_sha=CANDIDATE,
                         name=f"job-{i}") for i in range(1, 5)]

        def get(endpoint, *args):
            if endpoint.endswith("/pulls/42"):
                return current_pr()
            if endpoint.endswith("/runs?branch=task/42&event=pull_request&per_page=100"):
                self.assertEqual(args, ("--paginate", "--slurp"))
                return [dict(total_count=2, workflow_runs=rows)]
            if endpoint.endswith("/actions/runs/102/attempts/1"):
                return dict(id=102, run_attempt=1, event="pull_request", head_branch="task/42",
                            head_sha=CANDIDATE, path=gate.task_ci.WORKFLOW, repository=dict(full_name=REPO),
                            head_repository=dict(full_name=REPO), pull_requests=rows[1]["pull_requests"],
                            status="completed", conclusion="success")
            if endpoint.endswith("/actions/runs/102/attempts/1/jobs?per_page=100"):
                return [dict(total_count=4, jobs=job_rows)]
            self.fail(f"unexpected API request: {endpoint}")

        passed = SimpleNamespace(state="passed")
        with patch.object(gate.task_ci, "binding_from_jobs", return_value=identity.__dict__), \
                patch.object(gate, "verify_attempt", return_value=passed) as verify:
            gate.verify_task(event(), REPO, get=get)
            self.assertEqual(verify.call_args.args[0], identity)
            self.assertEqual(verify.call_args.kwargs["jobs"], job_rows)

    def test_newer_failed_run_is_not_replaced_by_an_older_success(self):
        rows = [run(101), run(102)]
        identity = Identity(REPO, 42, "task/42", "main", HEAD, BASE, CANDIDATE,
                            "task", "pull_request", gate.task_ci.WORKFLOW, 102, 1)
        job_rows = [dict(id=i, run_id=102, run_attempt=1, head_branch="task/42", head_sha=CANDIDATE,
                         name=f"job-{i}") for i in range(1, 5)]

        def get(endpoint, *args):
            if endpoint.endswith("/pulls/42"):
                return current_pr()
            if "/runs?branch=" in endpoint:
                return [dict(total_count=2, workflow_runs=rows)]
            if endpoint.endswith("/actions/runs/102/attempts/1"):
                return dict(id=102, run_attempt=1, event="pull_request", head_branch="task/42",
                            head_sha=CANDIDATE, path=gate.task_ci.WORKFLOW, repository=dict(full_name=REPO),
                            head_repository=dict(full_name=REPO), pull_requests=rows[1]["pull_requests"],
                            status="completed", conclusion="failure")
            if endpoint.endswith("/jobs?per_page=100"):
                return [dict(total_count=4, jobs=job_rows)]
            self.fail(endpoint)

        with patch.object(gate.task_ci, "binding_from_jobs", return_value=identity.__dict__), \
                patch.object(gate, "verify_attempt", return_value=SimpleNamespace(state="blocked")):
            with self.assertRaisesRegex(ValueError, "未全部通过"):
                gate.verify_task(event(), REPO, get=get)

    def test_legacy_reg_release_still_requires_the_exact_push_run_and_every_old_job(self):
        legacy = event("reg")
        snapshot = dict(id=201, run_attempt=1, status="completed", conclusion="success")
        selected = {name: {"name": name} for name in gate.delivery_check.REQUIRED}
        calls = []

        def get(endpoint, *args):
            calls.append(endpoint)
            if endpoint.endswith("/pulls/42"):
                pr = legacy["pull_request"]
                return dict(state="open", head=pr["head"], base=pr["base"])
            self.fail(f"unexpected API request: {endpoint}")

        with patch.object(gate.delivery_check, "branch_tip", return_value=HEAD), \
                patch.object(gate.delivery_check, "contains_merge", return_value=True), \
                patch.object(gate.delivery_check, "exact_run", return_value=snapshot) as exact, \
                patch.object(gate.delivery_check, "run_path", return_value="actions/runs/201/attempts/1"), \
                patch.object(gate.delivery_check, "required_jobs", return_value=selected) as required, \
                patch.object(gate.delivery_check, "verified_outcome", return_value="success"):
            gate.verify_reg(legacy, REPO, get=get, sleep=lambda _: self.fail("unexpected wait"))
            self.assertEqual(exact.call_args.args[1], HEAD)
            self.assertEqual(required.call_args.kwargs["strict"], True)
            self.assertEqual(required.call_args.args[1], "actions/runs/201/attempts/1")
            self.assertEqual(set(selected), set(gate.delivery_check.REQUIRED))

        with patch.object(gate.delivery_check, "branch_tip", return_value=HEAD), \
                patch.object(gate.delivery_check, "contains_merge", return_value=True), \
                patch.object(gate.delivery_check, "exact_run", return_value=snapshot), \
                patch.object(gate.delivery_check, "run_path", return_value="actions/runs/201/attempts/1"), \
                patch.object(gate.delivery_check, "required_jobs", return_value=selected), \
                patch.object(gate.delivery_check, "verified_outcome", side_effect=["success", "failure", "success", "success"]):
            with self.assertRaisesRegex(ValueError, "未全部通过"):
                gate.verify_reg(legacy, REPO, get=get, sleep=lambda _: self.fail("unexpected wait"))


if __name__ == "__main__":
    unittest.main()
