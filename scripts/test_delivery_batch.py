"""以真实批量 CLI 和临时 Git 仓库核对模拟 gh 的读写顺序和整批请求量。"""

import base64
import subprocess
import json
from pathlib import Path
import shutil
import signal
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
        self.pr['head'].update(ref='integration/320', repo=dict(full_name=REPO))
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
        self.data[key + COMMENTS] = [[dict(comment(number), user=self.data['user'], updated_at='time')]]

    def review_source(self, number=322, text=None):
        key = f'{ROOT}/issues/{number}'
        text = text or ('交付：作品终态补读失败会清除缓存，刷新后可恢复。\n\n'
                        '验证：\x60affected\x60 通过，隔离回归测试通过。')
        html = ''.join(f'<p>{s}</p>' for s in text.splitlines() if s).replace(
            '\x60affected\x60', '<code>affected</code>')
        note = dict(comment(number), user=self.data['user'], updated_at='before', body=text, body_html=html)
        self.data[key]['comments'] = 1
        self.data[key + COMMENTS] = [[note]]
        return note['id']

    def test_review_requires_each_result_and_keeps_original_after_lost_receipts(self):
        ident = self.review_source(320)
        old = self.data[PARENT + COMMENTS][0][0]
        link = 'https://github.com/example/project/actions/runs/123/attempts/1'
        old['body'] += '运行：' + link + '。'
        old['body_html'] = old['body_html'].removesuffix('</p>') + f'运行：<a href="{link}%E3%80%82">{link}。</a></p>'
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325', '--json')
        problem = json.loads(self.stdout)['diagnostics'][0]
        self.assertEqual((problem['issue'], problem['comment_id'], problem['line']), (320, ident, 1))
        self.assertIn('--review-comment', problem['next_step'])
        self.assertNotIn('作品终态', self.stdout)
        self.init('--review-comment', '320', str(ident), '--single', '320')
        plan = json.loads(self.plan.read_text())
        review = plan['tickets']['320']['review']
        self.assertEqual(review['items'], [dict(original='验收', verification='')])
        for result in ('', '通过', '预计缓存测试通过', '任务 CI 通过', '改动：处理缓存', '缓存测试通过，但仍有待办'):
            with self.subTest(result=result):
                review['items'][0]['verification'] = result
                self.plan.write_text(json.dumps(plan))
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--offline', '--json')
                self.assertFalse(self.requests())
                self.assertEqual(json.loads(self.stdout)['diagnostics'][0]['comment_id'], ident)
        review['items'][0]['verification'] = '终态补读缓存保护回归测试通过'
        self.plan.write_text(json.dumps(plan))
        self.preview('--single', '320')
        self.assertIn('历史复核：工单 #320，评论 420', self.stdout)
        self.data['writes'] = dict.fromkeys(STEPS, 'lost')
        self.apply()
        self.assertEqual(self.report['recovered'], 3)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        prior, new = self.data[PARENT + COMMENTS][0]
        self.assertEqual(prior, old)
        self.assertIn('复核清单第 1 项：终态补读缓存保护回归测试通过', new['body'])
        self.assertEqual(self.historical_joint_audit(0)['decision'], 'accepted_closed')
        self.data[PARENT]['comments'] += 1
        for text in ('异议：登录数据没有保存。', '我对交付结果持异议。', '反对关闭，登录仍异常。',
                     '更正：登录功能仍然无法使用。', '更正：登录数据有问题。'):
            self.data[PARENT + COMMENTS][0].append(dict(prior, id=999, body=text, body_html=f'<p>{text}</p>'))
            self.assertEqual(self.historical_joint_audit(1)['diagnostics'][0]['comment_id'], 999)
            self.data[PARENT + COMMENTS][0].pop()
        self.data[PARENT]['comments'] -= 1
        prior['updated_at'] = 'changed'
        self.assertEqual(self.historical_joint_audit(1)['diagnostics'][0]['comment_id'], new['id'])
        self.apply(1)
        self.assertFalse(self.writes())

    def test_review_requires_pr_scope_and_is_invalidated_by_source_or_correction(self):
        self.group()
        ident = self.review_source(text='实现已提交，PR #301 当前开放待验收。')
        original = self.data[CHILD + COMMENTS][0][0]
        endpoint = ROOT + '/pulls/301'
        self.data[endpoint] = dict(self.pr, number=301, merged=False, merged_at=None, merge_commit_sha=None)
        args = ('--review-comment', '322', str(ident))
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325', *args)
        self.assertIn('原 PR', self.stderr)
        self.data[endpoint].update(body_html='<p>Refs #322</p>', merged=True, merged_at='2026-01-02T00:00:00Z',
                                   merge_commit_sha=RELEASED)
        self.init(*args)
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--json')
        self.assertFalse(self.writes())
        plan = json.loads(self.plan.read_text())
        review = plan['tickets']['322']['review']
        review['items'][0]['verification'] = '相关测试通过'
        self.plan.write_text(json.dumps(plan))
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--offline')
        review['items'][0]['verification'] = '异步刷新和筛选回归测试通过'
        self.plan.write_text(json.dumps(plan))
        self.preview()
        self.assertIn('原 PR #301', self.stdout)
        correction = dict(original, id=423, body='撤回结论', body_html='<p>撤回结论</p>')
        for change in ({CHILD + COMMENTS: [[dict(original, updated_at='edited')]]},
                       {CHILD + COMMENTS: [[original, correction]], CHILD: {'comments': 2}},
                       {CHILD: {'body': '- [ ] 不同范围'}},
                       {CHILD + COMMENTS: [[dict(original, body_html='<p>更新</p>')]]}):
            with self.subTest(change=change):
                self.data['graph_changes'] = [{}, change]
                self.apply(1)
                self.assertFalse(self.writes())
        del self.data['graph_changes']
        self.data[endpoint]['state'] = 'open'
        self.apply(1)
        self.assertFalse(self.writes())
        self.data[endpoint]['state'] = 'closed'
        self.apply()
        self.assertEqual(self.writes(), [f'{step} 322' for step in STEPS])

    def test_review_normal_entry_cannot_erase_unresolved_comments(self):
        self.data[PARENT]['comments'] = 2
        success = dict(comment(320), user=self.data['user'], updated_at='after')
        for text in ('更正：登录测试失败，问题未解决。', '仍有待办。', '异议：登录数据没有保存。'):
            with self.subTest(text=text):
                prior = dict(success, id=419, body=text, body_html=f'<p>{text}</p>')
                self.data[PARENT + COMMENTS] = [[prior, success]]
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan,
                               '--init', '320', '325', '--json')
                self.assertEqual(json.loads(self.stdout)['diagnostics'][0]['comment_id'], 419)
                self.assertFalse(self.writes())

    def test_review_needs_distinct_objects_in_scope_and_manual_evidence(self):
        self.review_source(320, '历史：首轮测试失败。人工验收。')
        labels = ('验收登录功能', '验收刷新功能')
        self.data[PARENT].update(body='\n'.join('- [ ] ' + label for label in labels),
                                 body_html=''.join(f'<li><input type="checkbox">{label}</li>' for label in labels))
        self.init('--review-comment', '320', '420')
        plan = json.loads(self.plan.read_text())
        ticket = plan['tickets']['320']
        ticket['verified'] = [1, 2]
        first, second = ticket['review']['items']
        first['verification'] = '登录功能已修复并复测通过'
        for subject, manual, code in (('', True, 1), ('登录', True, 1), ('导入', True, 1),
                                      ('刷新', False, 1), ('刷新', True, 0)):
            with self.subTest(subject=subject, manual=manual):
                second['verification'] = subject + '已修复并复测通过' if subject else ''
                ticket['manual'] = '通过：逐项核实' if manual else ''
                self.plan.write_text(json.dumps(plan))
                self.run_check(code, self.prepare_gh(self.data), self.script, self.plan)
                self.assertFalse(self.writes())

    def test_review_rejects_other_trusted_unresolved_comments(self):
        self.review_source(320)
        note = self.data[PARENT + COMMENTS][0][0]
        self.data[PARENT]['comments'] = 2
        for text in ('验证：登录测试失败。', '仍有待办。', '不同意关闭。'):
            with self.subTest(text=text):
                prior = dict(note, id=419, body=text, body_html=f'<p>{text}</p>')
                self.data[PARENT + COMMENTS] = [[prior, note]]
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan,
                               '--init', '320', '325', '--review-comment', '320', '420')
                self.assertFalse(self.plan.exists())
                self.assertFalse(self.writes())

    def test_review_historical_failure_requires_explicit_retest(self):
        self.review_source(320, '历史：首轮测试失败。')
        self.init('--review-comment', '320', '420')
        plan = json.loads(self.plan.read_text())
        item = plan['tickets']['320']['review']['items'][0]
        for text in ('相关测试通过', '登录流程回归测试通过', '登录流程已修复并复测通过'):
            item['verification'] = text
            self.plan.write_text(json.dumps(plan))
            if '已修复' in text:
                self.preview()
            else:
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--offline')

    def test_review_does_not_hide_nearby_objections_or_weak_results(self):
        for text in (
                '反对关单，当前结果存疑。\n交付：作品终态补读失败会清除缓存。',
                '验收：测试失败。\n交付：作品终态补读失败会清除缓存。',
                '交付：作品终态补读失败会清除缓存。\n更正：仍有待办。'):
            with self.subTest(text=text):
                self.review_source(320, text)
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan,
                               '--init', '320', '325', '--review-comment', '320', '420', '--single', '320')
                self.assertIn('否定', self.stderr)
        self.review_source(320)
        self.init('--review-comment', '320', '420', '--single', '320')
        plan = json.loads(self.plan.read_text())
        ticket = plan['tickets']['320']
        for text in ('希望缓存测试通过', '要求缓存测试通过', '改动：缓存测试通过',
                     '期望终态补读缓存测试通过', '预估缓存测试通过', '假定缓存测试通过',
                     '缓存测试通过但还需测试通过', '原PR已关闭，全部验收通过', '缓存测试通过，但仍有缺陷'):
            with self.subTest(text=text):
                ticket['review']['items'][0]['verification'] = text
                self.plan.write_text(json.dumps(plan))
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, '--offline', '--json')
                self.assertEqual(json.loads(self.stdout)['diagnostics'][0]['comment_id'], 420)
        ticket['review']['items'][0]['verification'] = '终态补读缓存保护回归测试通过'
        self.plan.write_text(json.dumps(plan))
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan, '--offline', '--json')

    def direct_fixture(self, children=(322,)):
        self.group(children)
        exact = self.task_push()
        self.pr['changed_files'] = 1
        self.data[ROOT + '/pulls/325/files?per_page=100'] = [[dict(filename='scripts/test_manifest.py', status='modified')]]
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

    def independent_child(self):
        exact = self.direct_fixture()
        self.closed_at_reg(CHILD, 322)
        child = self.data[CHILD + COMMENTS][0][0]
        for key in ('body', 'body_html'):
            child[key] = child[key].replace(MERGE, DEPLOYED)
        self.data[ROOT + '/pulls/326'] = dict(self.pr, number=326, head=dict(self.pr['head'], sha=DEPLOYED),
                                              body_html='<p>Refs #322</p>', merge_commit_sha=RELEASED)
        self.data[ROOT + '/pulls/326/commits?per_page=100'] = [[dict(sha=DEPLOYED)]]
        self.data[ROOT + '/pulls/326/files?per_page=100'] = [[dict(filename='internal/foo_test.go', status='modified')]]
        self.data[ROOT + f'/compare/{RELEASED}...{MERGE}?per_page=1'] = dict(
            status='ahead', base_commit=dict(sha=RELEASED), merge_base_commit=dict(sha=RELEASED))
        contents = f'repos/{REPO}/contents/.github/workflows/task-ci.yml?ref='
        self.data[contents + RELEASED] = self.data[contents + MERGE]
        self.data[exact.replace(MERGE, RELEASED)] = runs(dict(self.run_info, id=82, head_sha=RELEASED))
        self.data[ROOT + '/actions/runs/82/attempts/1'] = dict(
            self.run_info, id=82, head_sha=RELEASED, run_attempt=1, conclusion='cancelled')
        original = [dict(job, run_id=82, head_sha=RELEASED) for job in self.jobs]
        original[0]['steps'] = [dict(name=f"task-v1 326 task/322 {DEPLOYED} {'c' * 40} {RELEASED} 82 2",
                                     status='completed', conclusion='success')]
        self.data[JOBS.replace('/81/', '/82/')] = [dict(total_count=4, jobs=original)]
        self.pr['head']['ref'] = 'task/320'
        step = self.jobs[0]['steps'][0]
        step['name'] = step['name'].replace('task/322', 'task/320')
        return original

    def test_cross_pr_status_and_reopened_child_before_parent_close(self):
        self.independent_child()
        self.pr['base']['sha'] = 'c' * 40
        self.data[ROOT + '/pulls/325/reviews?per_page=100'] = [[]]
        child = ('--child-pr', '322', '326')
        status = self.query_task(0, '--pr', '325', *child)
        self.assertEqual(status['issues']['322']['ci'], 'actions/runs/82/attempts/2')
        self.assertEqual(status['issues']['322']['merge'], RELEASED)
        self.assertEqual(status['issues']['320']['merge'], MERGE)
        self.init('--branch', 'main', *child)
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan, '--status', '--json', *DIRECT)
        status = json.loads(self.stdout)['delivery_status']
        self.assertEqual(status['issues']['322']['pr'], 326)
        self.assertTrue(status['in_main'])
        self.assertFalse(status['deployment']['requires_deployment'])
        self.preview(*DIRECT)
        self.data['graph_changes'] = [{}] * 3 + [{CHILD: dict(state='open', state_reason='reopened')}]
        self.apply(1, *DIRECT)
        self.assertEqual(self.writes(), ['comment 320', 'checklist 320'])

    def test_accepted_child_has_its_own_ci_scope_and_deployment(self):
        original = self.independent_child()
        self.init('--branch', 'main', '--child-pr', '322', '326')
        self.preview(*DIRECT)
        self.assertIn('PR #326', self.stdout)
        self.assertIn('actions/runs/82/attempts/2', self.stdout)
        original[-1]['conclusion'] = 'failure'
        self.apply(1, *DIRECT)
        self.assertFalse(self.writes())
        original[-1]['conclusion'] = 'success'
        entry = self.data[ROOT + '/pulls/326/files?per_page=100'][0][0]
        entry['filename'] = 'internal/foo.go'
        self.apply(1, *DIRECT)
        self.assertFalse(self.writes())
        entry['filename'] = 'internal/foo_test.go'
        self.apply(0, *DIRECT)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])
        self.assertEqual(self.report['before_parent']['children'], [322])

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

    def test_write_rechecks_pull_identity_after_scan(self):
        self.direct_fixture()
        self.init('--branch', 'main')
        self.preview(*DIRECT)
        for change in (dict(head=dict(self.pr['head'], sha=DEPLOYED)), dict(merged=False),
                       dict(head=dict(self.pr['head'], ref='task/320')),
                       dict(base=dict(self.pr['base'], sha=DEPLOYED)), dict(merge_commit_sha=DEPLOYED)):
            with self.subTest(change=change):
                self.data['graph_changes'] = [{}, {ROOT + '/pulls/325': change}]
                self.apply(1, *DIRECT)
                self.assertIn('批量 PR 身份', self.report['diagnostics'][0]['reason'])
                self.assertFalse(self.writes())

    def test_snapshot_blocks_foreign_pr_source_before_preview(self):
        self.group()
        self.pr.update(changed_files=1)
        self.pr["head"].update(ref="feature/delivery", repo=dict(full_name="example/other"))
        self.data[ROOT + "/pulls/325/files?per_page=100"] = [[
            dict(filename="scripts/test_delivery_batch.py", status="modified")]]
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, "--init", "320", "325", "--json")
        self.assertFalse(self.plan.exists())
        self.assertFalse(self.writes())
        self.assertIn("PR 来源仓库或分支不符", json.loads(self.stdout)["diagnostics"][0]["reason"])

    def test_task_status_without_plan(self):
        self.direct_fixture()
        key = ROOT + "/pulls?state=all&base=main&head=example:task/320&per_page=100"
        self.data[key] = [[dict(number=325)]]
        self.pr["head"]["ref"] = "task/320"
        self.pr["base"]["sha"] = "c" * 40
        self.pr.update(merged=False, merged_at=None, state="open", draft=True)
        reviews = ROOT + "/pulls/325/reviews?per_page=100"
        self.data[reviews] = [[dict(commit_id=HEAD, state="CHANGES_REQUESTED")]]
        result = self.query_task(0)
        self.assertEqual(result["review"]["changes_requested"], 1)
        self.assertEqual(result["stage"], "草稿")
        self.assertEqual(len(result["issues"]), 2)
        self.data[reviews] = ["denied"]
        self.assertTrue(self.query_task(1)["blocked"])
        self.data[reviews] = [[]]
        self.data[key][0].append(dict(number=326))
        self.data[ROOT + "/pulls/326"] = dict(self.pr, number=326, state="closed", draft=False)
        ambiguous = self.query_task(1)
        self.assertTrue(ambiguous["blocked"])
        self.assertIsNone(ambiguous["pr"])
        self.assertIn("--pr", ambiguous["gap"])
        self.assertEqual([row["state"] for row in ambiguous["candidates"]], ["open", "closed"])
        selected = self.query_task(0, "--pr", "325")
        self.assertEqual(selected["pr"], 325)
        self.assertIn("显式", selected["candidates"][0]["selection"])
        self.data[key][0][0].update(head=dict(sha=DEPLOYED))
        changed = self.query_task(1, "--pr", "325")
        self.assertIsNone(changed["pr"])
        self.assertIn("查询期间", changed["gap"])

    def test_task_status_no_local_branch_or_pr(self):
        self.direct_fixture()
        git = self.root / "git"
        git.write_text('#!/bin/bash\n[[ "$*" == "--no-replace-objects rev-parse --verify --quiet '
                       'refs/heads/task/320" ]] || exit 2\nexit 1\n')
        state = self.query_task(0)
        self.assertFalse(state["candidates"])
        self.assertEqual(state["base"], MERGE)
        self.assertIsNone(state["head"])
        self.assertIsNone(state["pr"])
        self.assertIn("尚无", state["stage"])
        self.assertEqual(state["worktree"], "未核实")
        self.assertEqual(state["cleanup"], "工作树由 Codex 管理")
        git.write_text(f'#!/bin/bash\necho {HEAD}\n')
        state = self.query_task(0)
        self.assertEqual((state["stage"], state["head"], state["base"]), ("开发中", HEAD, MERGE))

    def test_task_status_only_reads_git_worktree_versions(self):
        self.direct_fixture()
        shutil.copy(Path(__file__).with_name("resource_worktrees.py"), self.script.parent)
        self.pr["head"]["ref"] = "task/320"
        self.pr.update(merged=False, merged_at=None, state="open", draft=True)
        self.data[ROOT + "/pulls/325/reviews?per_page=100"] = [[]]
        git = self.root / "git"
        for branch, head, expected in (("task/320", HEAD, "任务头一致，未核实本地改动"),
                                       ("task/320", MERGE, "任务版本或归属已变化"),
                                       ("task/322", HEAD, "未发现任务分支工作树"),
                                       (None, None, "无法核实")):
            with self.subTest(branch=branch, head=head):
                git.write_text('#!/bin/bash\n[[ "$*" == *"worktree list --porcelain -z" ]] || exit 2\n'
                               + (f"printf 'worktree private-path\\0HEAD {head}\\0branch refs/heads/{branch}\\0locked\\0\\0'\n"
                                  if branch else "exit 1\n"))
                state = self.query_task(0, "--pr", "325")
                self.assertEqual(state["worktree"], expected)
                self.assertEqual(state["cleanup"], "工作树由 Codex 管理")
                self.assertEqual(state["head"], HEAD)
                self.assertEqual(state["review"]["current_head_reviews"], 0)

    def test_task_status_partial_integration_and_follow_up(self):
        # 同组两个子单，原集成明确排除其中一项，补修仍开放。
        self.tooling()
        root = ROOT + '/issues/570'
        self.data[root] = dict(self.data[PARENT], number=570, sub_issues_summary=dict(total=2))
        self.data[root + SUB] = [[issue(571), dict(self.data[PARENT], number=573)]]
        timeline = '/timeline?per_page=100'
        def link(number):
            return dict(event='cross-referenced', source=dict(issue=dict(
                number=number, repository_url=f'https://api.github.com/repos/{REPO}', pull_request={})))
        self.data[root + timeline] = [[link(582)], [link(600)]]
        self.data[ROOT + '/issues/573' + timeline] = [[link(600), link(591)]]
        self.data[ROOT + '/pulls/582'] = dict(
            self.pr, number=582, body_html='<p>Refs #570</p><p>Refs #571</p><p>Refs #573 (另行处理)</p>')
        follow = dict(self.pr, number=600, state='open', merged=False, merged_at=None,
                      created_at='2026-01-02T00:00:00Z', body_html='<p>Refs #570</p><p>Refs #573</p>')
        self.data[ROOT + '/pulls/600'] = follow
        self.data[ROOT + '/pulls/591'] = dict(follow, number=591, state='closed')
        status = self.query_task(1, parent=570)
        self.assertIsNone(status['pr'])
        self.assertEqual(status['issues']['571'], dict(checked=1, unchecked=0, state='closed'))
        self.assertEqual(status['issues']['573'], dict(checked=0, unchecked=1, state='open'))
        history, closed, opened = status['candidates']
        self.assertEqual((history['number'], history['state'], history['branch']), (582, 'merged', 'reg'))
        self.assertEqual(history['uncovered'], [573])
        self.assertEqual(history['declared'], [570, 571])
        self.assertIn('#571 清单完成', history['evidence']['verified'])
        self.assertIn('#573 声明', history['evidence']['missing'])
        self.assertIn('原合并提交 CI', history['evidence']['unverified'])
        self.assertEqual((closed['number'], closed['state']), (591, 'closed'))
        self.assertEqual((opened['number'], opened['state']), (600, 'open'))
        self.assertEqual(opened['linked_issues'], [570, 573])
        self.assertEqual(opened['follow_up_of'], [582])
        self.assertEqual(opened['uncovered'], [571])
        self.assertIn("GET " + root + timeline + "&page=2", self.requests())
        self.assertEqual(self.requests().count("GET " + ROOT + "/pulls/600"), 1)
        self.assertTrue(all(line.startswith("GET ") for line in self.requests()))
        self.assertIsNone(self.query_task(1, '--pr', '582', parent=570)['pr'])

    def test_task_status_explicit_pr_does_not_bypass_identity_or_pagination(self):
        self.direct_fixture()
        self.pr["base"]["sha"] = "c" * 40
        self.pr["head"]["ref"] = "task/320"
        self.pr.update(merged=False, merged_at=None, state="open", draft=True)
        for change in (dict(head=dict(self.pr["head"], ref="task/322")),
                       dict(base=dict(self.pr["base"], repo=dict(full_name="example/other"))),
                       dict(head=dict(self.pr["head"], repo=dict(full_name="example/other"))),
                       dict(head=dict(self.pr["head"], sha="bad")),
                       dict(base=dict(self.pr["base"], sha="bad")), dict(body_html="<p>Refs #320</p>")):
            with self.subTest(change=change):
                self.data[ROOT + "/pulls/325"] = dict(self.pr, **change)
                state = self.query_task(1, "--pr", "325")
                self.assertIsNone(state["pr"])
                self.assertTrue(state["candidates"][0]["diagnostics"])
        self.data[ROOT + "/pulls/325"] = self.pr
        for failure in ([], "denied", "truncated"):
            with self.subTest(failure=failure):
                self.data[CHILD + "/timeline?per_page=100"] = [[dict(event="closed")], failure]
                state = self.query_task(1, "--pr", "325")
                self.assertTrue(state["blocked"])
                self.assertIsNone(state["pr"])
                self.assertNotIn("GET " + ROOT + "/pulls/325", self.requests())

    def decision_plan(self):
        self.group()
        self.data[CHILD].update(body="- [ ] 验收默认只查一次，保留手动查询",
                                body_html='<li><input type="checkbox">验收默认只查一次，保留手动查询</li>')
        decision = dict(self.pr, number=501, merge_commit_sha="d" * 40,
                        body="默认改为持续跟踪", body_html="<p>默认改为持续跟踪</p>",
                        merged_at="2026-01-02T00:00:00Z")
        self.data[ROOT + "/pulls/501"] = decision
        self.init()
        plan = json.loads(self.plan.read_text())
        rule = dict(line=1, original="验收默认只查一次，保留手动查询", scope="默认只查一次",
                    pr=501, quote="默认改为持续跟踪", confirmed=True,
                    verification="持续跟踪测试通过", remainder="单次查询回归通过")
        plan["tickets"]["322"]["decisions"] = [rule]
        self.plan.write_text(json.dumps(plan))
        return decision

    def test_decision_preview_and_closure_preserve_original(self):
        self.decision_plan()
        self.preview()
        self.assertIn("正式取代", self.stdout)
        self.assertIn("PR #501", self.stdout)
        self.assertIn("持续跟踪测试通过", self.stdout)
        self.apply()
        remote = json.loads((self.root / "fixtures.json").read_text())
        self.assertEqual(remote[CHILD]["body"], "- [x] 验收默认只查一次，保留手动查询")
        self.assertIn("单次查询回归通过", remote[CHILD + COMMENTS][0][0]["body"])
        self.data = remote
        self.apply()
        self.assertFalse(self.writes())

    def test_decision_cannot_replace_unverified_remainder_or_conflicting_scope(self):
        source = self.decision_plan()
        plan = json.loads(self.plan.read_text())
        item = plan["tickets"]["322"]
        rule, = item["decisions"]
        for changes in (dict(confirmed=False), dict(pr=True), dict(scope="未指明"),
                        dict(verification="预计测试通过"), dict(remainder=""), dict(remainder="回归失败"),
                        dict(original="默认只查一次"), dict(quote="仅供讨论"), None):
            with self.subTest(changes=changes):
                item["decisions"] = [dict(rule, **changes)] if changes else [rule, rule]
                self.plan.write_text(json.dumps(plan))
                self.run_check(1, self.prepare_gh(self.data), self.script, self.plan)
                self.assertIn("#322 第 1 行", self.stderr)
                self.assertFalse(self.writes())
        item["decisions"] = [rule]
        self.plan.write_text(json.dumps(plan))
        for changes in (dict(merged=False), dict(body_html="<del>默认改为持续跟踪</del>"),
                        dict(merged_at=self.pr["merged_at"]), dict(body="已撤回")):
            self.data[ROOT + "/pulls/501"] = dict(source, **changes)
            self.run_check(1, self.prepare_gh(self.data), self.script, self.plan)
            self.assertFalse(self.writes())

    def test_decision_approval_covers_entire_source_and_original(self):
        source = self.decision_plan()
        self.preview()
        source["body"] += "。范围调整"
        self.apply(1)
        self.assertFalse(self.writes())
        self.preview()
        self.data[CHILD]["body"] += "。范围调整"
        self.apply(1)
        self.assertFalse(self.writes())

    def render_plan(self, project):
        self.direct_plan()
        plan = json.loads(self.plan.read_text())
        plan["tickets"]["322"].update(summary="调整 #463 的跟踪方式", history="首轮 CI 被取消，原提交第二轮复测通过。",
                                      verification="bbbbbbb 的 HTTP 400/422 回归测试通过")
        self.plan.write_text(json.dumps(plan))
        self.run_check(0, self.prepare_gh({}), self.script, self.plan, "--offline", *DIRECT)
        self.assertFalse(self.requests())
        self.assertIn(f"https://github.com/{REPO}/commit/{MERGE}", self.stdout.splitlines())
        self.assertIn("当前结论：通过", self.stdout)
        self.data["render_refs"] = project
        self.preview(*DIRECT)

    def test_delivery_autolinks_are_read_back_once(self):
        self.render_plan(REPO)
        self.apply(0, *DIRECT)
        self.assertEqual(self.writes(), [f"{step} {n}" for n in (322, 320) for step in STEPS])
        self.data = json.loads((self.root / "fixtures.json").read_text())
        self.apply(0, *DIRECT)
        self.assertFalse(self.writes())

    def test_delivery_autolink_conflict_stops_before_checklist_and_locates_comment(self):
        self.render_plan("other/project")
        self.apply(1, *DIRECT)
        self.assertEqual(self.writes(), ["comment 322"])
        self.assertEqual(self.report["reason"], "write_unverified")
        problem, = self.report["diagnostics"]
        self.assertEqual((problem["issue"], problem["comment_id"], problem["field"]), (322, 1, "验证"))
        self.assertGreater(problem["line"], 0)
        self.assertNotIn("other/project", self.stdout)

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

    def test_mock_deployment_upgrade_needs_no_deployment(self):
        self.direct_plan()
        self.pr.update(changed_files=2)
        self.data[ROOT + '/pulls/325/files?per_page=100'] = [
            [dict(filename='deploy/test-deploy-local.sh', status='modified')],
            [dict(filename='internal/relaygauge/deploy_local_upgrade_mysql_test.go', status='modified')]]
        declaration = ('--no-deploy-reason', '仅改模拟部署和升级测试')
        self.preview(*declaration)
        self.assertIn('无需部署', self.stdout)
        self.apply(0, *declaration)
        self.assertEqual(self.writes(), [f'{step} {n}' for n in (322, 320) for step in STEPS])
        self.assertIn('final', self.report['stats']['phases'])

    def test_preview_explains_deployment_paths_and_rename_sources(self):
        self.direct_plan()
        self.pr.update(changed_files=5)
        self.data[ROOT + '/pulls/325/files?per_page=100'] = [[
            dict(filename='deploy/test-deploy-local.sh', status='modified'),
            dict(filename='deploy/deploy-local.sh', status='modified'),
            dict(filename='web/example-test.js', status='added'),
            dict(filename='internal/foo_test.go', status='renamed', previous_filename='internal/foo.go'),
            dict(filename='deploy/test-deploy-extra.sh', status='added')]]
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *DIRECT)
        self.assertFalse(self.writes())
        self.assertNotIn('计划摘要', self.stdout)
        self.assertIn('deploy/deploy-local.sh（生产部署', self.stdout)
        self.assertIn('web/example-test.js（运行时嵌入', self.stdout)
        self.assertIn('internal/foo.go → internal/foo_test.go（原路径，Go 源码', self.stdout)
        self.assertIn('deploy/test-deploy-extra.sh（用途不明', self.stdout)
        self.assertNotIn('deploy/test-deploy-local.sh', self.stdout)
        self.assertIn('--verified-local-main', self.stderr)
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *DIRECT, '--json')
        self.assertNotIn('test-deploy-extra.sh', self.stdout)
        self.assertIn('--verified-local-main', self.stdout)

    def test_changed_non_runtime_scope_invalidates_approval(self):
        self.direct_plan()
        entry = self.data[ROOT + '/pulls/325/files?per_page=100'][0][0]
        entry.update(status='renamed', previous_filename='docs/original.md')
        self.preview(*DIRECT)
        entry.update(previous_filename='docs/other.md')
        self.apply(1, *DIRECT)
        self.assertIn('重新预览', self.report['diagnostics'][0]['reason'])
        self.assertFalse(self.writes())

    def test_exemption_rechecked_before_first_write(self):
        self.direct_plan()
        self.preview(*DIRECT)
        self.data['graph_changes'] = [{}, {
            ROOT + '/pulls/325/files?per_page=100': [[dict(filename='deploy/deploy-local.sh', status='modified')]]}]
        self.apply(1, *DIRECT)
        self.assertIn('部署范围', self.report['diagnostics'][0]['reason'])
        self.assertFalse(self.writes())

    def test_final_review_rejects_changed_deployment_scope(self):
        self.direct_plan()
        self.preview(*DIRECT)
        # 初查、写前复查和六次写后回读均保持原状，最终整组核验时才更换同数路径。
        self.data['graph_changes'] = [{}] * 8 + [{
            ROOT + '/pulls/325/files?per_page=100': [[dict(filename='web/app.js', status='modified')]]}]
        self.apply(1, *DIRECT)
        self.assertEqual(self.report['confirmed'], 6)
        self.assertIn('部署范围', self.report['diagnostics'][0]['reason'])
        self.assertIn('重新预览', self.report['diagnostics'][0]['reason'])

    def test_offline_declaration_cannot_replace_complete_online_manifest(self):
        self.direct_plan()
        self.pr.update(changed_files=2)
        self.run_check(0, self.prepare_gh({}), self.script, self.plan, '--offline', *DIRECT)
        self.assertFalse(self.requests())
        self.assertIn('部署范围须在线核实', self.stdout)
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *DIRECT)
        self.assertFalse(self.writes())
        self.assertIn('PR #325 文件清单', self.stderr)
        self.assertIn('重新预览', self.stderr)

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

    def tooling(self):
        self.pr.update(changed_files=2)
        self.pr['base']['sha'] = 'c' * 40
        self.pr['head'].update(ref='feat/delivery-320', repo=dict(full_name=REPO))
        self.data[ROOT + '/pulls/325/files?per_page=100'] = [
            [dict(filename='scripts/delivery_check.py', status='modified')],
            [dict(filename='docs/issue-check.md', status='added')]]

    def test_tooling_release_without_runtime_version(self):
        self.group()
        self.tooling()
        self.closed_at_reg(CHILD, 322)
        self.init()
        release = (*self.deployment()[2:], *DIRECT)
        self.preview(*release)
        self.assertIn('无需部署', self.stdout)
        self.assertNotIn('本地部署核验通过', self.stdout)
        self.apply(0, *release)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])
        remote = json.loads((self.root / 'fixtures.json').read_text())
        self.assertEqual(remote[PARENT]['state_reason'], 'completed')
        comment = remote[PARENT + COMMENTS][0][-1]['body']
        for evidence in (MERGE, RELEASED, '发布 PR #340', '无需部署', DIRECT[1]):
            self.assertIn(evidence, comment)
        self.assertIn('final', self.report['stats']['phases'])
        self.data = remote
        self.apply(0, *release)
        self.assertFalse(self.writes())

    def test_release_refuses_unproven_or_runtime_scope(self):
        self.group()
        self.tooling()
        self.closed_at_reg(CHILD, 322)
        self.init()
        release = (*self.deployment()[2:], *DIRECT)
        self.preview(*release)
        files = self.data[ROOT + '/pulls/325/files?per_page=100']
        for item in (dict(filename='internal/server.go', status='added'),
                     dict(filename='docs/old.md', status='renamed', previous_filename='web/app.js'),
                     dict(filename='docs/old.md', status='renamed'),
                     dict(filename='scripts/delivery_check.py', status='modified'), None):
            with self.subTest(item=item):
                files[1] = [item] if item else []
                self.apply(1, *release)
                self.assertFalse(self.writes())

    def query_task(self, expected, *options, parent=320):
        self.data.setdefault(f'{ROOT}/pulls?state=all&base=main&head=example:task/{parent}&per_page=100', [[]])
        root = f'{ROOT}/issues/{parent}'
        self.data.setdefault(root + '/timeline?per_page=100', [[]])
        for page in self.data[root + SUB]:
            for child in page:
                self.data.setdefault(f"{ROOT}/issues/{child['number']}/timeline?per_page=100", [[]])
        self.run_check(expected, self.prepare_gh(self.data), self.script, '--status', '--task', str(parent),
                       *options, '--json')
        self.assertTrue(all(line.startswith("GET ") or line == "POST graphql" for line in self.requests()))
        self.assertNotIn('digest', self.stdout)
        self.assertFalse(self.writes())
        self.assertFalse(self.plan.exists())
        self.assertNotIn('reviewer', self.stdout)
        self.assertNotIn('实现工单', self.stdout)
        return json.loads(self.stdout)['delivery_status']

    def test_history_must_travel_through_release_head(self):
        self.group()
        self.tooling()
        self.closed_at_reg(CHILD, 322)
        self.init()
        release = (*self.deployment()[2:], *DIRECT)
        head = 'd' * 40
        self.data[RELEASE_PR]['head']['sha'] = head
        self.data[f'{ROOT}/compare/{MERGE}...{head}?per_page=1'] = dict(
            status='ahead', base_commit=dict(sha=MERGE), merge_base_commit=dict(sha=MERGE))
        self.data[f'{ROOT}/compare/{head}...{RELEASED}?per_page=1'] = dict(
            status='diverged', base_commit=dict(sha=head), merge_base_commit=dict(sha=MERGE))
        self.run_check(1, self.prepare_gh(self.data), self.script, self.plan, *release)
        self.assertIn('发布 PR 源提交', self.stderr)
        self.assertFalse(self.writes())

    def test_discover_historical_integration_and_release_without_plan(self):
        self.group()
        self.tooling()
        self.closed_at_reg(CHILD, 322)
        self.data[PARENT]['assignees'] = []
        self.data[ROOT + '/pulls?state=all&base=main&head=example:task/320&per_page=100'] = [[]]
        self.data[PARENT + '/timeline?per_page=100'] = [[dict(
            event='cross-referenced', source=dict(issue=dict(
                number=325, repository_url=f'https://api.github.com/repos/{REPO}', pull_request=dict(
                    merged_at=self.pr['merged_at']))))]]
        self.deployment()
        self.data[ROOT + '/pulls?state=closed&base=main&head=example:reg&per_page=100'] = [[self.data[RELEASE_PR]]]
        self.data[ROOT + '/pulls/325/reviews?per_page=100'] = [[]]
        state = self.query_task(0)
        self.assertEqual(state['branch'], 'reg')
        verified = state['candidates'][0]['evidence']['verified']
        self.assertIn('原合并提交 CI', verified)
        self.assertIn('#322 交付记录', verified)
        self.assertEqual(state['release'], dict(pr=340, merge=RELEASED))
        self.assertTrue(state['in_main'])
        self.assertFalse(state['deployment']['requires_deployment'])
        self.assertIn('无需部署', state['next'])
        self.assertTrue(state['issues']['322']['accepted'])
        self.assertFalse(state['issues']['320']['accepted'])
        for row in state['issues'].values():
            self.assertEqual((row['pr'], row['merge'], row['ci']), (325, MERGE, 'actions/runs/81/attempts/2'))
        self.data[f'{ROOT}/compare/{RELEASED}...{DEPLOYED}?per_page=1'].update(
            status='diverged', merge_base_commit=dict(sha='d' * 40))
        state = self.query_task(1, '--pr', '325', '--verified-release-pr', '340', *DIRECT)
        self.assertEqual(state['ci'], 'actions/runs/81/attempts/2')
        self.assertIn('main', state['next'])
        self.assertFalse(state['in_main'])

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
        for outcome in ('已回滚', '运行版本无法确认', '部署失败', '健康检查未完成',
                        '健康异常', '健康检查异常', '健康检查不通过', '运行版本错误', '已执行回滚'):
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

    def test_reg_approval_binds_source_branch_and_base_revision(self):
        self.approved()
        for side, change in (('head', dict(ref='integration/other')), ('base', dict(sha=DEPLOYED))):
            with self.subTest(side=side):
                self.data[ROOT + '/pulls/325'] = dict(self.pr, **{side: dict(self.pr[side], **change)})
                self.apply(1)
                self.assertFalse(self.writes())

    def test_main_approval_binds_each_task_base_revision(self):
        self.independent_child()
        self.init('--branch', 'main', '--child-pr', '322', '326')
        self.preview(*DIRECT)
        for number in (325, 326):
            with self.subTest(pr=number):
                key = ROOT + f'/pulls/{number}'
                original = self.data[key]
                changed = dict(base=dict(original['base'], sha=DEPLOYED))
                self.data[key] = dict(original, **changed)
                self.apply(1, *DIRECT)
                self.assertFalse(self.writes())
                self.data[key] = original
                self.data['graph_changes'] = [{}, {key: changed}]
                self.apply(1, *DIRECT)
                self.assertFalse(self.writes())
                del self.data['graph_changes']

    def test_ci_drift_stops_writes(self):
        self.approved()
        for change in (dict(run_attempt=3), dict(conclusion='failure'), dict(id=82), None):
            with self.subTest(change=change):
                self.fresh_plan()
                later = runs(dict(self.run_info, **change)) if change else runs()
                self.data[EXACT] = {'sequence': [runs(self.run_info), later]}
                self.apply(1)
                self.assertFalse(self.writes())
                self.data[EXACT] = {'sequence': [runs(self.run_info)] * 2 + [later]}
                self.apply(1)
                self.assertFalse(self.writes())
                self.data[EXACT] = {'sequence': [runs(self.run_info)] * 3 + [later]}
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

    def test_legacy_pr_identity_requires_new_approval_and_preserves_inflight_request(self):
        import delivery_batch as batch

        self.group()
        self.init()
        plan = json.loads(self.plan.read_text())
        del plan['pr_identity']
        self.plan.write_text(json.dumps(plan))
        drafts = {int(n): batch.draft(batch.parse_issue(self.data[ROOT + '/issues/' + n]),
                                      ticket, MERGE, {HEAD, MERGE}, plan['history'])
                  for n, ticket in plan['tickets'].items()}
        old = batch.digest([plan, drafts, batch.digest(plan)])
        self.approval = old
        self.apply(1)
        self.assertFalse(self.writes())
        self.preview()
        self.assertNotEqual(old, self.approval)
        self.pr['base']['sha'] = DEPLOYED
        self.apply(1)
        self.assertFalse(self.writes())
        self.pr['base']['sha'] = 'c' * 40
        # 评论回读中断，模拟旧版共享登记。复制计划后本机只剩共同 Git 目录中的登记。
        late = self.interrupt(1)
        shared = self.root / '.git/relay-delivery' / ('issue-' + batch.digest([REPO, 322]))
        saved = json.loads(shared.read_text())
        saved['binding'] = batch.digest(old)
        saved['pending']['acknowledged'] = False
        shared.write_text(json.dumps(saved))
        del self.data['graphql']
        self.fresh_plan(same_remote=True)
        self.preview()
        self.assertIn('未生效确认摘要', self.stdout)
        self.apply(1)
        self.assertFalse(self.writes())
        self.data = late
        self.apply()
        self.assertEqual(self.writes(), ['checklist 322', 'close 322'])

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
        # 初次核验两次、扫描后一次、关单前一次、最终读取一次均正常，末次复查才发生重跑。
        later = runs(dict(self.run_info, run_attempt=3))
        self.data[EXACT] = {'sequence': [runs(self.run_info)] * 5 + [later]}
        stats = self.apply(1)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])
        self.assertIn('final', stats['phases'])
        self.assertEqual(self.requests()[-1], 'GET ' + EXACT)

    def test_task_status_retry_review_and_close_as_one_group(self):
        from test_delivery_transport import RetryCITests

        # 两个 CLI 共用同一批远端事实。首轮绿色但跳过，不得直接进入关单。
        self.direct_fixture()
        ident = self.review_source()
        session = RetryCITests()
        self.addCleanup(session.doCleanups)
        session.setUp()
        session.identity_only()
        session.pr.update(self.pr)
        session.pr['base']['sha'] = 'c' * 40
        session.data['user'].update(self.data['user'])
        session.data['post'] = 'lost'
        session.data = self.data = {**self.data, **session.data}
        self.data[ROOT + '/pulls/325/reviews?per_page=100'] = [[]]
        self.assertTrue(self.query_task(1, '--pr', '325')['blocked'])
        self.assertIn('GET ' + JOBS.replace('attempts/2', 'attempts/1'), self.requests())

        preview = session.retry(1)
        self.assertEqual(preview['reason'], 'identity_only')
        session.data['post'] = 'lost'
        pending = dict(session.run_info, status='in_progress', conclusion=None)
        session.data['after'] = dict(sequence=[runs(session.first), runs(pending), runs(session.run_info)])
        session.complete_identity_attempt()
        result = session.retry(0, '--authorized-exclusive', '--apply', preview['digest'])
        self.assertEqual((result['receipt'], result['run_attempt']), ('unknown', 2))
        self.assertEqual(sum(row.startswith('POST ') for row in session.requests()), 1)
        self.data = json.loads((session.root / 'fixtures.json').read_text())
        shutil.copy(Path(__file__).with_name('test_manifest.py'), self.root / 'scripts')
        state = self.query_task(0, '--pr', '325')
        self.assertEqual(state['ci'], 'actions/runs/81/attempts/2')

        self.init('--branch', 'main', '--review-comment', '322', str(ident))
        plan = json.loads(self.plan.read_text())
        self.assertEqual(plan['ci'], state['ci'])
        evidence = '终态补读缓存保护回归测试通过'
        plan['tickets']['322']['review']['items'][0]['verification'] = evidence
        self.plan.write_text(json.dumps(plan))
        self.preview(*DIRECT)
        complete = self.data[JOBS]
        rows = [job for job in complete[0]['jobs'] if not job['name'].startswith('Task regression shard (full-')]
        self.data[JOBS] = [dict(total_count=len(rows), jobs=rows)]
        self.apply(1, *DIRECT)
        self.assertFalse(self.writes())
        self.data[JOBS] = complete
        self.data['writes']['comment'] = 'lost'
        self.apply(0, *DIRECT)
        self.assertEqual(self.writes(), [f'{step} {n}' for n in (322, 320) for step in STEPS])
        self.assertEqual(self.report['recovered'], 2)
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        old, new = self.data[CHILD + COMMENTS][0]
        self.assertEqual(old['id'], ident)
        self.assertIn(evidence, new['body'])
        self.assertIn(state['ci'], new['body'])
        self.run_check(0, self.prepare_gh(self.data), self.script.with_name('delivery_check.py'),
                       '320', '325', '--branch', 'main', '--phase', 'after', '--json')
        self.assertEqual(json.loads(self.stdout)['decision'], 'accepted_closed')
        self.assertFalse(self.writes())

    def retry_historical_ci(self):
        from test_delivery_transport import RetryCITests

        # 独立会话与批量入口共用同一份模拟 GitHub 数据。批量入口只使用重跑后的回读结果。
        session = RetryCITests()
        self.addCleanup(session.doCleanups)
        session.setUp()
        session.data[ROOT + '/pulls/325'] = self.pr
        session.data['user'].update(self.data['user'])
        session.data['post'] = 'lost'
        session.data = self.data = {**self.data, **session.data}
        self.query_task(1, '--pr', '325')
        self.assertIn('GET ' + EXACT, self.requests())
        preview = session.retry(1)
        self.assertEqual(preview['reason'], 'cancelled')
        self.assertTrue(all(row.startswith('GET ') for row in session.requests()))
        result = session.retry(0, '--authorized-exclusive', '--apply', preview['digest'])
        self.assertEqual([row for row in session.requests() if row.startswith('POST ')],
                         [f'POST repos/{REPO}/actions/runs/81/rerun'])
        self.assertEqual((result['merge_sha'], result['original'], result['run_attempt'], result['conclusion']),
                         (MERGE, 'cancelled', 2, 'success'))
        self.assertEqual(result['receipt'], 'unknown')
        self.data = json.loads((session.root / 'fixtures.json').read_text())
        session.data = self.data
        self.assertEqual(session.retry(0)['original'], 'cancelled')
        self.assertTrue(all(row.startswith('GET ') for row in session.requests()))

    def historical_joint_audit(self, expected):
        self.run_check(expected, self.prepare_gh(self.data), self.script.with_name('delivery_check.py'),
                       '320', '325', '--phase', 'after', '--json')
        self.assertFalse(self.writes())
        self.assertIn('GET ' + JOBS, self.requests())
        return json.loads(self.stdout)

    def test_historical_group_across_retry_release_and_joint_audit(self):
        # 复现 #463 的历史工具交付。沿用合成工单号，#322 要等 #323 先完成。
        self.group((322, 323))
        self.tooling()
        original = '验收默认只查一次，保留手动查询'
        self.data[CHILD].update(body='- [ ] ' + original, issue_dependencies_summary=dict(total_blocked_by=1),
                                body_html=f'<li><input type="checkbox">{original}</li>')
        self.data[CHILD + BLOCKERS] = [[self.data[ROOT + '/issues/323']]]
        self.data[ROOT + '/pulls/501'] = dict(self.pr, number=501, merge_commit_sha='d' * 40,
                                             merged_at='2026-01-02T00:00:00Z', body='默认改为持续跟踪',
                                             body_html='<p>默认改为持续跟踪</p>')
        self.retry_historical_ci()
        release = (*self.deployment()[2:], '--no-deploy-reason', '仅改交付脚本和说明')
        self.data[ROOT + '/pulls/325/reviews?per_page=100'] = [[]]
        state = self.query_task(0, '--pr', '325', *release)
        self.assertEqual(state['issues']['322']['dependencies'], [323])
        self.assertEqual(state['ci'], 'actions/runs/81/attempts/2')
        self.assertFalse(state['deployment']['requires_deployment'])
        self.init()
        plan = json.loads(self.plan.read_text())
        self.assertEqual(plan['ci'], state['ci'])
        plan['tickets']['322'].update(
            summary='调整 #463 的跟踪方式', verification='bbbbbbb 的命令行回归通过',
            history='首轮 CI 被取消，原提交第二轮复测通过。',
            decisions=[dict(line=1, original=original, scope='默认只查一次', pr=501, quote='默认改为持续跟踪',
                            confirmed=True, verification='持续跟踪测试通过', remainder='单次查询回归通过')])
        self.plan.write_text(json.dumps(plan))
        self.data['render_refs'] = REPO
        self.preview()
        self.assertIn('正式取代', self.stdout)
        self.data['writes']['comment'] = 'lost'
        self.apply()
        self.assertEqual(self.writes(), [f'{step} {n}' for n in (323, 322) for step in STEPS])
        self.assertEqual(self.report['recovered'], 2)
        self.assertEqual(self.report['waiting_parent'], 320)
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        self.assertEqual(self.data[PARENT]['state'], 'open')
        self.assertEqual(self.data[CHILD]['body'], '- [x] ' + original)
        note, = self.data[CHILD + COMMENTS][0]
        for evidence in (MERGE, '第二轮复测通过', 'PR #501', '持续跟踪测试通过', '单次查询回归通过'):
            self.assertIn(evidence, note['body'])
        self.assertIn(f'https://github.com/{REPO}/commit/{HEAD}', note['body_html'])

        self.preview(*release)
        # 已请求关单，但首次回读仍为开放。即便原审批仍有效，也不能直接重发。
        self.data['writes']['close'] = 'not_applied'
        self.apply(1, *release)
        self.assertEqual(self.report['reason'], 'write_unverified')
        self.assertEqual(self.report['before_parent']['children'], [322, 323])
        self.assertEqual(self.report['resumed'], 6)
        self.assertEqual(self.writes(), [f'{step} 320' for step in STEPS])
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        parent_note, = self.data[PARENT + COMMENTS][0]
        for evidence in (MERGE, '发布 PR #340', RELEASED, '无需部署', release[-1]):
            self.assertIn(evidence, parent_note['body'])
        self.assertNotIn(DEPLOYED, parent_note['body'])
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan, '--status', '--json', *release)
        self.assertTrue(json.loads(self.stdout)['delivery_status']['pending_confirmation'])
        self.assertFalse(self.writes())
        self.apply(1, *release)
        self.assertFalse(self.writes())
        self.data[PARENT].update(state='closed', state_reason='completed')
        self.apply(0, *release)
        self.assertEqual(self.report['resumed'], 9)
        self.assertFalse(self.writes())
        self.assertEqual(self.historical_joint_audit(0)['decision'], 'accepted_closed')

        # 关单后任一子单重开，两个入口都须重新取证，不能沿用刚才的成功结果或自动补关。
        for row in (self.data[CHILD], self.data[PARENT + SUB][0][0]):
            row.update(state='open', state_reason='reopened')
        blocked = self.historical_joint_audit(1)
        self.assertNotIn('decision', blocked)
        self.assertTrue(any(item['issue'] == 322 for item in blocked['diagnostics']))
        self.apply(1, *release)
        self.assertFalse(self.writes())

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


