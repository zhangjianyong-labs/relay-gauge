"""通过隔离的 gh 和合成 REST 数据验证联合交付与独立 CI 报告。"""

import base64
import json
import os
import re
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from unittest.mock import patch


sys.path.insert(0, str(Path(__file__).resolve().parent))
from gh_fixture import GitHubFixture
import delivery_batch as batch

SCRIPT = Path(__file__).resolve().with_name("delivery_check.py")
ROOT = "repos/{owner}/{repo}"
REPO = "example/project"
MERGE = "a" * 40
HEAD = "b" * 40
RUNS = ROOT + "/actions/workflows/ci.yml/runs?branch=reg&event=push"
EXACT = RUNS + f"&head_sha={MERGE}&per_page=100"
SINCE_MERGE = RUNS + "&created=%3E%3D2026-01-01T00%3A00%3A00Z&per_page=100"
JOBS = ROOT + "/actions/runs/81/attempts/2/jobs?per_page=100"
NAMES = ["Security checks", "Quick checks", "Full suite with isolated MySQL",
         "Browser acceptance with isolated MySQL"]


def runs(*items):
    return [{"total_count": len(items), "workflow_runs": list(items)}]


def issue(number):
    return {"number": number, "comments": 1, "repository_url": f"https://api.github.com/repos/{REPO}",
            "state": "closed", "state_reason": "completed",
            "body_html": '<li><input type="checkbox" checked>验收</li>'}


def comment(number):
    return {"id": number + 100, "author_association": "OWNER",
            "body": f"改动：实现工单清单核对。\n合并提交 https://github.com/{REPO}/commit/{MERGE}\n验证：隔离回归测试通过。",
            "issue_url": f"https://api.github.com/repos/{REPO}/issues/{number}",
            "body_html": f'<p>改动：实现工单清单核对。</p><p>合并提交 <a href="https://github.com/{REPO}/commit/{MERGE}">链接</a></p>'
                         '<p>验证：隔离回归测试通过。</p>'}


class BatchTests(unittest.TestCase):
    def test_repair_must_contain_prior_merge_and_show_its_red_run(self):
        run = dict(id=81, run_attempt=2, path='.github/workflows/ci.yml', event='push', head_branch='reg',
                   head_sha=HEAD, repository=dict(full_name=REPO), status='completed', conclusion='failure')
        with patch.object(batch, 'pr_info', return_value=({}, HEAD)), patch.object(batch.audit, 'exact_run', return_value=run), \
                patch.object(batch.audit, 'contains_merge', side_effect=[False, True]):
            with self.assertRaises(batch.VerificationError):
                batch.history_note(6, REPO, MERGE)
            note = batch.history_note(6, REPO, MERGE)
            self.assertIn('failure', note)
            self.assertIn('/attempts/2', note)

    def test_native_dependencies_precede_parent_and_cycles_block(self):
        graph = {1: [], 2: [4], 3: [2], 4: []}
        self.assertEqual(batch.order(1, graph), [4, 2, 3, 1])
        self.assertEqual(graph[1], [])
        for invalid in ({1: [], 2: [1]}, {1: [], 2: [3], 3: [2]}):
            with self.assertRaises(batch.VerificationError):
                batch.order(1, invalid)

    def test_only_explicit_task_lines_can_change(self):
        body = '说明\r\n- [x] 原项\r\n- [ ] 新项\r\n'
        self.assertEqual(batch.checked_body(body, [3]), body.replace('[ ]', '[x]'))
        for lines in ([], [1], [2], [3, 3], [4], [True]):
            with self.assertRaises(batch.VerificationError):
                batch.checked_body(body, lines)
        with self.assertRaises(batch.VerificationError):
            batch.checked_body('```\n- [ ] 样例\n```', [2])

    def test_no_manual_decision_inferred_from_ci(self):
        item = batch.parse_issue(dict(issue(2), body_html='<p>人工验收</p>'))
        data = dict(summary='增加用例', verification='隔离测试通过', manual='', commits=[])
        with self.assertRaises(batch.VerificationError):
            batch.draft(item, data, MERGE, {MERGE}, '')
        with self.assertRaises(batch.VerificationError):
            batch.draft(item, dict(data, verification='隔离测试通过，人工验收已通过'), MERGE, {MERGE}, '')
        data['manual'] = '通过：已按计划人工复核'
        text = batch.draft(item, data, MERGE, {MERGE}, '')
        self.assertIn('人工验收：已通过', text)
        self.assertIn('/commit/' + MERGE, text)
        self.assertIn('人工验收：不适用', batch.draft(item, dict(data, manual='不适用：纯脚本'), MERGE, {MERGE}, ''))
        for change in (dict(verification='预计测试通过'), dict(verification='见附件'), dict(commits=[HEAD]), dict(manual='通过')):
            with self.assertRaises(batch.VerificationError):
                batch.draft(item, dict(data, **change), MERGE, {MERGE}, '')


class DeliveryBase(GitHubFixture):
    def setUp(self):
        super().setUp()
        self.workflow = self.root / "frozen-ci.yml"
        self.workflow.write_text("  full:\n      - name: Run full suite\n      - name: Verify race (required)\n")
        git = self.root / "git"
        git.write_text(f"""#!/bin/bash
[[ "$*" == "--no-replace-objects cat-file blob {MERGE}:.github/workflows/ci.yml" ]] || exit 1
printf '%s\\n' "$(<frozen-ci.yml)"
""")
        git.chmod(0o700)
        self.pr = dict(number=325, base=dict(repo=dict(full_name=REPO), ref='reg'),
                       merged_at='2026-01-01T00:00:00Z', head=dict(sha=HEAD), body_html='<p>Refs #320</p>',
                       state='closed', merged=True, draft=False, merge_commit_sha=MERGE, commits=1)
        self.run_info = dict(id=81, run_attempt=2, repository=dict(full_name=REPO), event='push',
                             head_branch='reg', head_sha=MERGE, path='.github/workflows/ci.yml',
                             status='completed', conclusion='success')
        self.jobs = [dict(id=i, name=name, head_sha=MERGE, run_id=81, run_attempt=2,
                          head_branch='reg', status='completed', conclusion='success')
                     for i, name in enumerate(NAMES, 1)]
        self.jobs[2]["steps"] = [
            dict(name="Run full race suite", status="completed", conclusion="success"),
            dict(name="Verify race (required)", status="completed", conclusion="success"),
        ]
        self.data = {ROOT: {'full_name': REPO}, ROOT + '/pulls/325': self.pr,
                     ROOT + '/branches/reg': {'name': 'reg', 'commit': {'sha': MERGE}},
                     EXACT: runs(self.run_info), JOBS: [dict(total_count=4, jobs=self.jobs)]}

    def task_push(self):
        path = ".github/workflows/task-ci.yml"
        self.pr["base"]["ref"] = "main"
        self.pr["head"].update(ref="task/322", repo=dict(full_name=REPO))
        self.data[ROOT + "/branches/main"] = dict(name="main", commit=dict(sha=MERGE))
        self.run_info.update(path=path, head_branch="main", head_repository=dict(self.run_info["repository"]))
        self.run_info.setdefault("workflow_id", 32)
        self.run_info.setdefault("created_at", "2026-01-01T00:00:00Z")
        exact = EXACT.replace("ci.yml", "task-ci.yml").replace("branch=reg", "branch=main")
        self.data[exact] = runs(self.run_info)
        self.data[ROOT + "/actions/runs/81/attempts/1"] = dict(self.run_info, run_attempt=1, conclusion="cancelled")
        names = ("Task identity", "Task security", "Task delivery", "Task regression")
        for job, name in zip(self.jobs, names):
            job.update(head_branch="main", name=name)
        self.jobs[0].update(url=f"https://api.github.com/repos/{REPO}/actions/jobs/1",
                            steps=[dict(name=f"task-v1 325 task/322 {HEAD} {'c' * 40} {MERGE} 81 2",
                                        status="completed", conclusion="success")])
        self.data[f"repos/{REPO}/contents/{path}?ref={MERGE}"] = dict(
            type="file", path=path, encoding="base64",
            content=base64.b64encode((SCRIPT.parents[1] / path).read_bytes()).decode())
        return exact

    def batch_workspace(self):
        scripts = self.root / 'scripts'
        scripts.mkdir()
        subprocess.run(['git', 'init', '-q'], cwd=self.root, check=True)
        for name in ('issue_check', 'delivery_stats', 'delivery_check', 'delivery_graph', 'delivery_decisions',
                     'delivery_history', 'delivery_review', 'delivery_batch'):
            shutil.copy(Path(__file__).with_name(name + '.py'), scripts)
        scanner = scripts / 'check-sensitive.sh'
        scanner.write_text(f'#!{sys.executable} -I\nimport sys\nassert sys.argv[1] == "snapshot"\nprint("private-scan")\n')
        scanner.chmod(0o700)
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.plan = Path(folder.name) / 'plan.json'
        self.script = scripts / 'delivery_batch.py'
        self.pr["base"]["sha"] = "c" * 40
        self.pr["head"].update(ref="task/320", repo=dict(full_name=REPO))


