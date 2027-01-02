"""任务 PR 草稿、远端回读和来源门禁的离线正反例。"""

from contextlib import redirect_stdout
from io import StringIO
import json
import multiprocessing
import os
import subprocess
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

import check_pr_body as draft
import check_task_pr as review
import main_release_gate as gate
import runner_evidence as evidence
import retry_source_gate as retry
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

    def test_timeout_cleans_scanner_copies(self):
        copies = []

        def timeout(command, *, env, **kwargs):
            folder = Path(env["TMPDIR"])
            self.assertEqual(folder, Path(command[-1]).parent.resolve())
            copy = folder / "sensitive-copy"
            copy.mkdir()
            (copy / "0.txt").write_text(self.body)
            copies.append(copy)
            raise subprocess.TimeoutExpired(command, kwargs["timeout"])

        with patch.object(draft.subprocess, "run", side_effect=timeout):
            with self.assertRaises(subprocess.TimeoutExpired):
                draft.scan(self.body)
        self.assertFalse(copies[0].exists())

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
        self.source = dict(run(103), event="pull_request_target", path=review.WORKFLOW,
                           display_title=f"Main source branch PR 42 {HEAD} {BASE}")
        self.identity = gate.Identity(REPO, 42, "task/42", "main", HEAD, BASE, CANDIDATE,
                                      "task", "pull_request", gate.task_ci.WORKFLOW, 102, 1)
        self.marker = gate.task_ci.marker(self.identity)
        self.source_job = self.job(103, 7, "Main release gate", "Verified " + gate.source_marker(self.identity, self.pr))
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
        if path.endswith(f"/runs/102/attempts/{self.task['run_attempt']}"):
            return self.task
        self.assertEqual(options, ("--paginate", "--slurp"))
        if "/workflows/" in path:
            item = self.source if "main-source-branch.yml" in path else self.task
            return [dict(total_count=1, workflow_runs=[item])]
        if f"/runs/{self.source['id']}/attempts/{self.source['run_attempt']}/jobs?" in path:
            return [dict(total_count=1, jobs=[self.source_job])]
        if f"/runs/102/attempts/{self.task['run_attempt']}/jobs?" in path:
            jobs = [self.job(102, i, name, self.marker if i == 1 else "test")
                    for i, name in enumerate(gate.task_ci.candidate_jobs(), 1)]
            jobs[0]["steps"].append(dict(name=gate.scope_marker([42]), status="completed", conclusion="success"))
            return [dict(total_count=len(jobs), jobs=jobs)]
        self.fail("未知请求")

    def check(self, sleep=None):
        with redirect_stdout(self.output):
            return review.check(self.args, "Refs #42\n", get=self.api, sleep=sleep)

    def test_release_gate_name_matches_workflow_and_rejects_other_checks(self):
        workflow = Path(review.WORKFLOW).read_text()
        self.assertIn("    name: Main release gate", workflow.splitlines())
        self.assertEqual(self.check(), 0)
        for name in ("PR source branch is reg", "Integration gate"):
            with self.subTest(name=name), patch.dict(self.source_job, name=name), self.assertRaises(draft.Blocked):
                self.check()

    def test_edited_pr_must_refresh_source_but_not_task(self):
        workflow = Path(gate.task_ci.WORKFLOW).read_text()
        self.assertIn("types: [opened, synchronize, reopened, ready_for_review, converted_to_draft]",
                      workflow.split("merge_group:", 1)[0])
        self.assertNotIn("edited", workflow.split("merge_group:", 1)[0])
        self.assertIn("edited", Path(review.WORKFLOW).read_text())
        self.pr.update(title="更正说明")
        with self.assertRaises(draft.Blocked):
            self.check()
        self.source_job["steps"][0]["name"] = "Verified " + gate.source_marker(self.identity, self.pr)
        self.assertEqual(self.check(), 0)
        self.pr.update(body="Refs #42\n补充证据")
        with self.assertRaises(draft.Blocked):
            review.check(self.args, self.pr["body"], get=self.api)

    def test_edited_body_uses_the_same_running_task_and_new_source_proof(self):
        self.args.wait = True
        self.pr.update(body="Refs #42\n补充证据")
        self.task.update(status="in_progress", conclusion=None)
        self.source.update(id=104, status="queued", conclusion=None)
        steps = []

        def advance(seconds):
            steps.append(seconds)
            if len(steps) == 1:
                self.task.update(status="completed", conclusion="success")
            else:
                self.source.update(status="completed", conclusion="success")
                self.source_job = self.job(104, 8, "Main release gate",
                                           "Verified " + gate.source_marker(self.identity, self.pr))

        with redirect_stdout(self.output):
            self.assertEqual(review.check(self.args, self.pr["body"], get=self.api, sleep=advance), 0)
        self.assertEqual(len(steps), 2)
        self.assertIn("102/1", self.output.getvalue())
        self.assertIn("104/1", self.output.getvalue())

    def test_conflicting_source_run_and_old_declaration_are_never_merge_proofs(self):
        for change in (dict(display_title="unknown"), dict(id=102)):
            with patch.dict(self.source, change), self.assertRaises(draft.Blocked):
                self.check()
        marker = self.source_job["steps"][0]
        with patch.dict(marker, name="Verified " + self.marker):
            review.verify_source_jobs(self.identity, (103, 1), [self.source_job])
            with self.assertRaisesRegex(draft.Blocked, "门禁缺少"):
                self.check()

    def test_issue_change_requires_new_candidate(self):
        self.pr.update(body="Refs #42\nRefs #43", body_html="<p>Refs #42</p><p>Refs #43</p>")
        with self.assertRaisesRegex(draft.Blocked, "工单范围变化"):
            gate.verify_task(dict(number=42, pull_request=self.pr), REPO, get=self.api)

    def test_proof_is_emitted_and_checked_for_same_task_attempt(self):
        with tempfile.TemporaryDirectory() as root:
            path = Path(root) / "result"
            gate.verify(event(), "task", REPO, get=self.api, output=path)
            self.assertEqual(path.read_text().strip(), "binding=" + gate.source_marker(self.identity, self.pr))
        self.assertIn("Verified ${{ steps.source.outputs.binding }}", Path(review.WORKFLOW).read_text())
        self.assertEqual(self.check(), 0)
        self.assertIn("102/1", self.output.getvalue())
        self.assertIn("103/1", self.output.getvalue())

    def prepare_retry(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.original = Path.cwd()
        self.addCleanup(os.chdir, self.original)
        os.chdir(self.root)
        clean = patch.dict(os.environ, {"PATH": os.environ["PATH"], "HOME": str(self.root),
                                       "GIT_CONFIG_NOSYSTEM": "1", "GIT_ALLOW_PROTOCOL": ""}, clear=True)
        clean.start()
        self.addCleanup(clean.stop)
        subprocess.run(["git", "init", "-q"], check=True)
        subprocess.run(["git", "remote", "add", "origin", "https://github.com/" + REPO], check=True)
        os.environ["RELAYGAUGE_SOURCE_EXECUTOR"] = retry.executor_id()
        self.args.candidate_sha = CANDIDATE
        self.args.authorized_exclusive = True
        self.source["conclusion"] = self.source_job["conclusion"] = "failure"
        self.source_job["steps"] = [
            dict(name="Verify release phase and source-specific evidence", status="completed", conclusion="failure"),
            dict(name="Wait expired " + gate.timeout_marker(self.identity, self.pr),
                 status="completed", conclusion="success")]
        self.posts = []

    def retry(self, post, sleep=None):
        with redirect_stdout(self.output):
            return retry.recover(self.args, self.pr["body"], get=self.api, post=post, sleep=sleep)

    def test_retry_title_drift_never_consumes_reservation(self):
        self.prepare_retry()
        original = review.current_pr
        reads = []

        def change_title(*args):
            pr = original(*args)
            reads.append(pr)
            return dict(pr, title="编辑后的标题") if len(reads) == 2 else pr

        with patch.object(retry, "reserve") as reserve, patch.object(review, "current_pr", change_title):
            with self.assertRaisesRegex(draft.Blocked, "标题"):
                self.retry(lambda *_: self.fail("标题漂移后不得补跑"))
            self.assertEqual(len(reads), 2)
            self.pr["title"] = "新标题"
            with self.assertRaises(draft.Blocked):
                self.retry(lambda *_: self.fail("旧超时凭证不得用于新标题"))
            reserve.assert_not_called()

    def test_authorized_retry_waits_for_the_same_task_and_checks_the_new_source_attempt(self):
        self.prepare_retry()
        self.args.wait = True
        self.task.update(status="in_progress", conclusion=None)

        def post(endpoint, timeout):
            self.assertEqual(self.task["conclusion"], "success")
            self.assertNotIn("核验通过", self.output.getvalue())
            self.posts.append(endpoint)
            self.source.update(run_attempt=2, status="queued", conclusion=None)

        def advance(seconds):
            if not self.posts:
                self.task.update(status="completed", conclusion="success")
            else:
                self.source.update(status="completed", conclusion="success")
                self.source_job = self.job(103, 8, "Main release gate", "Verified " + gate.source_marker(self.identity, self.pr))
                self.source_job["run_attempt"] = 2

        self.assertEqual(self.retry(post, advance), 0)
        self.assertIn("103/2", self.output.getvalue())
        self.assertEqual(self.posts, [f"repos/{REPO}/actions/runs/103/rerun"])

    def test_successful_source_rerun_must_not_include_a_timeout_or_failed_step(self):
        self.prepare_retry()
        failed, timeout = self.source_job["steps"]

        def post(endpoint, _):
            self.posts.append(endpoint)
            self.source.update(run_attempt=2, conclusion="success")
            self.source_job = self.job(103, 8, "Main release gate", "Verified " + gate.source_marker(self.identity, self.pr))
            self.source_job["run_attempt"] = 2
            self.source_job["steps"].append(timeout)

        with self.assertRaises(draft.Blocked):
            self.retry(post)
        self.assertEqual(len(self.posts), 1)
        self.source_job["steps"][-1] = failed
        with self.assertRaises(draft.Blocked):
            self.check()
        self.source_job["steps"][-1] = dict(timeout, name="Wait expired ", conclusion="skipped")
        self.assertEqual(self.check(), 0)

    def test_pr_repository_ids_must_match_the_repository_and_source_before_posting(self):
        self.prepare_retry()
        self.source["repository"]["id"] = self.source["head_repository"]["id"] = 7
        request = self.api
        for root_id, base_id, head_id in ((7, 7, 8), (9, 7, 7), (8, 8, 8), (7, 7, True)):
            self.pr["base"]["repo"]["id"] = base_id
            self.pr["head"]["repo"]["id"] = head_id

            def api(path, *options):
                if path == review.ROOT:
                    return dict(full_name=REPO, id=root_id)
                return request(path, *options)

            with self.subTest(ids=(root_id, base_id, head_id)), patch.object(self, "api", api), \
                    self.assertRaises(draft.Blocked):
                self.retry(lambda *_: self.fail("同名仓库编号冲突，不应补跑"))
        self.pr["base"]["repo"]["id"] = self.pr["head"]["repo"]["id"] = 7
        self.args.authorized_exclusive = False
        self.assertEqual(self.retry(lambda *_: self.fail("只诊断")), 1)

    def test_retry_refuses_ambiguous_run_history_even_after_body_edit(self):
        self.prepare_retry()
        request = self.api
        for change in (dict(run_attempt=2), dict(pull_requests=[]), dict(status="in_progress", conclusion=None),
                       dict(id=103), dict(path="wrong")):
            def api(path, *options):
                if "main-source-branch" in path:
                    older = dict(self.source, id=100)
                    older.update(change)
                    return [dict(total_count=2, workflow_runs=[self.source, older])]
                return request(path, *options)

            with self.subTest(change=change), patch.object(self, "api", api), self.assertRaises(draft.Blocked):
                self.retry(lambda *_: self.fail("来源历史不明，禁止发送"))

    def test_changed_history_before_submission_and_at_final_readback_blocks_even_a_successful_rerun(self):
        self.prepare_retry()
        request = self.api
        older = dict(self.source, id=101)
        observations = []

        def api(path, *options):
            if "main-source-branch" in path:
                observations.append(path)
                rows = [self.source, older]
                if len(observations) == changed_at:
                    rows = [self.source, *changed]
                return [dict(total_count=len(rows), workflow_runs=rows)]
            return request(path, *options)

        def post(endpoint, timeout):
            self.posts.append(endpoint)
            self.source.update(run_attempt=2, conclusion="success")
            self.source_job = self.job(103, 8, "Main release gate", "Verified " + gate.source_marker(self.identity, self.pr))
            self.source_job["run_attempt"] = 2

        with patch.object(self, "api", api):
            changed_at = 2
            for changed in ([], [older, dict(older, id=100)], [dict(older, conclusion="success")]):
                observations.clear()
                with self.subTest(changed=changed), self.assertRaises(draft.Blocked):
                    self.retry(lambda *_: self.fail("写前来源历史已变化"))
            changed_at, changed = 4, [dict(older, run_attempt=2)]
            observations.clear()
            with self.assertRaises(draft.Blocked):
                self.retry(post)
        self.assertEqual(len(self.posts), 1)
        self.assertNotIn("核验通过", self.output.getvalue())

    def test_source_pr_repository_ids_and_full_names_must_agree_when_supplied(self):
        pull = self.source["pull_requests"][0]
        self.source["repository"]["id"] = self.source["head_repository"]["id"] = 7
        pull["head"]["repo"] = dict(id=7, name="project")
        pull["base"]["repo"] = dict(full_name=REPO)
        self.assertEqual(self.check(), 0)
        for target, change in ((pull["head"]["repo"], dict(id=8)),
                               (pull["base"]["repo"], dict(full_name="other/project")),
                               (self.source["head_repository"], dict(id=8))):
            with self.subTest(change=change), patch.dict(target, change), self.assertRaises(draft.Blocked):
                self.check()

    def test_denied_post_stops_immediately_and_retains_the_reservation(self):
        self.prepare_retry()
        request = self.api

        def api(path, *options):
            if self.posts:
                self.fail("写请求已被明确拒绝，不得继续回查")
            return request(path, *options)

        def deny(endpoint, timeout):
            self.posts.append(endpoint)
            raise subprocess.CalledProcessError(1, "private", stderr=b"private: rate limit (HTTP 403)")

        with patch.object(self, "api", api), self.assertRaises(review.RequestDenied):
            self.retry(deny)
        with self.assertRaisesRegex(draft.Blocked, "已有补跑占用"):
            self.retry(deny)
        self.assertEqual(len(self.posts), 1)
        self.assertNotIn("private", self.output.getvalue())

    def test_lost_ack_requires_readback_including_the_final_task_jobs(self):
        self.prepare_retry()

        def post(endpoint, timeout):
            self.posts.append(endpoint)
            self.source.update(run_attempt=2, conclusion="success")
            self.source_job = self.job(103, 8, "Main release gate", "Verified " + gate.source_marker(self.identity, self.pr))
            self.source_job["run_attempt"] = 2
            self.marker += "2"
            raise subprocess.TimeoutExpired("private-value", timeout)

        with self.assertRaisesRegex(draft.Blocked, "同轮"):
            self.retry(post)
        self.assertEqual(len(self.posts), 1)
        self.assertIn("回执不明", self.output.getvalue())
        self.assertNotIn("核验通过", self.output.getvalue())
        self.assertNotIn("private-value", self.output.getvalue())

    def test_retry_freezes_the_first_seen_task_even_if_newer_proof_matches(self):
        self.prepare_retry()
        self.args.wait = True
        self.task.update(id=101, status="in_progress", conclusion=None)

        def advance(_):
            self.task.update(id=102, status="completed", conclusion="success")

        with self.assertRaisesRegex(draft.Blocked, "任务 CI 运行或轮次已变化"):
            self.retry(lambda *_: self.fail("任务已经更换，不得补跑"), advance)

    def test_new_source_run_while_waiting_for_task_requires_fresh_diagnosis(self):
        self.prepare_retry()
        self.task.update(status="in_progress", conclusion=None)
        self.args.wait = True

        def advance(_):
            self.task.update(status="completed", conclusion="success")
            self.source["id"] = self.source_job["run_id"] = 104

        with self.assertRaisesRegex(draft.Blocked, "来源运行已变化"):
            self.retry(lambda *_: self.fail("已换轮次"), advance)

    def test_linked_worktrees_compete_once_and_a_crash_cannot_reset_the_claim(self):
        self.prepare_retry()
        other = self.root / "linked"
        subprocess.run(["git", "worktree", "add", "-q", "--orphan", "-b", "fixture", str(other)], check=True)
        context = multiprocessing.get_context("fork")
        barrier = context.Barrier(2, timeout=10)
        requests = self.root / "requests"

        def interrupt(endpoint, _):
            with requests.open("a") as stream:
                print(endpoint, file=stream)
            os._exit(17)

        def compete(tree):
            os.chdir(tree)
            self.assertEqual(retry.executor_id(), os.environ["RELAYGAUGE_SOURCE_EXECUTOR"])
            barrier.wait()
            with self.assertRaisesRegex(draft.Blocked, "已有补跑占用"):
                self.retry(interrupt)

        children = [context.Process(target=compete, args=(tree,)) for tree in (self.root, other)]
        for child in children:
            child.start()
        for child in children:
            child.join(15)
            if child.is_alive():
                child.kill()
                child.join()
        self.assertCountEqual([child.exitcode for child in children], [0, 17])
        self.assertEqual(requests.read_text().splitlines(), [f"repos/{REPO}/actions/runs/103/rerun"])
        self.pr["body"] += "\n编辑"
        self.source["id"] = self.source_job["run_id"] = 104
        self.source_job["steps"][1]["name"] = "Wait expired " + gate.timeout_marker(self.identity, self.pr)
        with self.assertRaisesRegex(draft.Blocked, "已有补跑占用"):
            self.retry(lambda *_: self.fail("编辑正文不能重置"))
        record, = (self.root / ".git" / "relaygauge-source-retries").iterdir()
        record.write_bytes(b"")
        with self.assertRaisesRegex(draft.Blocked, "已有补跑占用"):
            self.retry(lambda *_: self.fail("损坏记录不能重置"))

    def test_retry_denies_missing_authority_and_other_executors(self):
        self.prepare_retry()

        def forbidden(*_):
            self.fail("未授权")

        self.args.authorized_exclusive = False
        self.assertEqual(self.retry(forbidden), 1)
        self.args.authorized_exclusive = True
        for change in (dict(RELAYGAUGE_SOURCE_EXECUTOR=""), dict(RELAYGAUGE_SOURCE_EXECUTOR="other"),
                       dict(GITHUB_ACTIONS="true"), dict(GH_HOST="other.example")):
            with patch.dict(os.environ, change), self.assertRaisesRegex(draft.Blocked, "未获指定"):
                self.retry(forbidden)
        with self.assertRaises(draft.Blocked):
            self.check()

    def test_retry_blocks_unverifiable_and_mismatched_evidence_before_writing(self):
        self.prepare_retry()
        steps = self.source_job["steps"]
        for item, change in (
                (self.source, dict(conclusion="cancelled")), (self.source, dict(event="pull_request")),
                (self.source_job, dict(run_attempt=2)), (self.source_job, dict(steps=steps[:1])),
                (self.source_job, dict(steps=steps + [dict(steps[0], name="checkout")])),
                (self.source_job, dict(steps=steps + [dict(steps[1], name="Verified " + gate.source_marker(self.identity, self.pr))])),
                (steps[1], dict(conclusion="skipped")), (steps[1], dict(name="Wait expired wait-v1 old")),
                (self.pr, dict(merge_commit_sha="d" * 40)), (self.pr, dict(body="Refs #42\n编辑")),
                (self.task, dict(conclusion="failure")), (self.task, dict(run_attempt=2))):
            with self.subTest(change=change), patch.dict(item, change), self.assertRaises(draft.Blocked):
                self.retry(lambda *_: self.fail("证据不完整"))
        with patch.object(self, "api", side_effect=review.NetworkError("private")), self.assertRaises(
                review.NetworkError):
            self.retry(lambda *_: self.fail("上游失败"))
        self.assertNotIn("private", self.output.getvalue())

    def test_lost_ack_and_stale_snapshot_never_allow_another_request(self):
        self.prepare_retry()

        def lose(endpoint, timeout):
            self.posts.append(endpoint)
            raise subprocess.TimeoutExpired("private", timeout)

        self.assertEqual(self.retry(lose), 1)
        with self.assertRaisesRegex(draft.Blocked, "已有补跑占用"):
            self.retry(lose)
        self.assertEqual(len(self.posts), 1)
        self.assertNotIn("核验通过", self.output.getvalue())

    def test_repeated_source_timeout_is_reported_without_further_retries(self):
        self.prepare_retry()

        def post(endpoint, timeout):
            self.posts.append(endpoint)
            self.source["run_attempt"] = self.source_job["run_attempt"] = 2

        with self.assertRaisesRegex(draft.Blocked, "再次等待超时"):
            self.retry(post)
        self.assertEqual(len(self.posts), 1)
        self.assertNotIn("核验通过", self.output.getvalue())

    def test_lost_receipt_recovers_only_by_reading_the_expected_attempt(self):
        self.prepare_retry()

        def lose(endpoint, timeout):
            self.posts.append(endpoint)
            self.source.update(run_attempt=2, conclusion="success")
            self.source_job = self.job(103, 8, "Main release gate", "Verified " + gate.source_marker(self.identity, self.pr))
            self.source_job["run_attempt"] = 2
            raise subprocess.TimeoutExpired("private", timeout)

        self.assertEqual(self.retry(lose), 0)
        self.assertEqual(len(self.posts), 1)
        self.assertIn("回执不明", self.output.getvalue())
        self.assertIn("103/2", self.output.getvalue())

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


class QueueTrackingTests(unittest.TestCase):
    """使用真实的会话入口、临时仓库和只接受查询的模拟 GitHub。"""

    def setUp(self):
        import shutil
        import sys
        from gh_fixture import FAKE_GH

        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.repo = self.root / "repo"
        self.plan = self.root / "plan"
        self.pending = self.repo / ".git/relay-delivery/merge-pending"
        self.env = dict(PATH=tmp.name + os.pathsep + os.environ["PATH"], HOME=tmp.name,
                        GIT_CONFIG_NOSYSTEM="1", GIT_ALLOW_PROTOCOL="")
        (self.repo / "scripts").mkdir(parents=True)
        for script in Path("scripts").glob("*.py"):
            shutil.copy(script, self.repo / "scripts")
        workflow = Path(gate.task_ci.WORKFLOW)
        (self.repo / workflow).parent.mkdir(parents=True)
        shutil.copy(workflow, self.repo / workflow)
        gh = self.root / "gh"
        gh.write_text(f"#!{sys.executable} -IS\n" + FAKE_GH)
        gh.chmod(0o700)
        (self.root / "requests").touch()

        def git(*args):
            return subprocess.check_output(["git", "-c", "user.name=Test", "-c", "user.email=test@example.org",
                                            *args], cwd=self.repo, env=self.env, text=True).strip()

        git("init", "--template=", "-q", "-b", "task/42")
        git("commit", "--allow-empty", "-qm", "initial")
        self.head = git("rev-parse", "HEAD")
        self.pr = dict(current_pr(), merged=False, merged_at=None,
                       body=draft.prefix([42], BASE, self.head, None) + "说明")
        self.pr["head"]["sha"] = self.head
        body = self.root / "body"
        body.write_text(self.pr["body"])
        self.tip = dict(sha=BASE)
        self.data = {review.ROOT: dict(full_name=REPO), "user": dict(login="test"),
                     review.ROOT + "/branches/main": dict(name="main", commit=self.tip),
                     review.ROOT + "/pulls/42": self.pr}
        self.call(0, "prepare", "merge", self.plan, "--title", self.pr["title"],
                  "--body-file", body, "--pr", "42")

    def call(self, expected, *args):
        import sys
        from gh_fixture import CONTROLLED_TIME
        (self.root / "fixtures.json").write_text(json.dumps(self.data))
        proc = subprocess.run([sys.executable, "-I", "-B", "-c", CONTROLLED_TIME,
                               "scripts/delivery_session.py", *args], cwd=self.repo, env=self.env,
                              capture_output=True, text=True, timeout=15)
        self.assertEqual(proc.returncode, expected, proc.stderr + proc.stdout)
        self.assertFalse((self.root / "unexpected").exists())
        self.assertFalse((self.root / "write-order").exists())
        self.assertNotIn("private-", proc.stdout + proc.stderr)
        return [json.loads(line) for line in proc.stdout.splitlines()] if args[0] == "recover" else []

    def follow(self, expected, minutes=1):
        records = self.call(expected, "recover", self.plan, "--wait", "--timeout-minutes", str(minutes))
        self.assertTrue(records[-1]["next_step"])
        return records

    def entry(self, entry, events=()):
        pr = dict(number=42, headRefOid=self.head, baseRefName="main", mergeQueueEntry=entry,
                  timelineItems=dict(nodes=events))
        return dict(data=dict(repository=dict(nameWithOwner=REPO, pullRequest=pr)))

    def merge(self, commit):
        import base64
        self.pr.update(state="closed", merged=True, merge_commit_sha=commit)
        self.tip.update(sha=commit)
        path = gate.task_ci.WORKFLOW
        push = dict(run(300), path=path, event="push", head_branch="main", head_sha=commit)
        exact = review.ROOT + f"/actions/workflows/task-ci.yml/runs?branch=main&event=push&head_sha={commit}&per_page=100"
        self.data[exact] = [dict(total_count=1, workflow_runs=[push])]
        jobs = [dict(id=i, run_id=300, run_attempt=1, head_sha=commit, head_branch="main",
                     name=name, status="completed", conclusion="success",
                     url=f"https://api.github.com/repos/{REPO}/actions/jobs/{i}")
                for i, name in enumerate(gate.task_ci.REQUIRED_JOBS, 1)]
        jobs[0]["steps"] = [dict(name=f"task-v1 42 task/42 {self.head} {BASE} {commit} 300 1",
                                 status="completed", conclusion="success")]
        self.data[review.ROOT + "/actions/runs/300/attempts/1/jobs?per_page=100"] = [
            dict(total_count=len(jobs), jobs=jobs)]
        self.data[f"repos/{REPO}/contents/{path}?ref={commit}"] = dict(
            type="file", path=path, encoding="base64", content=base64.b64encode(Path(path).read_bytes()).decode())
        return push, jobs

    def test_resume_after_merge_hands_off_before_checking_actual_push(self):
        commit = "d" * 40
        push, jobs = self.merge(commit)
        with patch.dict(push, conclusion="failure"):
            result = self.follow(1)
            self.assertEqual([row["state"] for row in result], ["merged", "main_failed"])
            self.assertFalse(self.pending.exists())
            self.assertEqual(json.loads(self.pending.with_name("last-merge").read_text()),
                             dict(pr=42, merge=commit))
        with patch.dict(jobs[-1], run_attempt=2):
            self.assertEqual(self.follow(2)[-1]["state"], "unverified")
        result = self.follow(0)
        self.assertEqual(result[-1]["state"], "main_passed")
        self.assertEqual(result[-1]["merge"], commit)
        self.assertEqual(result[-1]["run"], [300, 1])

    def candidate(self, candidate, base=BASE, attempt=1):
        import base64
        branch = "gh-readonly-queue/main/pr-42-abc"
        task = gate.task_ci.WORKFLOW
        source = review.WORKFLOW
        identity = gate.Identity(REPO, 42, "task/42", "main", self.head, base, candidate,
                                 "task", "merge_group", task, 102, attempt)
        entry = dict(id="entry", state="AWAITING_CHECKS", position=1, headCommit=dict(oid=candidate))
        self.data["graphql"] = self.entry(entry)
        self.data[review.ROOT + f"/git/commits/{candidate}"] = dict(
            sha=candidate, parents=[dict(sha=base), dict(sha=self.head)])
        self.data[review.ROOT + "/git/ref/heads/" + branch] = dict(
            ref="refs/heads/" + branch, object=dict(type="commit", sha=candidate))
        self.data[f"repos/{REPO}/contents/{task}?ref={candidate}"] = dict(
            type="file", path=task, encoding="base64", content=base64.b64encode(Path(task).read_bytes()).decode())
        result = []
        for path, rid, title, names, markers in (
                (task, 102, f"Task CI merge_group {candidate} candidate", gate.task_ci.candidate_jobs(),
                 [gate.task_ci.marker(identity), gate.scope_marker([42])]),
                (source, 103, f"Main queue {candidate}", [review.SOURCE_JOB],
                 ["Verified " + gate.source_marker(identity, self.pr)])):
            row = dict(run(rid), path=path, event="merge_group", head_branch=branch, head_sha=candidate,
                       run_attempt=attempt, display_title=title, pull_requests=[])
            jobs = [dict(id=i, run_id=rid, run_attempt=attempt, head_branch=branch, head_sha=candidate,
                         name=name, status="completed", conclusion="success",
                         url=f"https://api.github.com/repos/{REPO}/actions/jobs/{i}")
                    for i, name in enumerate(names, rid * 100)]
            jobs[0]["steps"] = [dict(name=name, status="completed", conclusion="success") for name in markers]
            url = review.ROOT + f"/actions/workflows/{Path(path).name}/runs?event=merge_group&head_sha={candidate}&per_page=100"
            self.data[url] = [dict(total_count=1, workflow_runs=[row])]
            self.data[review.ROOT + f"/actions/runs/{rid}/attempts/{attempt}/jobs?per_page=100"] = [
                dict(total_count=len(jobs), jobs=jobs)]
            result.append((row, jobs))
        return result

    def test_candidate_is_rechecked_and_never_counts_as_merge(self):
        queue = "e" * 40
        (task, jobs), (source, checks) = self.candidate(queue, attempt=2)
        records = self.follow(1)
        self.assertEqual([row["state"] for row in records], ["candidate_passed", "timeout"])
        self.assertEqual(records[0]["candidate"], queue)
        self.assertEqual(records[0]["task"], [102, 2])
        self.assertEqual(records[0]["source"], [103, 2])
        for obj, change in ((task, dict(event="pull_request")), (jobs[-1], dict(run_attempt=1)),
                            (checks[0], dict(run_id=104)), (source, dict(head_sha=CANDIDATE)),
                            (checks[0]["steps"][0], dict(name="Verified task-v1 wrong"))):
            with self.subTest(change=change), patch.dict(obj, change):
                self.assertEqual(self.follow(2)[-1]["state"], "unverified")
        self.assertTrue(self.pending.exists())

    def test_exit_missing_and_query_failure_preserve_pending_without_writes(self):
        for response, code, expected in (
                (self.entry(None, [dict(__typename="RemovedFromMergeQueueEvent", createdAt="2035-01-01T00:00:00Z")]), 1, "dequeued"),
                (self.entry(None), 2, "entry_missing"), ("denied", 2, "query_error"),
                ("eof", 2, "query_error")):
            with self.subTest(expected=expected):
                self.data["graphql"] = response
                self.assertEqual(self.follow(code)[-1]["state"], expected)
                self.assertTrue(self.pending.exists())

    def test_rebuild_and_new_round_through_actual_merge_and_main_ci(self):
        old = "7" * 40
        new = "8" * 40
        merged = "9" * 40
        self.candidate(old, base="6" * 40)
        obsolete = self.data["graphql"]
        (task, _), _ = self.candidate(new, attempt=2)
        valid = self.data["graphql"]
        self.data["graphql"] = dict(sequence=[
            self.entry(dict(id="entry", state="QUEUED", position=1, headCommit=None)),
            obsolete, valid, valid, valid, self.entry(None)])
        opened = self.pr.copy()
        self.merge(merged)
        self.data[review.ROOT + "/pulls/42"] = dict(sequence=[opened] * 6 + [self.pr])
        original = dict(name="main", commit=dict(sha=BASE))
        self.data[review.ROOT + "/branches/main"] = dict(sequence=[
            *([original] * 6), dict(name="main", commit=self.tip)])
        for path, rows in list(self.data.items()):
            if "/workflows/task-ci.yml/runs?" not in path or old in path:
                continue
            if "merge_group" in path:
                rows[0] = dict(sequence=[dict(total_count=1, workflow_runs=[
                    dict(task, run_attempt=1, status="in_progress", conclusion=None)]), rows[0]])
            else:
                rows[0] = dict(sequence=[dict(total_count=0, workflow_runs=[]), rows[0]])
        result = self.follow(0, 5)
        self.assertEqual([row["state"] for row in result], [
            "queued", "rebuilding", "candidate_running", "candidate_passed",
            "merged", "main_pending", "main_passed"])
        self.assertEqual(result[2]["task"], [102, 1])
        self.assertEqual(result[3]["task"], [102, 2])
        self.assertEqual(result[3]["candidate"], new)
        self.assertEqual(result[-1]["merge"], merged)
        self.assertFalse(self.pending.exists())

    def test_failed_and_conflicting_queue_checks(self):
        (task, _), _ = self.candidate("e" * 40)
        with patch.dict(task, conclusion="failure"):
            self.assertEqual(self.follow(1)[-1]["state"], "candidate_failed")
        with patch.dict(task, pull_requests=[dict(number=43)]):
            self.assertEqual(self.follow(2)[-1]["state"], "unverified")
        self.assertTrue(self.pending.exists())

    def test_completed_plan_can_resume_during_another_pending_merge(self):
        self.merge("d" * 40)
        self.follow(0)
        self.pending.write_text(json.dumps(dict(operation="merge", branch="task/53", pr=53)))
        before = [file.read_bytes() for file in (self.pending, self.pending.with_name("last-merge"))]
        self.assertEqual(self.follow(0)[-1]["state"], "main_passed")
        self.assertEqual([file.read_bytes() for file in (self.pending, self.pending.with_name("last-merge"))], before)

    def test_old_failure_cannot_stop_a_new_round_or_rebuilt_candidate(self):
        candidate = "e" * 40
        (task, _), _ = self.candidate(candidate, attempt=2)
        path = next(key for key in self.data if "/workflows/task-ci.yml/runs?" in key)
        page = self.data[path][0]
        failed = dict(total_count=1, workflow_runs=[dict(task, run_attempt=1, conclusion="failure")])
        self.data[path] = [dict(sequence=[failed, page])]
        records = self.follow(1)
        self.assertEqual([r["state"] for r in records], ["candidate_running", "candidate_passed", "timeout"])
        self.assertEqual(records[1]["task"], [102, 2])
        self.data[path] = [failed]
        old = self.data["graphql"]
        self.candidate("6" * 40)
        self.data["graphql"] = dict(sequence=[old, self.data["graphql"]])
        records = self.follow(1)
        self.assertEqual([r["state"] for r in records], ["rebuilding", "candidate_passed", "timeout"])
        self.assertEqual(records[1]["candidate"], "6" * 40)
        self.assertTrue(self.pending.exists())

    def test_wait_budget_keeps_queued_operation_pending(self):
        self.data["graphql"] = self.entry(dict(id="entry", state="QUEUED", position=2, headCommit=None))
        records = self.follow(1)
        self.assertEqual([row["state"] for row in records], ["queued", "timeout"])
        self.assertEqual(records[0]["position"], 2)
        self.assertTrue(self.pending.exists())


class RecoveryTests(unittest.TestCase):
    def test_registration_scans_one_snapshot_and_stops_on_timeout(self):
        import delivery_session as session
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            body = folder / "body"
            args = SimpleNamespace(command="prepare", operation="create", title="标题", body_file=body,
                                   plan=folder / "plan", pr=None)
            body.write_text("初稿\r\n")
            with patch.object(draft, "scan", side_effect=lambda _: body.write_text("另一次修改")) as scan:
                self.assertEqual(session.prepare_inputs(args), dict(title="标题", body="初稿"))
                self.assertEqual([c.args[0] for c in scan.call_args_list], ["标题", "初稿"])
            timeout = subprocess.TimeoutExpired("private-command", 60)
            with patch.object(draft, "scan", side_effect=[None, timeout]):
                with self.assertRaisesRegex(session.RegistrationBlocked, "^PR 正文敏感信息检查超时，未登记。$"):
                    session.recover(args, folder, folder / "repo")
            self.assertEqual(list(folder.iterdir()), [body])

    def test_remote_postconditions(self):
        from delivery_session import reconcile
        plan = dict(repository=REPO, head=HEAD, base=BASE, branch="task/123",
                    title="测试任务", body="Refs #123", pr=123)
        pr = dict(number=123, title=plan["title"], body=plan["body"], state="open", merged=False,
                  head=dict(ref=plan["branch"], sha=HEAD, repo=dict(full_name=REPO)),
                  base=dict(ref="main", sha=BASE, repo=dict(full_name=REPO)))
        for op in ("push", "create", "update", "merge"):
            with self.subTest(op=op):
                plan["operation"] = op
                self.assertFalse(reconcile(plan, None, None, BASE))
                self.assertEqual(reconcile(plan, HEAD, pr, BASE), op != "merge")
                self.assertFalse(reconcile(plan, BASE, pr, BASE))
        pr.update(state="closed", merged=True, merge_commit_sha=CANDIDATE)
        self.assertTrue(reconcile(plan, HEAD, pr, CANDIDATE))
        self.assertFalse(reconcile(plan, HEAD, pr, BASE))
        self.assertFalse(reconcile(plan, HEAD, dict(pr, body="其他"), CANDIDATE))

    def test_local_admission_and_expired_wait(self):
        from delivery_session import exclusive
        with tempfile.TemporaryDirectory() as folder:
            with exclusive(Path(folder), "admission"):
                with self.assertRaises(BlockingIOError):
                    with exclusive(Path(folder), "admission"):
                        self.fail("同一仓库重复进入")
            with exclusive(Path(folder), "admission"):
                pass

    def test_only_unchanged_targeted_inputs(self):
        from delivery_session import reusable
        record = dict(head=HEAD, inputs="original", tests=["unit"], base=BASE)
        self.assertTrue(reusable(record, record, {"README.md"}, {"source.py"}))
        for change in (dict(head=BASE), dict(inputs="different"), dict(tests=[])):
            self.assertFalse(reusable(record, dict(record, **change), {"README.md"}, {"source.py"}))
        self.assertFalse(reusable(record, record, {"source.py"}, {"test.py"}))
        self.assertFalse(reusable(record, record, {"README.md"}, {"README.md"}))

    def test_dead_holder_releases_local_admission(self):
        import sys
        from delivery_session import exclusive
        with tempfile.TemporaryDirectory() as folder:
            code = ("from delivery_session import exclusive; import sys, time; from pathlib import Path\n"
                    "with exclusive(Path(sys.argv[1]), 'acceptance.lock'):\n"
                    " print('entered', flush=True)\n time.sleep(20)")
            with subprocess.Popen([sys.executable, "-B", "-c", code, folder], cwd=Path(__file__).parent,
                                  stdout=subprocess.PIPE, text=True) as proc:
                try:
                    self.assertEqual(proc.stdout.readline().strip(), "entered")
                    with self.assertRaises(BlockingIOError):
                        with exclusive(Path(folder), "acceptance.lock"):
                            self.fail()
                finally:
                    proc.terminate()
            with exclusive(Path(folder), "acceptance.lock"):
                pass

    def test_pending_merge_stops_next_admission_until_verified(self):
        import delivery_session as session
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            plan = folder / "merge-pending"
            plan.write_text(json.dumps(dict(operation="merge", pr=123)))
            with patch.object(session, "remote", side_effect=ValueError):
                with self.assertRaises(ValueError):
                    session.resolve_pending(folder)
            self.assertTrue(plan.exists())
            with patch.object(session, "remote", return_value=dict(merge=CANDIDATE, pr=123)):
                session.resolve_pending(folder)
            self.assertFalse(plan.exists())
            with patch.object(session.subprocess, "run", side_effect=subprocess.CalledProcessError(1, "ci")):
                with self.assertRaises(subprocess.CalledProcessError):
                    session.verify_previous(folder, folder, CANDIDATE)

    def test_no_automatic_release_when_request_is_unknown(self):
        import delivery_session as session
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            pending = folder / "merge-pending"
            plan = dict(operation="merge", pr=123, head=HEAD)
            session.write_private(pending, plan)
            with self.assertRaises(ValueError):
                session.cancel_unsent(folder, dict(plan, head=BASE))
            self.assertTrue(pending.exists())
            session.cancel_unsent(folder, plan)
            self.assertFalse(pending.exists())

    def test_recover_four_writes_in_isolated_repository(self):
        import shutil
        import sys
        from gh_fixture import FAKE_GH
        from delivery_session import ROOT
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            scripts = repo / "scripts"
            scripts.mkdir(parents=True)
            for name in ("delivery_session", "delivery_check", "delivery_stats", "issue_check", "resource_worktrees",
                         "reg_push", "check_pr_body"):
                shutil.copy(Path(__file__).with_name(name + ".py"), scripts)
            gh = root / "gh"
            gh.write_text(f"#!{sys.executable} -IS\n" + FAKE_GH)
            gh.chmod(0o700)
            env = dict(PATH=tmp + os.pathsep + os.environ["PATH"], HOME=tmp, GIT_CONFIG_NOSYSTEM="1",
                       GIT_ALLOW_PROTOCOL="")
            def git(*args):
                return subprocess.check_output(["git", "-c", "user.name=Test", "-c",
                        "user.email=test@example.org", *args], cwd=repo, env=env, text=True).strip()
            git("init", "--template=", "-q", "-b", "task/123")
            git("commit", "--allow-empty", "-qm", "initial")
            head = git("rev-parse", "HEAD")
            body = root / "body"
            body.write_text("Refs #123")
            pr = dict(number=123, title="test", body=body.read_text(), state="open", merged=False,
                      head=dict(ref="task/123", sha=head, repo=dict(full_name=REPO)),
                      base=dict(ref="main", sha=BASE, repo=dict(full_name=REPO)))
            main = dict(sha=BASE)
            ref = dict(sha=head)
            rows = []
            data = {ROOT: dict(full_name=REPO), "user": dict(login="test"),
                    ROOT + "/branches/main": dict(commit=main), ROOT + "/git/ref/heads/task/123": dict(object=ref),
                    ROOT + "/pulls/123": pr,
                    ROOT + "/pulls?state=all&base=main&head=" + REPO.split("/")[0] + ":task/123&per_page=100": [rows]}
            def call(expected, *args):
                (root / "fixtures.json").write_text(json.dumps(data))
                proc = subprocess.run([sys.executable, "-I", "-B", "scripts/delivery_session.py", *args],
                                      cwd=repo, env=env, capture_output=True, text=True, timeout=10)
                self.assertNotIn("private-", proc.stdout + proc.stderr)
                self.assertEqual(proc.returncode, expected, proc.stderr)
                self.assertFalse((root / "unexpected").exists())
                return proc.stderr if expected else proc.stdout

            def blocked(reason, *args):
                self.assertIn(reason, call(1, "prepare", *args))
                self.assertFalse((root / "blocked").exists())
                self.assertFalse(list((repo / ".git/relay-delivery").glob("pending-*")))

            doctor = scripts / "security_hooks.py"
            blocked("推送预检", "push", root / "blocked")
            for error in ("RuntimeError('private-error')", "SystemExit(0)", "SystemExit('private-error')"):
                doctor.write_text("raise " + error)
                blocked("推送预检", "push", root / "blocked")
            doctor.write_text("from types import SimpleNamespace\n"
                              "def diagnose(): return SimpleNamespace(healthy=True, config='active')\n"
                              "def inspect_config(): return 'active'\n"
                              "def git(*args): return '.git/info/grafts'\n")
            scanner = scripts / "check-sensitive.sh"
            scanner.write_text("#!/bin/sh\n[ \"$1\" = message ] || exit 2\ncat \"$2\" >&2\n"
                               "grep -q private- \"$2\" && exit 1\nexit 0\n")
            scanner.chmod(0o700)
            for op in ("create", "update"):
                args = [op, root / "blocked", "--body-file", body]
                if op == "update":
                    args += ["--pr", "123"]
                blocked("标题", *args, "--title", "private-title")
                body.write_text("private-body")
                blocked("正文", *args, "--title", "test")
                body.write_text(pr["body"])
            scanner.chmod(0o600)
            blocked("标题", "create", root / "blocked", "--body-file", body, "--title", "test")
            scanner.chmod(0o700)
            for op in ("push", "create", "update", "merge"):
                plan = root / op
                opts = [] if op == "push" else ["--body-file", body, "--title", "test"]
                if op in ("update", "merge"):
                    opts += ["--pr", "123"]
                call(0, "prepare", op, plan, *opts)
                call(1, "prepare", op, root / "another", *opts)
                if op == "create":
                    call(1, "recover", plan)
                    rows.append(pr)
                elif op == "update":
                    with patch.dict(pr, title="edited"):
                        call(1, "recover", plan)
                elif op == "push":
                    doctor.unlink()  # 已有登记的回读不能依赖钩子仍然可用。
                    with patch.dict(ref, sha=BASE):
                        call(1, "recover", plan)
                else:
                    call(1, "recover", plan)
                    pr.update(state="closed", merged=True, merge_commit_sha=CANDIDATE)
                    main.update(sha=CANDIDATE)
                if op in ("create", "update"):
                    with patch.dict(main, sha=CANDIDATE), patch.dict(pr["base"], sha=CANDIDATE):
                        data[ROOT + f"/compare/{BASE}...{CANDIDATE}?per_page=1"] = dict(
                            status="ahead", base_commit=dict(sha=BASE), merge_base_commit=dict(sha=BASE))
                        result = json.loads(call(0, "recover", plan))
                        self.assertTrue(result["verified"] and result["recheck_base"])
                else:
                    self.assertTrue(json.loads(call(0, "recover", plan))["verified"])

    def test_pending_is_bound_to_attempt_and_target(self):
        import delivery_session as session
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            for operation in ("push", "create", "update", "merge"):
                plan = dict(operation=operation, pr=123, head=HEAD, branch="task/123",
                            repository=REPO, attempt="first")
                pending = session.intent_path(folder, plan)
                session.write_private(pending, dict(plan, attempt="second"))
                with self.assertRaises(ValueError):
                    session.cancel_unsent(folder, plan)
                self.assertTrue(pending.exists())
                session.cancel_unsent(folder, dict(plan, attempt="second"))
                self.assertFalse(pending.exists())

    def test_ready_queue_and_blocked_holder_timeout(self):
        import sys
        import time
        import delivery_session as session
        with tempfile.TemporaryDirectory() as tmp:
            folder = Path(tmp)
            subprocess.run(["git", "init", "-q", "--template=", tmp], check=True)
            code = """import sys, time
from pathlib import Path
from delivery_session import queued, run_acceptance
folder = Path(sys.argv[1]) / '.git'
with queued(folder, 10, int(sys.argv[2])) as fd:
    print('entered', flush=True)
    if sys.argv[3] == 'hold':
        import subprocess
        try:
            descendant = "import signal,time; signal.signal(signal.SIGTERM, signal.SIG_IGN); time.sleep(12)"
            parent = ("import subprocess, sys, time; subprocess.Popen([sys.executable, '-c', "
                      + repr(descendant) + "], close_fds=False); time.sleep(60)")
            run_acceptance([sys.executable, '-c', parent], folder, fd, 2)
        except subprocess.TimeoutExpired:
            sys.exit(42)
    else:
        with (folder / 'order').open('a') as out:
            out.write(sys.argv[3])
"""
            def start(rank, name):
                proc = subprocess.Popen([sys.executable, "-B", "-c", code, tmp, str(rank), name],
                                        cwd=Path(__file__).parent, stdout=subprocess.PIPE, text=True)
                self.addCleanup(proc.__exit__, None, None, None)
                return proc
            holder = start(1, "hold")
            self.assertEqual(holder.stdout.readline(), "entered\n")
            slow = start(1, "b")
            for _ in range(100):
                if list((folder / ".git").glob("waiting-*")):
                    break
                time.sleep(.01)
            ready = start(0, "a")
            self.assertEqual(holder.wait(timeout=10), 42)
            self.assertEqual(ready.wait(timeout=10), 0)
            self.assertEqual(slow.wait(timeout=10), 0)
            self.assertEqual((folder / ".git/order").read_text(), "ab")

    def test_targeted_command_reuses_only_disjoint_docs_on_same_inputs(self):
        import shutil
        import sys
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            repo = root / "repo"
            scripts = repo / "scripts"
            scripts.mkdir(parents=True)
            env = dict(PATH=os.environ["PATH"], HOME=tmp, GIT_CONFIG_NOSYSTEM="1", GIT_ALLOW_PROTOCOL="")
            def git(*args):
                return subprocess.check_output(["git", "-c", "user.name=Test", "-c",
                        "user.email=test@example.org", *args], cwd=repo, env=env, text=True).strip()
            git("init", "--template=", "-q", "-b", "main")
            for name in ("delivery_session", "delivery_check", "delivery_stats", "issue_check",
                         "resource_worktrees", "run_python_suite", "runner_docs"):
                shutil.copy(Path(__file__).with_name(name + ".py"), scripts)
            (scripts / "test_task_pr.py").write_text(
                "import unittest, os\nfrom pathlib import Path\nclass Example(unittest.TestCase):\n"
                " def test_run(self):\n  with (Path.home() / 'runs').open('a') as f: f.write('x')\n")
            git("add", ".")
            git("commit", "-qm", "initial")
            old = git("rev-parse", "HEAD")
            git("update-ref", "refs/remotes/origin/main", old)
            def execute(base):
                return subprocess.check_output([sys.executable, "-I", "-B", "scripts/delivery_session.py",
                        "targeted", "--main", base, "test_task_pr"], cwd=repo, env=env, text=True, stderr=subprocess.PIPE)
            execute(old)
            (repo / "README.md").write_text("documentation")
            git("add", "README.md")
            git("commit", "-qm", "documentation")
            new = git("rev-parse", "HEAD")
            git("update-ref", "refs/remotes/origin/main", new)
            git("switch", "--quiet", "--detach", old)
            self.assertIn('"reused": true', execute(new))
            self.assertEqual((root / "runs").read_text(), "x")
            target = scripts / "test_task_pr.py"
            original = target.read_text()
            target.write_text(original + "  self.fail()\n")
            with self.assertRaises(subprocess.CalledProcessError):
                execute(new)
            target.write_text(original)
            self.assertIn('"reused": false', execute(new))
            git("update-ref", "refs/remotes/origin/main", old)
            execute(old)
            git("update-ref", "refs/remotes/origin/main", new)
            env["LANG"] = "C"
            execute(new)
            self.assertEqual((root / "runs").read_text(), "xxxxx")


if __name__ == "__main__":
    unittest.main()