class WriteGuardTests(DeliveryFixture):
    def setUp(self):
        super().setUp()
        self.pr['head'].update(ref='task/320', repo=dict(full_name=REPO))

    def prepare_single(self):
        self.prepare_batch()
        self.data['writes'] = dict.fromkeys(STEPS, 'ok')

    def run_plan(self, expected, *options):
        self.run_check(expected, self.prepare_gh(self.data), self.script, self.plan, *options)
        self.data = json.loads((self.root / 'fixtures.json').read_text())
        return (self.root / 'write-order').read_text().splitlines()

    def preview(self, *options):
        self.assertEqual(self.run_plan(0, *options), [])
        self.approval = self.stdout.strip().split('计划摘要：')[-1]
        self.assertRegex(self.approval, r'^[0-9a-f]{64}$')

    def copy_plan(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.plan = Path(shutil.copy(self.plan, folder.name))

    def test_single_close_late_receipt_is_shared_with_batch_entry(self):
        self.prepare_single()
        self.init('--single', '320')
        self.preview()
        self.data['writes']['close'] = 'not_applied'
        self.assertEqual(self.run_plan(1, '--single', '320', '--apply', self.approval, '--json'),
                         ['comment 320', 'checklist 320', 'close 320'])
        self.assertEqual(json.loads(self.stdout)['reason'], 'write_unverified')
        self.copy_plan()
        for options in ((), ('--single', '320'), ()):
            self.assertEqual(self.run_plan(1, '--apply', self.approval, '--json', *options), [])
            self.assertIn('延迟', json.loads(self.stdout)['next_step'])
        self.data[PARENT].update(state='closed', state_reason='completed')
        self.assertEqual(self.run_plan(0, '--apply', self.approval, '--json'), [])
        self.assertEqual(json.loads(self.stdout)['resumed'], 3)
        self.copy_plan()
        self.data[PARENT].update(state='open', state_reason='reopened')
        self.assertEqual(self.run_plan(1, '--apply', self.approval), [])

    def prepare_revision(self):
        self.prepare_single()
        self.data[PARENT]['comments'] = 1
        self.data[PARENT + COMMENTS] = [[dict(comment(320), user=self.data['user'], updated_at='before')]]
        self.data['writes'].update(revise='lost', checklist='lost', close='lost')

    def test_revision_and_remaining_writes_with_lost_receipts(self):
        self.prepare_revision()
        self.init('--revise-comment', '320', '420')
        self.preview('--single', '320')
        self.assertIn('#issuecomment-420', self.stdout)
        self.assertEqual(self.run_plan(0, '--apply', self.approval, '--json'),
                         ['revise 320', 'checklist 320', 'close 320'])
        self.assertEqual(json.loads(self.stdout)['recovered'], 3)
        self.assertEqual(self.data[PARENT]['comments'], 1)
        note, = self.data[PARENT + COMMENTS][0]
        self.assertEqual(note['id'], 420)
        self.assertIn('验证：隔离回归测试通过', note['body'])
        self.assertIn('PATCH revise', self.requests())
        self.assertEqual(self.run_plan(0, '--single', '320', '--apply', self.approval), [])

    def test_revision_requires_own_unchanged_latest_record_and_original_approval(self):
        self.prepare_revision()
        note = self.data[PARENT + COMMENTS][0][0]
        note['user'] = dict(login='other')
        self.assertEqual(self.run_plan(1, '--init', '320', '325', '--revise-comment', '320', '420'), [])
        self.assertFalse(self.plan.exists())
        self.data[PARENT + COMMENTS][0][0]['user'] = self.data['user']
        self.init('--revise-comment', '320', '420')
        self.preview()
        original = self.plan.read_bytes()
        plan = json.loads(original)
        del plan['tickets']['320']['revision']
        self.plan.write_text(json.dumps(plan))
        self.assertEqual(self.run_plan(1, '--apply', self.approval), [])
        self.plan.write_bytes(original)
        self.assertEqual(self.run_plan(1, '--single', '322', '--apply', self.approval), [])
        old = self.data[PARENT + COMMENTS][0][0]
        self.data['graph_changes'] = [{}, {PARENT + COMMENTS: [[dict(old, updated_at='edited')]]}]
        self.assertEqual(self.run_plan(1, '--apply', self.approval), [])
        self.assertEqual(self.data[PARENT + COMMENTS][0][0]['updated_at'], 'edited')

    def test_interrupted_revision_resumes_after_rechecking_the_original_comment(self):
        self.prepare_revision()
        self.init('--revise-comment', '320', '420')
        self.preview()
        # 中止实际 CLI，模拟服务已写入，客户端还没收到回执。
        gh = self.root / 'gh'
        original = gh.read_text()
        hook = """
    if step == 'revise':
        import signal
        os.kill(os.getppid(), signal.SIGKILL)
"""
        gh.write_text(original.replace("    if outcome == 'ok':", hook + "    if outcome == 'ok':"))
        self.assertEqual(self.run_plan(-signal.SIGKILL, '--single', '320', '--apply', self.approval),
                         ['revise 320'])
        gh.write_text(original)
        initial_plan = self.plan
        self.copy_plan()
        comment_copy = self.data[PARENT + COMMENTS][0][0]
        self.data[PARENT + COMMENTS] = [[dict(comment_copy, id=421)]]
        self.assertEqual(self.run_plan(1, '--apply', self.approval), [])
        self.data[PARENT + COMMENTS] = [[comment_copy]]
        self.assertEqual(self.run_plan(0, '--apply', self.approval, '--json'), ['checklist 320', 'close 320'])
        self.assertEqual(json.loads(self.stdout)['resumed'], 1)
        # 回到中断前的入口，旧线索不能阻止重新核实已在另一个会话完成的交付。
        self.plan = initial_plan
        self.assertEqual(self.run_plan(0, '--single', '320', '--apply', self.approval), [])

    def test_client_disconnect_is_not_proof_of_non_delivery(self):
        self.prepare_single()
        self.init()
        self.preview()
        text = self.stdout.split('改动：', 1)[1].split('计划摘要：')[0].strip()
        self.data['writes']['comment'] = 'client_closed'
        self.assertEqual(self.run_plan(1, '--apply', self.approval, '--json'), ['comment 320'])
        self.assertEqual(json.loads(self.stdout)['reason'], 'write_unverified')
        self.copy_plan()
        self.assertEqual(self.run_plan(1, '--single', '320', '--apply', self.approval), [])
        body = '改动：' + text
        html = ''.join(f'<p><a href="{line}">{line}</a></p>' if line.startswith('https://')
                       else f'<p>{line}</p>' for line in body.splitlines())
        self.data[PARENT]['comments'] = 1
        self.data[PARENT + COMMENTS] = [[dict(comment(320), body=body, body_html=html,
                                              user=self.data['user'], updated_at='late')]]
        self.assertEqual(self.run_plan(0, '--apply', self.approval), ['checklist 320', 'close 320'])

    def test_request_timeout_status_is_not_proof_of_non_delivery(self):
        self.prepare_single()
        self.init()
        self.preview()
        self.data['writes']['comment'] = 'request_timeout'
        self.assertEqual(self.run_plan(1, '--apply', self.approval, '--json'), ['comment 320'])
        self.assertEqual(json.loads(self.stdout)['reason'], 'write_unverified')
        self.copy_plan()
        self.assertEqual(self.run_plan(1, '--single', '320', '--apply', self.approval, '--json'), [])
        self.assertIn('延迟', json.loads(self.stdout)['next_step'])

    def test_confirmed_close_survives_plan_copy_and_reopening(self):
        self.prepare_single()
        self.init()
        self.preview()
        self.assertEqual(self.run_plan(0, '--apply', self.approval), ['comment 320', 'checklist 320', 'close 320'])
        self.copy_plan()
        self.data[PARENT].update(state='open', state_reason=None)
        self.assertEqual(self.run_plan(1, '--apply', self.approval), [])


if __name__ == '__main__':
    unittest.main()