class DeliveryTests(DeliveryBase):
    def setUp(self):
        super().setUp()
        self.parent = dict(issue(320), sub_issues_summary={"total": 1})
        self.child = issue(322)
        self.pr["body_html"] = "<p>Refs #320 · Refs #322</p>"
        self.data[ROOT + "/issues/320"] = self.parent
        self.data[ROOT + "/issues/320/sub_issues?per_page=100"] = [[self.child]]
        self.data[SINCE_MERGE] = self.data[EXACT]
        self.data[ROOT + "/pulls/325/commits?per_page=100"] = [[{"sha": HEAD}]]
        self.comments = {number: comment(number) for number in (320, 322)}
        for number, record in self.comments.items():
            self.data[f"{ROOT}/issues/{number}/comments?per_page=100"] = [[record]]

    def check(self, expected, phase="before", *options):
        return self.run_check(expected, self.prepare_gh(self.data), SCRIPT, "320", "325", "--phase", phase, *options)

    def ci(self, expected, *options):
        return self.independent(expected, "--ci-only", "--pr", "325", *options)

    def independent(self, expected, *options):
        data = {ROOT: {"full_name": REPO}, **{key: value for key, value in self.data.items()
                if "/issues/" not in key and "/commits?" not in key and key != SINCE_MERGE}}
        self.run_check(expected, self.prepare_gh(data), SCRIPT, *options, controlled_time=True)
        return json.loads(self.stdout) if "--json" in options else self.stdout

    def open_pr(self):
        self.pr.update(merged=False, state="open", mergeable=True, mergeable_state="clean",
                       merged_at=None, merge_commit_sha="c" * 40)
        self.pr["base"]["sha"] = MERGE
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = {
            "status": "ahead", "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}

    def pre_merge(self, expected, *options):
        return self.independent(expected, "--pre-merge", "--pr", "325", "--head-sha", HEAD,
                                "--base-sha", MERGE, "--json", *options)

    def test_fixed_gh_reads_match_mutable_fixture_and_preserve_fault_sequences(self):
        prefix = ["api", "-X", "GET", "-H", "Accept: application/vnd.github.full+json"]
        self.data[ROOT]["quoted"] = "it's a literal $(false)"
        self.data[EXACT] = {"sequence": ["network", self.data[EXACT]]}
        env = self.prepare_gh(self.data)
        for endpoint, options in ((ROOT, []), (JOBS, ["--include"])):
            original = self.root / "gh"
            original.chmod(0o600)
            fast = subprocess.check_output(["gh", *prefix, endpoint, *options], env=env)
            original.chmod(0o700)
            regular = subprocess.check_output([self.root / "gh", *prefix, endpoint, *options], env=env)
            self.assertEqual(fast, regular)
        args = ["gh", *prefix, EXACT, "--include"]
        self.assertNotEqual(subprocess.run(args, capture_output=True, env=env).returncode, 0)
        self.assertIn(b"HTTP/2.0 200 OK", subprocess.check_output(args, env=env))
        self.assertEqual(self.requests(), ["GET " + target for target in (ROOT, ROOT, JOBS, JOBS, EXACT, EXACT)])

    def test_batch_pr_info_does_not_require_independent_gate_options(self):
        with patch.object(batch, "read_api", return_value=self.pr):
            self.assertEqual(batch.pr_info(325, REPO), (self.pr, MERGE))
            self.open_pr()
            with self.assertRaises(batch.VerificationError):
                batch.pr_info(325, REPO)

    def test_baseline_without_pr_checks_only_the_pinned_tip(self):
        del self.data[ROOT + "/pulls/325"]
        report = self.independent(0, "--base-ci", "--base-sha", MERGE, "--json")
        self.assertEqual((report["base_sha"], report["pr"], report["result"]), (MERGE, None, "passed"))
        self.assertNotIn("merge_sha", report)
        self.assertIn("未核对 PR", self.independent(0, "--base-ci", "--base-sha", MERGE))

    def test_baseline_preview_can_pin_the_pr_before_formal_testing_without_authorizing_merge(self):
        self.open_pr()
        options = ("--base-ci", "--base-sha", MERGE, "--json")
        self.data[EXACT] = runs()
        self.assertEqual(self.independent(0, *options)["result"], "pending")
        options += ("--pr", "325", "--head-sha", HEAD)
        report = self.independent(0, *options)
        self.assertEqual((report["decision"], report["head_sha"]), ("baseline_checked", HEAD))
        self.pr.update(draft=True, mergeable_state="draft")
        self.assertEqual(self.independent(0, *options)["decision"], "baseline_checked")
        self.assertEqual(self.pre_merge(1)["decision"], "stop")
        self.pr["head"]["sha"] = "c" * 40
        self.assertEqual(self.independent(1, *options)["decision"], "stop")

    def push_repo(self):
        (self.root / "git").unlink()
        for command in ("git", "bash"):
            (self.root / command).symlink_to(shutil.which(command))
        (self.root / "python3").symlink_to(sys.executable)
        scripts = self.root / "scripts"
        scripts.mkdir()
        (scripts / "reg_push.py").symlink_to(SCRIPT.with_name("reg_push.py"))
        scanner = scripts / "check-sensitive.sh"
        scanner.write_text('#!/bin/bash\necho "$@" > scanned\n[[ ! -e reject ]]\n')
        scanner.chmod(0o755)
        self.push_env = dict(HOME=str(self.root), PATH=str(self.root), GIT_CONFIG_NOSYSTEM="1",
                             GIT_CONFIG_GLOBAL=os.devnull, RELAYGAUGE_RELEASE_PHASE="shadow")

        def git(*args):
            return subprocess.check_output(["git", *args], cwd=self.root, env=self.push_env, text=True).strip()

        git("init", "-q", "-b", "reg")
        git("remote", "add", "origin", "git@github.com:example/project.git")
        git("config", "user.name", "Fixture")
        git("config", "user.email", "fixture@example.com")
        path = self.root / ".github/workflows/ci.yml"
        path.parent.mkdir(parents=True)
        shutil.copy(self.workflow, path)
        git("add", ".github/workflows/ci.yml")
        git("commit", "-qm", "base")
        self.base = git("rev-parse", "HEAD")
        git("commit", "-qm", "candidate", "--allow-empty")
        self.head = git("rev-parse", "HEAD")
        self.git = git
        self.data = json.loads(json.dumps(self.data).replace(MERGE, self.base))
        self.data[ROOT] = {"full_name": REPO, "html_url": f"https://github.com/{REPO}"}
        del self.data[ROOT + "/pulls/325"]

    def push_check(self, expected=0, *options):
        return self.independent(expected, "--pre-push", "--base-sha", self.base, "--head-sha", self.head,
                                "--json", *options)

    def test_pre_push_checks_local_candidate_without_a_pr(self):
        self.push_repo()
        report = self.push_check()
        self.assertEqual((report["base_sha"], report["head_sha"], report["pr"], report["result"]),
                         (self.base, self.head, None, "passed"))
        self.git("commit", "-qm", "changed", "--allow-empty")
        self.assertEqual(self.push_check()["head_sha"], self.head)
        self.head = HEAD
        self.assertEqual(self.push_check(2)["result"], "unverified")
        self.git("checkout", "-q", "--orphan", "unrelated")
        self.git("commit", "-qm", "unrelated", "--allow-empty")
        self.head = self.git("rev-parse", "HEAD")
        self.assertIn("不包含", self.push_check(1)["reasons"][0])

    def test_push_candidate_shares_ci_deadline(self):
        report = batch.audit.CIReport(None, "reg", base_sha=MERGE, head_sha=HEAD)
        api = batch.audit.CIQuery(1)
        with patch.object(api, "remaining", side_effect=[0.5, TimeoutError]), patch.object(subprocess, "run") as run:
            with self.assertRaises(TimeoutError):
                batch.audit.check_push_candidate(report, api)
            self.assertEqual(run.call_args.kwargs["timeout"], 0.5)

    def push_hook(self, expected, updates, url="git@github.com:example/project.git", authorization=""):
        gh = self.root / "gh"
        gh.write_text('#!/bin/bash\ntest "$*" = "api repos/example/project/issues/comments/123" || exit 1\nexec /bin/cat approval\n')
        gh.chmod(0o755)
        env = self.push_env.copy()
        env["RELAYGAUGE_REG_EMERGENCY_COMMENT"] = authorization
        result = subprocess.run([SCRIPT.parents[1] / ".githooks/pre-push", "origin", url],
                                input=updates, cwd=self.root, env=env, capture_output=True, text=True, timeout=10)
        output = result.stdout + result.stderr
        self.assertEqual(result.stdout, "")
        self.assertFalse((self.root / "unexpected").exists(), output)
        self.assertNotIn("Traceback", output)
        self.assertNotIn("private-", output)
        self.assertEqual(result.returncode, expected, output)
        return output

    def test_push_hook_scans_actual_range_without_report_or_ci(self):
        self.push_repo()
        scanned = self.root / "scanned"
        other = f"HEAD {self.head} refs/heads/topic {self.base}\n"
        self.push_hook(0, other, url="private-remote")
        self.assertFalse(scanned.exists())
        for source in ("refs/heads/reg", "HEAD", self.head, self.head[:12]):
            update = f"{source} {self.head} refs/heads/reg {self.base}\n"
            approval = {"id": 123, "author_association": "OWNER",
                        "body": f"reg-emergency example/project {self.base} {self.head}\n故障恢复"}
            (self.root / "approval").write_text(json.dumps(approval))
            self.push_hook(0, other + update, "https://github.com/example/project", "123")
            self.assertEqual(scanned.read_text().strip(), f"range {self.base} {self.head}")
            scanned.unlink()
        (self.root / "reject").touch()
        self.push_hook(1, update, authorization="123")

    def test_push_hook_rejects_wrong_remote_and_unsafe_updates(self):
        self.push_repo()
        update = f"refs/heads/reg {self.head} refs/heads/reg {self.base}\n"
        self.push_hook(1, update, "https://github.com/other/project")
        self.push_hook(2, update, "private-remote")
        self.push_hook(2, update + update)
        self.push_hook(2, "invalid\n")
        self.push_hook(1, f"HEAD {self.base} refs/heads/reg {self.head}\n")
        self.push_hook(1, update.replace(self.base, "0" * 40))
        self.push_hook(1, update.replace(self.head, "0" * 40))
        self.assertFalse((self.root / "scanned").exists())

    def test_pre_push_waits_only_on_the_pinned_base(self):
        self.push_repo()
        exact = EXACT.replace(MERGE, self.base)
        self.data[exact] = {"sequence": [runs(), self.data[exact]]}
        self.assertEqual(self.push_check(1)["decision"], "stop")
        self.assertEqual(self.push_check(0, "--wait")["query_count"], 2)
        tip = ROOT + "/branches/reg"
        self.data[tip] = {"sequence": [self.data[tip], {"name": "reg", "commit": {"sha": HEAD}}]}
        self.assertIn("冻结基线", self.push_check(1, "--wait")["reasons"][0])

    def test_git_invokes_hook_for_reg_but_allows_other_refs(self):
        self.push_repo()
        self.push_env.update(GIT_ALLOW_PROTOCOL="file", PATH=str(self.root) + os.pathsep + os.defpath)
        self.git("init", "-q", "--bare", "remote.git")
        self.git("config", "core.hooksPath", str(SCRIPT.parents[1] / ".githooks"))
        self.git("push", "-q", "remote.git", "HEAD:refs/heads/topic")
        for source in ("HEAD", self.head):
            result = subprocess.run(["git", "push", "remote.git", f"{source}:refs/heads/reg"], cwd=self.root,
                                    env=self.push_env, capture_output=True, text=True, timeout=10)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("拒绝创建、删除 reg", result.stderr)
        self.assertEqual(self.git("ls-remote", "--heads", "remote.git"), self.head + "\trefs/heads/topic")

    def test_pre_merge_requires_frozen_open_pr_and_current_base_ancestor(self):
        self.open_pr()
        report = self.pre_merge(0)
        self.assertEqual((report["base_sha"], report["head_sha"], report["run_attempt"]), (MERGE, HEAD, 2))
        self.assertEqual(report["jobs"], dict.fromkeys(NAMES, "success"))
        self.assertNotIn("merge_sha", report)
        for change in (dict(draft=True), dict(state="closed", merged=True), dict(head={"sha": MERGE}),
                       dict(base=dict(self.pr["base"], ref="main")), dict(base=dict(self.pr["base"], sha=HEAD)),
                       dict(base=dict(self.pr["base"], repo={"full_name": "other/project"}))):
            self.data[ROOT + "/pulls/325"] = dict(self.pr, **change)
            self.assertEqual(self.pre_merge(1)["result"], "blocked")
        self.data[ROOT + "/pulls/325"] = dict(self.pr, head={})
        self.assertEqual(self.pre_merge(2)["result"], "unverified")
        self.data[ROOT + "/pulls/325"] = self.pr
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"].update(
            status="diverged", merge_base_commit={"sha": "d" * 40})
        self.assertIn("不包含", self.pre_merge(1)["reasons"][0])

    def test_pre_merge_requires_known_mergeability(self):
        self.open_pr()
        for state, mergeable, code in (("dirty", False, 1), ("blocked", True, 1), ("unknown", None, 2)):
            self.pr.update(mergeable=mergeable, mergeable_state=state)
            self.assertIn("合并", self.pre_merge(code)["reasons"][0])

    def test_only_authorized_verified_pr_can_merge_on_pending_baseline(self):
        self.open_pr()
        attest = ("--authorized", "--local-verified")
        for state in ("completed", None, "queued", "in_progress"):
            run = self.run_info if state == "completed" else dict(self.run_info, status=state, conclusion=None)
            self.data[EXACT] = runs(run) if state else runs()
            report = self.pre_merge(0, *attest)
            self.assertEqual((report["decision"], report["status"]), ("merge_allowed", state))
            self.assertEqual(report["result"], "passed" if state == "completed" else "pending")
            self.assertIn("允许合并", report["next_step"])
        for flag in attest:
            self.assertEqual(self.pre_merge(1, flag)["decision"], "stop")
        active = self.data[EXACT]
        self.data[EXACT] = runs(dict(self.run_info, status="waiting", conclusion=None))
        self.assertEqual(self.pre_merge(1, *attest)["decision"], "stop")
        self.data[EXACT] = active
        self.jobs[0]["conclusion"] = "failure"
        self.assertEqual(self.pre_merge(1, *attest)["decision"], "stop")
        self.data[EXACT] = runs(dict(self.run_info, conclusion="failure"))
        self.assertEqual(self.pre_merge(1, *attest)["decision"], "stop")
        self.data[EXACT] = "denied"
        self.assertEqual(self.pre_merge(2, *attest)["decision"], "stop")

    def test_pre_merge_verifies_baseline_that_completes_during_recheck(self):
        self.open_pr()
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[EXACT] = {"sequence": [active, runs(self.run_info)]}
        attest = ("--authorized", "--local-verified")
        report = self.pre_merge(0, *attest)
        self.assertEqual((report["decision"], report["result"], report["query_count"]), ("merge_allowed", "passed", 1))
        self.assertEqual(self.requests().count("GET " + JOBS), 2)
        self.assertEqual(self.requests().count("GET " + EXACT), 3)
        failed = [*self.jobs[:-1], dict(self.jobs[-1], conclusion="failure")]
        self.data[JOBS] = {"sequence": [self.data[JOBS], [dict(total_count=4, jobs=failed)]]}
        self.assertEqual(self.pre_merge(1, *attest)["decision"], "stop")

    def test_pre_merge_rechecks_pr_and_remote_tip_after_reading_jobs(self):
        self.open_pr()
        for path, changed in (("/pulls/325", dict(self.pr, head={"sha": "c" * 40})),
                              ("/branches/reg", {"name": "reg", "commit": {"sha": HEAD}})):
            key = ROOT + path
            original = self.data[key]
            self.data[key] = {"sequence": [original, changed]}
            self.assertEqual(self.pre_merge(1)["result"], "blocked")
            self.data[key] = original

    def test_pre_merge_refreshes_ci_after_network_retry_during_final_check(self):
        self.open_pr()
        tip = self.data[ROOT + "/branches/reg"]
        self.data[ROOT + "/branches/reg"] = {"sequence": [tip, "network", tip]}
        success = runs(self.run_info)
        failed = runs(dict(self.run_info, run_attempt=3, conclusion="failure"))
        self.data[EXACT] = {"sequence": [success, success, failed]}
        jobs = [dict(job, run_attempt=3) for job in self.jobs]
        jobs[-1]["conclusion"] = "failure"
        self.data[JOBS.replace("attempts/2", "attempts/3")] = [{"total_count": 4, "jobs": jobs}]
        report = self.pre_merge(1, "--wait", "--timeout-minutes", "1")
        self.assertEqual((report["retries"], report["query_count"], report["elapsed_seconds"]), (1, 2, 0.25))
        self.assertEqual((report["run_attempt"], report["jobs"][NAMES[-1]]), (3, "failure"))

    def test_pre_merge_wait_never_follows_a_moving_baseline_or_ignores_failed_jobs(self):
        self.open_pr()
        self.jobs[2]["conclusion"] = "failure"
        report = self.pre_merge(1, "--wait")
        self.assertEqual((report["jobs"][NAMES[2]], report["query_count"]), ("failure", 1))
        self.jobs[2]["conclusion"] = "success"
        self.run_info["conclusion"] = "cancelled"
        self.assertEqual(self.pre_merge(1, "--wait")["conclusion"], "cancelled")
        self.run_info["conclusion"] = "success"
        self.data[EXACT] = {"sequence": [runs(), runs(self.run_info)]}
        self.assertEqual(self.pre_merge(0, "--wait")["query_count"], 2)
        self.data[EXACT] = runs()
        preview = self.pre_merge(0)
        self.assertEqual((preview["result"], preview["decision"]), ("pending", "baseline_checked"))
        self.data[ROOT + "/branches/reg"] = {"sequence": [self.data[ROOT + "/branches/reg"],
                                                        {"name": "reg", "commit": {"sha": HEAD}}]}
        self.assertEqual(self.pre_merge(1, "--wait")["query_count"], 2)

    def test_baseline_arguments_cannot_silently_select_another_gate(self):
        for args in (("--pre-merge", "--base-sha", MERGE), ("--pre-merge", "--pr", "325", "--base-sha", MERGE),
                     ("--pre-push", "--base-sha", MERGE), ("--pre-push", "--base-sha", MERGE, "--head-sha", MERGE),
                     ("--pre-push", "--base-sha", MERGE, "--head-sha", HEAD, "--pr", "325"),
                     ("--pre-push", "--base-sha", MERGE, "--head-sha", HEAD, "--branch", "main"),
                     ("--base-ci", "--base-sha", MERGE, "--pr", "325"), ("--base-ci", "--base-sha", "private-input"),
                     ("--base-ci", "--base-sha", MERGE, "--branch", "main"), ("--base-ci", "--ci-only", "--pr", "325"),
                     ("--ci-only", "--pr", "325", "--head-sha", HEAD), ("320", "325", "--phase", "after", "--base-sha", MERGE)):
            self.run_check(2, self.prepare_gh({}), SCRIPT, *args)

    def test_ci_race_gate_checks_real_step_outcome_and_report(self):
        workflow = (SCRIPT.parents[1] / ".github/workflows/ci.yml").read_text()
        gate = workflow.split("- name: Verify race (", 1)[1].split("run: |", 1)[1].split("\n      - ", 1)[0]
        scripts = self.root / "scripts"
        scripts.mkdir()
        verifier = scripts / "ci_evidence.py"
        verifier.write_text("""import os, sys
from pathlib import Path
report = Path(os.environ["RUNNER_TEMP"]) / "relaygauge-race-3.json"
sys.exit(0 if sys.argv[1:] == ["race", str(report)] and report.read_text() == "fixture" else 2)
""")
        summary = self.root / "summary"
        report = self.root / "relaygauge-race-3.json"
        for scope, outcome, evidence, passed in (
                ("required", "failure", True, False), ("required", "cancelled", True, False),
                ("required", "", True, False), ("required", "skipped", True, False),
                ("unknown", "skipped", True, False), ("", "skipped", True, False),
                ("required", "success", False, False), ("unknown", "success", True, True),
                ("required", "success", True, True), ("exempt", "skipped", False, True)):
            with self.subTest(scope=scope, outcome=outcome, evidence=evidence):
                report.unlink(missing_ok=True)
                if evidence:
                    report.write_text("fixture")
                env = dict(PATH=os.environ["PATH"], RUNNER_TEMP=str(self.root), GITHUB_SHA=MERGE,
                           GITHUB_STEP_SUMMARY=str(summary), CI_SLOT="race-3", RACE_SCOPE=scope, RACE_OUTCOME=outcome)
                run = subprocess.run(["bash", "-e", "-c", textwrap.dedent(gate)], env=env, cwd=self.root,
                                     capture_output=True)
                self.assertEqual(run.returncode == 0, passed)
        self.assertIn("免测", summary.read_text())

    def test_ci_requires_race_evidence_in_the_successful_full_job(self):
        race, verify = self.jobs[2]["steps"]
        skipped = dict(race, conclusion="skipped")
        unknown = dict(verify, name="Verify race (unknown)")
        exempt = dict(verify, name="Verify race (exempt)")
        for steps in ([], [verify], [race], [race, race, verify], [skipped, verify], [skipped, unknown],
                      [race, dict(verify, conclusion="skipped")], [race, verify, exempt],
                      [dict(race, conclusion="failure"), verify], [dict(race, conclusion="cancelled"), verify]):
            with self.subTest(steps=steps):
                self.jobs[2]["steps"] = steps
                self.assertIn("竞态", "".join(self.ci(2, "--json")["reasons"]))
        self.jobs[2]["steps"] = [skipped, verify]
        self.assertIn("竞态", self.check(2))
        for steps in ([race, verify], [race, unknown], [skipped, exempt]):
            self.jobs[2]["steps"] = steps
            self.assertEqual(self.ci(0, "--json")["result"], "passed")

    def test_workflow_fallback_is_bound_to_commit_and_fails_closed(self):
        (self.root / "git").unlink()
        key = ROOT + "/contents/.github/workflows/ci.yml?ref=" + MERGE
        self.data[key] = dict(type="file", path=".github/workflows/ci.yml", encoding="base64",
                              content=base64.b64encode(self.workflow.read_bytes()).decode())
        self.ci(0, "--json")
        self.assertIn("GET " + key, self.requests())
        for value in ("?", base64.b64encode(b"  full:").decode()):
            self.data[key]["content"] = value
            self.assertIn("工作流", "".join(self.ci(2, "--json")["reasons"]))

    def install_round(self, *, matrix=False, traffic=True, race="required"):
        def step(name, result="success"):
            return dict(name=name, status="completed", conclusion=result)

        def add(name, *steps):
            self.jobs.append(dict(self.jobs[0], name=name, steps=list(steps), id=len(self.jobs) + 1))

        def reports(status):
            if not matrix:
                return [step(upload, status)]
            return [step("Record same-round exemption", "success" if status == "skipped" else "skipped"),
                    step(upload)]

        del self.jobs[4:]
        upload = "Upload test report"
        identity = "Record matrix identity"
        traffic_status = "success" if traffic else "skipped"
        race_status = "skipped" if race == "exempt" else "success"
        self.jobs[0]["steps"] = [step("Select database traffic and race coverage"),
                                 step("Check all commits pending for main and current files")]
        self.jobs[1]["steps"] = [step("Test local deployment with mock commands"), step("Run quick suite"), step(upload)]
        self.jobs[3]["steps"] = [step("Run browser acceptance suite"), step(upload)]
        downloads = ([step("Download MySQL matrix reports")] if matrix else
                     [step("Download full report"), step("Download traffic report", traffic_status),
                      step("Download race report", race_status)])
        self.jobs[2]["steps"] = [step("Require parallel suites"),
                                 *(step(f"Download {role} report") for role in ("delivery", "quick", "accept")),
                                 *downloads, step("Verify same-round evidence")]
        add("Python delivery", step("Verify and run all Python delivery suites"), step(upload))
        suffixes = [f"-{i}" for i in range(5)] if matrix else [""]
        for suffix in suffixes:
            add("MySQL / full" + suffix, step(identity), step("Run full suite"),
                step("Require real MySQL fault coverage"), *reports("success"))
        add("MySQL / traffic", step(identity),
            step(f"Check paired database traffic smoke report ({str(traffic).lower()})", traffic_status),
            step("Explain traffic exemption", "skipped" if traffic else "success"), *reports(traffic_status))
        for suffix in suffixes:
            add("MySQL / race" + suffix, step(identity), step("Run full race suite", race_status),
                step(f"Verify race ({race})"), *reports(race_status))
        self.data[JOBS] = [dict(total_count=len(self.jobs), jobs=self.jobs)]

    def test_round_requires_producer_and_summary_steps_from_frozen_workflow(self):
        self.workflow.write_text("    name: MySQL / ${{ matrix.suite }}\n"
                                 "        run: python3 -I -B scripts/ci_evidence.py require\n"
                                 "        run: python3 -I -B scripts/ci_evidence.py round\n")
        self.ci(2, "--json")  # 即使返回完整旧版四项也不能退回串行规则。
        for exempt in (True, False):
            self.install_round(traffic=not exempt, race="exempt" if exempt else "unknown")
            self.ci(0, "--json")
            self.check(0)
            for job in self.jobs:
                with self.subTest(job=job["name"], exempt=exempt):
                    steps = job["steps"]
                    with patch.dict(job, steps=steps[:-1]):
                        self.ci(2, "--json")
            for job, index in ((2, -2), (6, 2), (7, 1)):
                with patch.dict(self.jobs[job]["steps"][index], conclusion="failure"):
                    self.ci(2, "--json")
            with patch.dict(self.jobs[7], run_attempt=1):
                self.ci(2, "--json")

    def test_matrix_requires_exact_jobs_from_frozen_workflow(self):
        workflow = (SCRIPT.parents[1] / ".github/workflows/ci.yml").read_text()
        self.workflow.write_text(workflow)
        self.install_round()
        self.ci(2, "--json")  # 旧版同轮证据不能替代分片。
        for traffic, race in ((True, "required"), (False, "unknown"), (True, "exempt"), (False, "exempt")):
            self.install_round(matrix=True, traffic=traffic, race=race)
            self.assertEqual(self.ci(0, "--json")["jobs"], {job["name"]: "success" for job in self.jobs})
        self.check(0)
        last = self.jobs[-1]
        with patch.dict(last, conclusion="skipped"):
            self.assertEqual(self.ci(1, "--json")["jobs"][last["name"]], "skipped")
        with patch.dict(last, run_attempt=1):
            self.ci(2, "--json")
        with patch.dict(last, id=self.jobs[-2]["id"]):
            self.check(2)
        with patch.dict(last, steps=last["steps"][:-1]):
            self.check(2)
        self.data[JOBS] = [dict(total_count=15, jobs=self.jobs[:-1])]
        self.assertIn(last["name"], "".join(self.ci(2, "--json")["reasons"]))
        for name in (last["name"], "MySQL / full-5", "MySQL / race"):
            with self.subTest(extra=name):
                self.data[JOBS] = [dict(total_count=17, jobs=self.jobs),
                                   dict(total_count=17, jobs=[dict(last, name=name, id=17)])]
                self.ci(2, "--json")
        self.install_round()
        self.workflow.write_text(workflow.replace("matrix-round", "round"))
        self.assertIn("工作流", "".join(self.ci(2, "--json")["reasons"]))

    def test_matrix_checks_every_step_and_consistent_race_scope(self):
        for exempt in (False, True):
            self.install_round(matrix=True, traffic=not exempt, race="exempt" if exempt else "required")
            required = {job["name"]: job for job in self.jobs}
            def verify():
                batch.audit.verify_parallel_steps(required, "matrix")

            verify()
            for job in self.jobs:
                steps = job["steps"]
                for i, item in enumerate(steps):
                    with self.subTest(job=job["name"], step=item["name"], exempt=exempt):
                        for invalid in (steps[:i] + steps[i+1:], steps + [item]):
                            with patch.dict(job, steps=invalid), self.assertRaises(batch.VerificationError):
                                verify()
                        wrong = "skipped" if item["conclusion"] == "success" else "success"
                        with patch.dict(item, conclusion=wrong), self.assertRaises(batch.VerificationError):
                            verify()
            other = self.jobs[-1]["steps"]
            other[1]["conclusion"] = "success"
            other[-2]["conclusion"] = "skipped"
            other[2]["name"] = "Verify race (unknown)"
            with self.assertRaisesRegex(batch.VerificationError, "范围不一致"):
                verify()

    def test_parallel_ci_requires_same_attempt_and_real_suite_steps(self):
        self.workflow.write_text("  delivery:\n  mysql:\n  full:\n    needs: [security, delivery, mysql]\n"
                                 "      - name: Require parallel suites\n")
        def step(name, conclusion="success"):
            return dict(name=name, status="completed", conclusion=conclusion)

        race_steps = self.jobs[2].pop("steps")
        self.jobs[2]["steps"] = [step("Require parallel suites")]
        extra = [
            dict(self.jobs[0], id=5, name="Python delivery", steps=[step("Verify and run all Python delivery suites")]),
            dict(self.jobs[0], id=6, name="MySQL / full", steps=[step("Run full suite"), step("Require real MySQL fault coverage")]),
            dict(self.jobs[0], id=7, name="MySQL / traffic", steps=[step("Check paired database traffic smoke report (true)")]),
            dict(self.jobs[0], id=8, name="MySQL / race", steps=race_steps),
        ]

        def check(code, rows):
            jobs = self.jobs + rows
            self.data[JOBS] = [dict(total_count=len(jobs), jobs=jobs)]
            return self.ci(code, "--json")

        self.assertEqual(len(check(0, extra)["jobs"]), 8)
        for i, job in enumerate(extra):
            with self.subTest(job=job["name"]):
                check(2, extra[:i] + extra[i+1:])
                check(2, extra + [dict(job, id=9)])
                check(2, extra[:i] + [dict(job, steps=[])] + extra[i+1:])
                check(1, extra[:i] + [dict(job, conclusion="failure")] + extra[i+1:])
        check(2, extra[:-1] + [dict(extra[-1], run_attempt=1)])
        race, verify = race_steps
        extra[-1]["steps"] = [dict(race, conclusion="skipped"), verify]
        check(2, extra)
        extra[-1]["steps"][1] = step("Verify race (exempt)")
        extra[2]["steps"] = [step("Check paired database traffic smoke report (true)", "skipped")]
        check(2, extra)
        extra[2]["steps"] = [step("Check paired database traffic smoke report (false)", "skipped")]
        self.assertEqual(check(0, extra)["decision"], "ci_accepted")
        self.check(0)

    def test_parallel_ci_binds_artifact_ids_and_checks_failures_before_download(self):
        workflow = (SCRIPT.parents[1] / ".github/workflows/ci.yml").read_text()
        self.assertIn("name: MySQL / ${{ matrix.slot }}", workflow)
        slots = re.findall(r"- suite: (\w+)\s+executor: '(\d*)'\s+slot: ([\w-]+)", workflow)
        self.assertCountEqual(slots, [("traffic", "", "traffic")] +
                              [(role, str(i), f"{role}-{i}") for role in ("full", "race") for i in range(5)])
        self.assertIn("CI_EXECUTOR: ${{ matrix.executor }}", workflow)
        self.assertIn("CI_SLOT: ${{ matrix.slot }}", workflow)
        self.assertIn("Record same-round exemption\n        if: env.RUN_SUITE == 'false'", workflow)
        self.assertIn("if: always() && (env.RUN_SUITE == 'true' || env.RUN_SUITE == 'false')", workflow)
        self.assertIn("fail-fast: false", workflow)
        self.assertEqual(workflow.count("    needs: security\n"), 4)
        self.assertIn("needs: [security, delivery, quick, mysql, browser_accept]", workflow)
        self.assertIn("if: env.RUN_SUITE == 'true'\n        run: |\n          command -v mysqld\n          command -v mysql", workflow)
        self.assertIn("CI_NEEDS: ${{ toJSON(needs) }}", workflow)
        gate = workflow.split("- name: Require parallel suites", 1)[1]
        before, downloads = gate.split("uses: actions/download-artifact", 1)
        self.assertIn("scripts/ci_evidence.py matrix-require", before)
        for job in ("quick", "mysql", "full"):
            steps = re.split(r"\n  \w+:\n", workflow.split(f"\n  {job}:\n")[1], maxsplit=1)[0]
            self.assertIn("uses: actions/setup-go@", steps)
            self.assertIn("go-version: '1.25.7'", steps)
        self.assertIn('scripts/ci_evidence.py matrix-round "$RUNNER_TEMP/evidence"', downloads)
        self.assertEqual(workflow.count("uses: actions/download-artifact"), 5)
        delivery_shard = (SCRIPT.parents[1] / ".github/actions/python-delivery/action.yml").read_text()
        self.assertEqual(workflow.count("if-no-files-found: error"), 4)
        self.assertIn("if-no-files-found: error", delivery_shard)
        self.assertIn("uses: ./.github/actions/python-delivery", workflow)
        attempt = "-${{ github.run_id }}-${{ github.run_attempt }}"
        for role in ("delivery", "quick", "accept"):
            if role == "delivery":
                self.assertIn('ci_delivery.py collect "$RUNNER_TEMP/parts" "$RUNNER_TEMP/relaygauge-delivery.json"', workflow)
                self.assertIn('delivery --ci-role delivery --report "$RUNNER_TEMP/delivery-${CI_EXECUTOR}.json"', delivery_shard)
            else:
                self.assertIn(f'--ci-role {role} --report "$RUNNER_TEMP/relaygauge-{role}.json"', workflow)
            self.assertIn("name: relaygauge-" + role + attempt, workflow)
            job = "browser_accept" if role == "accept" else role
            expression = "${{ needs." + job + ".outputs.artifact }}"
            self.assertIn("artifact-ids: " + expression, gate)
            self.assertIn("path: ${{ runner.temp }}/evidence/" + expression, gate)
        for role in ("full", "traffic", "race"):
            self.assertIn(f'--ci-role {role} --report "$RUNNER_TEMP/relaygauge-${{CI_SLOT}}.json"', workflow)
        self.assertIn("name: relaygauge-mysql-${{ matrix.slot }}" + attempt, workflow)
        self.assertIn("path: ${{ runner.temp }}/relaygauge-${{ matrix.slot }}.json", workflow)
        self.assertNotIn("needs.mysql.outputs", gate)
        self.assertIn("pattern: relaygauge-mysql-*" + attempt + "\n          merge-multiple: false\n"
                      "          path: ${{ runner.temp }}/evidence/mysql", downloads)

    def test_prior_ci_workflow_requires_its_original_successful_steps(self):
        self.workflow.write_text("      - name: Select database traffic smoke coverage\n  full:\n      - name: Run full suite\n")
        self.jobs[2]["steps"] = [dict(name="Run full suite", status="completed", conclusion="success")]
        self.open_pr()
        self.assertEqual(self.pre_merge(2)["decision"], "stop")
        self.jobs[0]["steps"] = [dict(name="Select database traffic smoke coverage",
                                     status="completed", conclusion="success")]
        self.assertEqual(self.pre_merge(0)["result"], "passed")

    def test_task_push_requires_matching_first_attempt_before_accepting_rerun(self):
        self.task_push()
        first = self.data[ROOT + "/actions/runs/81/attempts/1"]
        for change in (dict(head_repository=dict(full_name="example/other")), dict(workflow_id=99),
                       dict(created_at="2026-01-02T00:00:00Z")):
            with self.subTest(change=change), patch.dict(first, change):
                self.assertIn("首轮运行身份", self.ci(2, "--branch", "main", "--json")["reasons"][0])
        for key in ("workflow_id", "created_at"):
            with self.subTest(key=key), patch.dict(self.run_info), patch.dict(first):
                del self.run_info[key], first[key]
                self.assertIn("首轮运行身份", self.ci(2, "--branch", "main", "--json")["reasons"][0])
        for invalid in (dict(workflow_id=True), dict(created_at="unknown")):
            with self.subTest(invalid=invalid), patch.dict(self.run_info, invalid), patch.dict(first, invalid):
                self.assertIn("首轮运行身份", self.ci(2, "--branch", "main", "--json")["reasons"][0])

    def test_task_push_waits_for_binding_and_rechecks_attempt(self):
        exact = self.task_push()
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[exact] = {"sequence": [runs(), active, active, runs(self.run_info)]}
        self.data[JOBS] = {"sequence": [[dict(total_count=0, jobs=[])], self.data[JOBS]]}
        report = self.ci(0, "--branch", "main", "--json", "--wait")
        self.assertEqual((report["decision"], report["query_count"], report["elapsed_seconds"]),
                         ("ci_accepted", 3, 60))
        self.assertTrue(report["contains_merge"])
        self.assertEqual(self.requests().count("GET " + exact), 5)
        self.data[JOBS] = self.data[JOBS]["sequence"][-1]
        self.data[exact] = {"sequence": [runs(self.run_info), active]}
        self.assertNotIn("success", self.ci(1, "--branch", "main", "--json")["jobs"].values())
        self.data[exact] = {"sequence": [runs(self.run_info), runs(dict(self.run_info, run_attempt=3))]}
        self.data[JOBS.replace("attempts/2", "attempts/3")] = self.data[JOBS]
        changed = self.ci(2, "--branch", "main", "--json")
        self.assertEqual(changed["run_attempt"], 3)
        self.assertEqual(set(changed["jobs"].values()), {"unknown"})

    def test_group_and_original_task_have_disjoint_commits(self):
        exact = self.task_push()
        original, tip = "d" * 40, "e" * 40
        self.data[ROOT + "/issues/322"] = dict(self.child, sub_issues_summary={"total": 0})
        self.data[ROOT + "/issues/322/sub_issues?per_page=100"] = [[]]
        self.data[ROOT + "/pulls/326"] = dict(self.pr, number=326, body_html="<p>Refs #322</p>",
                                              head=dict(self.pr["head"], sha=tip), merge_commit_sha=original)
        self.data[ROOT + "/pulls/326/commits?per_page=100"] = [[dict(sha=tip)]]
        self.data[ROOT + f"/compare/{original}...{MERGE}?per_page=1"] = dict(
            status="ahead", base_commit=dict(sha=original), merge_base_commit=dict(sha=original))
        key = f"repos/{REPO}/contents/.github/workflows/task-ci.yml?ref="
        self.data[key + original] = self.data[key + MERGE]
        self.data[exact.replace(MERGE, original)] = runs(dict(self.run_info, id=82, head_sha=original))
        self.data[ROOT + "/actions/runs/82/attempts/1"] = dict(
            self.run_info, id=82, head_sha=original, run_attempt=1, conclusion="cancelled")
        jobs = [dict(job, run_id=82, head_sha=original) for job in self.jobs]
        jobs[0]["steps"] = [dict(name=f"task-v1 326 task/322 {tip} {'c' * 40} {original} 82 2",
                                 status="completed", conclusion="success")]
        self.data[JOBS.replace("/81/", "/82/")] = [dict(total_count=4, jobs=jobs)]
        self.pr["head"]["ref"] = "task/320"
        self.jobs[0]["steps"][0]["name"] = self.jobs[0]["steps"][0]["name"].replace("task/322", "task/320")
        for key in ("body", "body_html"):
            self.comments[322][key] = self.comments[322][key].replace(MERGE, tip)
        args = ("after", "--branch", "main", "--json")
        self.check(1, *args)
        args += ("--child-pr", "322", "326")
        self.check(0, *args)
        self.assertEqual(json.loads(self.stdout)["task"]["child"]["head"], tip)
        with patch.dict(jobs[-1], conclusion="failure"):
            self.check(1, *args)
        with patch.dict(self.comments[320], body=self.comments[322]["body"], body_html=self.comments[322]["body_html"]):
            self.check(1, *args)
        self.child.update(state="open", state_reason=None)
        self.data[ROOT + "/issues/322"].update(state="open", state_reason=None)
        self.check(1, *args)

    def test_only_verified_closed_task_exposes_identity_for_local_retirement(self):
        self.task_push()
        args = ("after", "--branch", "main", "--json")
        self.check(0, *args)
        self.assertEqual(json.loads(self.stdout)["task"], dict(repository=REPO, parent=320, pr=325,
                                                              branch="task/322", head=HEAD, merge=MERGE))
        self.jobs[0]["steps"][0]["name"] = self.jobs[0]["steps"][0]["name"].replace("task/322", "task/333")
        self.pr["head"]["ref"] = "task/333"
        self.check(0, *args)
        self.assertNotIn("task", json.loads(self.stdout))
        self.parent.update(state="open", state_reason=None)
        self.check(1, *args)
        self.assertNotIn("task", json.loads(self.stdout))

    def test_task_push_joint_check_and_independent_require_main_membership_and_same_source(self):
        exact = self.task_push()
        self.check(0, "before", "--branch", "main")
        self.assertEqual(self.requests().count("GET " + exact), 2)
        self.assertNotIn("GET " + EXACT, self.requests())
        with patch.dict(self.pr["head"], sha="d" * 40):
            self.check(2, "before", "--branch", "main")
        with patch.dict(self.pr["head"], repo=dict(full_name="other/project")):
            self.ci(2, "--branch", "main", "--json")
        with patch.dict(self.run_info, path="task-ci.yml"):
            self.ci(2, "--branch", "main", "--json")
        with patch.dict(self.jobs[-1], conclusion="skipped"):
            self.check(1, "before", "--branch", "main")
        self.data[exact] = runs()
        pending = self.ci(1, "--branch", "main", "--json")
        self.assertEqual(pending["decision"], "merged_pending")
        self.assertIn("Task identity", pending["jobs"])
        self.check(1, "before", "--branch", "main")
        self.data[ROOT + "/branches/main"]["commit"]["sha"] = HEAD
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = dict(
            status="behind", base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=HEAD))
        self.assertFalse(self.ci(1, "--branch", "main", "--json")["contains_merge"])
        self.check(1, "before", "--branch", "main")
        self.assertNotIn("GET " + exact, self.requests())

    def test_ci_only_proves_exact_attempt_without_issue_or_comment_access(self):
        self.pr.pop("body_html")
        notice = dict(self.jobs[0], id=5, name="Notification", conclusion="skipped")
        self.data[JOBS] = [{"total_count": 5, "jobs": self.jobs[:2]},
                           {"total_count": 5, "jobs": self.jobs[2:] + [notice]}]
        report = self.ci(0, "--json")
        self.assertEqual((report["pr"], report["branch"], report["merge_sha"], report["contains_merge"]),
                         (325, "reg", MERGE, True))
        self.assertEqual((report["run_id"], report["run_attempt"], report["status"], report["conclusion"]),
                         (81, 2, "completed", "success"))
        self.assertEqual(report["url"], "https://github.com/example/project/actions/runs/81/attempts/2")
        self.assertEqual(report["jobs"], dict.fromkeys(NAMES, "success"))
        self.assertEqual((report["result"], report["reasons"], report["query_count"]), ("passed", [], 1))
        self.assertIn("CI 验收通过", self.ci(0))

    def test_ci_only_distinguishes_wrong_target_from_incomplete_evidence(self):
        for change, code, reason in (({"merged": False}, 1, "未合并"),
                                     ({"base": {"ref": "main", "repo": {"full_name": REPO}}}, 1, "目标分支"),
                                     ({"base": {"ref": "reg", "repo": {"full_name": "other/repo"}}}, 1, "目标仓库"),
                                     ({"merge_commit_sha": None}, 2, "合并提交"),
                                     ({"base": {"repo": {}}}, 2, "PR")):
            with self.subTest(change=change):
                self.data[ROOT + "/pulls/325"] = dict(self.pr, **change)
                report = self.ci(code, "--json")
                self.assertIsNone(report["merge_sha"])
                self.assertIn(reason, report["reasons"][0])
        self.data[ROOT + "/pulls/325"] = self.pr
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        compare = f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"
        self.data[compare] = {"status": "diverged", "base_commit": {"sha": MERGE},
                              "merge_base_commit": {"sha": "c" * 40}}
        self.assertIs(self.ci(1, "--json")["contains_merge"], False)
        self.data[compare] = {"status": "ahead"}
        self.assertIsNone(self.ci(2, "--json")["contains_merge"])

    def test_ci_only_does_not_infer_branch_membership_from_conflicting_evidence(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        compare = f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"
        for status, ancestor in (("ahead", "c" * 40), ("diverged", MERGE), ("behind", MERGE)):
            with self.subTest(status=status):
                self.data[compare] = {"status": status, "base_commit": {"sha": MERGE},
                                      "merge_base_commit": {"sha": ancestor}}
                report = self.ci(2, "--json")
                self.assertIsNone(report["contains_merge"])
                self.assertEqual(report["result"], "unverified")

    def test_ci_only_rejects_invalid_sources_or_incomplete_results_without_echoing_data(self):
        for change in ({"id": True}, {"run_attempt": 0}, {"event": "pull_request"}, {"head_sha": HEAD},
                       {"head_branch": "main"}, {"path": "other"}, {"repository": {"full_name": "other/project"}},
                       {"status": "private-state"}, {"conclusion": None}, {"conclusion": "private-response"}):
            with self.subTest(change=change):
                self.data[EXACT] = [{"total_count": 1, "workflow_runs": [dict(self.run_info, **change)]}]
                self.assertEqual(self.ci(2, "--json")["result"], "unverified")
        self.data[EXACT] = [{"total_count": 2, "workflow_runs": [self.run_info, dict(self.run_info, id=82)]}]
        self.assertIn("不唯一", self.ci(2))
        self.data[EXACT] = [{"total_count": 1, "workflow_runs": [self.run_info]}]
        for jobs in (self.jobs[:-1], self.jobs + self.jobs[:1],
                     *([dict(self.jobs[0], **change)] + self.jobs[1:] for change in (
                         {"run_attempt": 1}, {"run_id": 82}, {"head_branch": "main"}, {"head_sha": HEAD},
                         {"status": "private-state"}, {"conclusion": None}))):
            self.data[JOBS] = [{"total_count": len(jobs), "jobs": jobs}]
            self.assertIn("无法核实", self.ci(2))
        for response in ("denied", "truncated", [{"total_count": 5, "jobs": self.jobs}]):
            self.data[JOBS] = response
            self.assertTrue(self.ci(2, "--json")["reasons"])

    def test_ci_only_requires_named_distinct_job_entities_across_pages(self):
        unnamed = dict(self.jobs[0], id=5, conclusion="failure")
        del unnamed["name"]
        for extra in ([unnamed], [dict(unnamed, name=" ")], []):
            jobs = self.jobs + extra if extra else [dict(job, id=1) for job in self.jobs]
            self.data[JOBS] = [{"total_count": len(jobs), "jobs": jobs[:1]},
                               {"total_count": len(jobs), "jobs": jobs[1:]}]
            with self.subTest(count=len(jobs)):
                self.assertEqual(self.ci(2, "--json")["result"], "unverified")

    def test_ci_only_rechecks_identity_and_discards_all_jobs_on_attempt_change(self):
        first = runs(self.run_info)
        for changed in (runs(), runs(dict(self.run_info, id=82)), runs(dict(self.run_info, run_attempt=1)),
                        runs(self.run_info, self.run_info), runs(dict(self.run_info, event="pull_request"))):
            self.data[EXACT] = {"sequence": [first, changed]}
            self.assertEqual(self.ci(2, "--json")["result"], "unverified")
        for conclusion, code in (("failure", 1), ("success", 0)):
            next_run = dict(self.run_info, run_attempt=3, conclusion=conclusion)
            self.data[EXACT] = {"sequence": [first, runs(next_run)]}
            jobs = [dict(job, run_attempt=3) for job in self.jobs]
            jobs[-1]["conclusion"] = conclusion
            self.data[JOBS.replace("attempts/2", "attempts/3")] = [{"total_count": 4, "jobs": jobs}]
            report = self.ci(code, "--json")
            self.assertEqual(report["run_attempt"], 3)
            self.assertEqual(report["jobs"][NAMES[-1]], conclusion)
            self.assertEqual(report["conclusion"], conclusion)
        self.data[EXACT] = {"sequence": [first, runs(dict(self.run_info, conclusion="cancelled"))]}
        report = self.ci(1, "--json")
        self.assertEqual(report["conclusion"], "cancelled")
        self.assertNotIn("success", report["jobs"].values())

    def test_ci_snapshot_reports_pending_and_points_to_tracking(self):
        for state in (None, "queued", "in_progress"):
            first = runs(dict(self.run_info, status=state, conclusion=None)) if state else runs()
            self.data[EXACT] = {"sequence": [first, "denied"]}
            report = self.ci(1, "--json")
            self.assertEqual((report["decision"], report["status"], report["elapsed_seconds"]),
                             ("merged_pending", state, 0))
            self.assertIn("--ci-only --pr", report["next_step"])
            self.assertIn("--wait", report["next_step"])
            self.assertEqual(bool(report["url"]), bool(state))
            self.assertIn("已合并待验收", self.ci(1))
        self.run_info["run_attempt"] = 3
        self.data[EXACT] = runs(self.run_info)
        self.data[JOBS.replace("attempts/2", "attempts/3")] = [
            {"total_count": 4, "jobs": [dict(job, run_attempt=3) for job in self.jobs]}]
        self.assertEqual(self.ci(0, "--json")["run_attempt"], 3)

    def test_ci_only_waits_for_first_run_and_reports_only_changed_states(self):
        queued = runs(dict(self.run_info, status="queued", conclusion=None))
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[EXACT] = {"sequence": [runs(), runs(), queued, queued, queued, queued, active, active,
                                         runs(self.run_info)]}
        empty = [{"total_count": 0, "jobs": []}]
        self.data[JOBS] = {"sequence": [empty, empty, empty, self.data[JOBS]]}
        once = self.ci(1, "--json")
        self.assertEqual((once["query_count"], once["elapsed_seconds"]), (1, 0))
        report = self.ci(0, "--wait", "--json")
        self.assertEqual((report["query_count"], report["elapsed_seconds"]), (6, 150))
        self.assertEqual(report["decision"], "ci_accepted")
        self.assertIn("关单前联合检查", report["next_step"])
        self.assertIn("main", report["next_step"])
        self.assertIn("本地部署", report["next_step"])
        for state in ("未出现", "queued", "in_progress"):
            self.assertEqual(self.stderr.count(state), 1, self.stderr)
        self.assertEqual(report["result"], "passed")

    def test_ci_only_wait_reuses_jobs_and_rechecks_branch_before_accepting_task(self):
        exact = self.task_push()
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[exact] = {"sequence": [active, active, runs(self.run_info)]}
        self.jobs[0].update(started_at="2026-01-01T00:00:00Z", completed_at="2026-01-01T00:00:07Z")
        self.jobs[-1].update(started_at="2026-01-01T00:00:10Z", completed_at="2026-01-01T00:00:54Z")
        shard = dict(self.jobs[0], id=5, name="Task regression shard (race-2)",
                     url=f"https://api.github.com/repos/{REPO}/actions/jobs/5", completed_at="2026-01-01T00:10:01Z")
        boundary = dict(shard, id=6, name="Python delivery shard (1)",
                        url=f"https://api.github.com/repos/{REPO}/actions/jobs/6", completed_at="2026-01-01T00:10:00Z")
        partial = [*self.jobs[:-1], dict(shard, status="in_progress", conclusion=None)]
        self.data[JOBS] = {"sequence": [[dict(total_count=4, jobs=partial)]] * 2 +
                           [[dict(total_count=6, jobs=self.jobs), dict(total_count=6, jobs=[shard, boundary])]]}
        report = self.ci(0, "--branch", "main", "--wait", "--json")
        self.assertEqual((report["elapsed_seconds"], report["query_count"]), (60, 3))
        self.assertEqual(report["jobs"], {job["name"]: "success" for job in self.jobs})
        self.assertEqual(report["slowest_job"], {"name": shard["name"], "seconds": 601})
        self.assertEqual(report["job_progress"]["over_600s"], [report["slowest_job"]])
        self.assertEqual(self.stderr.count("已完成 3/4"), 1)
        self.assertIn("Task regression shard (race-2)：运行中", self.stderr)
        self.assertIn("最慢任务：Task identity 7 秒", self.stderr)
        self.assertIn("最慢任务：Task regression shard (race-2) 601 秒", self.stderr)
        self.assertEqual(self.stderr.count(">600s"), 1)
        requests = self.requests()
        branch = ROOT + "/branches/main"
        self.assertEqual(requests.count("GET " + branch), 2)
        self.assertEqual(requests.count("GET " + exact), 4)
        self.assertEqual(requests.count("GET " + JOBS), 3)
        self.assertEqual(requests.count("GET " + JOBS + "&page=2"), 1)
        self.assertEqual(requests[3:7], ["GET " + exact, "GET " + JOBS] * 2)
        self.assertEqual(requests[-1], "GET " + exact)

        self.data[branch] = {"sequence": [self.data[branch], dict(name="main", commit=dict(sha=HEAD))]}
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = dict(
            status="behind", base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=HEAD))
        # 第二次轮询在读取任务期间转绿，不能绕过分支复核。
        self.data[exact] = {"sequence": [active, active, runs(self.run_info)]}
        self.data[JOBS]["sequence"][1] = [dict(total_count=4, jobs=self.jobs)]
        report = self.ci(1, "--branch", "main", "--wait", "--json")
        self.assertIs(report["contains_merge"], False)
        self.assertEqual(report["decision"], "stop")

    def test_ci_only_task_first_success_rechecks_branch_after_binding_then_run(self):
        exact = self.task_push()
        branch = ROOT + "/branches/main"
        workflow = f"repos/{REPO}/contents/.github/workflows/task-ci.yml?ref={MERGE}"
        options = ("--branch", "main", "--wait", "--json")
        report = self.ci(0, *options)
        self.assertEqual(report["query_count"], 1)
        endpoints = (branch, exact, JOBS, workflow, ROOT + "/actions/runs/81/attempts/1", branch, exact)
        self.assertEqual(self.requests()[2:], ["GET " + endpoint for endpoint in endpoints])

        self.data[branch] = {"sequence": [self.data[branch], dict(name="main", commit=dict(sha=HEAD))]}
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = dict(
            status="behind", base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=HEAD))
        report = self.ci(1, *options)
        self.assertEqual((report["contains_merge"], report["decision"]), (False, "stop"))
        self.assertFalse(self.ci(1, "--branch", "main", "--json")["contains_merge"])
        self.check(1, "before", "--branch", "main")

    def test_ci_only_task_binding_distinguishes_deadline_from_request_timeout(self):
        self.task_push()
        workflow = f"repos/{REPO}/contents/.github/workflows/task-ci.yml?ref={MERGE}"
        self.data[workflow] = "request_timeout"
        for minutes, code, result in (("1", 1, "blocked"), ("2", 2, "unverified")):
            with self.subTest(minutes=minutes):
                report = self.ci(code, "--branch", "main", "--wait", "--timeout-minutes", minutes, "--json")
                self.assertEqual((report["result"], report["decision"], report["elapsed_seconds"]),
                                 (result, "stop", 60))
                self.assertEqual((report["run_attempt"], report["conclusion"]), (2, "success"))
                self.assertEqual("等待 CI 超时" in report["reasons"], code == 1)
                self.assertEqual(self.requests()[-1], "GET " + workflow)

    def test_ci_only_wait_redacts_extra_jobs_and_requires_same_round_even_for_diagnostics(self):
        self.task_push()
        extra = dict(self.jobs[1], id=9, name="Task regression shard (private-input)\nspoof",
                     conclusion="failure", started_at="2026-01-01T00:00:00Z", completed_at="2026-01-01T00:10:00Z")
        self.data[JOBS] = [dict(total_count=5, jobs=[*self.jobs, extra])]
        report = self.ci(0, "--branch", "main", "--wait", "--json")
        self.assertEqual(report["decision"], "ci_accepted")
        self.assertEqual(report["slowest_job"], {"name": "job #9", "seconds": 600})
        self.assertIn("job #9：失败", self.stderr)
        self.assertNotIn(">600s", self.stderr)
        for change in (dict(run_attempt=1), dict(head_sha=HEAD), dict(run_id=12), dict(id=1)):
            with self.subTest(change=change), patch.dict(extra, **change):
                report = self.ci(2, "--branch", "main", "--wait", "--json")
                self.assertIsNone(report["slowest_job"])
                self.assertNotIn("job #9", self.stderr)

    def test_ci_only_task_wait_rechecks_failure_and_never_accepts_pending_identity(self):
        exact = self.task_push()
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[exact] = {"sequence": [active, runs(self.run_info)]}
        partial = [*self.jobs[:-1], dict(self.jobs[-1], status="in_progress", conclusion=None)]
        self.data[JOBS] = {"sequence": [[dict(total_count=4, jobs=partial)], self.data[JOBS]]}
        with patch.dict(partial[1], conclusion="failure"):
            report = self.ci(1, "--branch", "main", "--wait", "--json")
            self.assertEqual((report["elapsed_seconds"], report["jobs"]["Task security"]), (0, "failure"))
            self.assertEqual(self.requests().count("GET " + exact), 2)
        with patch.dict(self.jobs[0], steps=[]):
            report = self.ci(2, "--branch", "main", "--wait", "--json")
            self.assertEqual((report["elapsed_seconds"], report["decision"]), (30, "stop"))
            self.assertEqual(self.requests().count("GET " + JOBS), 2)

    def test_ci_only_task_wait_detects_run_drift_after_pending_jobs(self):
        exact = self.task_push()
        active = dict(self.run_info, status="in_progress", conclusion=None)
        self.data[JOBS] = [dict(total_count=1, jobs=[dict(self.jobs[0], status="queued", conclusion=None)])]
        for changed in (runs(), runs(dict(active, id=99)), runs(dict(active, run_attempt=1))):
            with self.subTest(changed=bool(changed[0]["total_count"])):
                self.data[exact] = {"sequence": [runs(active), changed]}
                report = self.ci(2, "--branch", "main", "--wait", "--json")
                self.assertEqual((report["elapsed_seconds"], report["decision"]), (30, "stop"))
                self.assertEqual(self.requests().count("GET " + JOBS), 1)

    def test_ci_only_wait_timing_is_optional_and_never_crosses_attempts(self):
        self.jobs[0].update(started_at="2026-01-01T00:00:00Z", completed_at="2026-01-01T00:08:00Z")
        self.data[EXACT] = {"sequence": [runs(self.run_info), runs(dict(self.run_info, run_attempt=3))]}
        jobs = [dict(job, run_attempt=3) for job in self.jobs]
        jobs[0]["completed_at"] = "private-time"
        jobs[1].update(started_at="2026-01-01T00:01:00Z", completed_at="2026-01-01T00:00:00Z")
        jobs[2].update(started_at=42, completed_at=[])
        jobs[3].update(started_at="2026-01-01T00:00:00", completed_at="2026-01-01T00:02:00")
        jobs.append(dict(jobs[0], id=5, name="extra", started_at="2026-01-01T00:00:00+00:99",
                         completed_at="2026-01-01T00:15:00+00:99"))
        jobs.append(dict(jobs[0], id=6, name="another", completed_at="2026-01-01T24:00:00Z"))
        self.data[JOBS.replace("attempts/2", "attempts/3")] = [dict(total_count=len(jobs), jobs=jobs)]
        report = self.ci(0, "--wait", "--json")
        self.assertEqual(report["run_attempt"], 3)
        self.assertIsNone(report["slowest_job"])
        self.assertEqual(report["job_progress"]["over_600s"], [])
        self.assertNotIn("480 秒", self.stderr)
        self.data[EXACT] = {"sequence": [runs(self.run_info), runs(dict(self.run_info, conclusion="failure"))]}
        self.assertIsNone(self.ci(1, "--wait", "--json")["slowest_job"])

    def test_ci_only_wait_reports_failed_job_and_reuses_frozen_workflow(self):
        (self.root / "git").unlink()
        key = ROOT + "/contents/.github/workflows/ci.yml?ref=" + MERGE
        self.data[key] = dict(type="file", path=".github/workflows/ci.yml", encoding="base64",
                              content=base64.b64encode(self.workflow.read_bytes()).decode())
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[EXACT] = {"sequence": [active] * 3 + [runs(self.run_info)]}
        failed = dict(self.jobs[1], conclusion="failure", started_at="2026-01-01T00:00:00Z",
                      completed_at="2026-01-01T00:00:12.500Z")
        self.data[JOBS] = {"sequence": [[dict(total_count=0, jobs=[])], [dict(total_count=1, jobs=[failed])]]}
        report = self.ci(1, "--wait", "--json")
        self.assertEqual(report["jobs"][NAMES[1]], "failure")
        self.assertEqual(report["slowest_job"], {"name": NAMES[1], "seconds": 12.5})
        self.assertIn("Quick checks：失败", self.stderr)
        self.assertIn("失败步骤", self.stderr)
        self.assertIn(report["url"], self.stderr)
        self.assertEqual(self.requests().count("GET " + key), 1)
        self.assertEqual(self.requests().count("GET " + JOBS), 2)
        self.assertEqual(self.requests().count("GET " + EXACT), 4)

    def test_ci_only_wait_deadline_expiring_during_request_keeps_last_state(self):
        self.run_info.update(status="in_progress", conclusion=None)
        self.data[JOBS] = "request_timeout"
        for minutes, code, result in (("1", 1, "blocked"), ("2", 2, "unverified")):
            with self.subTest(minutes=minutes):
                report = self.ci(code, "--wait", "--timeout-minutes", minutes, "--json")
                self.assertEqual((report["result"], report["elapsed_seconds"], report["status"]),
                                 (result, 60, "in_progress"))
                self.assertEqual(report["retries"], 0)
                self.assertEqual(self.requests()[-1], "GET " + JOBS)

    def test_ci_only_timeout_keeps_latest_attempt_without_resetting_deadline(self):
        active = dict(self.run_info, status="in_progress", conclusion=None)
        self.data[EXACT] = {"sequence": [runs(), runs(active), runs(dict(active, run_attempt=3))]}
        self.data[JOBS.replace("attempts/2", "attempts/3")] = [{"total_count": 1, "jobs": [
            dict(self.jobs[0], status="in_progress", conclusion=None, run_attempt=3)]}]
        report = self.ci(1, "--wait", "--timeout-minutes", "1", "--json")
        self.assertEqual((report["elapsed_seconds"], report["query_count"]), (60, 2))
        self.assertEqual((report["run_attempt"], report["status"]), (3, "in_progress"))
        self.assertEqual(report["jobs"][NAMES[0]], "in_progress")
        self.assertIn("超时", "".join(report["reasons"]))

    def test_ci_only_retries_only_transient_network_failures_within_one_budget(self):
        self.data[EXACT] = {"sequence": ["network", "network", "network", runs(self.run_info)]}
        self.assertIn("网络", self.ci(2))
        self.data[EXACT] = {"sequence": ["network", "network", runs(self.run_info)]}
        recovered = self.ci(0, "--wait", "--json")
        self.assertEqual((recovered["retries"], recovered["elapsed_seconds"]), (2, 0.75))
        active = runs(dict(self.run_info, status="queued", conclusion=None))
        self.data[EXACT] = {"sequence": ["network", active]}
        limited = self.ci(1, "--wait", "--timeout-minutes", "1", "--json")
        self.assertEqual(limited["elapsed_seconds"], 60)
        self.assertIn("超时", limited["reasons"][-1])
        self.data[EXACT] = {"sequence": ["network", "network", runs(self.run_info)]}
        self.data[JOBS] = {"sequence": ["network", self.data[JOBS]]}
        exhausted = self.ci(2, "--wait", "--json")
        self.assertEqual((exhausted["retries"], exhausted["elapsed_seconds"]), (2, 0.75))
        self.assertIn("网络", exhausted["reasons"][-1])
        for response in ("denied", "truncated"):
            self.data[EXACT] = {"sequence": [response, runs(self.run_info)]}
            report = self.ci(2, "--wait", "--json")
            self.assertEqual((report["retries"], report["elapsed_seconds"]), (0, 0))

    def test_ci_only_stops_on_cancellation_even_if_branch_advanced_and_on_terminal_jobs(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = {
            "status": "ahead", "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}
        self.data[EXACT.replace(MERGE, HEAD)] = runs(dict(self.run_info, id=82, head_sha=HEAD))
        self.run_info["conclusion"] = "cancelled"
        report = self.ci(1, "--wait", "--json")
        self.assertEqual((report["merge_sha"], report["conclusion"], report["elapsed_seconds"]),
                         (MERGE, "cancelled", 0))
        self.run_info.update(status="in_progress", conclusion=None)
        for conclusion in ("failure", "cancelled", "skipped"):
            self.jobs[0]["conclusion"] = conclusion
            report = self.ci(1, "--wait", "--json")
            self.assertEqual((report["jobs"][NAMES[0]], report["elapsed_seconds"]), (conclusion, 0))

    def test_ci_only_does_not_retry_after_observing_a_terminal_failure(self):
        jobs = self.data[JOBS]
        options = ("--wait", "--timeout-minutes", "1", "--json")
        for source in ("run", "job"):
            with self.subTest(source=source):
                if source == "run":
                    self.data[EXACT] = runs(dict(self.run_info, conclusion="cancelled"))
                    self.data[JOBS] = "network"
                else:
                    active = runs(dict(self.run_info, status="in_progress", conclusion=None))
                    self.data[EXACT] = {"sequence": [active, "network"]}
                    self.jobs[0]["conclusion"] = "failure"
                    self.data[JOBS] = jobs
                report = self.ci(2, *options)
                self.assertEqual((report["elapsed_seconds"], report["retries"]), (0, 0))
                if source == "run":
                    self.assertEqual(report["conclusion"], "cancelled")
                else:
                    self.assertEqual(report["jobs"][NAMES[0]], "failure")
                self.assertIn("网络", "".join(report["reasons"]))

    def test_ci_only_keeps_same_attempt_failures_and_invalid_evidence(self):
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        success = runs(self.run_info)
        green = self.data[JOBS]
        for conclusion in ("failure", "cancelled", "skipped", None):
            with self.subTest(conclusion=conclusion):
                job = dict(self.jobs[0], conclusion=conclusion)
                if conclusion is None:
                    del job["status"]
                self.data[EXACT] = {"sequence": [active, success]}
                self.data[JOBS] = {"sequence": [[{"total_count": 1, "jobs": [job]}], green]}
                report = self.ci(1 if conclusion else 2, "--wait", "--json")
                self.assertEqual(report["elapsed_seconds"], 0)
                if conclusion:
                    self.assertEqual(report["jobs"][NAMES[0]], conclusion)
        self.data[JOBS] = green
        failed = runs(dict(self.run_info, conclusion="failure"))
        for transitions in ([failed, active, success], [failed, success], [success, active, success]):
            with self.subTest(rollback=len(transitions)):
                self.data[EXACT] = {"sequence": transitions}
                report = self.ci(1, "--wait", "--json")
                self.assertEqual(report["elapsed_seconds"], 0)

    def test_ci_only_does_not_reuse_a_success_that_changed_status_during_verification(self):
        active = runs(dict(self.run_info, status="in_progress", conclusion=None))
        self.data[EXACT] = {"sequence": [runs(self.run_info), active]}
        report = self.ci(1, "--json")
        self.assertEqual((report["status"], report["result"]), ("in_progress", "blocked"))
        self.assertNotIn("success", report["jobs"].values())
        self.data[EXACT] = {"sequence": [active, runs(self.run_info)]}
        self.data[JOBS] = {"sequence": [[{"total_count": 0, "jobs": []}], self.data[JOBS]]}
        report = self.ci(0, "--wait", "--json")
        self.assertEqual(report["elapsed_seconds"], 0)
        self.assertEqual(report["jobs"], dict.fromkeys(NAMES, "success"))

    def test_argument_errors_do_not_echo_private_input(self):
        for args in (("--pr", "private-input"), ("--wait", "--timeout-minutes", "private-input"),
                     ("--phase", "private-input"), ("--private-option",)):
            with self.subTest(option=args[0]):
                self.run_check(2, self.prepare_gh({}), SCRIPT, "--ci-only", *args)
                self.assertIn("--pr", self.stderr)

    def test_ci_only_rejects_mixed_arguments_before_querying_and_supports_other_targets(self):
        for args in (("--ci-only",), ("--ci-only", "--pr", "0"), ("--ci-only", "--pr", "325", "--phase", "after"),
                     ("--ci-only", "--pr", "325", "--timeout-minutes", "1"),
                     ("--ci-only", "--pr", "325", "--wait", "--timeout-minutes", "0"),
                     ("320", "325", "--phase", "before", "--wait"), ("320", "325")):
            self.run_check(2, self.prepare_gh({}), SCRIPT, *args)
        self.pr["base"]["ref"] = "release/test"
        self.data[ROOT + "/branches/release%2Ftest"] = {"name": "release/test", "commit": {"sha": MERGE}}
        self.run_info["head_branch"] = "release/test"
        self.data[EXACT.replace("branch=reg", "branch=release%2Ftest")] = runs(self.run_info)
        for job in self.jobs:
            job["head_branch"] = "release/test"
        self.assertEqual(self.ci(0, "--branch", "release/test", "--json")["branch"], "release/test")

    def test_ci_only_does_not_repeat_identical_progress_when_jobs_change(self):
        self.run_info.update(status="in_progress", conclusion=None)
        self.data[JOBS] = {"sequence": [[{"total_count": 0, "jobs": []}], self.data[JOBS]]}
        self.ci(1, "--wait", "--timeout-minutes", "1", "--json")
        messages = self.stderr.splitlines()
        self.assertEqual(len(messages), len(set(messages)), messages)

    def test_joint_diagnostics_locate_rendering_and_other_independent_findings(self):
        link = f"https://github.com/{REPO}/commit/{MERGE}"
        raw = (f"改动摘要：private-summary\n提交证据： {link}\n验证对象：隔离回归测试通过。\n"
               "历史异常及处理结果：无\n最终验收结论：通过")
        html = raw.replace(link, f'<a href="{link}">链接</a>').replace("\n", "<br>")
        self.comments[322].update(body=raw, body_html=html.replace("隔离回归", "专项"))
        self.parent.update(state="open", state_reason=None)
        self.jobs[0].update(conclusion="failure")
        output = self.check(1, "after", "--json")
        report = json.loads(output)
        self.assertEqual(report["result"], "blocked")
        self.assertNotIn("decision", report)
        self.assertNotIn(REPO, output)
        findings = report["diagnostics"]
        mismatch, = [item for item in findings if "原文与渲染" in item["reason"]]
        self.assertEqual((mismatch["source"], mismatch["issue"], mismatch["comment_id"],
                          mismatch["field"], mismatch["line"]), ("comment", 322, 422, "验证对象", 3))
        self.assertIs(mismatch["recoverable"], False)
        self.assertIn("渲染", mismatch["next_step"])
        self.assertTrue(any(item["issue"] == 320 and "未以完成" in item["reason"] for item in findings))
        self.assertTrue(any(item["source"] == "ci" and "失败" in item["reason"] for item in findings))
        calls = self.requests()
        text = self.check(1, "after")
        self.assertEqual(calls, self.requests())
        for item in findings:
            self.assertIn(item["reason"], text)
            self.assertIn(item["next_step"], text)

    def test_draft_does_not_use_test_merge_sha(self):
        self.pr.update(state="open", merged=False, draft=True)
        report = self.check(1)
        self.assertIn("清单完成 2/2", report)
        self.assertIn("阻塞：PR #325 草稿，未合并", report)
        self.assertIn("待人工确认：合并后再核对 CI 与交付记录", report)
        self.assertNotIn(MERGE, report)

    def test_wrong_base_or_unverifiable_merge_blocks_ci(self):
        for field, value, code, reason in (
                ("base", {"repo": {"full_name": REPO}, "ref": "main"}, 1, "目标分支不符"),
                ("base", {"repo": {"full_name": "other/project"}, "ref": "reg"}, 1, "目标仓库不符"),
                ("number", 326, 2, "PR"), ("merged", None, 2, "PR"),
                ("merge_commit_sha", "abc", 2, "合并提交")):
            with self.subTest(field=field, value=value):
                self.data[ROOT + "/pulls/325"] = {**self.pr, field: value}
                self.assertIn(reason, self.check(code))

    def test_merge_ci_links_exact_attempt_and_required_jobs(self):
        report = self.check(0, "after")
        self.assertIn(f"已合并：{MERGE}", report)
        self.assertIn("https://github.com/example/project/actions/runs/81/attempts/2", report)
        for name in NAMES:
            self.assertIn(f"{name}：成功", report)

    def test_joint_comment_window_checks_the_same_issues_and_rejects_drift(self):
        for number in range(323, 333):
            self.parent["sub_issues_summary"]["total"] += 1
            self.data[ROOT + "/issues/320/sub_issues?per_page=100"][0].append(issue(number))
            self.data[f"{ROOT}/issues/{number}/comments?per_page=100"] = [[comment(number)]]
            self.pr["body_html"] += f"<p>Refs #{number}</p>"
        result = json.loads(self.check(0, "after", "--json"))
        self.assertLessEqual(result["stats"]["logical"], 10)
        self.assertEqual(result["stats"]["graphql"], 1)
        self.assertFalse(any("/comments?" in call for call in self.requests()))
        self.data["graph_changes"] = [{ROOT + "/issues/320": {"state": "open"}}]
        self.assertIn("#320", self.check(2, "after"))
        self.data["graphql"] = "limited"
        report = json.loads(self.check(2, "after", "--json"))
        self.assertIn("限流", report["diagnostics"][0]["reason"])
        self.assertEqual(self.requests()[-1], "POST graphql")

    def test_joint_reuses_only_the_same_commit_pair_and_rechecks_a_moving_branch(self):
        exact = self.task_push()
        branch = ROOT + "/branches/main"
        other = "f" * 40
        compare = f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"
        self.data[compare] = dict(status="ahead", base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=MERGE))
        self.data[compare.replace(HEAD, other)] = dict(
            status="behind", base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=other))
        self.data[branch]["commit"]["sha"] = HEAD
        self.check(0, "after", "--branch", "main")
        self.assertEqual(self.requests().count("GET " + compare), 1)
        self.assertEqual(self.requests().count("GET " + branch), 2)
        self.assertEqual(self.requests().count("GET " + exact), 2)
        self.data[branch] = {"sequence": [self.data[branch], dict(name="main", commit=dict(sha=other))]}
        self.check(1, "after", "--branch", "main")
        self.assertIn("GET " + compare.replace(HEAD, other), self.requests())

    def test_joint_reports_skipped_checks_and_keeps_independent_comment_findings(self):
        self.data[ROOT + "/pulls/325/commits?per_page=100"] = [[]]
        self.child["comments"] = 0
        self.data[ROOT + "/issues/322/comments?per_page=100"] = [[]]
        findings = json.loads(self.check(2, "after", "--json"))["diagnostics"]
        self.assertTrue(any(item["issue"] == 322 and "缺少可信" in item["reason"] for item in findings))
        self.assertTrue(any(item["field"] == "提交证据" and item["status"] == "skipped" for item in findings))
        self.data[ROOT + "/pulls/325"] = "denied"
        self.parent.update(state="open", state_reason=None)
        findings = json.loads(self.check(2, "after", "--json"))["diagnostics"]
        self.assertEqual(self.requests()[-1], "GET " + ROOT + "/pulls/325")
        self.assertTrue(any(item["source"] == "issue" and "未以完成" in item["reason"] for item in findings))
        self.assertEqual({item["source"] for item in findings if item["status"] == "skipped"},
                         {"ci", "commits", "comment"})

    def test_joint_history_is_explicit_and_normal_reads_are_constant(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        candidates = []
        for index in range(50):
            commit = HEAD if index == 49 else f"{index + 1:040x}"
            self.data[f"{ROOT}/compare/{MERGE}...{commit}?per_page=1"] = dict(
                status="ahead", base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=MERGE))
            candidates.append(dict(self.run_info, id=82 + index, head_sha=commit))
        calls = []
        for count in (0, 50):
            self.data[SINCE_MERGE] = runs(self.run_info, *candidates[:count])
            report = json.loads(self.check(0, "after", "--json"))
            calls.append(self.requests())
            self.assertEqual(report["stats"]["actual"], len(calls[-1]))
            self.assertEqual(calls[-1].count("GET " + EXACT), 2)
            self.assertNotIn("GET " + SINCE_MERGE, calls[-1])
        self.assertEqual(calls[0], calls[1])
        report = json.loads(self.check(0, "after", "--history", "--json"))
        self.assertEqual(len(report["history"]), 50)
        self.assertEqual(report["history"][25]["sha"], candidates[25]["head_sha"])
        self.assertTrue(report["history"][25]["contains_merge"])
        self.assertEqual(sum("/compare/" in call for call in self.requests()), 50)
        self.assertEqual(self.requests().count("GET " + SINCE_MERGE), 1)
        self.data[SINCE_MERGE] = runs(dict(self.run_info, run_attempt=3))
        self.assertIn("检查期间发生变化", self.check(1, "after", "--history"))
        self.data[EXACT] = {"sequence": [runs(self.run_info), runs()]}
        self.assertIn("运行消失", self.check(2, "after"))

    def test_merge_ci_changes_during_verification_require_a_fresh_check(self):
        for phase in ("before", "after"):
            for change, outcome in (({"run_attempt": 3, "conclusion": "failure"}, "失败"),
                                    ({"run_attempt": 3}, "成功"), ({"id": 82}, "成功"),
                                    ({"status": "in_progress", "conclusion": None}, "运行中"),
                                    ({"conclusion": "cancelled"}, "取消")):
                with self.subTest(phase=phase, change=change):
                    observed = {**self.run_info, **change}
                    self.data[EXACT] = {"sequence": [runs(self.run_info), runs(observed)]}
                    report = self.check(1, phase)
                    self.assertIn("阻塞：合并提交 CI 在检查期间发生变化", report)
                    self.assertIn(f"{outcome} https://github.com/{REPO}/actions/runs/"
                                  f"{observed['id']}/attempts/{observed['run_attempt']}", report)
                    self.assertNotIn("合并提交 CI：成功", report)

    def test_known_run_failure_survives_job_lookup_error(self):
        self.run_info["conclusion"] = "failure"
        self.data[JOBS] = "denied"
        report = self.check(2)
        self.assertIn("阻塞：合并提交 CI：失败", report)
        self.assertIn("无法核实", report)

    def test_green_results_from_other_sources_or_attempts_never_count(self):
        for source, field, value in (
                (self.run_info, "head_sha", HEAD), (self.run_info, "event", "pull_request"),
                (self.run_info, "head_branch", "dev"), (self.run_info, "path", "other.yml"),
                (self.run_info, "repository", {"full_name": "other/project"}),
                (self.run_info, "id", True), (self.run_info, "run_attempt", None),
                (self.jobs[0], "head_sha", HEAD), (self.jobs[0], "run_id", 99),
                (self.jobs[0], "run_attempt", 1), (self.jobs[0], "head_branch", "dev")):
            with self.subTest(field=field, value=value):
                original = source[field]
                source[field] = value
                self.assertIn("无法核实", self.check(2))
                source[field] = original

    def test_run_and_required_checks_must_finish_successfully(self):
        for source, label in ((self.run_info, "合并提交 CI"), (self.jobs[0], NAMES[0])):
            for status, conclusion, reason in (("queued", None, "等待"), ("in_progress", None, "运行中"),
                                               ("completed", "skipped", "跳过"), ("completed", "failure", "失败"),
                                               ("completed", "cancelled", "取消"), ("completed", None, "未知")):
                with self.subTest(label=label, reason=reason):
                    source.update(status=status, conclusion=conclusion)
                    self.assertIn(f"{label}：{reason}", self.check(1))
            source.update(status="completed", conclusion="success")
        self.jobs[0]["name"] = "notify_feishu"
        self.assertIn("Security checks：未运行", self.check(1))
        self.data[EXACT] = [{"total_count": 0, "workflow_runs": []}]
        self.assertIn("合并提交 CI：未运行", self.check(1))

    def test_joint_check_stops_ci_discovery_when_merged_commit_is_still_pending(self):
        self.data[SINCE_MERGE] = "denied"
        for state in ("queued", "in_progress", "requested", "waiting", "pending"):
            with self.subTest(state=state):
                self.run_info.update(status=state, conclusion=None)
                self.assertIn("已合并待验收", self.check(1))
                self.assertNotIn("GET " + JOBS, self.requests())
                self.assertNotIn("GET " + SINCE_MERGE, self.requests())
        self.data[EXACT] = runs()
        self.assertIn("已合并待验收", self.check(1))

    def test_later_green_run_is_separate_even_if_it_contains_the_merge(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        comparison = {"status": "ahead", "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = comparison
        self.data[SINCE_MERGE] = [
            {"total_count": 1, "workflow_runs": [dict(self.run_info, id=82, head_sha=HEAD)]}]
        self.run_info["conclusion"] = "cancelled"
        report = self.check(1)
        self.assertIn("合并提交 CI：取消", report)
        self.assertIn(f"替代候选：{HEAD} 包含合并提交", report)
        self.assertIn("成功 https://github.com/example/project/actions/runs/82/attempts/2", report)
        self.assertIn("不能替代", report)
        comparison.update(status="diverged", merge_base_commit={"sha": "c" * 40})
        self.run_info["conclusion"] = "success"
        self.assertIn("无法证明目标分支包含合并提交", self.check(1))

    def cancelled_with_successor(self):
        self.run_info["conclusion"] = "cancelled"
        self.data[ROOT + "/pulls/326"] = dict(self.pr, number=326, merge_commit_sha=HEAD, body_html="")
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        self.data[f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1"] = {
            "status": "ahead", "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}
        self.data[ROOT + "/contents/.github/workflows/ci.yml?ref=" + HEAD] = dict(
            type="file", path=".github/workflows/ci.yml", encoding="base64",
            content=base64.b64encode(self.workflow.read_bytes()).decode())
        successor = dict(self.run_info, id=82, head_sha=HEAD, conclusion="success")
        self.data[EXACT.replace(MERGE, HEAD)] = runs(successor)
        self.data[JOBS.replace("runs/81", "runs/82")] = [
            {"total_count": 4, "jobs": [dict(job, run_id=82, head_sha=HEAD) for job in self.jobs]}]
        return ("--supplement-pr", "326")

    def test_supplement_requires_review_and_one_confirmation_bound_to_both_attempts(self):
        options = self.cancelled_with_successor()
        preview = self.check(1, "before", *options)
        digest = preview.split("补充验收摘要：")[1].splitlines()[0]
        review = ("--diff-reviewed", "--coverage-reviewed", "--confirm-supplement", digest)
        for incomplete in (review[1:], review[:1] + review[2:], review[:2], review[:3] + ("0" * 64,)):
            self.assertIn("待人工确认", self.check(1, "before", *options, *incomplete))
        for phase, extra in (("before", ("--closing", "322")), ("after", ())):
            report = self.check(0, phase, *options, *review, *extra)
            self.assertIn("原合并提交 CI：取消", report)
            self.assertIn("补充验收通过", report)
            if phase == "after":
                self.assertIn("已验收关闭", report)
        self.run_info["run_attempt"] = 3
        self.assertIn("待人工确认", self.check(1, "before", *options, *review))

    def test_supplement_does_not_offer_confirmation_without_matching_ci_and_ancestry(self):
        options = self.cancelled_with_successor()
        for key, bad in ((EXACT, runs(dict(self.run_info, conclusion="failure"))),
                         (EXACT, {"sequence": [runs(self.run_info), runs(dict(self.run_info, run_attempt=3))]}),
                         (EXACT.replace(MERGE, HEAD), runs()),
                         (JOBS.replace("runs/81", "runs/82"), [{"total_count": 1, "jobs": [
                             dict(self.jobs[0], run_id=82, head_sha=HEAD, conclusion="failure")]}]),
                         (f"{ROOT}/compare/{MERGE}...{HEAD}?per_page=1", {
                             "status": "diverged", "base_commit": {"sha": MERGE},
                             "merge_base_commit": {"sha": "c" * 40}})):
            original = self.data[key]
            self.data[key] = bad
            self.assertNotIn("补充验收摘要：", self.check(2 if "jobs?" in key else 1, "before", *options))
            self.data[key] = original

    def test_intermediate_runs_have_individual_relationships_even_without_tip_ci(self):
        self.data[ROOT + "/branches/reg"]["commit"]["sha"] = HEAD
        middle, unrelated = "c" * 40, "d" * 40
        for commit in (HEAD, middle, unrelated):
            self.data[f"{ROOT}/compare/{MERGE}...{commit}?per_page=1"] = {
                "status": "diverged" if commit == unrelated else "ahead",
                "base_commit": {"sha": MERGE}, "merge_base_commit": {"sha": MERGE}}
        self.data[SINCE_MERGE] = [
            {"total_count": 3, "workflow_runs": [dict(self.run_info, id=83, head_sha=unrelated)]},
            {"total_count": 3, "workflow_runs": [dict(self.run_info, id=82, head_sha=middle), self.run_info]}]
        self.run_info["conclusion"] = "cancelled"
        report = self.check(1)
        self.assertIn("合并提交 CI：取消", report)
        self.assertIn("分支最新提交 CI：未运行", report)
        self.assertIn(f"替代候选：{middle} 包含合并提交", report)
        self.assertIn(f"替代候选：{unrelated} 未证实包含合并提交", report)
        self.assertIn("成功 https://github.com/example/project/actions/runs/82/attempts/2", report)
        self.assertIn("不能替代", report)

    def test_parent_only_cannot_vouch_for_undeclared_child_without_evidence(self):
        self.pr["body_html"] = "<p>Refs #320</p>"
        self.child["comments"] = 0
        self.data[ROOT + "/issues/322/comments?per_page=100"] = [[]]
        for phase in ("before", "after"):
            self.assertIn("待人工确认：未声明子工单归属：#322", self.check(1, phase))

    def test_only_explicit_declarations_define_delivery_scope(self):
        self.parent["sub_issues_summary"]["total"] = 2
        self.data[ROOT + "/issues/320/sub_issues?per_page=100"][0].append(issue(321))
        self.pr["body_html"] = ('<p>背景 #321</p><pre>Refs #321</pre><blockquote>Refs #321</blockquote>'
                                '<p>Refs <a href="https://github.com/example/project/issues/320">#320</a>'
                                '<br>Closes #322</p>')
        report = self.check(1)
        self.assertIn("PR 声明：#320、#322", report)
        self.assertIn("未声明：#321", report)
        self.assertIn("待人工确认：未声明子工单归属：#321", report)
        for body in ("<p>关联 #320</p>", "<p>Refs other/project#320</p>", "<code>Refs #320</code>",
                     '<p>Refs <a href="https://github.com/other/project/issues/320">#320</a></p>'):
            self.pr["body_html"] = body + "<p>Refs #322</p>"
            self.assertIn("未声明父工单", self.check(1))
        self.pr["body_html"] = "<p>Refs #320 · Refs #322 · Refs #999</p>"
        self.assertIn("待人工确认：声明超出父子范围：#999", self.check(1))

    def test_before_exempts_only_current_issue_and_after_requires_completed(self):
        self.parent.update(state="open", state_reason=None)
        self.assertIn("关单前：#320", self.check(0))
        self.assertIn("#320 未以完成状态关闭", self.check(1, "after"))
        self.child.update(state="open", state_reason=None)
        self.assertIn("#322 未以完成状态关闭", self.check(1))
        self.parent["body_html"] = '<li><input type="checkbox">整合</li>'
        self.assertIn("关单前：#322", self.check(0, "before", "--closing", "322"))
        self.child.update(state="closed", state_reason="not_planned")
        self.assertIn("#322 未以完成状态关闭", self.check(1))
        self.child.update(state_reason="completed", body_html='<li><input type="checkbox">遗漏</li>')
        self.assertIn("阻塞：#322 清单未完成", self.check(1, "after"))
        self.child["body_html"] = ""
        self.assertIn("待人工确认：#322 无清单", self.check(1))
        self.assertIn("未声明待关工单", self.check(1, "before", "--closing", "999"))
        self.check(2, "after", "--closing", "322")

    def test_per_issue_evidence_uses_trusted_rendered_comments_across_pages(self):
        endpoint = ROOT + "/issues/322/comments?per_page=100"
        self.child["comments"] = 2
        self.data[endpoint] = [[dict(comment(322), id=8, body_html="旧记录")], [self.comments[322]]]
        report = self.check(0, "after")
        self.assertIn("https://github.com/example/project/issues/322#issuecomment-422", report)
        self.assertIn(f"https://github.com/example/project/commit/{MERGE}", report)
        self.assertIn("关单后复核通过", report)
        self.data[endpoint] = [[]]
        self.child["comments"] = 0
        self.assertIn("待人工确认：#322 缺少可信交付记录", self.check(1))
        self.data[endpoint] = [[dict(comment(322), author_association="NONE")]]
        self.child["comments"] = 1
        self.assertIn("待人工确认：#322 缺少可信交付记录", self.check(1))
        self.data[endpoint] = [[comment(320)]]
        self.assertIn("无法核实", self.check(2))

    def test_thanks_do_not_replace_delivery_but_corrections_still_block(self):
        self.child["comments"] = 3
        later = dict(comment(322), id=423, body_html="谢谢，辛苦了！")
        thanks = dict(later, id=424)
        self.data[ROOT + "/issues/322/comments?per_page=100"] = [[self.comments[322]], [later, thanks]]
        self.assertIn("issuecomment-422", self.check(0))
        for note in ("撤回此前结论", "实测未通过", "原验收结论无效", "不认可此前交付", "仍有待办", "待补充证据",
                     "改动：补充校验，验证：回归测试通过"):
            with self.subTest(note=note):
                later["body_html"] = note
                self.assertIn("待人工确认：#322", self.check(1))
        later["body_html"] = comment(322)["body_html"]
        self.assertIn("issuecomment-423", self.check(0))

    def test_permalink_must_target_this_merge_or_a_commit_listed_in_this_pr(self):
        self.pr["commits"] = 2
        self.data[ROOT + "/pulls/325/commits?per_page=100"] = [[{"sha": "c" * 40}], [{"sha": HEAD}]]
        record = self.comments[322]
        original = record["body_html"]
        record["body"] = record["body"].replace(MERGE, HEAD)
        record["body_html"] = original.replace(MERGE, HEAD)
        self.assertIn(f"https://github.com/{REPO}/commit/{HEAD}", self.check(0))
        for invalid in (original.replace(MERGE, "d" * 40), original.replace(MERGE, MERGE[:7]),
                        original.replace(REPO, "other/project"), original.replace(MERGE, MERGE + "?x"),
                        original.replace("/commit/", "/blob/")):
            with self.subTest(invalid=invalid):
                record["body_html"] = invalid
                self.assertIn("#322 缺少本次交付的永久提交链接", self.check(1))
        for hidden in (f"<blockquote>{original}</blockquote>", f"<pre>{original}</pre>", f"<!--{original}-->"):
            record["body_html"] = hidden
            self.assertIn("#322 缺少可信交付记录", self.check(1))

    def offline(self, expected, *options):
        report = self.run_check(expected, self.prepare_gh({}), SCRIPT, *options)
        self.assertEqual([], self.requests())
        return report

    def test_comment_template_is_offline_and_has_no_decision(self):
        template = self.offline(0, "--comment-template")
        self.assertEqual(["改动摘要：", "提交证据：", "验证对象：", "历史异常及处理结果：", "最终验收结论："],
                         template.splitlines())
        self.offline(2, "--comment-template", "320", "325", "--phase", "before")

    def draft(self, expected, text, *options):
        path = self.root / "private-comment.md"
        path.write_text(text, encoding="utf-8")
        return self.offline(expected, "--comment-draft", path, *options)

    def test_comment_draft_needs_each_field_and_distinct_test_evidence(self):
        template = self.offline(0, "--comment-template")
        empty = self.draft(1, template)
        lines = []
        values = ("更新组合筛选", f"https://github.com/{REPO}/commit/{MERGE}", "隔离回归测试通过", "无", "通过")
        for number, (label, value) in enumerate(zip(template.splitlines(), values), 1):
            self.assertIn(f"第 {number} 行 {label}", empty)
            lines.append(label + value)
        draft = "\n".join(lines)
        self.assertIn("未核验远端", self.draft(0, draft))
        for line, value in enumerate(("  ", MERGE[:8], "private-预计通过", "  ", "可能通过")):
            with self.subTest(line=line):
                invalid = draft.replace(lines[line], template.splitlines()[line] + value)
                report = self.draft(1, invalid)
                self.assertIn(f"第 {line + 1} 行 {template.splitlines()[line]}", report)
                self.draft(1, draft.replace(lines[line], ""))
                self.draft(1, draft + "\n" + lines[line])
        self.offline(2, "--comment-draft", self.root / "private-missing")
        self.offline(2, "--comment-draft", self.root / "private-comment.md", "--ci-only", "--pr", "325")

    def test_history_with_render_wait_and_current_correction(self):
        text = (f"改动：现等待渠道详情渲染后再断言。\nhttps://github.com/{REPO}/commit/{MERGE}\n"
                "历史：首次测试失败，已修复并复测通过。\n验证：隔离回归测试通过。")
        self.draft(0, text)
        for detail in ("仍有 1 个失败用例", "仍有一项待修复", "失败用例：2", "还有失败用例"):
            self.draft(1, text.replace("复测通过。", "复测通过，" + detail + "。"))
        for detail in ("失败用例数为 0", "0 个失败用例", "覆盖失败用例"):
            self.draft(0, text + detail + "。")
        for extra in ("仍在等待", "部署失败", "更正：实际 3/5 通过", "待部署"):
            self.draft(1, text + extra)

    def test_historical_delivery_comment_separates_the_permalink_and_ci_attempts(self):
        link = f"https://github.com/{REPO}/commit/{MERGE}"
        draft = (f"改动摘要：调整 #463 的跟踪方式。\n提交证据：\n{link}\n"
                 "验证对象：HTTP 400/422 隔离回归测试通过。\n"
                 "历史异常及处理结果：首轮 CI 被取消，原提交第二轮复测通过。\n最终验收结论：通过")
        self.draft(0, draft)
        for change in ("原提交第二轮复测通过率 50%", "其他提交第二轮复测通过", "原提交第二轮复测通过，实际 3/5 通过"):
            self.assertIn("第 5 行 历史异常及处理结果", self.draft(1, draft.replace("原提交第二轮复测通过", change)))
        self.assertIn("第 2 行 提交证据", self.draft(1, draft.replace(link, "参考：" + link)))

    def test_comment_autolinks_require_the_same_repository_reference_and_unique_commit(self):
        root = f"https://github.com/{REPO}"
        link = f"{root}/commit/{MERGE}"
        raw = (f"改动摘要：调整 #463 的跟踪方式。\n提交证据：\n{link}\n"
               f"验证对象：{HEAD[:7]} 的 HTTP 400/422 回归测试通过。\n"
               "历史异常及处理结果：首轮 CI 被取消，原提交第二轮复测通过。\n最终验收结论：通过")
        rendered = (raw.replace("#463", f'<a href="{root}/issues/463">#463</a>')
                    .replace(link, f'<a href="{link}"><code>{MERGE[:7]}</code></a>')
                    .replace(HEAD[:7], f' <a href="{root}/commit/{HEAD}"><code>{HEAD[:9]}</code></a>')
                    .replace("\n", "<br>\n"))
        record = self.comments[322]
        record.update(body=raw, body_html=rendered)
        self.check(0)
        for changed, field in ((rendered.replace("/issues/463", "/issues/464"), "改动摘要"),
                               (rendered.replace("/issues/463", "/issues/463#other"), "改动摘要"),
                               (rendered.replace("#463", "#464"), "改动摘要"),
                               (rendered.replace(HEAD, "c" * 40), "验证对象"),
                               (rendered.replace(HEAD[:9] + "</code>", "c" * 9 + "</code>"), "验证对象"),
                               (rendered.replace(REPO + "/commit/" + HEAD, "another/project/commit/" + HEAD), "验证对象"),
                               (rendered.replace(MERGE, HEAD), "提交证据"),
                               (rendered.replace("回归测试通过", "<span hidden>回归测试通过</span>"), "验证对象")):
            with self.subTest(field=field, changed=changed):
                record.update(body_html=changed)
                self.assertIn(field, self.check(1))
        record.update(body_html=rendered)
        self.pr["commits"] = 2
        self.data[ROOT + "/pulls/325/commits?per_page=100"][0].append({"sha": HEAD[:7] + "d" * 33})
        self.assertIn("原文第 4 行 验证对象", self.check(1))

    def test_comment_context_keeps_current_failures_in_any_field(self):
        history = "来源检查首轮等待超时，第二轮通过。"
        body = ("改动摘要：自动排除未通过组合。\n"
                f"提交证据：https://github.com/{REPO}/commit/{MERGE}\n"
                "验证对象：隔离回归测试通过，覆盖排除未通过组合。\n"
                f"历史异常及处理结果：{history}\n最终验收结论：通过")
        self.draft(0, body)
        for reason in ("待填写", "处理结果未知", "未见处理结果"):
            self.assertIn("第 4 行 历史异常及处理结果", self.draft(1, body.replace(history, reason)))
        self.assertIn("第 7 行", self.draft(1, body + "\n\nprivate-field：7/8"))
        self.assertIn("第 6 行", self.draft(1, body + "\n其他：https://github.com/another/project/commit/" + HEAD))
        for note in ("当前仍在等待", "测试部分通过", "失败未解决", "撤销此前结论", "原证据冲突",
                     "来源检查首轮等待超时", "当前来源检查超时", "实测 3/5 通过", "任务 CI 未通过",
                     "排除未通过组合，但验收未通过", "来源检查首轮等待超时，第二轮通过率 0%"):
            with self.subTest(note=note):
                report = self.draft(1, body + "\nprivate-field：" + note)
                self.assertIn("第 6 行", report)
                self.assertIn("第 4 行 历史异常及处理结果：", self.draft(1, body.replace(history, history + note)))

    def test_offline_legacy_record_preserves_verification_manual_and_link_rules(self):
        link = f"https://github.com/{REPO}/commit/{MERGE}"
        text = f"改动：排除未通过组合。\n合并提交：{link}\n历史：来源检查首轮等待超时，第二轮通过。\n验证：HTTP 400/422 测试通过。"
        self.draft(0, text)
        self.draft(0, text.replace("HTTP 400/422 测试通过。", "证据失效反例测试通过。"))
        self.draft(0, text.replace("HTTP 400/422 测试通过。", "测试通过（5/5 项）。"))
        for note in ("验证：通过", "验证：回归未通过", "验证：如果测试通过", "验证：测试通过 3/5",
                     "验证：测试通过？", "验证：HTTP 400/422 测试通过，实际仅 7/8 通过。"):
            with self.subTest(note=note):
                self.assertIn("第 4 行 验证", self.draft(1, text.rsplit("\n", 1)[0] + "\n" + note))
        self.assertIn("提交证据", self.draft(1, text.replace(MERGE, MERGE[:8])))
        self.assertIn("改动摘要", self.draft(1, text.split("\n", 1)[1]))
        self.assertIn("人工验收", self.draft(1, text, "--manual-required"))
        self.assertIn("人工验收", self.draft(1, text + "\n人工验收：private-input"))
        self.draft(0, text + "\n人工验收：已通过，逐条核对。", "--manual-required")
        self.assertIn("人工验收：", self.offline(0, "--comment-template", "--manual-required"))

    def test_manual_result_must_be_a_current_independent_statement(self):
        link = f"https://github.com/{REPO}/commit/{MERGE}"
        text = (f"改动摘要：调整组合筛选。\n提交证据： {link}\n验证对象：隔离回归测试通过。\n"
                "历史异常及处理结果：无\n最终验收结论：通过\n")
        self.child["body_html"] += "<p>需人工验收</p>"
        for note in ("如果人工验收已通过，则关单。", "历史：首轮人工验收已通过。"):
            with self.subTest(note=note, draft=True):
                self.assertIn("人工验收未确认", self.draft(1, text + note, "--manual-required"))
            with self.subTest(note=note, draft=False):
                html = (text + note).replace(link, f'<a href="{link}">链接</a>').replace("\n", "<br>\n")
                self.comments[322].update(body=text + note, body_html=f"<p>{html}</p>")
                self.assertIn("#322 人工验收未确认", self.check(1, "before", "--closing", "322"))
        self.draft(0, text + "人工验收：不适用：纯脚本。", "--manual-required")

    def test_remote_comment_must_still_render_match_commit_and_survive_corrections(self):
        link = f"https://github.com/{REPO}/commit/{MERGE}"
        text = (f"改动摘要：排除未通过组合。\n提交证据： {link}\n验证对象：隔离回归测试通过。\n"
                "历史异常及处理结果：来源检查首轮等待超时，第二轮通过。\n最终验收结论：通过")
        self.draft(0, text)
        html = "<p>" + text.replace(link, f'<a href="{link}">链接</a>').replace("\n", "<br>\n") + "</p>"
        record = self.comments[322]
        record.update(body=text, body_html=html)
        self.assertIn("关单前检查通过", self.check(0, "before", "--closing", "322"))
        for missing in (None, 42):
            with self.subTest(missing=missing):
                record["body"] = missing
                self.assertIn("#322 评论原文与渲染不符", self.check(1, "before", "--closing", "322"))
        record["body"] = text
        for changed in (html.replace("隔离回归测试通过。", "<code>隔离回归测试通过。</code>"),
                        html.replace(MERGE, "c" * 40), html.replace("结论：通过", "结论："),
                        html.replace(MERGE, "c" * 40) + f'<p>其他参考：<a href="{link}">链接</a></p>',
                        html.replace("排除未通过组合", "调整组合筛选"),
                        html.replace("第二轮通过", "第二轮部分通过"),
                        html.replace("排除未通过组合", "排除未通过组合，当前仍在等待")):
            with self.subTest(html=changed):
                record["body_html"] = changed
                self.assertIn("#322 评论原文与渲染不符", self.check(1, "before", "--closing", "322"))
        # 即使原文与实际渲染一致，也不能让其他正确的参考链接替代主证据。
        for label in ("其他参考", "其他提交证据", "<em>其他</em>提交证据"):
            with self.subTest(label=label):
                visible = re.sub("<[^>]+>", "", label)
                record["body"] = text.replace(MERGE, "c" * 40) + "\n" + visible + "： " + link
                record["body_html"] = html.replace(MERGE, "c" * 40) + f'<p>{label}： <a href="{link}">链接</a></p>'
                self.assertIn("#322 缺少本次交付的永久提交链接", self.check(1, "before", "--closing", "322"))
        record["body"] = text
        record["body_html"] = html
        self.child["body_html"] += "<p>需人工验收</p>"
        self.assertIn("#322 人工验收未确认", self.check(1, "after"))
        record["body_html"] += "<p>人工验收已通过，已逐项执行。</p>"
        record["body"] += "\n人工验收已通过，已逐项执行。"
        self.assertIn("关单后复核通过", self.check(0, "after"))
        self.child["comments"] = 2
        later = dict(record, id=999, body="更正：原结论已撤销。", body_html="<p>更正：原结论已撤销。</p>")
        self.data[ROOT + "/issues/322/comments?per_page=100"] = [[record, later]]
        self.assertIn("#322 交付后有否定", self.check(1, "after"))

        correction = "更正：无法排除未通过组合测试的情况。"
        later.update(body=correction, body_html=f"<p>{correction}</p>")
        with self.subTest(draft=True):
            self.assertIn("第 6 行", self.draft(1, text + "\n" + correction))
        with self.subTest(draft=False):
            self.assertIn("#322 交付后有否定", self.check(1, "after"))

        later.update(body="最终验收结论：暂缓。", body_html="<p>最终验收结论：暂缓。</p>")
        self.assertIn("#322 缺少本次交付的永久提交链接", self.check(1, "after"))

    def test_comment_cannot_hide_failed_checks_or_supply_conflicting_evidence(self):
        url = f"https://github.com/{REPO}/commit/{MERGE}"
        original = f"改动：排除未通过组合。\n合并提交：{url}\n验证：隔离测试通过。"
        for alteration in ("\n记录：证据与实际不符", "\n其他：仍在排队", "\n更正：当前未决", "\n结论：不通过",
                           "\n备注：未能解决", "\n结果：验证尚未完成", "\n提交证据：" + url.replace(REPO, "other/project")):
            with self.subTest(alteration=alteration):
                self.draft(1, original + alteration)
        for hidden in ("    验证：测试通过", "> 验证：测试通过", "~~验证：测试通过~~", "<!-- 验证：测试通过。 -->",
                       "~~~\n验证：测试通过\n~~~", "\x60验证：测试通过。\x60", "验证：预期：测试通过。"):
            with self.subTest(hidden=hidden):
                self.draft(1, original.replace("验证：隔离测试通过。", hidden))
        self.draft(1, original.replace("隔离测试通过。", "来源检查首轮等待超时，第二轮通过。"))
        self.draft(1, original.replace("隔离测试通过。", "人工验收已通过。"))
        self.draft(1, original.replace(url, "private-prefix-" + url))

    def test_change_summary_is_not_a_verification_result(self):
        record = self.comments[322]
        original = record["body_html"].replace("<p>验证：隔离回归测试通过。</p>", "")
        for phase in ("before", "after"):
            for summary in ("新增测试通过率统计", "调整 CI 通过后的通知", "记录回归测试通过"):
                with self.subTest(phase=phase, summary=summary):
                    record["body_html"] = original.replace("实现工单清单核对", summary)
                    self.assertIn("待人工确认：#322 验证说明", self.check(1, phase))

    def test_summary_and_verification_need_distinct_evidence(self):
        record = self.comments[322]
        original = record["body_html"].replace("验证：隔离回归测试通过。", "隔离回归测试通过。")
        for phase in ("before", "after"):
            with self.subTest(phase=phase):
                record["body"] = (record["body"].replace("实现工单清单核对", "新增测试通过率统计")
                                  .replace("验证：隔离回归测试通过。", "隔离回归测试通过。"))
                record["body_html"] = original.replace("实现工单清单核对", "新增测试通过率统计")
                self.assertIn("交付评论：", self.check(0, phase))
                record["body_html"] = original.replace("改动：实现工单清单核对。", "")
                self.assertIn("#322 缺少改动摘要", self.check(1, phase))
                record["body_html"] = original.replace("隔离回归测试通过。", "验证：统计测试通过率。")
                self.assertIn("#322 验证说明", self.check(1, phase))

    def test_partial_or_predicted_success_is_not_verification(self):
        record = self.comments[322]
        original = record["body_html"]
        for phase in ("before", "after"):
            for note in ("预计隔离测试通过，实际未执行", "单元测试通过，集成测试尚未执行", "测试通过，浏览器验收已跳过",
                         "预计隔离测试通过", "测试通过，但验收结论已撤销", "仅当 CI 通过，才发送通知。",
                         "验证：单元测试通过，集成测试没跑。", "验证：仅部分测试通过。", "回归通过，跳过用例：浏览器验收。",
                         "隔离测试通过。</p><p>集成测试还没执行。", "单元测试通过，浏览器验收未跑。",
                         "隔离测试通过（仅 3/5 项）。", "单元测试通过，集成测试未实际执行。",
                         "单元测试通过，集成测试只通过了一部分。", "改动：集成测试仅部分通过。</p><p>验证：单元测试通过。"):
                with self.subTest(phase=phase, note=note):
                    record["body_html"] = original.replace("验证：隔离回归测试通过。", note)
                    self.assertIn("待人工确认：#322 验证说明", self.check(1, phase))

    def test_complete_results_are_not_partial(self):
        record = self.comments[322]
        original = record["body_html"]
        for note in ("前后端两部分测试全部通过。", "隔离回归测试通过！", "测试通过（5/5 项）。",
                     "当前分支测试通过。", "回归测试通过，覆盖仅当 CI 通过才通知的场景。"):
            with self.subTest(note=note):
                record["body"] = comment(322)["body"].replace("隔离回归测试通过。", note)
                record["body_html"] = original.replace("隔离回归测试通过。", note)
                self.assertIn("关单前检查通过", self.check(0))

    def set_verification_comments(self, note, later=""):
        record = comment(320)
        record.update(user={"login": "reviewer"}, updated_at="2026-01-01T00:00:00Z",
                      body=f"改动：实现工单清单核对。\n合并提交 https://github.com/{REPO}/commit/{MERGE}\n验证：{note}",
                      body_html=record["body_html"].replace("隔离回归测试通过。", note))
        notes = [record]
        if later:
            notes.append(dict(record, id=421, body=later, body_html=f"<p>{later}</p>"))
        self.parent["comments"] = len(notes)
        self.data[ROOT + "/issues/320/comments?per_page=100"] = [notes]

    def test_http_status_pairs_in_joint_check_and_batch_preview(self):
        self.parent.update(state="open", state_reason=None, body="- [x] 验收", assignees=[{"login": "reviewer"}])
        self.data["user"] = {"login": "reviewer"}
        self.child.update(body="- [x] 验收", assignees=[self.data["user"]], sub_issues_summary={"total": 0})
        self.comments[322].update(user=self.data["user"], updated_at="2026-01-01T00:00:00Z",
                                  body=f"改动：实现工单清单核对。\n合并提交 https://github.com/{REPO}/commit/{MERGE}\n验证：隔离回归测试通过。")
        for ticket in (self.parent, self.child):
            ticket["issue_dependencies_summary"] = {"total_blocked_by": 0}
            self.data[f"{ROOT}/issues/{ticket['number']}"] = ticket
            self.data[f"{ROOT}/issues/{ticket['number']}/dependencies/blocked_by?per_page=100"] = [[]]
        self.batch_workspace()
        plan = self.plan

        def preview(expected, *args):
            return self.run_check(expected, self.prepare_gh(self.data), self.script, plan, *args)

        success = "HTTP 400/422 测试通过。"
        self.set_verification_comments(success)
        self.assertIn("关单前检查通过", self.check(0))
        preview(0, "--init", "320", "325")
        data = json.loads(plan.read_text())
        data["tickets"]["320"].update(summary="实现工单清单核对", verification=success)
        plan.write_text(json.dumps(data))
        self.assertIn("计划摘要：", preview(0))

        for note, expected in (("HTTP 状态码 400/422 测试通过。", 0), ("HTTP 400/422 项测试通过（共 422 项）。", 1)):
            with self.subTest(draft=note):
                self.set_verification_comments(success)
                data["tickets"]["320"]["verification"] = note
                plan.write_text(json.dumps(data))
                preview(expected)
            with self.subTest(record=note):
                self.set_verification_comments(note)
                self.check(expected)
        data["tickets"]["320"]["verification"] = success
        plan.write_text(json.dumps(data))
        for note, later in (("测试通过 400/422。", ""), ("HTTP 7/8 测试通过。", ""),
                            ("HTTP 400/422 测试通过，实际仅 7/8 通过。", ""),
                            ("HTTP 400/422 测试通过，回归测试通过 400/422。", ""),
                            (success + "\n回归结果：7/8。", ""), (success + "<br>回归结果：7/8。", ""),
                            (success + "<br />\n回归结果：7/8。", ""),
                            (success, "更正：测试失败，问题未解决。")):
            with self.subTest(note=note, later=later):
                self.set_verification_comments(note, later)
                self.assertIn("#320 交付后有否定或待办" if later else "#320 验证说明", self.check(1))
                self.assertIn("#320 现有评论含否定或待办", preview(1))

    def test_feature_names_do_not_hide_negative_results(self):
        ticket = batch.parse_issue(issue(322))
        def check(note):
            result = batch.audit.AuditResult()
            batch.audit.check_explanation(ticket, "改动：修复设置保存。\n验证：" + note, result)
            return result.pending

        for note in ("取消保存功能测试通过", "请求取消功能测试通过", "失败恢复流程验证通过", "证据失效反例测试通过",
                     "单元测试通过，取消保存功能测试通过后显示已保存。",
                     "测试通过，覆盖：证据失效反例、刷新。", "测试通过，覆盖干净环境和证据失效反例。",
                     "回归通过，覆盖：取消保存、刷新。", "回归通过，覆盖保存、取消保存和刷新。",
                     "测试通过，覆盖保存、取消保存及刷新。", "测试通过，覆盖保存，取消保存，刷新。",
                     "隔离 MySQL 和浏览器回归通过，覆盖四种组合保存与刷新、取消保存、并发保存及保留人工结论与质量策略。"):
            self.assertFalse(check(note), note)
            for correction in ("浏览器验收已取消", "测试失败", "仍有待办事项", "CI 被取消", "部分测试通过",
                               "测试失败恢复流程验证通过", "取消保存后测试失败", "覆盖取消保存、验收已取消",
                               "原证据已失效", "更正：证据失效。", "覆盖：证据失效反例，实际证据失效。",
                               "更正：失败用例数为 2。", "更正：浏览器验收取消、只跑了单测。", "仍有测试待跑",
                               "\n更正：实际仅通过 3/5 项。", "更正：原结论不正确。", "更正：未覆盖取消保存。"):
                self.assertTrue(check(note + "。" + correction), correction)
        for note in ("如果取消保存功能测试通过", "仅部分验证通过", "失败恢复流程验证通过（3/5 项）",
                     "回归通过，原证据失效反例测试通过", "测试通过，证据失效反例测试通过率",
                     "测试通过，覆盖实际证据失效反例。", "测试通过，覆盖证据失效反例外的场景。",
                     "覆盖：证据失效反例。", "验证：证据失效，反例测试通过。", "证据失效反例测试通过（仅 3/5 项）。",
                     "回归通过，未覆盖取消保存。", "测试通过，但未覆盖保存、取消保存、刷新。",
                     "请求取消功能测试通过，才允许合并。", "失败恢复流程验证通过，才可合并。",
                     "若满足以下条件：\n取消保存功能测试通过。", "测试通过，取消保存", "验证：通过", "验证通过", "验收取消保存功能测试通过"):
            self.assertTrue(check(note), note)

    def test_unresolved_comment_survives_later_success(self):
        for message in ("更正：登录测试失败，问题未解决。", "仍有待办。", "异议：登录数据没有保存。"):
            with self.subTest(message=message):
                self.set_verification_comments("登录测试通过。", message)
                self.data[ROOT + "/issues/320/comments?per_page=100"][0].reverse()
                self.assertIn("#320 交付后有否定或待办", self.check(1))

    def test_correction_after_success_blocks_delivery(self):
        ticket = batch.parse_issue(dict(issue(322), comments=2))
        for note in ("未覆盖取消保存。", "实际仅通过 3/5 项。", "原结论不正确。", "证据失效反例测试通过，但原证据已失效。"):
            later = dict(comment(322), id=999, body_html=f"<p>更正：{note}</p>")
            _, correction = batch.audit.review_comments(ticket, [comment(322), later])
            self.assertEqual(999, correction, note)

    def test_evidence_expiry_expectations_do_not_prove_test_results(self):
        ticket = batch.parse_issue(issue(322))
        for label in ("预期", "前提", "验收标准", "验收要求"):
            for history in ("", "任务 CI 通过。\n"):
                for goal in ("证据失效反例测试通过。", "覆盖证据失效反例，测试通过。", "测试通过，覆盖证据失效反例。"):
                    with self.subTest(label=label, history=history, goal=goal):
                        result = batch.audit.AuditResult()
                        text = f"改动：修复检查器。\n{history}验证：{label}：{goal}"
                        batch.audit.check_explanation(ticket, text, result)
                        self.assertTrue(result.pending)

    def test_summary_can_list_evidence_expiry_counterexamples(self):
        record = self.comments[322]
        summary = "整合审查、受限交付、干净环境和证据失效反例，注明适用范围"
        for key in ("body", "body_html"):
            record[key] = record[key].replace("实现工单清单核对", summary)
        self.assertIn("关单前检查通过", self.check(0))
        record["body_html"] += "<p>更正：原证据已失效。</p>"
        self.assertIn("待人工确认：#322 验证说明", self.check(1))

    def test_summary_describing_cancelled_runs_is_not_a_cancelled_verification(self):
        record = self.comments[322]
        for key in ("body", "body_html"):
            record[key] = record[key].replace("实现工单清单核对", "区分 CI 取消、跳过和替代运行")
        self.assertIn("关单前检查通过", self.check(0))
        record["body_html"] += "<p>浏览器验收已取消</p>"
        self.assertIn("待人工确认：#322 验证说明", self.check(1))

    def test_only_a_concrete_positive_verification_without_pending_work_counts(self):
        record = self.comments[322]
        original = record["body_html"]
        for note in ("", "验证：通过", "验证：尚未通过", "验证：隔离回归测试未通过", "验证：待确认",
                     "验证：隔离测试通过？", "验证：隔离测试预计通过", "隔离测试通过，待上线验收",
                     "验证：隔离测试未能全部通过", "测试通过，CI 仍在等待", "CI 通过，但回归被跳过",
                     "验证：隔离测试通过。验收尚未结束", "验证：隔离测试通过，仍有待办",
                     "验证：隔离回归测试通过，但仍有失败", "<code>验证：隔离测试通过</code>",
                     "验证：隔离测试通过。人工验收待确认", "验证：隔离回归测试通过。仍需上线验证"):
            with self.subTest(note=note):
                record["body_html"] = original.replace("验证：隔离回归测试通过。", note)
                self.assertIn("待人工确认：#322", self.check(1))
        record["body_html"] = original.replace("改动：实现工单清单核对。", "")
        self.assertIn("#322 缺少改动摘要", self.check(1))
        record["body"] += "人工验收已通过。"
        record["body_html"] = original.replace("验证：隔离回归测试通过。", "验证：隔离回归测试通过。人工验收已通过。")
        self.assertIn("人工验收", self.check(0))

    def test_checked_manual_gate_still_needs_explicit_evidence(self):
        self.child["body_html"] = '<li><input type="checkbox" checked>需人工验收或手工复核页面</li>'
        self.assertIn("待人工确认：#322 人工验收", self.check(1, "after"))
        self.comments[322]["body"] += "\n人工验收已通过：核对浏览器页面。"
        self.comments[322]["body_html"] += "<p>人工验收已通过：核对浏览器页面。</p>"
        self.assertIn("仅核对记录", self.check(0, "after"))

    def test_referenced_issues_outside_native_children_need_confirmation(self):
        child_endpoint = ROOT + "/issues/320/sub_issues?per_page=100"
        self.parent["sub_issues_summary"]["total"] = 0
        self.data[child_endpoint] = [[]]
        report = self.check(1)
        self.assertIn("声明超出父子范围：#322", report)

    def test_declaration_lists_and_ambiguous_refs_cannot_silently_drop_scope(self):
        self.pr["body_html"] = "<p>Refs #320, #322</p>"
        self.assertIn("PR 声明：#320、#322", self.check(0))
        self.pr["body_html"] = "<p>Refs #320<br>Refs other/project#322</p>"
        self.assertIn("待人工确认：PR 声明无法完整识别", self.check(1))
        self.pr["body_html"] = "<p>Refs #320<br>Refs #322（本次交付）</p>"
        self.assertIn("待人工确认：PR 声明无法完整识别", self.check(1))

    def test_missing_pages_or_denied_queries_preserve_other_findings_and_fail_closed(self):
        self.parent.update(state="open", state_reason=None)
        self.child["comments"] = 2
        self.assertIn("#322 评论数量不符", self.check(2, "after"))
        self.child["comments"] = 1
        self.data[JOBS][0]["total_count"] = 5
        self.assertIn("分页不完整", self.check(2, "after"))
        self.data[JOBS] = "denied"
        report = self.check(2, "after")
        self.assertIn("无法核实", report)
        self.assertIn("阻塞：#320 未以完成状态关闭", report)
        self.assertNotIn("issuecomment-422", report)
        self.assertEqual(self.requests()[-1], "GET " + JOBS)
        self.assertNotIn("复核通过", report)

    def test_child_precheck_defers_open_parent_evidence_but_not_its_own(self):
        self.parent.update(state="open", state_reason=None, comments=0)
        self.child.update(state="open", state_reason=None)
        self.data[ROOT + "/issues/320/comments?per_page=100"] = [[]]
        self.assertIn("仅检查 #322 的交付记录", self.check(0, "before", "--closing", "322"))
        self.assertIn("#320 缺少可信交付记录", self.check(1))
        self.child["comments"] = 0
        self.data[ROOT + "/issues/322/comments?per_page=100"] = [[]]
        self.assertIn("#322 缺少可信交付记录", self.check(1, "before", "--closing", "322"))


if __name__ == "__main__":
    unittest.main()
