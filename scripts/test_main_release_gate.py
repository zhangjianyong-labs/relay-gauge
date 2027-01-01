"""main 发布门禁的阶段策略和候选选择测试。"""

import base64
from hashlib import sha256
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import main_release_gate as gate
from task_evidence import Identity


REPO = "example/project"
HEAD, BASE, CANDIDATE = "a" * 40, "b" * 40, "c" * 40


def event(branch="task/42"):
    return dict(repository=dict(full_name=REPO), number=42, pull_request=dict(draft=False, title="任务", body="Refs #42",
        head=dict(repo=dict(full_name=REPO), ref=branch, sha=HEAD),
        base=dict(repo=dict(full_name=REPO), ref="main", sha=BASE)))


def current_pr():
    value = event()["pull_request"]
    return dict(number=42, draft=False, state="open", merge_commit_sha=CANDIDATE, title=value["title"], body=value["body"],
                body_html="<p>Refs #42</p>", head=value["head"], base=value["base"])


def run(number):
    return dict(id=number, run_attempt=1, display_title=f"Task CI pull_request {CANDIDATE} candidate",
                event="pull_request", head_branch="task/42",
                head_sha=HEAD, path=gate.task_ci.WORKFLOW, status="completed", conclusion="success",
                repository=dict(full_name=REPO), head_repository=dict(full_name=REPO),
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

    def task_api(self, *, candidate=CANDIDATE, first=None, final=None, final_pr=None, omit=None):
        rows = [run(101), run(102)]
        lists = iter((rows if first is None else first, rows if final is None else final))
        pulls = iter((current_pr(), current_pr() if final_pr is None else final_pr))
        identity = Identity(REPO, 42, "task/42", "main", HEAD, BASE, candidate,
                            "task", "pull_request", gate.task_ci.WORKFLOW, 102, 1)
        jobs = [dict(id=i, run_id=102, run_attempt=1, head_branch="task/42", head_sha=HEAD,
                     name=name, status="completed", conclusion="success",
                     url=f"https://api.github.com/repos/{REPO}/actions/jobs/{i}")
                for i, name in enumerate(gate.task_ci.REQUIRED_JOBS +
                         tuple(f"Python delivery shard ({i})" for i in range(12)) +
                         tuple(f"Task regression shard ({key})" for key in (
                             "quick", "accept", "traffic", *(f"full-{i}" for i in range(5)),
                             *(f"race-{i}" for i in range(5)))), 1) if name != omit]
        jobs[0]["steps"] = [dict(name=gate.task_ci.marker(identity), status="completed", conclusion="success")]
        jobs[0]["steps"].append(dict(name=gate.scope_marker([42]), status="completed", conclusion="success"))
        root = f"repos/{REPO}"
        attempt = f"{root}/actions/runs/102/attempts/1"
        endpoint = f"{root}/actions/workflows/task-ci.yml/runs?branch=task/42&event=pull_request&per_page=100"
        self.calls = []

        def get(path, *args):
            self.calls.append(path)
            if path == f"{root}/pulls/42":
                return next(pulls)
            if path == f"{gate.delivery_check.ROOT}/branches/main":
                return dict(name="main", commit=dict(sha=BASE))
            if path == endpoint:
                self.assertEqual(args, ("--paginate", "--slurp"))
                batch = next(lists)
                return [dict(total_count=len(batch), workflow_runs=batch)]
            if path == attempt:
                return run(102)
            if path == f"{attempt}/jobs?per_page=100":
                return [dict(total_count=len(jobs), jobs=jobs)]
            self.fail(f"unexpected API request: {path}")

        return get

    def test_task_gate_uses_latest_exact_head_base_run_and_attempt(self):
        gate.verify_task(event(), REPO, get=self.task_api())
        self.assertEqual(self.calls.count(f"repos/{REPO}/pulls/42"), 2)
        self.assertEqual(sum("/actions/workflows/" in path for path in self.calls), 2)

    def test_edited_event_reuses_only_a_trusted_task_workflow(self):
        edited = dict(event(), action="edited", changes={"title": {"from": "旧标题"}})
        workflow = gate.task_ci.WORKFLOW
        for contents in (b"changed", Path(workflow).read_bytes()):
            request = self.task_api()
            received = []

            def get(path, *options):
                if path == f"repos/{REPO}/contents/{workflow}?ref={CANDIDATE}":
                    received.append(path)
                    return dict(type="file", path=workflow, encoding="base64",
                                content=base64.b64encode(contents).decode())
                return request(path, *options)

            if contents == b"changed":
                with self.assertRaisesRegex(ValueError, "可信任务工作流"):
                    gate.verify_task(edited, REPO, get=get)
            else:
                self.assertEqual(gate.verify_task(edited, REPO, get=get).run_id, 102)
            self.assertEqual(len(received), 1)
            self.assertEqual(sum("/jobs?" in path for path in self.calls), 1)

    def test_retarget_and_changed_base_require_full_retest(self):
        changed = dict(event(), action="edited", changes={"base": {"ref": {"from": "reg"}}})
        with self.assertRaisesRegex(ValueError, "完整重测"):
            gate.verify_task(changed, REPO, get=self.task_api())
        old = run(102)
        old["pull_requests"][0]["base"]["sha"] = "e" * 40
        with self.assertRaisesRegex(ValueError, "完整重测"):
            gate.verify_task(event(), REPO, get=self.task_api(first=[old]))
        with patch.object(gate.delivery_check, "branch_tip", return_value="e" * 40), self.assertRaisesRegex(
                ValueError, "主线基线已变化"):
            gate.verify_task(event(), REPO, get=self.task_api())

    def test_metadata_and_rendered_scope_must_be_stable(self):
        for change in (dict(title="更新"), dict(title=None), dict(body="Refs #42\n修改"),
                       dict(body_html="<p>Refs #42</p><p>Refs #43</p>")):
            with self.subTest(change=change), self.assertRaises(ValueError):
                gate.verify_task(event(), REPO, get=self.task_api(final_pr=dict(current_pr(), **change)))

    def test_conflicting_head_between_list_attempt_and_last_readback_is_rejected(self):
        other = dict(run(102), head_sha=CANDIDATE)
        with self.assertRaisesRegex(ValueError, "候选标记"):
            gate.verify_task(event(), REPO, get=self.task_api(first=[other]))
        with self.assertRaisesRegex(ValueError, "提交身份"):
            gate.verify_task(event(), REPO, get=self.task_api(final=[other]))

    def test_scope_step_must_be_unique_and_pass_in_the_same_attempt(self):
        for mode in ("missing", "duplicate", "skipped", "cross-round"):
            request = self.task_api()

            def get(path, *options):
                data = request(path, *options)
                if "/jobs?" in path:
                    jobs = data[0]["jobs"]
                    steps = jobs[0]["steps"]
                    if mode == "missing":
                        steps.pop()
                    elif mode == "duplicate":
                        steps.append(steps[-1])
                    elif mode == "skipped":
                        steps[-1]["conclusion"] = "skipped"
                    else:
                        jobs[-1]["run_attempt"] = 2
                return data

            with self.subTest(mode=mode), self.assertRaisesRegex(ValueError, "完整重测"):
                gate.verify_task(event(), REPO, get=get)

    def test_newer_identity_conflict_cannot_hide_behind_older_success(self):
        conflict = dict(run(102), head_sha="e" * 40, pull_requests=[])
        with self.assertRaisesRegex(ValueError, "身份冲突"):
            gate.verify_task(event(), REPO, get=self.task_api(first=[run(102), conflict]))

    def test_newer_failed_run_is_not_replaced_by_an_older_success(self):
        rows = [run(101), dict(run(102), conclusion="failure")]
        with self.assertRaisesRegex(ValueError, "未全部通过"):
            gate.verify_task(event(), REPO, get=self.task_api(first=rows))

    def test_newer_unidentified_run_blocks_fallback_to_success(self):
        for head in (HEAD, CANDIDATE):
            rows = [run(102), dict(run(105), head_sha=head, pull_requests=[], conclusion="failure")]
            with self.assertRaisesRegex(ValueError, "最新任务"):
                gate.verify_task(event(), REPO, get=self.task_api(first=rows))

    def test_job_marker_cannot_supply_the_expected_merge_candidate(self):
        with self.assertRaisesRegex(ValueError, "未全部通过"):
            gate.verify_task(event(), REPO, get=self.task_api(candidate="d" * 40))

    def test_candidate_must_be_known_and_stable(self):
        for sha in (None, "0" * 40, "d" * 40, HEAD):
            with self.subTest(sha=sha), self.assertRaisesRegex(ValueError, "候选"):
                gate.verify_task(event(), REPO, get=self.task_api(final_pr=dict(current_pr(), merge_commit_sha=sha)))
        stale = event()
        stale["pull_request"]["merge_commit_sha"] = "d" * 40
        with self.assertRaisesRegex(ValueError, "候选"):
            gate.verify_task(stale, REPO, get=self.task_api())

    def test_final_recheck_rejects_new_runs_attempts_and_changed_conclusions(self):
        for rows in ([run(102), run(103)], [dict(run(102), run_attempt=2)],
                     [dict(run(102), conclusion="cancelled")], [run(101)], []):
            with self.subTest(rows=rows), self.assertRaisesRegex(ValueError, "复查"):
                gate.verify_task(event(), REPO, get=self.task_api(final=rows))

    def test_draft_cannot_authorize_merge_even_with_the_same_head(self):
        draft = event()
        draft["pull_request"]["draft"] = True
        with self.assertRaisesRegex(ValueError, "草稿"):
            gate.verify_task(draft, REPO, get=self.task_api())
        with self.assertRaisesRegex(ValueError, "变化"):
            gate.verify_task(event(), REPO, get=self.task_api(final_pr=dict(current_pr(), draft=True)))
        wrong = dict(run(102), display_title=f"Task CI pull_request {HEAD} candidate")
        with self.assertRaisesRegex(ValueError, "合并候选不符"):
            gate.verify_task(event(), REPO, get=self.task_api(first=[run(101), wrong]))
        for title in ("", f"Task CI pull_request {CANDIDATE}", f"Task CI pull_request {CANDIDATE} draft"):
            stale = dict(run(102), display_title=title)
            now = [0]
            with self.subTest(title=title), patch.object(gate.time, "monotonic", side_effect=lambda: now[0]), \
                    self.assertRaisesRegex(ValueError, "超时"):
                gate.verify_task(event(), REPO, get=self.task_api(first=[run(101), stale]),
                                 sleep=lambda seconds: now.__setitem__(0, seconds), timeout=1)
            self.assertFalse(any("/attempts/" in path for path in self.calls))

    def test_candidate_requires_all_shards_even_when_summaries_pass(self):
        for name in ("Python delivery shard (11)", "Task regression shard (accept)",
                     "Task regression shard (race-4)", "Task regression shard (full-0)"):
            with self.subTest(name=name), self.assertRaisesRegex(ValueError, "未全部通过"):
                gate.verify_task(event(), REPO, get=self.task_api(omit=name))

    def test_task_polling_keeps_short_intervals_in_the_first_thirty_seconds(self):
        now = [0]
        waits = []
        final = self.task_api()
        pending = dict(run(102), status="in_progress", conclusion=None)

        def get(path, *args):
            if now[0] < 42:
                if path.endswith("/pulls/42"):
                    return current_pr()
                if "/actions/workflows/" in path:
                    return [dict(total_count=1, workflow_runs=[pending])]
            return final(path, *args)

        def sleep(seconds):
            waits.append(seconds)
            now[0] += seconds

        with patch.object(gate.time, "monotonic", side_effect=lambda: now[0]):
            gate.verify_task(event(), REPO, get=get, sleep=sleep)
        self.assertEqual(waits, [2] * 15 + [6, 6])

    def test_pending_run_cannot_extend_the_nine_minute_deadline(self):
        now = [0]
        pending = dict(run(102), status="queued", conclusion=None)
        get = self.task_api(first=[pending])

        def sleep(seconds):
            self.assertEqual(seconds, 2)
            now[0] = 9 * 60

        with patch.object(gate.time, "monotonic", side_effect=lambda: now[0]), self.assertRaisesRegex(ValueError, "超时"):
            gate.verify_task(event(), REPO, get=get, sleep=sleep)

    def test_only_known_pending_task_can_emit_timeout_evidence_on_the_trusted_gate(self):
        now = [0]
        pending = dict(run(102), status="in_progress", conclusion=None)

        def wait(seconds):
            now[0] += seconds

        def get(path, *options):
            if path.endswith("/pulls/42"):
                return current_pr()
            return [dict(total_count=1, workflow_runs=[pending])]

        with tempfile.TemporaryDirectory() as root, patch.object(gate.time, "monotonic", side_effect=lambda: now[0]):
            path = Path(root) / "output"
            with self.assertRaisesRegex(ValueError, "超时"):
                gate.verify(event(), "task", REPO, get=get, output=path, sleep=wait)
            self.assertEqual(now[0], 540)
            self.assertRegex(path.read_text(), r"^timeout=wait-v2 102/1 [a-f0-9]{64}\n$")
        workflow = Path(".github/workflows/main-source-branch.yml").read_text()
        self.assertIn("Wait expired ${{ steps.source.outputs.timeout }}", workflow)
        self.assertIn("failure() && steps.source.outputs.timeout != ''", workflow)
        self.assertNotIn(": write", workflow)
        self.assertIn("ref: ${{ github.event.merge_group.base_sha || github.event.pull_request.base.sha }}", workflow)

    def test_timeout_proof_excludes_unavailable_drifting_and_terminal_tasks(self):
        queued = dict(run(102), status="queued", conclusion=None)
        for mode in ("missing", "api", "restart", "failure", "cancelled"):
            now = [0]

            def get(path, *options):
                if path.endswith("/pulls/42"):
                    return current_pr()
                if mode == "api":
                    now[0] = 540
                batch = [queued]
                if mode == "missing":
                    batch = []
                if mode == "restart" and now[0]:
                    batch = [dict(queued, run_attempt=2)]
                if mode in ("failure", "cancelled"):
                    batch = [dict(run(102), conclusion=mode)]
                return [dict(total_count=len(batch), workflow_runs=batch)]

            with self.subTest(mode=mode), tempfile.TemporaryDirectory() as root, \
                    patch.object(gate.time, "monotonic", side_effect=lambda: now[0]):
                path = Path(root) / "output"
                with self.assertRaises(ValueError):
                    gate.verify(event(), "task", REPO, get=get, output=path,
                                sleep=lambda wait: now.__setitem__(0, now[0] + wait))
                self.assertFalse(path.exists())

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
            self.assertEqual(exact.call_count, 2)
            self.assertEqual(exact.call_args.args[1], HEAD)
            self.assertEqual(required.call_args.kwargs["strict"], True)
            self.assertEqual(required.call_args.args[1], "actions/runs/201/attempts/1")
            self.assertEqual(set(selected), set(gate.delivery_check.REQUIRED))
            exact.side_effect = [snapshot, dict(snapshot, run_attempt=2)]
            with patch.object(gate.delivery_check, "run_path", side_effect=["attempts/1", "attempts/2"]):
                with self.assertRaisesRegex(ValueError, "复查"):
                    gate.verify_reg(legacy, REPO, get=get)

        with patch.object(gate.delivery_check, "branch_tip", return_value=HEAD), \
                patch.object(gate.delivery_check, "contains_merge", return_value=True), \
                patch.object(gate.delivery_check, "exact_run", return_value=snapshot), \
                patch.object(gate.delivery_check, "run_path", return_value="actions/runs/201/attempts/1"), \
                patch.object(gate.delivery_check, "required_jobs", return_value=selected), \
                patch.object(gate.delivery_check, "verified_outcome", side_effect=["success", "failure", "success", "success"]):
            with self.assertRaisesRegex(ValueError, "未全部通过"):
                gate.verify_reg(legacy, REPO, get=get, sleep=lambda _: self.fail("unexpected wait"))



class QueueTests(unittest.TestCase):
    branch = "gh-readonly-queue/main/pr-42-abc"

    def setUp(self):
        self.group = dict(base_ref="refs/heads/main", head_ref="refs/heads/" + self.branch,
                          head_sha=CANDIDATE, base_sha=BASE)
        import check_pr_body
        self.pr = current_pr()
        self.pr["body"] = check_pr_body.prefix([42], BASE, HEAD, None) + "说明"
        self.pr["merge_commit_sha"] = "f" * 40
        self.commit = dict(sha=CANDIDATE, parents=[dict(sha=BASE), dict(sha=HEAD)])
        self.row = dict(run(102), event="merge_group", head_branch=self.branch, head_sha=CANDIDATE,
                        display_title=f"Task CI merge_group {CANDIDATE} candidate", pull_requests=[])
        self.jobs = [dict(id=i, run_id=102, run_attempt=1, head_branch=self.branch, head_sha=CANDIDATE,
                          name=name, status="completed", conclusion="success",
                          url=f"https://api.github.com/repos/{REPO}/actions/jobs/{i}")
                     for i, name in enumerate(gate.task_ci.candidate_jobs(), 1)]
        identity = Identity(REPO, 42, "task/42", "main", HEAD, BASE, CANDIDATE,
                            "task", "merge_group", gate.task_ci.WORKFLOW, 102, 1)
        self.jobs[0]["steps"] = [dict(name=name, status="completed", conclusion="success")
                                 for name in (gate.task_ci.marker(identity), gate.scope_marker([42]))]
        self.workflow = Path(gate.task_ci.WORKFLOW).read_bytes()
        self.tip = CANDIDATE
        self.reads = 0

    def get(self, path, *args):
        root = f"repos/{REPO}"
        if path == root + "/pulls/42":
            return self.pr
        if path == root + f"/contents/{gate.task_ci.WORKFLOW}?ref={CANDIDATE}":
            return dict(type="file", path=gate.task_ci.WORKFLOW, encoding="base64",
                        content=base64.b64encode(self.workflow).decode())
        if path == root + "/git/ref/heads/" + self.branch:
            return dict(ref=self.group["head_ref"], object=dict(type="commit", sha=self.tip))
        if path == root + "/git/commits/" + CANDIDATE:
            return self.commit
        if path == root + "/branches/main":
            return dict(name="main", commit=dict(sha=BASE))
        if path == root + f"/actions/workflows/task-ci.yml/runs?event=merge_group&head_sha={CANDIDATE}&per_page=100":
            self.reads += 1
            return [dict(total_count=1, workflow_runs=[self.row.copy()])]
        if path == root + "/actions/runs/102/attempts/1":
            return self.row.copy()
        if path == root + "/actions/runs/102/attempts/1/jobs?per_page=100":
            return [dict(total_count=len(self.jobs), jobs=self.jobs)]
        self.fail(path)

    def verify(self):
        payload = dict(action="checks_requested", repository=dict(full_name=REPO), merge_group=self.group)
        return gate.verify(payload, "task-only", REPO, get=self.get, sleep=lambda _: self.fail("unexpected wait"))

    def test_queue_checks_the_actual_group_not_the_pr_merge_sha(self):
        self.assertEqual(self.verify(), "passed")
        self.assertEqual(self.reads, 2)
        workflow = Path(".github/workflows/main-source-branch.yml").read_text()
        self.assertIn("  merge_group:\n    types: [checks_requested]", workflow)
        self.assertIn("github.event.merge_group.base_sha", workflow)
        self.assertIn("github.event.merge_group.head_ref", workflow)
        self.assertNotIn(": write", workflow)

    def test_wrong_source_stale_ref_or_incomplete_round_blocks(self):
        for obj, change in [(self.row, dict(event="pull_request")),
                            (self.row, dict(pull_requests=[dict(number=43)])), (self.row, dict(head_sha=HEAD)),
                            (self.pr, dict(draft=True)), (self.pr, dict(body="Refs #43")),
                            (self.pr["head"], dict(repo=dict(full_name="other/project"))),
                            (self.commit["parents"][1], dict(sha="e" * 40)),
                            (self.group, dict(base_ref="refs/heads/reg")),
                            (self.jobs[-1], dict(run_attempt=2)), (self.jobs[-1], dict(conclusion="skipped")),
                            (self.jobs[0]["steps"][1], dict(name=gate.scope_marker([43])))]:
            with self.subTest(change=change), patch.dict(obj, change), self.assertRaises(ValueError):
                self.verify()
        with patch.object(self, "workflow", b"changed"), self.assertRaises(ValueError):
            self.verify()
        self.tip = BASE
        with self.assertRaises(ValueError):
            self.verify()
        self.tip = CANDIDATE
        self.jobs.pop()
        with self.assertRaises(ValueError):
            self.verify()

    def test_authorized_queue_upgrade_requires_removing_the_grant(self):
        old = self.workflow
        self.workflow = b"reviewed version"
        grant = dict(repository=REPO, task="task/42", current=sha256(old).hexdigest(),
                     target=sha256(self.workflow).hexdigest(), expires="2030-01-01T00:00:00Z")
        self.commit["tree"] = dict(sha="d" * 40)
        tree = dict(sha="d" * 40, truncated=False, tree=[
            dict(path=gate.task_ci.WORKFLOW, mode="100644", type="blob")])
        original = self.get

        def get(path, *args):
            if path == f"repos/{REPO}/git/trees/{'d' * 40}?recursive=1":
                return tree
            return original(path, *args)

        self.get = get
        with tempfile.TemporaryDirectory() as tmp, patch.object(gate, "UPGRADE", Path(tmp) / "grant"), \
                patch("time.time", return_value=1893455999):
            gate.UPGRADE.write_text(json.dumps(grant, indent=2) + "\n")
            self.assertEqual(self.verify(), "passed")
            with patch("time.time", side_effect=[1893455999, 1893456000]), self.assertRaisesRegex(ValueError, "过期"):
                self.verify()
            for change in (dict(repository="other/project"), dict(task="task/43"), dict(current=grant["target"]),
                           dict(target=grant["current"]), dict(expires="2029-12-31T23:59:59Z"),
                           dict(expires="2030-1-1T0:0:0Z"), dict(extra="x")):
                gate.UPGRADE.write_text(json.dumps(dict(grant, **change), indent=2) + "\n")
                with self.subTest(change=change), self.assertRaises(ValueError):
                    self.verify()
            gate.UPGRADE.write_text(json.dumps(grant, indent=2) + "\n")
            for obj, change in ((tree, dict(truncated=True)), (tree, dict(sha=BASE)),
                                (tree["tree"][0], dict(mode="120000")), (self.jobs[-1], dict(conclusion="failure"))):
                with patch.dict(obj, change), self.assertRaises(ValueError):
                    self.verify()
            with patch.object(self, "workflow", self.workflow + b" "), self.assertRaises(ValueError):
                self.verify()
            gate.UPGRADE.unlink()
            with self.assertRaises(ValueError):
                self.verify()
            with patch.object(self, "workflow", old):
                self.assertEqual(self.verify(), "passed")
            gate.UPGRADE.write_text(json.dumps(grant, indent=2) + "\n")
            tree["tree"].append(dict(path=".github/task-ci-upgrade.json", type="blob", mode="100644"))
            with self.assertRaises(ValueError):
                self.verify()

    def test_targeted_drift_requires_disjoint_plain_documents_and_unique_record(self):
        import check_pr_body as body
        old = "e" * 40
        targeted = body.prefix([42], old, HEAD, None) + "说明"
        self.pr["body"] = targeted
        raw = ":100644 100644 aaaa bbbb M\0README.md\0"
        with patch("runner_evidence.git", side_effect=[old, old, raw, "go.mod\0"] * 2):
            self.assertEqual(self.verify(), "passed")
        for data in ([old, old, raw, "README.md\0"], [old, old, raw.replace("100644", "100755"), "x\0"],
                     [BASE, old], [old, old, raw.replace("README.md", "go.mod"), "x\0"]):
            with self.subTest(data=data), patch("runner_evidence.git", side_effect=data), self.assertRaises(ValueError):
                self.verify()
        example = "\n```\n" + body.versions(old, HEAD) + "\n" + body.TARGETED + "\n```"
        self.pr["body"] = targeted.replace(body.TARGETED, body.COMMAND) + example
        with self.assertRaisesRegex(ValueError, "正式验收"):
            self.verify()

    def test_lagging_pr_base_must_match_proven_targeted_baseline(self):
        import check_pr_body as body
        old = "e" * 40
        self.pr["base"]["sha"] = old
        self.row["pull_requests"] = run(102)["pull_requests"]
        self.row["pull_requests"][0]["base"]["sha"] = old
        self.pr["body"] = body.prefix([42], old, HEAD, None) + "说明"
        raw = ":100644 100644 aaaa bbbb M\0README.md\0"
        with patch("runner_evidence.git", side_effect=[old, old, raw, "go.mod\0"] * 2):
            self.assertEqual(self.verify(), "passed")
        with patch("runner_evidence.git", side_effect=[old, old, raw, "README.md\0"]), self.assertRaises(ValueError):
            self.verify()
        with patch.dict(self.pr["base"], sha="d" * 40), self.assertRaises(ValueError):
            self.verify()
        with patch.dict(self.row["pull_requests"][0]["base"], sha="d" * 40), \
                patch("runner_evidence.git", side_effect=[old, old, raw, "go.mod\0"]), self.assertRaises(ValueError):
            self.verify()
        original = self.get

        def refreshed(path, *args):
            result = original(path, *args)
            if result is self.pr and self.reads:
                return dict(result, base=dict(result["base"], sha=BASE))
            return result

        self.reads = 0
        with patch.object(self, "get", refreshed), \
                patch("runner_evidence.git", side_effect=[old, old, raw, "go.mod\0"] * 2):
            self.assertEqual(self.verify(), "passed")
        self.pr["body"] = self.pr["body"].replace(body.TARGETED, body.COMMAND)
        with self.assertRaisesRegex(ValueError, "正式验收"):
            self.verify()

    def test_new_attempt_during_final_check_blocks(self):
        original = self.get
        def changed(path, *args):
            if self.reads and "/workflows/" in path:
                self.row["run_attempt"] += 1
            return original(path, *args)
        self.get = changed
        with self.assertRaises(ValueError):
            self.verify()


if __name__ == "__main__":
    unittest.main()
