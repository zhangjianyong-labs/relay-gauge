"""任务 PR 草稿、远端回读和来源门禁的离线正反例。"""

from contextlib import redirect_stdout
from io import StringIO
import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

import check_pr_body as draft
import check_task_pr as review
import main_release_gate as gate
import runner_evidence as evidence
from test_main_release_gate import BASE, HEAD, CANDIDATE, REPO, current_pr, event, run


def report():
    return dict(mode="affected", commit=HEAD, base=BASE, coordination={}, selection=dict(
        accept=True, browser_scenarios=["review"], gaps=["private-gap"]))


class DraftTests(unittest.TestCase):
    def setUp(self):
        self.data = report()
        self.expected = draft.prefix([42, 43], BASE, HEAD, self.data)
        self.body = self.expected + "说明 `echo example`\n"

    def test_body_binds_declared_scope_and_verification(self):
        draft.validate_body(self.body, self.expected, [42, 43])
        self.assertNotIn("private-gap", self.body)
        for wrong in (self.body.replace(HEAD, ""), self.body.replace(BASE, "e" * 40),
                      self.body.replace("review", "workspace"), self.body.replace("Refs #43", ""),
                      self.body + "Refs #44", self.body + "Closes #42", self.body + "fixes example/project#1",
                      self.body + "Closes https://github.com/example/project/issues/42",
                      self.body + "Refs #42", self.expected):
            with self.subTest(), self.assertRaises(draft.Blocked):
                draft.validate_body(wrong, self.expected, [42, 43])

    def test_no_report_or_failed_or_duplicate_data_cannot_pass(self):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "input"
            args = SimpleNamespace(issue=[42], head_sha=HEAD, base_sha=BASE, report=path)
            with patch.object(evidence, "git", side_effect=lambda cmd, *_: "task/42" if cmd == "branch" else BASE), \
                    patch.object(evidence, "resolve", return_value=HEAD):
                for raw in ("{}", '{"status":"fail","status":"pass"}', json.dumps(self.data)):
                    path.write_text(raw)
                    with self.assertRaisesRegex(draft.Blocked, "正式报告"):
                        draft.local_body(args)

    def test_targeted_evidence_cannot_pass_as_formal(self):
        expected = draft.prefix([42, 43], BASE, HEAD, None)
        body = expected + "定向测试已执行。"
        draft.validate_body(body, expected, [42, 43])
        self.assertNotIn(draft.COMMAND, body)
        with self.assertRaises(draft.Blocked):
            draft.validate_body(body, self.expected, [42, 43])
        with self.assertRaises(draft.Blocked):
            draft.validate_body(self.body, expected, [42, 43])

    def test_scanner_is_mandatory(self):
        with patch.object(draft.subprocess, "run", return_value=SimpleNamespace(returncode=2)) as scanner:
            with self.assertRaisesRegex(draft.Blocked, "敏感信息"):
                draft.scan(self.body)
            self.assertEqual(scanner.call_args.args[0][:2], ["./scripts/check-sensitive.sh", "message"])

    def test_visible_scope_and_generated_versions(self):
        pr = dict(current_pr(), body=self.body, body_html="<p>Refs #42</p><p>Refs #43</p>")
        self.assertEqual(draft.check_remote(pr, REPO), {42, 43})
        for html in ("<pre>Refs #42</pre>", "<blockquote>Refs #42</blockquote>",
                     "Refs #41", "<p>Refs #42</p><p>Closes #44</p>"):
            with self.assertRaises(draft.Blocked):
                draft.check_remote(dict(pr, body_html=html), REPO)
        with self.assertRaisesRegex(draft.Blocked, "关单"):
            draft.check_remote(dict(pr, body=self.body + "fixes other/repo#1"), REPO)
        with self.assertRaisesRegex(draft.Blocked, "版本"):
            draft.check_remote(dict(pr, body=self.body.replace(draft.COMMAND, "")), REPO)
        with self.assertRaisesRegex(draft.Blocked, "版本"):
            draft.check_remote(dict(pr, body=self.body.replace(BASE, "")), REPO)


