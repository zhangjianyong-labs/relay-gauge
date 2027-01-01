"""只用合成的 Actions 元数据验证计时边界。"""

from contextlib import redirect_stdout
from datetime import datetime, timedelta, timezone
import io
import json
import unittest
from unittest.mock import Mock

import ci_timing


def stamp(seconds):
    start = datetime(2027, 1, 1, tzinfo=timezone.utc)
    return (start + timedelta(seconds=seconds)).isoformat().replace("+00:00", "Z")


def sample(workflow, event, jobs, *, attempt=1, run_id=101):
    branch = {"main-source-branch": "reg", "ci": "reg", "integration-ci": "integration/123"}.get(
        workflow, "main" if event == "push" else "task/123")
    repo = dict(full_name="example/repo")
    title = f"Task CI {event} {'3'*40} candidate" if workflow == "task-ci" else ""
    run = dict(id=run_id, run_attempt=attempt, event=event, path=f".github/workflows/{workflow}.yml",
               display_title=title, repository=repo, head_repository=repo, pull_requests=[],
               head_sha="1" * 40, head_branch=branch, status="completed", conclusion="success",
               created_at=stamp(0), run_started_at=stamp(0), updated_at=stamp(82))
    rows = [dict(name=name, id=i, run_id=run_id, run_attempt=attempt, head_sha=run["head_sha"],
                 head_branch=run["head_branch"], started_at=stamp(start), completed_at=stamp(end),
                 status="completed", conclusion="success")
            for i, (name, start, end) in enumerate(jobs, 1)]
    if workflow == "main-source-branch":
        run.update(display_title=f"Main source branch PR 123 {'1'*40} {'2'*40}")
    return run, rows


def delivery():
    return [(f"Python delivery shard ({i})", 13, 22) for i in range(ci_timing.DELIVERY_SHARD_COUNT)]


def candidate():
    rows = [("Task identity", 4, 5), ("Task security", 6, 12), ("Task delivery", 23, 25),
            ("Task regression shard (quick)", 13, 19), ("Task regression", 26, 29),
            ("Task regression shard (traffic)", 13, 22), ("Task regression shard (accept)", 13, 22)]
    rows += [(f"Task regression shard ({role}-{i})", 13, 22)
             for role in ("full", "race") for i in range(ci_timing.CI_SHARD_COUNT)]
    task, jobs = sample("task-ci", "pull_request", rows + delivery())
    marker = f"task-v1 123 task/123 {'1'*40} {'2'*40} {'3'*40} 101 1"
    jobs[0].update(url="https://api.github.com/repos/example/repo/actions/jobs/1",
                   steps=[dict(name=marker, status="completed", conclusion="success")])
    return task, jobs


