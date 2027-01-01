"""以真实批量 CLI 和临时 Git 仓库核对模拟 gh 的读写顺序和整批请求量。"""

import base64
import subprocess
import json
from pathlib import Path
import shutil
import sys
import tempfile
import time
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from test_delivery_check import ROOT, REPO, EXACT, JOBS, HEAD, MERGE, comment, issue, runs
from gh_fixture import fixed_reads
from test_delivery_transport import DeliveryFixture


RELEASED = 'f' * 40
DEPLOYED = 'e' * 40
RELEASE_PR = ROOT + '/pulls/340'
PARENT = ROOT + '/issues/320'
CHILD = ROOT + '/issues/322'
SUB = '/sub_issues?per_page=100'
BLOCKERS = '/dependencies/blocked_by?per_page=100'
COMMENTS = '/comments?per_page=100'
STEPS = ('comment', 'checklist', 'close')
DIRECT = ('--no-deploy-reason', '仅调整项目技能和测试')
TEN_CHILDREN = (322, 323, 324, 326, 327, 328, 329, 330, 331, 332)
NEXT = '待发布：合入 main 并完成本地部署'


class BatchCLITests(DeliveryFixture):
    def setUp(self):
        super().setUp()
        self.prepare_batch()
        self.data['writes'] = dict.fromkeys(STEPS, 'ok')

    def prepare_gh(self, data):
        env = super().prepare_gh(data)
        # 模拟写入只会更新工单、评论及其关系。其余只读对象可在每次 CLI 启动前
        # 重新序列化。观测并发时所有请求都必须经过带事件记录的 gh。
        if "writes" in data and "graph_changes" not in data and not getattr(self, "observing", False):
            prefixes = tuple(ROOT + path for path in ("/branches/", "/pulls/", "/actions/", "/contents/"))
            readonly = {key: value for key, value in data.items() if key == ROOT or key.startswith(prefixes)}
            env["PATH"] = fixed_reads(self.root, readonly)
        return env

    def group(self, children=(322,)):
        parent = self.data[PARENT]
        parent['sub_issues_summary']['total'] = len(children)
        self.pr['body_html'] = '<p>' + ' · '.join(f'Refs #{n}' for n in (320, *children)) + '</p>'
        for n in children:
            key = f'{ROOT}/issues/{n}'
            ticket = dict(parent, number=n, sub_issues_summary={'total': 0})
            self.data[PARENT + SUB][0].append(ticket)
            self.data.update({key: ticket, key + BLOCKERS: [[]], key + COMMENTS: [[]]})

    def preview(self, *options, timeout=10):
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan, *options, timeout=timeout)
        self.assertFalse(self.writes())
        self.assertIn('1: - [x] 验收', self.stdout)
        self.approval = self.stdout.strip().split('计划摘要：')[-1]
        self.assertRegex(self.approval, r'^[0-9a-f]{64}$')
        self.assertIn(f'请求：逻辑 {len(self.requests())}（', self.stderr)
        return len(self.requests())

    def apply(self, expected=0, *options, timeout=10):
        self.run_check(expected, self.prepare_gh(self.data), self.script, self.plan, '--apply', self.approval, '--json',
                       *options, timeout=timeout)
        self.assertNotIn(self.approval, self.stdout)
        self.report = json.loads(self.stdout)
        self.assertEqual(self.report['result'], 'unverified' if expected else 'passed')
        self.assertEqual(self.report['stats']['actual'], len(self.requests()))
        return self.report['stats']

    def writes(self):
        return (self.root / 'write-order').read_text().splitlines()

    def observe_concurrency(self):
        self.observing = True
        # 必须在模拟 gh 锁定夹具文件前记录开始，否则并发请求也会看似串行。
        gh = self.root / 'gh'
        shebang, body = gh.read_text().split('\n', 1)
        gh.write_text(shebang + r"""
import atexit, sys
from pathlib import Path
kind = 'write' if '--method' in sys.argv else 'read'
def event(action):
    with Path('events').open('a') as log:
        print(action, kind, file=log)
event('start')
atexit.register(event, 'end')
""" + body)

    def check_concurrency(self, total):
        active = {'read': 0, 'write': 0}
        events = (self.root / 'events').read_text().splitlines()
        self.assertEqual(len(events), total * 2)
        for event in events:
            action, kind = event.split()
            active[kind] += 1 if action == 'start' else -1
            self.assertLessEqual(active['read'], 4)
            if active['write']:
                self.assertEqual(active, {'read': 0, 'write': 1})
        self.assertEqual(active, {'read': 0, 'write': 0})

    def closed_at_reg(self, key, number):
        self.data[key].update(issue(number), body='- [x] 验收')
        self.data[key + COMMENTS] = [[dict(comment(number), user=self.data['user'], updated_at='time',
                                           body=f'改动：实现工单清单核对。\nhttps://github.com/example/project/commit/{MERGE}'
                                                '\n验证：隔离回归测试通过。')]]

    def direct_fixture(self, children=(322,)):
        self.group(children)
        exact = self.task_push()
        for name in ('task_ci.py', 'task_evidence.py'):
            shutil.copy(Path(__file__).with_name(name), self.root / 'scripts')
        workflow = Path('.github/workflows/task-ci.yml')
        (self.root / workflow.parent).mkdir(parents=True)
        shutil.copy(Path(__file__).resolve().parents[1] / workflow, self.root / workflow)
        return exact

    def direct_plan(self):
        exact = self.direct_fixture()
        self.init('--branch', 'main')
        return exact

    def test_offline_and_status_are_read_only(self):
        self.direct_plan()
        self.run_check(0, self.prepare_gh({}), self.script, self.plan, "--offline", *DIRECT, "--json")
        self.assertEqual(json.loads(self.stdout)["stats"]["actual"], 0)
        self.assertFalse(self.requests())
        self.data[ROOT + "/pulls/325/reviews?per_page=100"] = [[]]
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan, "--status", *DIRECT, "--json")
        status = json.loads(self.stdout)["delivery_status"]
        self.assertEqual(status["remaining"], 6)
        self.assertEqual(status["stage"], "已合入，核对交付进度")
        self.assertEqual(status["head"], HEAD)
        self.assertEqual(status["next"], [322, "comment"])
        self.assertFalse(self.writes())

    def test_task_status_without_plan(self):
        self.direct_fixture()
        key = ROOT + "/pulls?state=all&base=main&head=example:task/320&per_page=100"
        self.data[key] = [[dict(number=325)]]
        self.pr["head"]["ref"] = "task/320"
        self.pr["base"]["sha"] = "c" * 40
        self.pr.update(merged=False, merged_at=None, state="open", draft=True)
        reviews = ROOT + "/pulls/325/reviews?per_page=100"
        self.data[reviews] = [[dict(commit_id=HEAD, state="CHANGES_REQUESTED")]]
        def query(code):
            self.run_check(code, self.prepare_gh(self.data), self.script, "--status", "--task", "320", "--json")
            self.assertFalse(self.writes())
            self.assertFalse(self.plan.exists())
            return json.loads(self.stdout)["delivery_status"]
        result = query(0)
        self.assertEqual(result["review"]["changes_requested"], 1)
        self.assertEqual(result["stage"], "草稿")
        self.assertEqual(len(result["issues"]), 2)
        self.data[reviews] = ["denied"]
        self.assertTrue(query(1)["blocked"])
        self.data[key][0].append(dict(number=326))
        self.assertTrue(query(1)["blocked"])

    def test_offline_history_does_not_mask_remaining_problem(self):
        self.direct_plan()
        plan = json.loads(self.plan.read_text())
        ticket = plan["tickets"]["322"]
        ticket["history"] = "首次测试失败，已修复并复测通过。"
        self.plan.write_text(json.dumps(plan))
        self.run_check(0, self.prepare_gh({}), self.script, self.plan, "--offline", *DIRECT)
        self.assertIn("历史：", self.stdout)
        self.assertIn("当前结论：通过", self.stdout)
        self.preview(*DIRECT)
        self.assertIn("历史：首次测试失败，已修复并复测通过。", self.stdout)
        for detail in ("未部署", "待复核", "回归测试通过 2/3", "当前检查失败",
                       "仍有 1 个失败用例", "仍有一项待修复"):
            ticket["history"] = "首次测试失败，已修复并复测通过，" + detail
            self.plan.write_text(json.dumps(plan))
            self.run_check(1, self.prepare_gh({}), self.script, self.plan, "--offline", *DIRECT)
            self.assertFalse(self.requests())
        ticket["history"] = "首次测试失败，已修复并复测通过。更正：仍在等待部署。"
        self.plan.write_text(json.dumps(plan))
        self.run_check(1, self.prepare_gh({}), self.script, self.plan, "--offline", *DIRECT)
        self.assertFalse(self.requests())

    def test_direct_delivery_closes_parent_last_with_task_evidence(self):
        exact = self.direct_plan()
        self.preview(*DIRECT)
        self.assertIn('无需部署', self.stdout)
        self.assertIn('PR #325', self.stdout)
        self.assertIn('actions/runs/81/attempts/2', self.stdout)
        self.apply(0, *DIRECT)
        self.assertEqual(self.writes(), [f'{step} {n}' for n in (322, 320) for step in STEPS])
        self.assertIsNone(self.report['waiting_parent'])
        self.assertEqual(self.report['before_parent']['children'], [322])
        self.assertIn('GET ' + exact, self.requests())
        self.assertNotIn('GET ' + EXACT, self.requests())
        self.assertEqual(self.requests().count('GET ' + JOBS), 2)

    def test_direct_requires_open_parent_for_new_plan(self):
        self.direct_fixture()
        self.closed_at_reg(CHILD, 322)
        self.closed_at_reg(PARENT, 320)
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325',
                       '--branch', 'main')
        self.assertFalse(self.plan.exists())

    def test_direct_requires_same_task_and_successful_jobs(self):
        self.direct_plan()
        self.preview(*DIRECT)
        for row, change in (
                (self.pr['head'], dict(ref='reg')),
                (self.pr['head'], dict(repo=dict(full_name='example/fork'))),
                (self.jobs[0], dict(steps=[])),
                (self.jobs[-1], dict(conclusion='skipped')),
                (self.run_info, dict(head_repository=dict(full_name='example/fork'))),
                (self.data[JOBS][0], dict(total_count=3, jobs=self.jobs[:-1]))):
            with self.subTest(change=change):
                saved = row.copy()
                row.update(change)
                self.apply(1, *DIRECT)
                self.assertFalse(self.writes())
                row.update(saved)

    def test_direct_requires_same_deployment_statement(self):
        self.direct_plan()
        self.preview(*DIRECT)
        deployed = ('--verified-local-main', MERGE)
        for options in ((), ('--no-deploy-reason', '仅文档'), deployed, (*DIRECT, *deployed),
                        (*deployed, '--verified-release-pr', '340'), ('--branch', 'reg', *DIRECT)):
            with self.subTest(options=options):
                self.apply(1, *options)
                self.assertFalse(self.writes())
        self.data['link_deployment'] = True
        self.preview(*deployed)
        self.assertIn('本地部署核验通过', self.stdout)
        self.apply(0, *deployed)

    def test_direct_cannot_hide_verification_or_deployment_reason(self):
        self.direct_plan()
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan,
                       '--no-deploy-reason', '<!--仅文档-->')
        plan = json.loads(self.plan.read_text())
        plan['tickets']['322']['verification'] = '<!--隔离回归测试通过。-->'
        self.plan.write_text(json.dumps(plan))
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *DIRECT)
        self.assertFalse(self.writes())

    def test_direct_generated_ci_and_health_cannot_replace_visible_test_result(self):
        self.direct_plan()
        plan = json.loads(self.plan.read_text())
        plan['tickets']['322'].update(verification='<del>隔离回归测试通过。</del>', manual='通过：人工已核实结果')
        self.plan.write_text(json.dumps(plan))
        self.preview('--verified-local-main', MERGE)
        self.apply(1, '--verified-local-main', MERGE)
        self.assertEqual(self.writes(), ['comment 322'])
        self.assertEqual(self.report['reason'], 'write_unverified')

    def test_direct_must_recheck_deployed_version_before_writing(self):
        self.direct_plan()
        self.deployment()
        deployed = ('--verified-local-main', DEPLOYED)
        self.preview(*deployed)
        self.data['graph_changes'] = [{}, {ROOT + '/branches/main': dict(commit=dict(sha=MERGE))}]
        self.data[f'{ROOT}/compare/{DEPLOYED}...{MERGE}?per_page=1'] = dict(
            status='behind', base_commit=dict(sha=DEPLOYED), merge_base_commit=dict(sha=MERGE))
        self.apply(1, *deployed)
        self.assertFalse(self.writes())

    def test_direct_rerun_after_scan_stops_before_first_write(self):
        exact = self.direct_plan()
        self.preview(*DIRECT)
        self.data[exact] = {'sequence': [runs(self.run_info)] * 2 + [runs(dict(self.run_info, run_attempt=3))]}
        self.apply(1, *DIRECT)
        self.assertFalse(self.writes())

    def test_direct_recovers_after_lost_ack_and_interrupted_readback(self):
        self.direct_plan()
        self.preview(*DIRECT)
        self.data['writes']['comment'] = 'lost'
        self.data['graphql'] = {'sequence': ['auto'] * 5 + ['denied']}
        self.apply(1, *DIRECT)
        self.assertEqual(self.report['recovered'], 1)
        self.assertEqual(self.report['reason'], 'write_unverified')
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        del self.data['graphql']
        self.apply(0, *DIRECT)
        self.assertEqual(self.report['resumed'], 4)
        self.assertEqual(self.writes(), ['checklist 320', 'close 320'])
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        self.apply(0, *DIRECT)
        self.assertFalse(self.writes())

    def test_direct_eleven_ticket_request_budget(self):
        exact = self.direct_fixture(TEN_CHILDREN)
        self.data[CHILD]['issue_dependencies_summary'] = {'total_blocked_by': 1}
        self.data[CHILD + BLOCKERS] = [[self.data[ROOT + '/issues/331']]]
        init = self.init('--branch', 'main', timeout=None)
        preview = self.preview(*DIRECT, timeout=None)
        apply = self.apply(0, *DIRECT, timeout=None)
        writes = self.writes()
        closed = [int(line.split()[1]) for line in writes if line.startswith('close ')]
        self.assertCountEqual(closed, (*TEN_CHILDREN, 320))
        self.assertLess(closed.index(331), closed.index(322))
        self.assertEqual(closed[-1], 320)
        self.assertEqual(writes, [f'{step} {n}' for n in closed for step in STEPS])
        self.assertEqual(self.report['confirmed'], 33)
        self.assertEqual(self.report['before_parent']['children'], list(TEN_CHILDREN))
        self.assertEqual(apply['phases']['readback']['graphql'], 33)
        self.assertGreaterEqual(self.requests().count('GET ' + exact), 11)
        self.assertEqual(self.requests().count('GET ' + JOBS), 2)
        total = init['logical'] + preview + apply['logical']
        print(f"模拟主线 11 单：初始化 {init['logical']}，预览 {preview}，执行 {apply['logical']}，"
              f"合计 {total}（含写 {len(writes)}，写后回读 {apply['phases']['readback']['logical']}）")
        # 原逐单联合检查 140 次，不含写入和写后回读。批量执行即使计入回读，读请求也应减半。
        self.assertLessEqual(total - len(writes) - apply['phases']['readback']['logical'], 70)
        self.assertLessEqual(apply['logical'] - len(writes), 70)

    def test_closed_parent_with_only_reg_evidence_requires_manual_review(self):
        self.group()
        self.closed_at_reg(CHILD, 322)
        self.closed_at_reg(PARENT, 320)
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325')
        self.assertIn('人工核实发布与部署', self.stderr)
        self.assertFalse(self.plan.exists())

    def test_legacy_plan_without_parent_cannot_certify_release(self):
        release = self.release_plan()
        self.closed_at_reg(PARENT, 320)
        plan = json.loads(self.plan.read_text())
        plan['tickets'] = {}
        for key in ('ci', 'commits_digest', 'assignees', 'completed', 'counts'):
            del plan[key]
        self.plan.write_text(json.dumps(plan))
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release)
        self.assertIn('人工核实发布与部署', self.stderr)
        self.assertFalse(self.writes())

    def test_child_becoming_a_parent_blocks_reg_delivery(self):
        self.approved()
        self.data[CHILD]['sub_issues_summary']['total'] = 1
        self.apply(1)
        self.assertFalse(self.writes())

    def test_group_root_with_its_own_parent_requires_manual_review(self):
        self.group()
        ancestor = ROOT + '/issues/319'
        self.data[ancestor] = issue(319)
        self.data[ancestor + SUB] = [[self.data[PARENT]]]
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325')
        self.assertIn('人工按层核对', self.stderr)
        self.assertFalse(self.plan.exists())

    def test_closed_child_gaining_subissues_blocks_release(self):
        release = self.release_plan()
        self.data['graph_changes'] = [{}, {CHILD: {'sub_issues_summary': {'total': 1}}}]
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release, '--apply', self.approval)
        self.assertIn('人工按层核对', self.stderr)
        self.assertFalse(self.writes())

    def test_reg_accepts_only_children_without_parent_confirmation(self):
        self.group()
        self.init()
        plan = json.loads(self.plan.read_text())
        plan['tickets']['320'].update(summary='', verification='', verified=[])
        self.plan.write_text(json.dumps(plan))
        self.preview()
        self.assertIn(f'父单 #320 保持开放，{NEXT}', self.stdout)
        self.assertNotIn('#320 依赖', self.stdout)
        self.data['graph_changes'] = [{}, {PARENT: {'body': '新增范围\n- [ ] 验收'}}]
        self.apply(1)
        self.assertFalse(self.writes())
        del self.data['graph_changes']
        self.apply()
        self.assertEqual(self.writes(), [f'{step} 322' for step in STEPS])
        self.assertIsNone(self.report['before_parent'])
        self.assertEqual(self.report['waiting_parent'], 320)
        self.assertEqual(self.report['next_step'], NEXT)

        # 部署后用新计划验收父单，原计划和已关闭子单均不改写。
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        self.parent_progress()
        self.plan = self.plan.with_name('release.json')
        self.init()
        self.assertEqual(list(json.loads(self.plan.read_text())['tickets']), ['320'])
        release = self.deployment()
        self.preview(*release)
        self.apply(0, *release)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])

    def deployment(self):
        pr = dict(self.pr, number=340, base=dict(ref='main', repo=dict(full_name=REPO)),
                  head=dict(ref='reg', repo=dict(full_name=REPO), sha=MERGE), merge_commit_sha=RELEASED)
        self.data[RELEASE_PR] = pr
        self.data[ROOT + '/pulls/341'] = dict(pr, number=341)
        self.data[ROOT + '/branches/main'] = dict(name='main', commit=dict(sha=DEPLOYED))
        for base, tip in ((MERGE, RELEASED), (RELEASED, DEPLOYED), (MERGE, DEPLOYED)):
            self.data[f'{ROOT}/compare/{base}...{tip}?per_page=1'] = dict(
                status='ahead', base_commit=dict(sha=base), merge_base_commit=dict(sha=base))
        return '--verified-local-main', DEPLOYED, '--verified-release-pr', '340'

    def release_plan(self):
        self.group()
        self.closed_at_reg(CHILD, 322)
        self.init()
        release = self.deployment()
        self.preview(*release)
        return release

    def test_release_must_be_merged_from_same_repo_reg_into_main(self):
        release = self.release_plan()
        pr = self.data[RELEASE_PR]
        for change in (dict(merged=False), dict(number=341), dict(base=self.pr['base']),
                       dict(head=dict(pr['head'], ref='feature')),
                       dict(head=dict(pr['head'], repo=dict(full_name='example/fork'))),
                       dict(base=dict(pr['base'], repo=dict(full_name='example/other')))):
            with self.subTest(change=change):
                self.data[RELEASE_PR] = dict(pr, **change)
                self.apply(1, *release)
                self.assertFalse(self.writes())

    def test_release_requires_closed_children_and_distinct_pr(self):
        self.group()
        self.init()
        release = self.deployment()
        for number in ('0', '325', '320', '322', '340'):
            with self.subTest(pr=number):
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release[:-1], number)
                self.assertIn('先完成子单' if number == '340' else '发布 PR', self.stderr)
                self.assertFalse(self.writes())

    def test_parent_continues_after_deployment_with_new_approval(self):
        self.approved()
        self.apply()
        self.assertEqual(self.writes(), [f'{step} 322' for step in STEPS])
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        release = self.deployment()
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release[:2])
        self.assertIn('发布 PR', self.stderr)
        self.apply(1, *release)  # 子单摘要不能授权父单。
        self.assertFalse(self.writes())
        self.preview(*release)
        self.assertIn(DEPLOYED, self.stdout)
        self.assertIn(f'发布 PR #340（合并 {RELEASED}）', self.stdout)
        self.assertNotIn('#322 依赖', self.stdout)
        self.apply(1, *release[:-1], '341')
        self.assertFalse(self.writes())
        self.apply(0, *release)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])
        remote = json.loads((self.root / 'fixtures.json').read_text())
        self.assertIn(f'发布 PR #340（合并 {RELEASED}）；本地部署核验通过（main） {DEPLOYED}，健康检查通过',
                      remote[PARENT + COMMENTS][0][-1]['body'])
        self.assertNotIn('发布 PR', remote[CHILD + COMMENTS][0][-1]['body'])
        before = self.report['before_parent']
        self.assertEqual(before['children'], [322])
        self.assertEqual(before['confirmed'], 2)
        self.assertEqual(before['stats']['actual'], self.requests().index('PATCH close'))
        self.assertEqual(self.report['resumed'], 3)
        self.assertIsNone(self.report['waiting_parent'])

        # 关单后可按原发布计划再次复核，不能退回 reg 模式或重复写入。
        self.data = remote
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan)
        self.assertIn('人工核实发布与部署', self.stderr)
        self.apply(0, *release)
        self.assertFalse(self.writes())

    def test_release_merge_is_bound_even_when_another_commit_also_fits(self):
        release = self.release_plan()
        self.data[RELEASE_PR]['merge_commit_sha'] = DEPLOYED
        self.apply(1, *release)
        self.assertFalse(self.writes())
        self.preview(*release)
        self.assertIn(f'发布 PR #340（合并 {DEPLOYED}）', self.stdout)

    def test_release_change_after_scan_blocks_parent_write(self):
        release = self.release_plan()
        self.data['graph_changes'] = [{}, {RELEASE_PR: {'merge_commit_sha': DEPLOYED}}]
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release, '--apply', self.approval)
        self.assertIn('发布 PR 合并提交已变化', self.stderr)
        self.assertFalse(self.writes())

    def test_unconfirmed_parent_comment_cannot_switch_release_or_resend(self):
        release = self.release_plan()
        self.data['writes']['comment'] = 'not_applied'
        self.apply(1, *release)
        self.assertEqual(self.writes(), ['comment 320'])
        self.data['writes']['comment'] = 'ok'
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release[:-1], '341')
        self.assertIn('进度不符', self.stderr)
        self.apply(1, *release)
        self.assertFalse(self.writes())

    def test_release_cannot_approve_conflicting_deployment_evidence(self):
        self.group()
        self.closed_at_reg(CHILD, 322)
        self.init()
        release = self.deployment()
        plan = json.loads(self.plan.read_text())
        for outcome in ('已回滚', '运行版本无法确认', '部署失败', '健康检查未完成'):
            with self.subTest(outcome=outcome):
                plan['tickets']['320']['verification'] = f'隔离回归测试通过；{outcome}。'
                self.plan.write_text(json.dumps(plan))
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release)
                self.assertNotIn('计划摘要：', self.stdout)
                self.assertFalse(self.writes())

    def test_unresolved_deployment_in_parent_comment_blocks_release_plan(self):
        self.group()
        self.closed_at_reg(CHILD, 322)
        for outcome in ('已自动回滚', '已回滚至上一健康版本', '版本无法确认', '无法核实运行版本',
                        '部署版本不明', '运行版本未核实', '健康检查未通过'):
            with self.subTest(outcome=outcome):
                self.plan = self.plan.parent / f'{outcome}.json'
                self.parent_progress(f'本机部署：{outcome}。')
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325')
                self.assertIn('否定或待办', self.stderr)
                self.assertFalse(self.plan.exists())

    def test_simulated_rollback_verification_does_not_block_verified_release(self):
        self.group()
        self.closed_at_reg(CHILD, 322)
        self.init()
        plan = json.loads(self.plan.read_text())
        plan['tickets']['320']['verification'] = '模拟回滚验证通过。上一健康版本的回滚副本与部署前程序摘要一致。'
        self.plan.write_text(json.dumps(plan))
        release = self.deployment()
        self.preview(*release)
        self.apply(0, *release)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])

    def test_release_chain_and_main_recheck_before_close(self):
        release = self.release_plan()
        self.apply(1, release[0], DEPLOYED[:7], *release[2:])
        self.assertFalse(self.writes())
        # 即使部署包含功能合并，也不能跳过中间的发布合并。
        for base, target in ((MERGE, RELEASED), (RELEASED, DEPLOYED)):
            compare = f'{ROOT}/compare/{base}...{target}?per_page=1'
            self.data[compare].update(status='diverged', merge_base_commit=dict(sha='c' * 40))
            self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release)
            self.assertIn('发布', self.stderr)
            self.deployment()
        tip = 'd' * 40
        self.data[ROOT + '/branches/main']['commit']['sha'] = tip
        relation = f'{ROOT}/compare/{DEPLOYED}...{tip}?per_page=1'
        self.data[relation] = dict(status='diverged', base_commit=dict(sha=DEPLOYED), merge_base_commit=dict(sha=MERGE))
        self.apply(1, *release)
        self.assertFalse(self.writes())
        # main 正常前进不影响验收；父单勾选后的回读发现改写时不能关单。
        self.data[relation].update(status='ahead', merge_base_commit=dict(sha=DEPLOYED))
        self.data['graph_changes'] = [{}] * 3 + [{ROOT + '/branches/main': dict(commit=dict(sha=MERGE))}]
        self.data[f'{ROOT}/compare/{DEPLOYED}...{MERGE}?per_page=1'] = dict(
            status='behind', base_commit=dict(sha=DEPLOYED), merge_base_commit=dict(sha=MERGE))
        self.apply(1, *release)
        self.assertEqual(self.writes(), ['comment 320', 'checklist 320'])
        self.assertIsNone(self.report['before_parent'])

    def test_partial_parent_write_pins_deployment_on_resume(self):
        release = self.release_plan()
        self.data['writes']['checklist'] = 'denied'
        self.apply(1, *release)
        self.assertEqual(self.writes()[-2:], ['comment 320', 'checklist 320'])
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        self.data['writes']['checklist'] = 'ok'
        # 旧版本只写过部署 SHA，不把该评论视为未发过。
        note = self.data[PARENT + COMMENTS][0][-1]
        original = note.copy()
        for key in ('body', 'body_html'):
            note[key] = note[key].replace(f'发布 PR #340（合并 {RELEASED}）；', '').replace('，健康检查通过', '')
        self.apply(1, *release)
        self.assertFalse(self.writes())
        note.update(original)
        # 即使另一版也属于 main 并包含 reg，不能换版本续办已写过父单的计划。
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, release[0], RELEASED, *release[2:])
        self.assertIn('评论已变化', self.stderr)
        self.assertFalse(self.writes())
        self.apply(0, *release)
        self.assertEqual(self.writes(), ['checklist 320', 'close 320'])

    def test_ten_issues_request_budget_without_local_workflow(self):
        (self.root / "git").unlink()
        key = ROOT + "/contents/.github/workflows/ci.yml?ref=" + MERGE
        self.data[key] = dict(type="file", path=".github/workflows/ci.yml", encoding="base64",
                              content=base64.b64encode(self.workflow.read_bytes()).decode())
        self.check_ten_issues_budget()
        self.assertIn("GET " + key, self.requests())

    def test_ten_issues_request_budget(self):
        self.check_ten_issues_budget()

    def check_ten_issues_budget(self):
        # 默认交付十张子单，另有一张保持开放的父单。
        children = TEN_CHILDREN
        self.group(children)
        # 逆序依赖：仅按子单列表顺序写入会过早关闭 #322。
        self.data[CHILD]['issue_dependencies_summary'] = {'total_blocked_by': 1}
        self.data[CHILD + BLOCKERS] = [[self.data[ROOT + '/issues/331']]]
        self.observe_concurrency()
        start = time.monotonic()
        init = self.init(timeout=None)
        initialized = time.monotonic()
        preview = self.preview(timeout=None)
        previewed = time.monotonic()
        apply = self.apply(timeout=None)
        finished = time.monotonic()
        phases = apply['phases']
        total = init['logical'] + preview + apply['logical']
        print(f'模拟十单：init {init["logical"]} 次/{initialized - start:.6f}s，'
              f'preview {preview} 次/{previewed - initialized:.6f}s，'
              f'apply {apply["logical"]} 次/{finished - previewed:.6f}s'
              f'（含读回 {phases["readback"]["logical"]} 次/{phases["readback"]["total_seconds"]:.6f}s、'
              f'最终复核 {phases["final"]["logical"]} 次/{phases["final"]["total_seconds"]:.6f}s），'
              f'共 {total} 次，耗时 {finished - start:.6f}s，执行 GraphQL {apply["graphql"]} 次/'
              f'{apply["graphql_objects"]} 对象')
        self.assertLessEqual(total, 100)
        self.check_concurrency(total)
        self.assertIsNone(self.report['before_parent'])
        self.assertEqual(self.report['waiting_parent'], 320)
        self.assertEqual(self.report['confirmed'], 30)
        log = self.requests()
        self.assertNotIn('GET ' + ROOT + '/branches/reg', log)
        self.assertEqual(init['retries'] + apply['retries'], 0)
        self.assertGreaterEqual(phases['readback']['graphql'], 30)
        self.assertGreaterEqual(phases['final']['graphql_objects'], 10)
        self.assertEqual(apply['graphql'], log.count('POST graphql'))
        self.assertEqual(apply['graphql_objects'], 13 * apply['graphql'])
        order = self.writes()
        closed = [int(line.split()[1]) for line in order if line.startswith('close ')]
        self.assertCountEqual(closed, children)
        self.assertLess(closed.index(331), closed.index(322))
        self.assertEqual(order, [f'{step} {n}' for n in closed for step in STEPS])
        for i, request in enumerate(log):
            if request in ('POST comment', 'PATCH checklist', 'PATCH close'):
                self.assertEqual(log[i + 1], 'POST graphql')
        final = log[-phases['final']['actual']:]
        for endpoint in (EXACT, JOBS):
            self.assertIn('GET ' + endpoint, final)

    def approved(self):
        self.group()
        self.init()
        self.preview()

    def fresh_plan(self, *, same_remote=False):
        if not same_remote:
            for item in (self.root / ".git/relay-delivery").glob("issue-*"):
                item.unlink()
        # 同一审批计划的独立故障场景，不能遗留上一轮私有进度。
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.plan = Path(shutil.copy(self.plan, folder.name))

    def interrupt(self, count):
        # 初始图和扫描后复查通过，在第 count 次实际写入的回读处中断。
        self.data['graphql'] = {'sequence': ['auto'] * (count + 1) + ['denied']}
        self.apply(1)
        self.assertEqual(self.writes(), [f'{step} 322' for step in STEPS[:count]])
        remote = json.loads((self.root / 'fixtures.json').read_text())
        del remote['graphql']
        return remote

    def test_resume_after_each_write(self):
        self.approved()
        original, initial = self.plan, self.data
        expected = [f'{step} 322' for step in STEPS]
        for count in range(1, 4):
            with self.subTest(after=STEPS[count - 1]):
                self.fresh_plan()
                self.data = initial.copy()
                self.data = self.interrupt(count)
                done = self.writes()
                if count == 2:
                    original_approval = self.approval
                    self.preview()
                    self.assertEqual(self.approval, original_approval)
                self.apply()
                self.assertEqual(done + self.writes(), expected)
                self.assertEqual(self.report['resumed'], count)
                self.assertEqual(self.plan.read_bytes(), original.read_bytes())
        # 全部完成后再执行也要重新验收，不能仅依赖本地记录。
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        stats = self.apply()
        self.assertFalse(self.writes())
        self.assertIn('final', stats['phases'])
        self.assertIn('GET ' + JOBS, self.requests())

    def test_copied_plan_cannot_bypass_pending_or_concurrent_writer(self):
        self.approved()
        self.data["writes"]["comment"] = "not_applied"
        scanner = self.root / "scripts/check-sensitive.sh"
        original = scanner.read_text()
        scanner.write_text(original + """
import pathlib, time
pathlib.Path("entered").touch()
for _ in range(500):
    if pathlib.Path("resume").exists():
        break
    time.sleep(.02)
""")
        env = self.prepare_gh(self.data)
        args = ["--apply", self.approval, "--json"]
        with subprocess.Popen([sys.executable, "-I", "-B", self.script, self.plan, *args],
                              env=env, cwd=self.root, stdout=subprocess.PIPE) as first:
            try:
                for _ in range(400):
                    if (self.root / "entered").exists():
                        break
                    time.sleep(.02)
                self.assertTrue((self.root / "entered").exists())
                self.fresh_plan(same_remote=True)
                scanner.write_text(original)
                result = subprocess.run([sys.executable, "-I", "-B", self.script, self.plan, *args],
                                        env=env, cwd=self.root, capture_output=True, timeout=6)
                self.assertEqual(result.returncode, 1)
                self.assertFalse(self.writes())
            finally:
                (self.root / "resume").touch()
            first.communicate(timeout=8)
        self.assertEqual(self.writes(), ["comment 322"])
        self.apply(1)
        self.assertFalse(self.writes())
        self.preview()
        self.assertIn("未生效确认摘要", self.stdout)

    def test_unapplied_write_needs_explicit_confirmation_for_this_attempt(self):
        self.approved()
        approval = self.approval
        self.data['writes']['checklist'] = 'not_applied'
        self.apply(1)
        self.assertEqual(self.writes(), ['comment 322', 'checklist 322'])
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        self.apply(1)
        self.assertFalse(self.writes())

        def confirmation():
            self.preview()
            self.assertEqual(self.approval, approval)
            self.assertIn('#322 checklist', self.stdout)
            return self.stdout.split('未生效确认摘要：')[1].splitlines()[0]

        first = confirmation()
        self.apply(1, '--confirm-not-applied', first)
        self.assertFalse(self.writes())
        self.assertIn("延迟", self.report["next_step"])
        self.apply(1, '--confirm-not-applied', first, '--verified-no-late-write')
        self.assertEqual(self.writes(), ['checklist 322'])  # 第二次仍未生效，不能沿用本次确认。
        latest = confirmation()
        self.assertNotEqual(first, latest)
        self.data['writes']['checklist'] = 'ok'
        self.apply(1, '--confirm-not-applied', first)
        self.assertFalse(self.writes())
        self.approval = '0' * 64
        self.apply(1, '--confirm-not-applied', latest)
        self.assertFalse(self.writes())
        self.approval = approval
        self.data['graph_changes'] = [{}, {CHILD: {'comments': 0}, CHILD + COMMENTS: [[]]}]
        self.apply(1, '--confirm-not-applied', latest)
        self.assertFalse(self.writes())
        del self.data['graph_changes']
        self.apply(0, '--confirm-not-applied', latest, '--verified-no-late-write')
        self.assertEqual(self.report['resumed'], 1)
        self.assertEqual(self.writes(), ['checklist 322', 'close 322'])
        self.assertNotIn(latest, self.stdout)

    def test_head_mismatch(self):
        self.approved()
        self.pr['head']['sha'] = 'c' * 40
        self.apply(1)
        self.assertFalse(self.writes())

    def test_ci_drift_stops_writes(self):
        self.approved()
        for change in (dict(run_attempt=3), dict(conclusion='failure'), dict(id=82), None):
            with self.subTest(change=change):
                self.fresh_plan()
                later = runs(dict(self.run_info, **change)) if change else runs()
                self.data[EXACT] = {'sequence': [runs(self.run_info), later]}
                self.apply(1)
                self.assertEqual(self.writes(), ['comment 322', 'checklist 322'])

    def test_pr_scope_loss_after_scan_blocks_first_write(self):
        self.approved()
        self.data['graph_changes'] = [{}, {ROOT + '/pulls/325': {'body_html': '<p>Refs #320</p>'}}]
        self.apply(1)
        self.assertFalse(self.writes())

    def test_remote_drift_stops_writes(self):
        self.approved()
        note = dict(comment(320), body='补充内容', body_html='<p>补充内容</p>',
                    user=self.data['user'], updated_at='time')
        changes = {
            'actor': {'user': {'login': 'another'}},
            'assignees': {PARENT: {'assignees': [self.data['user'], {'login': 'another'}]}},
            'body': {PARENT: {'body': '变更说明\n- [ ] 验收'}},
            'comment': {PARENT: {'comments': 1}, PARENT + COMMENTS: [[note]]},
            'dependency': {PARENT: {'issue_dependencies_summary': {'total_blocked_by': 1}},
                           PARENT + BLOCKERS: [[issue(319)]]},
        }
        for label, change in changes.items():
            with self.subTest(drift=label):
                self.fresh_plan()
                self.data['graph_changes'] = [{}, {}, change]
                self.apply(1)
                self.assertEqual(self.writes(), ['comment 322'])

    def test_scan_failure_and_changed_operator_block_before_post(self):
        # 即使两位用户都是负责人，也只能由原账号执行。
        self.data[PARENT]['assignees'].append({'login': 'another'})
        self.approved()
        self.data['graph_changes'] = [{}, {'user': {'login': 'another'}}]
        self.apply(1)
        self.assertFalse(self.writes())
        del self.data['graph_changes']
        self.script.with_name('check-sensitive.sh').write_text('#!/bin/sh\nexit 1\n')
        self.apply(1)
        self.assertFalse(self.writes())

    def test_changed_plan_missing_confirmation_or_wrong_approval_blocks_all_writes(self):
        self.approved()
        original = self.plan.read_text()
        for edit in (dict(verified=[]), dict(summary='改写原计划')):
            plan = json.loads(original)
            plan['tickets']['320'].update(edit)
            self.plan.write_text(json.dumps(plan))
            if not edit.get('verified', True):
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan)
                self.assertIn('未确认', self.stderr)
            self.apply(1)
            self.assertFalse(self.writes())
        self.plan.write_text(original)
        self.approval = '0' * 64
        self.apply(1)
        self.assertFalse(self.writes())

    def test_deleted_comment_after_checklist_write_stops_before_close(self):
        self.approved()
        self.data['graph_changes'] = [{}, {}, {}, {CHILD: {'comments': 0}, CHILD + COMMENTS: [[]]}]
        self.apply(1)
        self.assertEqual(self.writes(), ['comment 322', 'checklist 322'])

    def test_reopened_dependency_blocks_parent_close(self):
        release = self.deployment()
        self.group()
        self.closed_at_reg(CHILD, 322)
        self.data[PARENT]['issue_dependencies_summary'] = {'total_blocked_by': 1}
        self.data[PARENT + BLOCKERS] = [[self.data[CHILD]]]
        self.init()
        self.preview(*release)
        reopened = dict(self.data[CHILD], state='open', state_reason=None)
        self.data['graph_changes'] = [{}] * 3 + [{CHILD: {'state': 'open', 'state_reason': None},
                                                 PARENT + BLOCKERS: [[reopened]]}]
        self.apply(1, *release)
        self.assertEqual(self.writes(), ['comment 320', 'checklist 320'])

    def test_invalid_first_graph_tip_cannot_be_hidden_by_later_page(self):
        self.group((322, 323))
        self.data[PARENT + SUB] = [[ticket] for ticket in self.data[PARENT + SUB][0]]
        for tip in ("bad", HEAD):
            with self.subTest(tip=tip):
                self.data['graph_changes'] = [{ROOT + '/branches/reg': dict(commit=dict(sha=value))}
                                              for value in (tip, MERGE)]
                self.data[f'{ROOT}/compare/{MERGE}...{HEAD}?per_page=1'] = dict(
                    status='diverged', base_commit=dict(sha=MERGE), merge_base_commit=dict(sha='c' * 40))
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325')
                self.assertNotIn('GET ' + EXACT, self.requests())
                self.assertFalse(self.plan.exists())
                self.assertFalse(self.writes())

    def test_branch_advance_during_pagination_checks_new_tip(self):
        self.group((322, 323))
        self.data[PARENT + SUB] = [[ticket] for ticket in self.data[PARENT + SUB][0]]
        self.data['graph_changes'] = [{}, {ROOT + '/branches/reg': dict(commit=dict(sha=HEAD))}]
        compare = f'{ROOT}/compare/{MERGE}...{HEAD}?per_page=1'
        self.data[compare] = dict(status='ahead', base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=MERGE))
        self.init()
        self.assertEqual(self.requests().count('GET ' + compare), 1)

    def test_branch_divergence_before_close_blocks_close(self):
        self.approved()
        self.data['graph_changes'] = [{}] * 3 + [{ROOT + '/branches/reg': dict(commit=dict(sha=HEAD))}]
        self.data[f'{ROOT}/compare/{MERGE}...{HEAD}?per_page=1'] = dict(
            status='diverged', base_commit=dict(sha=MERGE), merge_base_commit=dict(sha='c' * 40))
        self.apply(1)
        self.assertEqual(self.writes(), ['comment 322', 'checklist 322'])

    def test_branch_advance_does_not_replace_valid_original_ci(self):
        self.approved()
        self.data['graph_changes'] = [{}] * 3 + [{ROOT + '/branches/reg': dict(commit=dict(sha=HEAD))}]
        self.data[f'{ROOT}/compare/{MERGE}...{HEAD}?per_page=1'] = dict(
            status='ahead', base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=MERGE))
        self.apply()
        self.assertLess(self.requests().index(f'GET {ROOT}/compare/{MERGE}...{HEAD}?per_page=1'),
                        self.requests().index('PATCH close'))
        self.assertEqual(self.writes()[-1], 'close 322')

    def test_resume_rejects_reopened_child_or_deleted_confirmed_comment(self):
        self.approved()
        initial = self.data
        for step in ('comment', 'close'):
            with self.subTest(step=step):
                self.fresh_plan()
                writes = dict.fromkeys(STEPS, 'ok')
                if step == 'comment':
                    writes['checklist'] = 'denied'
                self.data = dict(initial, writes=writes)
                self.apply(1 if step == 'comment' else 0)
                self.assertIn(f'{step} 322', self.writes())
                self.data = json.loads((self.root / 'fixtures.json').read_text())
                self.data['writes'] = dict.fromkeys(STEPS, 'ok')
                if step == 'comment':
                    self.data[CHILD]['comments'] = 0
                    self.data[CHILD + COMMENTS] = [[]]
                else:
                    self.data[CHILD].update(state='open', state_reason=None)
                self.apply(1)
                self.assertFalse(self.writes())
                progress, = self.plan.parent.glob('delivery-progress-*.json')
                self.assertEqual(progress.stat().st_mode & 0o777, 0o600)
                self.assertNotIn('实现工单', progress.read_text())

    def test_final_audit_includes_child_closed_before_resume(self):
        self.approved()
        self.data = self.interrupt(3)
        release = self.deployment()
        self.preview(*release)
        # 子单关闭后恢复：初始、扫描后、父单三次写后读回均正常，最终复核才发现子单评论丢失。
        self.data['graph_changes'] = [{}] * 5 + [{CHILD: {'comments': 0}, CHILD + COMMENTS: [[]]}]
        stats = self.apply(1, *release)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])
        self.assertIn('final', stats['phases'])

    def parent_progress(self, objection=''):
        self.data[PARENT]['comments'] = 1
        text = f'集成进度：reg PR #325，合并 SHA `{MERGE}`。{NEXT}。{objection}'
        html = text.replace(f'`{MERGE}`', f'<code>{MERGE}</code>')
        self.data[PARENT + COMMENTS] = [[dict(comment(320), user=self.data['user'], updated_at='time',
                                              body=text, body_html=f'<p>{html}</p>')]]

    def test_objection_blocks_initialization(self):
        self.group()
        self.parent_progress('撤回验收，仍需复核')
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325')
        self.assertIn('否定或待办', self.stderr)
        self.assertFalse(self.plan.exists())

    def test_resume_revalidates_repository_pr_commits_and_trusted_comment(self):
        self.approved()
        remote = self.interrupt(1)
        foreign = dict(self.pr, base=dict(ref='reg', repo=dict(full_name='example/other')))
        for endpoint, change in ((ROOT + '/pulls/325', foreign),
                                 (ROOT + '/pulls/325/commits?per_page=100', [[{'sha': 'c' * 40}]])):
            with self.subTest(endpoint=endpoint):
                self.data = {**remote, endpoint: change}
                self.apply(1)
                self.assertFalse(self.writes())
        self.data = remote
        self.data[CHILD + COMMENTS][0][0]['author_association'] = 'NONE'
        self.apply(1)
        self.assertFalse(self.writes())

    def test_legacy_plan_needs_enough_evidence_and_a_fresh_preview(self):
        self.approved()
        plan = json.loads(self.plan.read_text())
        for key in ('ci', 'commits_digest', 'assignees', 'completed', 'counts'):
            del plan[key]
        legacy = json.dumps(plan)
        del plan['tickets']['322']['comments']
        self.plan.write_text(json.dumps(plan))
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--apply', self.approval)
        self.assertIn('重新预览', self.stderr)
        self.assertFalse(self.writes())
        self.plan.write_text(legacy)
        self.apply(1)  # 另一版本计划的确认不能复用。
        self.assertFalse(self.writes())
        self.preview()
        self.apply()
        self.assertEqual(self.writes()[-1], 'close 322')

    def test_graph_pages_share_two_retries_for_one_group_read(self):
        self.group((322, 323))
        self.data[PARENT + SUB] = [[ticket] for ticket in self.data[PARENT + SUB][0]]
        self.data['graphql'] = {'sequence': ['network', 'network', 'auto', 'network', 'network', 'auto']}
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325', '--json',
                       controlled_time=True)
        stats = self.check_stats('init')['stats']
        self.assertEqual((stats['graphql'], stats['graphql_objects'], stats['retries']), (2, 8, 2))
        self.assertEqual(self.requests().count('POST graphql'), 4)
        self.assertFalse(self.plan.exists())

    def test_graph_pagination_and_incomplete_or_duplicate_pages(self):
        self.group((322, 323))
        self.data[PARENT + SUB] = [[ticket] for ticket in self.data[PARENT + SUB][0]]
        self.data[CHILD]['issue_dependencies_summary'] = {'total_blocked_by': 2}
        self.data[CHILD + BLOCKERS] = [[issue(318)], [issue(319)]]
        self.data[CHILD]['comments'] = 2
        note = dict(comment(322), body='补充内容', body_html='<p>补充内容</p>',
                    user=self.data['user'], updated_at='time')
        self.data[CHILD + COMMENTS] = [[note], [dict(note, id=423)]]
        stats = self.init()
        # 三单同读，子单、评论、阻塞各一页续查。
        self.assertEqual((stats['graphql'], stats['graphql_objects']), (4, 14))
        self.assertEqual(self.requests().count('POST graphql'), 4)
        self.preview()
        for endpoint in (PARENT + SUB, CHILD + BLOCKERS, CHILD + COMMENTS):
            for failure in ('missing', 'duplicate'):
                with self.subTest(endpoint=endpoint, failure=failure):
                    pages = self.data[endpoint]
                    self.data[endpoint] = pages[:1] * (1 if failure == 'missing' else 2)
                    self.apply(1)
                    self.assertFalse(self.writes())
                    self.data[endpoint] = pages

    def test_final_ci_recheck_detects_new_attempt_after_job_lookup(self):
        self.init()
        self.preview()
        # 初次核验、父单关单前、最终核验首次读取正常；末次查询才发生重跑。
        later = runs(dict(self.run_info, run_attempt=3))
        self.data[EXACT] = {'sequence': [runs(self.run_info)] * 3 + [later]}
        stats = self.apply(1)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])
        self.assertIn('final', stats['phases'])
        self.assertEqual(self.requests()[-1], 'GET ' + EXACT)

    def test_cancelled_previous_pr_requires_explicit_supplement_review(self):
        self.data[ROOT + '/pulls/310'] = dict(self.pr, number=310, merge_commit_sha=HEAD)
        self.data[f'{ROOT}/compare/{HEAD}...{MERGE}?per_page=1'] = dict(
            status='ahead', base_commit=dict(sha=HEAD), merge_base_commit=dict(sha=HEAD))
        self.data[EXACT.replace(MERGE, HEAD)] = runs(dict(self.run_info, id=80, head_sha=HEAD, conclusion='cancelled'))
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325',
                       '--previous-pr', '310')
        self.assertIn('取消', self.stderr)
        self.assertFalse(self.plan.exists())
        self.assertFalse(self.writes())


if __name__ == '__main__':
    unittest.main()