class ReviewTests(unittest.TestCase):
    def setUp(self):
        self.args = SimpleNamespace(issue=[42], head_sha=HEAD, base_sha=BASE, pr=42, timeout=90, wait=False)
        self.pr = dict(current_pr(), draft=False, merged=False, merged_at=None, mergeable=True, mergeable_state="clean")
        self.task = run(102)
        self.source = dict(run(103), event="pull_request_target", path=review.WORKFLOW)
        self.identity = gate.Identity(REPO, 42, "task/42", "main", HEAD, BASE, CANDIDATE,
                                      "task", "pull_request", gate.task_ci.WORKFLOW, 102, 1)
        self.marker = gate.task_ci.marker(self.identity)
        self.source_job = self.job(103, 7, "PR source branch is reg", "Verified " + self.marker)
        self.branch = BASE
        self.output = StringIO()

    def job(self, run_id, number, name, step):
        return dict(id=number, run_id=run_id, run_attempt=1, head_branch="task/42", head_sha=HEAD,
                    url=f"https://api.github.com/repos/{REPO}/actions/jobs/{number}",
                    name=name, status="completed", conclusion="success",
                    steps=[dict(name=step, status="completed", conclusion="success")])

    def api(self, path, *options):
        if path == review.ROOT:
            return dict(full_name=REPO)
        if path.endswith("/pulls/42"):
            return self.pr
        if path.endswith("/branches/main"):
            return dict(name="main", commit=dict(sha=self.branch))
        if path.endswith("/runs/102/attempts/1"):
            return self.task
        self.assertEqual(options, ("--paginate", "--slurp"))
        if "/workflows/" in path:
            item = self.source if "main-source-branch.yml" in path else self.task
            return [dict(total_count=1, workflow_runs=[item])]
        if "/runs/103/attempts/1/jobs?" in path:
            return [dict(total_count=1, jobs=[self.source_job])]
        if "/runs/102/attempts/1/jobs?" in path:
            jobs = [self.job(102, i, name, self.marker if i == 1 else "test")
                    for i, name in enumerate(gate.task_ci.candidate_jobs(), 1)]
            return [dict(total_count=len(jobs), jobs=jobs)]
        self.fail("未知请求")

    def check(self, sleep=None):
        with redirect_stdout(self.output):
            return review.check(self.args, "Refs #42\n", get=self.api, sleep=sleep)

    def test_proof_is_emitted_and_checked_for_same_task_attempt(self):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "result"
            gate.verify(event(), "task", REPO, get=self.api, output=path)
            self.assertEqual(path.read_text().strip(), "binding=" + self.marker)
        self.assertIn("Verified ${{ steps.source.outputs.binding }}", Path(review.WORKFLOW).read_text())
        self.assertEqual(self.check(), 0)
        self.assertIn("102/1", self.output.getvalue())
        self.assertIn("103/1", self.output.getvalue())

    def test_changed_candidate_and_body_block(self):
        for change in (dict(merged=True), dict(draft=True), dict(body="changed"), dict(mergeable=False), dict(mergeable_state="blocked"),
                       dict(merge_commit_sha="d" * 40), dict(body_html="<p>Refs #42</p><p>Refs #43</p>")):
            with self.subTest(change=change), patch.dict(self.pr, change), self.assertRaises(draft.Blocked):
                self.check()
        self.branch = "d" * 40
        with self.assertRaisesRegex(draft.Blocked, "主线"):
            self.check()

    def test_missing_failed_or_unrelated_gate_job_is_rejected(self):
        for change in (dict(id=None), dict(url="invalid"), dict(run_attempt=2), dict(steps=[]), dict(head_sha="d" * 40), dict(conclusion="failure"),
                       dict(steps=[dict(self.source_job["steps"][0], name="Verified " + self.marker[:-1] + "2")])):
            with patch.dict(self.source_job, change), self.assertRaises(draft.Blocked):
                self.check()
        for change in (dict(pull_requests=[]), dict(event="push"), dict(conclusion="cancelled")):
            with patch.dict(self.source, change), self.assertRaises(draft.Blocked):
                self.check()

    def test_pending_snapshot_wait_and_timeout(self):
        self.task.update(status="queued", conclusion=None)
        self.assertEqual(self.check(), 1)
        self.args.wait = True
        ticks = []

        def sleep(seconds):
            ticks.append(seconds)
            if len(ticks) == 2:
                self.task.update(status="completed", conclusion="success")

        self.output = StringIO()
        self.assertEqual(self.check(sleep), 0)
        self.assertEqual(self.output.getvalue().count("排队"), 1)
        self.source.update(status="queued", conclusion=None)
        now = [0]
        with patch.object(review.time, "monotonic", side_effect=lambda: now[0]), self.assertRaisesRegex(
                draft.Blocked, "超时"):
            self.check(lambda _: now.__setitem__(0, self.args.timeout))

    def test_wait_rejects_disappearing_and_older_attempts(self):
        self.args.wait = True
        for item in (self.task, self.source):
            with patch.dict(item, run_attempt=2, status="queued", conclusion=None), self.assertRaisesRegex(
                    draft.Blocked, "倒退"):
                self.check(lambda _: item.update(run_attempt=1, status="completed", conclusion="success"))
        history = gate.RunHistory()
        history.observe("任务 CI", self.task)
        with self.assertRaisesRegex(draft.Blocked, "消失"):
            history.observe("任务 CI", None)

    def test_task_restarts_while_source_is_being_checked(self):
        api = self.api

        def restart(path, *options):
            if "main-source-branch.yml" in path:
                self.task.update(run_attempt=2, status="queued", conclusion=None)
            return api(path, *options)

        with patch.object(self, "api", restart), self.assertRaisesRegex(draft.Blocked, "复查"):
            self.check()

    def test_read_failure_never_prints_success(self):
        with patch.object(self, "api", side_effect=review.NetworkError("private-value")), self.assertRaises(
                review.NetworkError):
            self.check()
        self.assertFalse(self.output.getvalue())

    def test_candidate_is_frozen_during_wait(self):
        self.source.update(status="queued", conclusion=None)
        self.args.wait = True
        with self.assertRaisesRegex(draft.Blocked, "候选已变化"):
            self.check(lambda _: self.pr.update(merge_commit_sha="d" * 40))


if __name__ == "__main__":
    unittest.main()