class TimingTests(unittest.TestCase):
    def test_queue_and_finalization_count_towards_inclusive_30_second_budget(self):
        run, jobs = sample("main-source-branch", "pull_request_target", [("Main release gate", 44, 74)])
        result = ci_timing.measure(run, jobs)
        self.assertEqual(result["queue_seconds"], 44)
        self.assertEqual(result["execution_seconds"], 30)
        self.assertEqual(result["end_to_end_seconds"], 82)
        self.assertFalse(result["within_budget"])
        jobs[0].update(started_at=stamp(4), completed_at=stamp(29))
        run.update(updated_at=stamp(30))
        self.assertTrue(ci_timing.measure(run, jobs)["within_budget"])
        run.update(updated_at=stamp(30.001))
        self.assertFalse(ci_timing.measure(run, jobs)["within_budget"])
        run.update(run_attempt=2, run_started_at=stamp(4))
        jobs[0].update(run_attempt=2)
        self.assertTrue(ci_timing.measure(run, jobs)["within_budget"])

    def test_waits_between_jobs_count_and_reruns_do_not_inherit_previous_rounds(self):
        run, jobs = sample("task-ci", "push", [
            ("Task identity", 44, 45), ("Task security", 46, 48), ("Task delivery", 49, 70),
            ("Task regression plan", 49, 50), ("Task regression shard (quick)", 52, 61),
            ("Task regression", 73, 75)], attempt=2)
        run.update(run_started_at=stamp(40), display_title=f"Task CI push {'3'*40}")
        result = ci_timing.measure(run, list(reversed(jobs)))
        self.assertEqual(result["queue_seconds"], 4)
        self.assertEqual(result["execution_seconds"], 31)
        self.assertEqual(result["end_to_end_seconds"], 42)
        self.assertEqual(result["total_seconds"], 82)
        self.assertTrue(result["baseline"])
        self.assertNotIn("within_budget", result)
        for bad in [jobs[1:], jobs[:-1], jobs[:4] + jobs[5:], jobs[:1] * 2 + jobs[1:],
                    jobs[:-1] + [dict(jobs[-1], run_attempt=1)]]:
            with self.assertRaises(ci_timing.VerificationError):
                ci_timing.measure(run, bad)

    def test_candidate_requires_all_groups_and_cannot_qualify_alone(self):
        run, jobs = candidate()
        result = ci_timing.measure(run, jobs)
        self.assertFalse(result["baseline"])
        self.assertNotIn("within_budget", result)
        for prefix in ("Python delivery shard (", "Task regression shard (full-", "Task regression shard (race-",
                       "Task regression shard (accept)", "Task regression shard (traffic)", "Python delivery shard (2)"):
            with self.subTest(prefix=prefix), self.assertRaises(ci_timing.VerificationError):
                ci_timing.measure(run, [row for row in jobs if not row["name"].startswith(prefix)])
        run.update(display_title=run["display_title"].replace("candidate", "draft"), updated_at=stamp(30))
        self.assertTrue(ci_timing.measure(run, jobs)["within_budget"])

    def test_push_allows_selected_regression_but_requires_quick_and_delivery(self):
        rows = [("Task identity", 4, 5), ("Task security", 6, 12), ("Task delivery", 23, 25),
                ("Task regression shard (quick)", 13, 19), ("Task regression", 26, 29)]
        run, jobs = sample("task-ci", "push", rows + delivery())
        run.update(updated_at=stamp(30))
        self.assertTrue(ci_timing.measure(run, jobs)["within_budget"])
        for bad in (jobs[:-1], jobs[:5], jobs[:3] + jobs[4:]):
            with self.assertRaises(ci_timing.VerificationError):
                ci_timing.measure(run, bad)

    def test_pair_requires_same_pr_head_base_and_latest_attempt_and_counts_both_workflows(self):
        task, jobs = candidate()
        gate, checks = sample("main-source-branch", "pull_request_target", [("Main release gate", 2, 33)],
                              run_id=102)
        gate.update(head_branch=task["head_branch"], updated_at=stamp(83))
        proof = dict(name="Verified " + jobs[0]["steps"][0]["name"], status="completed", conclusion="success")
        checks[0].update(head_branch=task["head_branch"], steps=[proof],
                         url="https://api.github.com/repos/example/repo/actions/jobs/1")
        self.assertNotIn("within_budget", ci_timing.measure(gate, checks))

        def report(expected, first=task, second=gate, last=task):
            with redirect_stdout(io.StringIO()) as output:
                api = Mock(side_effect=[first, [dict(total_count=len(jobs), jobs=jobs)],
                                        second, [dict(total_count=len(checks), jobs=checks)], last, second])
                self.assertEqual(ci_timing.main(["--pr-pair", "101", "102"], get=api), expected)
                return json.loads(output.getvalue())

        for steps in ([], [proof, proof], [dict(proof, conclusion="failure")],
                      [dict(proof, name=proof["name"][:-1] + "4")]):
            checks[0]["steps"] = steps
            report(2)
        checks[0]["steps"] = [proof]
        result = report(1)
        checks[0]["name"] = "PR source branch is reg"
        self.assertEqual(report(1), result)
        checks[0]["name"] = "Integration gate"
        report(2)
        checks[0]["name"] = "Main release gate"
        self.assertEqual(result["execution_seconds"], 31)
        self.assertEqual(result["queue_seconds"], 2)
        self.assertEqual(result["end_to_end_seconds"], 83)
        checks[0].update(completed_at=stamp(30))
        task.update(updated_at=stamp(30))
        gate.update(updated_at=stamp(31))
        self.assertFalse(report(1)["within_budget"])
        gate.update(updated_at=stamp(30))
        self.assertTrue(report(0)["within_budget"])
        for before, after in [("123", "124"), ("1"*40, "4"*40), ("2"*40, "4"*40)]:
            report(2, second=dict(gate, display_title=gate["display_title"].replace(before, after)))
        report(2, second=dict(gate, display_title="no evidence"))
        report(2, first=dict(task, display_title=task["display_title"].replace("candidate", "draft")))
        report(2, first=dict(task, display_title=task["display_title"].replace("3"*40, "4"*40)))
        report(2, last=dict(task, run_attempt=2))
        report(2, second=dict(gate, head_repository={"full_name": "example/other"}))
        pull = dict(number=123, head=dict(ref="task/123", sha="1" * 40), base=dict(ref="main", sha="2" * 40))
        report(0, second=dict(gate, pull_requests=[pull]))
        report(2, second=dict(gate, pull_requests=[dict(pull, number=124)]))
        jobs[0]["steps"] = []
        report(2)

    def test_daily_pr_requires_security_and_affected_and_cannot_stand_in_for_push(self):
        run, jobs = sample("task-ci", "pull_request", [
            ("Task identity", 4, 5), ("Task security", 8, 11), ("Task affected", 13, 32),
            ("Task delivery", 32, 32), ("Task regression", 32, 32)])
        run.update(display_title=run["display_title"].replace("candidate", "draft"))
        for job in jobs[3:]:
            job.update(conclusion="skipped", started_at=None, completed_at=None)
        with self.assertRaises(ci_timing.VerificationError):
            ci_timing.measure(dict(run, display_title=run["display_title"].replace("draft", "candidate")), jobs)
        result = ci_timing.measure(run, jobs)
        self.assertEqual(result["execution_seconds"], 28)
        self.assertEqual(result["scope"], "affected")
        with self.assertRaises(ci_timing.VerificationError):
            ci_timing.measure(dict(run, event="push"), jobs)
        with self.assertRaises(ci_timing.VerificationError):
            ci_timing.measure(run, jobs[1:])
        with self.assertRaises(ci_timing.VerificationError):
            ci_timing.measure(run, jobs[:2] + jobs[3:])
        with self.assertRaises(ci_timing.VerificationError):
            ci_timing.measure(run, jobs[:3] + [dict(jobs[3], conclusion="failure")])

    def test_full_reg_and_integration_count_all_matrix_jobs_but_not_notification(self):
        for workflow in ("ci", "integration-ci"):
            common = ["Python delivery", "Quick checks", "Browser acceptance with isolated MySQL",
                      "MySQL / traffic", *(f"MySQL / {role}-{i}" for role in ("full", "race") for i in range(5))]
            if workflow == "ci":
                event = "push"
                names = ["Security checks", *common, "Full suite with isolated MySQL"]
            else:
                event = "pull_request"
                names = ["Integration manifest", "Integration security", *common,
                         "Integration evidence", "Integration gate"]
            run, jobs = sample(workflow, event, [(name, 3 + i, 8 + i) for i, name in enumerate(names)])
            expected = jobs[-1]["completed_at"]
            with self.assertRaises(ci_timing.VerificationError):
                ci_timing.measure(run, jobs)
            jobs[names.index("Python delivery")]["steps"] = [
                dict(name="Install pinned Gitleaks CLI", status="completed", conclusion="success")]
            self.assertTrue(ci_timing.measure(run, jobs)["baseline"])
            jobs[names.index("Python delivery")].pop("steps")
            run, jobs = sample(workflow, event, [(name, 3 + i, 8 + i) for i, name in enumerate(names)] + delivery())
            if workflow == "ci":
                jobs.append(dict(jobs[-1], name="notify_feishu", id=101, started_at=stamp(42),
                                 completed_at=stamp(79)))
            result = ci_timing.measure(run, jobs)
            self.assertEqual(result["execution_seconds"], 4 + len(names))
            self.assertEqual(result["end_to_end_seconds"], 82)
            with self.assertRaises(ci_timing.VerificationError):
                ci_timing.measure(run, [j for j in jobs if j["completed_at"] != expected])
            with self.assertRaises(ci_timing.VerificationError):
                ci_timing.measure(run, [j for j in jobs if j["name"] != "MySQL / full-2"])

    def test_failed_cancelled_or_empty_and_malformed_durations_never_qualify(self):
        run, jobs = sample("main-source-branch", "pull_request_target", [("Main release gate", 4, 24)])
        for result in ("failure", "cancelled", "skipped"):
            with self.subTest(result=result), self.assertRaises(ci_timing.VerificationError):
                ci_timing.measure(dict(run, conclusion=result), jobs)
        for changes in (dict(conclusion="failure"), dict(run_id=102), dict(head_branch="other"),
                        dict(head_sha="0" * 40), dict(started_at=stamp(25)),
                        dict(completed_at=stamp(4)), dict(completed_at=stamp(85))):
            with self.subTest(changes=changes), self.assertRaises(ci_timing.VerificationError):
                ci_timing.measure(run, [dict(jobs[0], **changes)])
        with self.assertRaises(ci_timing.VerificationError):
            ci_timing.measure(run, [])

    def test_cli_uses_attempt_pages_and_rechecks_latest_attempt_after_fetching_jobs(self):
        run, jobs = sample("main-source-branch", "pull_request_target", [("Main release gate", 4, 24)])
        run.update(updated_at=stamp(30))
        page = dict(total_count=1, jobs=jobs)
        url = "repos/{owner}/{repo}/actions/runs/101"
        for expected, first, pages, last in (
                (0, run, [page], run),
                (1, dict(run, updated_at=stamp(35)), [page], dict(run, updated_at=stamp(35))),
                (2, run, [dict(page, total_count=2)], run),
                (2, run, [page], dict(run, run_attempt=2)),
                (2, dict(run, id=102), [page], run)):
            with self.subTest(expected=expected), redirect_stdout(io.StringIO()) as output:
                api = Mock(side_effect=[first, pages, last])
                self.assertEqual(ci_timing.main(["101"], get=api), expected)
                report = json.loads(output.getvalue())
                self.assertEqual(report["run_id"], 101)
                if expected == 2:
                    self.assertNotIn("within_budget", report)
                else:
                    self.assertIs(report["within_budget"], expected == 0)
                    self.assertEqual([call.args for call in api.call_args_list], [
                        (url,), (url + "/attempts/1/jobs?per_page=100", "--paginate", "--slurp"), (url,)])


if __name__ == "__main__":
    unittest.main()
