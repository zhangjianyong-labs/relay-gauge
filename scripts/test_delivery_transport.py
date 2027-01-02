"""通过隔离 CLI 和模拟 gh 的请求序列核对交付传输统计与写后确认。"""

import base64
from datetime import datetime, timezone
import json
from pathlib import Path
import shutil
import subprocess
import sys
import time
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from test_delivery_check import DeliveryBase, ROOT, REPO, MERGE, HEAD, RUNS, EXACT, JOBS, SINCE_MERGE, runs


FIRST_JOBS = JOBS.replace('attempts/2', 'attempts/1')
ASSOCIATED = f'repos/{REPO}/commits/{MERGE}/pulls?per_page=100'


class DeliveryFixture(DeliveryBase):
    def prepare_batch(self):
        self.batch_workspace()
        target = ROOT + '/issues/320'
        self.data.update({
            'user': dict(login='reviewer'), SINCE_MERGE: runs(self.run_info),
            ROOT + '/pulls/325/commits?per_page=100': [[dict(sha=HEAD)]],
            target: dict(number=320, comments=0, repository_url=f'https://api.github.com/repos/{REPO}',
                         state='open', state_reason=None, sub_issues_summary=dict(total=0), body='- [ ] 验收',
                         body_html='<li><input type="checkbox">验收</li>', assignees=[dict(login='reviewer')],
                         issue_dependencies_summary=dict(total_blocked_by=0)),
            target + '/sub_issues?per_page=100': [[]], target + '/dependencies/blocked_by?per_page=100': [[]],
            target + '/comments?per_page=100': [[]]})

    def init(self, *options, timeout=10):
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325', '--json', *options,
                       timeout=timeout)
        stats = self.check_stats('init')['stats']
        plan = json.loads(self.plan.read_text())
        for ticket in plan['tickets'].values():
            ticket.update(summary='实现工单清单核对', verification='隔离回归测试通过', verified=[1])
        self.plan.write_text(json.dumps(plan))
        return stats

    def check_stats(self, *phases):
        report = json.loads(self.stdout)
        stats = report['stats']
        self.assertEqual(set(stats['phases']), set(phases))
        self.assertEqual(stats['actual'], len(self.requests()))
        self.assertEqual(stats['actual'], sum(row['actual'] for row in stats['phases'].values()))
        self.assertNotIn('reviewer', self.stdout)
        self.assertNotIn('实现工单', self.stdout)
        return report


class TransportTests(DeliveryFixture):
    def ci(self, expected, *extra):
        script = Path(__file__).with_name('delivery_check.py')
        self.run_check(expected, self.prepare_gh(self.data), script, '--ci-only', '--pr', '325',
                       '--json', *extra, controlled_time=True)
        return json.loads(self.stdout)

    def test_ci_counts_each_page_not_just_check_rounds(self):
        self.data[JOBS] = [dict(total_count=4, jobs=part) for part in (self.jobs[:2], self.jobs[2:])]
        report = self.ci(0)
        self.assertEqual(report['query_count'], 1)
        stats = report['stats']
        self.assertEqual((stats['logical'], stats['actual'], stats['rest'], stats['pages']), (7, 7, 7, 4))
        self.assertEqual(self.requests(), ['GET ' + key for key in
                         (ROOT, ROOT + '/pulls/325', ROOT + '/branches/reg', EXACT, JOBS, JOBS + '&page=2', EXACT)])

    def test_queued_ci_does_not_cause_retry_or_poll_by_default(self):
        self.run_info.update(status='queued', conclusion=None)
        report = self.ci(1)
        self.assertEqual((report['query_count'], report['retries'], report['stats']['wait_seconds']), (1, 0, 0))

    def test_retry_failed_page_only(self):
        self.data[JOBS] = [dict(total_count=4, jobs=self.jobs[:2]),
                           {'sequence': ['network', 'network', dict(total_count=4, jobs=self.jobs[2:])]}]
        report = self.ci(0)
        stats = report['stats']
        self.assertEqual((report['query_count'], report['retries'], stats['wait_seconds']), (1, 2, 0.75))
        self.assertEqual((stats['logical'], stats['pages'], stats['actual']), (7, 4, 9))
        self.assertEqual(len(self.requests()), 9)
        self.assertEqual(self.requests().count('GET ' + JOBS), 1)
        self.assertEqual(self.requests().count('GET ' + JOBS + '&page=2'), 3)

    def test_explicit_wait_does_not_reset_retry_budget_on_the_next_page(self):
        self.data[JOBS] = [{'sequence': ['network', dict(total_count=4, jobs=self.jobs[:2])]},
                           {'sequence': ['network', 'network', dict(total_count=4, jobs=self.jobs[2:])]}]
        report = self.ci(2, '--wait')
        self.assertEqual((report['result'], report['retries']), ('unverified', 2))
        self.assertEqual(self.requests().count('GET ' + JOBS + '&page=2'), 2)

    def test_graphql_parallel_reads_count_requested_objects_and_reject_partial_results(self):
        # 临时 CLI 直接驱动公开的 GraphQL 只读接口。
        script = self.root / 'read.py'
        script.write_text('''
import json, sys
from concurrent.futures import ThreadPoolExecutor
sys.path.insert(0, sys.argv[1])
from issue_check import read_graphql, VerificationError
from delivery_stats import stats
query = 'query { viewer { login } repository(owner:"example", name:"project") { id } }'
def read(i):
    return read_graphql(query, {}, objects=2)['viewer']['login']
stats.reset('preview')
try:
    with ThreadPoolExecutor(max_workers=4) as pool:
        assert list(pool.map(read, range(8))) == ['reviewer'] * 8
except VerificationError:
    print(json.dumps(stats.snapshot()))
    sys.exit(2)
try:
    read_graphql('mutation { privateField }', {}, objects=1)
except VerificationError:
    print(json.dumps(stats.snapshot()))
else:
    sys.exit(1)
''')
        data = {'viewer': {'login': 'reviewer'}, 'repository': {'id': 'example'}}
        for expected, response in [(0, dict(data=data)), (2, dict(data=data, errors=[{'message': 'private-error'}]))]:
            self.run_check(expected, self.prepare_gh({'graphql': response}), script, str(Path(__file__).parent))
            stats = json.loads(self.stdout)
            self.assertEqual(stats['graphql'], len(self.requests()))
            self.assertEqual(stats['graphql_objects'], stats['graphql'] * 2)
            self.assertEqual(stats['actual'], stats['phases']['preview']['logical'])
            self.assertGreater(stats['network_seconds'], 0)
            self.assertAlmostEqual(stats['total_seconds'], stats['local_seconds'] + stats['network_seconds'], places=5)
            if not expected:
                self.assertEqual(self.requests(), ['POST graphql'] * 8)

    def test_graphql_retry_stops_if_next_delay_would_exhaust_total_budget(self):
        script = self.root / 'read.py'
        script.write_text('''
import json, sys
sys.path.insert(0, sys.argv[1])
from issue_check import read_graphql, NetworkError
from delivery_stats import stats
try:
    read_graphql('query { viewer { login } }', {}, objects=1, timeout=0.75, page=True)
except NetworkError:
    print(json.dumps(stats.snapshot()))
    sys.exit(2)
''')
        self.run_check(2, self.prepare_gh({'graphql': 'eof'}), script, str(Path(__file__).parent), controlled_time=True)
        stats = json.loads(self.stdout)
        self.assertEqual(self.requests(), ['POST graphql', 'POST graphql'])
        self.assertEqual((stats['logical'], stats['graphql_objects'], stats['pages']), (1, 1, 1))
        self.assertEqual((stats['retries'], stats['actual'], stats['wait_seconds']), (1, 2, 0.25))

    def test_bare_eof_retries_and_exhaustion_is_unverified_even_with_explicit_wait(self):
        self.data[EXACT] = {'sequence': ['eof', 'eof', 'eof', runs(self.run_info)]}
        report = self.ci(2, '--wait')
        self.assertEqual((report['result'], report['retries'], report['elapsed_seconds']), ('unverified', 2, 0.75))
        self.assertEqual(self.requests().count('GET ' + EXACT), 3)

    def test_joint_report_stops_at_denial_without_echoing_private_data(self):
        target = ROOT + '/issues/320'
        self.data[target] = dict(number=320, comments=0, repository_url=f'https://api.github.com/repos/{REPO}',
                                 state='closed', state_reason='completed', sub_issues_summary=dict(total=0),
                                 body_html='<li><input type="checkbox" checked>private-title</li>')
        self.data[target + '/sub_issues?per_page=100'] = [[]]
        for failure in ('denied', 'limited', 'network'):
            self.data[JOBS] = failure
            self.run_check(2, self.prepare_gh(self.data), Path(__file__).with_name('delivery_check.py'),
                           '320', '325', '--phase', 'after', '--json', controlled_time=True)
            report = json.loads(self.stdout)
            self.assertEqual(report['result'], 'unverified')
            stats = report['stats']
            self.assertEqual(stats['actual'], len(self.requests()))
            self.assertEqual(self.requests()[-1], 'GET ' + JOBS)
            self.assertEqual(stats['retries'], 2 if failure == 'network' else 0)

    def test_batch_init_and_preview_json_hide_private_outputs(self):
        self.prepare_batch()
        self.init()
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan, '--json')
        self.assertEqual(self.check_stats('preview')['result'], 'passed')
        self.assertTrue(all(line.startswith('GET ') or line == 'POST graphql' for line in self.requests()))

    def apply(self, expected, writes):
        self.prepare_batch()
        self.init()
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan)
        approval = self.stdout.strip().split('计划摘要：')[-1]
        self.assertRegex(approval, r'^[0-9a-f]{64}$')
        self.data['writes'] = writes
        self.run_check(expected, self.prepare_gh(self.data), self.script, self.plan, '--apply', approval, '--json')
        self.assertNotIn(approval, self.stdout)
        return [line for line in self.requests() if not line.startswith('GET ') and line != 'POST graphql']

    def test_lost_write_responses_require_matching_readbacks_before_continuing(self):
        writes = self.apply(0, dict(comment='lost', checklist='lost', close='lost'))
        self.assertEqual(writes, ['POST comment', 'PATCH checklist', 'PATCH close'])
        report = self.check_stats('apply', 'readback', 'final')
        self.assertEqual(report['stats']['retries'], 0)
        self.assertEqual(report['recovered'], 3)
        log = self.requests()
        for write in writes:
            self.assertEqual(log[log.index(write) + 1], 'POST graphql')
        script = self.script.with_name('delivery_check.py')
        self.run_check(0, {'HOME': str(self.root), 'PATH': str(self.root)}, script,
                       '320', '325', '--phase', 'after', '--json')
        self.assertEqual(json.loads(self.stdout)['decision'], 'accepted_closed')

    def test_uncertain_checklist_stops_without_closing_and_leaves_private_hint(self):
        writes = self.apply(1, dict(comment='ok', checklist='not_applied', close='ok'))
        self.assertEqual(writes, ['POST comment', 'PATCH checklist'])
        report = self.check_stats('apply', 'readback')
        self.assertEqual(report['reason'], 'write_unverified')
        hint, = self.plan.parent.glob('delivery-pending-*.json')
        self.assertEqual(hint.stat().st_mode & 0o777, 0o600)
        pending = json.loads(hint.read_text())
        self.assertEqual((pending['number'], pending['step'], pending['confirmed']), (320, 'checklist', 1))
        self.assertNotIn('reviewer', hint.read_text())
        self.assertNotIn('实现工单', hint.read_text())

    def test_write_denial_is_not_a_lost_response(self):
        self.assertEqual(self.apply(1, dict(comment='denied')), ['POST comment'])
        self.assertEqual(self.requests()[-1], 'POST comment')
        self.assertEqual(self.check_stats('apply')['reason'], 'denied')


class RetryCITests(DeliveryBase):
    def setUp(self):
        super().setUp()
        self.batch_workspace()
        self.script = self.script.with_name('delivery_session.py')
        for name in ('delivery_session', 'delivery_retry', 'resource_worktrees', 'reg_push', 'task_ci', 'task_evidence'):
            source = Path(__file__).with_name(name + '.py')
            shutil.copy(source, self.script.parent)
        shutil.copy(Path(__file__).with_name('test_manifest.py'), self.script.parent)
        subprocess.run(['git', 'remote', 'add', 'origin', f'https://github.com/{REPO}'], cwd=self.root, check=True)
        git = self.root / 'git'
        git.unlink()
        git.symlink_to(shutil.which('git'))
        self.data[ROOT + '/contents/.github/workflows/ci.yml?ref=' + MERGE] = dict(
            path='.github/workflows/ci.yml', type='file', encoding='base64',
            content=base64.b64encode(self.workflow.read_bytes()).decode())
        self.data[ROOT].update(id=42, html_url=f'https://github.com/{REPO}', permissions=dict(push=True))
        self.data['user'] = dict(login='private-actor', id=19)
        self.pr['head'].update(ref='feature', repo=dict(full_name=REPO))
        self.run_info.update(head_repository=dict(full_name=REPO, id=42), workflow_id=32,
                             created_at=datetime.now(timezone.utc).strftime('%Y-%m-%dT%H:%M:%SZ'))
        self.run_info['repository']['id'] = 42
        self.first = dict(self.run_info, run_attempt=1, conclusion='cancelled')
        self.data[ROOT + '/actions/runs/81/attempts/1'] = self.first
        self.data['post'] = 'ok'
        self.data['after'] = runs(self.run_info)
        gh = self.root / 'gh'
        gh.write_text(gh.read_text().replace('options = []', '''
if args == ["api", "-X", "POST", "repos/example/project/actions/runs/81/rerun"]:
    record("POST", args[-1])
    log.flush()
    if data["post"] == "denied":
        sys.exit("gh: private-denial (HTTP 403)")
    if data["post"] == "interrupt":
        os.kill(os.getppid(), 9)
        sys.exit(0)
    if data["post"] == "hold":
        import time
        while not os.path.exists(os.path.join(folder, "release")):
            time.sleep(0.02)
    data[data["exact"]] = data["after"]
    save()
    if data["post"] == "lost":
        sys.exit("private-response: EOF")
    sys.exit(0)
options = []''', 1))
        self.branch = 'reg'
        self.data['exact'] = EXACT
        # 可变读走模拟服务，避免预生成的静态响应遮蔽写后状态。
        self.data[EXACT] = dict(sequence=[runs(self.first)])
        self.data[JOBS.replace('attempts/2', 'attempts/1')] = [
            dict(total_count=1, jobs=[dict(self.jobs[0], run_attempt=1, conclusion='cancelled')])]
        for status in ('in_progress', 'queued', 'pending', 'requested', 'waiting'):
            self.data[RUNS + '&status=' + status + '&per_page=100'] = runs()

    def retry(self, expected, *options):
        self.run_check(expected, self.prepare_gh(self.data), self.script, 'retry-ci', '--pr', '325',
                       '--branch', self.branch, '--merge-sha', MERGE, '--json', *options, controlled_time=True)
        report = json.loads(self.stdout)
        self.assertEqual(report['stats']['actual'], len(self.requests()))
        return report

    def test_cancelled_preview_never_sends_without_exclusive_authorization(self):
        preview = self.retry(1)
        self.assertEqual(preview['reason'], 'cancelled')
        self.assertIn('并发', preview['next_step'])
        self.assertRegex(preview['digest'], '^[0-9a-f]{64}$')
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))
        self.assertEqual(self.retry(1, '--apply', preview['digest'])['reason'], 'authorization')
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))

    def test_lost_receipt_tracks_same_run_after_delay_and_checks_all_jobs(self):
        self.data['post'] = 'lost'
        queued = dict(self.run_info, status='queued', conclusion=None)
        self.data['after'] = dict(sequence=[runs(self.first), runs(queued), runs(self.run_info)])
        approval = self.retry(1)['digest']
        result = self.retry(0, '--authorized-exclusive', '--apply', approval)
        self.assertEqual((result['original'], result['run_attempt'], result['conclusion']),
                         ('cancelled', 2, 'success'))
        self.assertEqual(result['stats']['wait_seconds'], 60)
        self.assertEqual(result['receipt'], 'unknown')
        log = self.requests()
        send = 'POST repos/example/project/actions/runs/81/rerun'
        self.assertEqual(log.count(send), 1)
        self.assertLess(log.index(send), log.index('GET ' + JOBS))
        self.assertEqual(log[-1], 'GET ' + EXACT)
        self.assertNotIn(approval, self.stdout)

    def main_run(self, conclusion):
        exact = self.task_push()
        task = self.root / '.github/workflows/task-ci.yml'
        task.parent.mkdir(parents=True)
        shutil.copy(Path(__file__).resolve().parents[1] / task.relative_to(self.root), task)
        self.first.update(path=self.run_info['path'], head_branch='main', conclusion=conclusion)
        self.data[ROOT + '/actions/runs/81/attempts/1'] = self.first
        self.data[exact] = dict(sequence=[runs(self.first)])
        self.data['exact'] = exact
        self.data.update({key.replace('ci.yml', 'task-ci.yml').replace('branch=reg', 'branch=main'): runs()
                          for key in self.data if '&status=' in key})
        self.branch = 'main'
        return exact

    def identity_only(self, ref='task/322'):
        exact = self.main_run('success')
        self.pr['head']['ref'] = ref
        step = self.jobs[0]['steps'][0]
        step['name'] = step['name'].replace('task/322', ref)
        self.data[ASSOCIATED] = [[self.pr]]
        names = [job['name'] for job in self.jobs] + [
            'Task affected', 'Python delivery shard (${{ matrix.executor }})', 'Task regression shard (${{ matrix.key }})']
        jobs = [dict(self.jobs[0], id=i, name=name, run_attempt=1, conclusion='skipped', steps=[],
                     url=f'https://api.github.com/repos/{REPO}/actions/jobs/{i}')
                for i, name in enumerate(names, 11)]
        steps = ('Set up job', 'Freeze candidate', 'run', 'scope-v1 ', 'Complete job')
        jobs[0].update(conclusion='success', steps=[
            dict(number=i, name=name, status='completed', conclusion='skipped' if i == 4 else 'success')
            for i, name in enumerate(steps, 1)])
        self.data[FIRST_JOBS] = [dict(total_count=len(jobs), jobs=jobs)]
        return exact

    def complete_identity_attempt(self, conclusion='success'):
        names = ['Task identity', 'Task security', 'Task delivery', 'Task regression', 'Task affected']
        names.extend(f'Python delivery shard ({index})' for index in range(12))
        names.extend(f'Task regression shard ({key})' for key in
                     ('quick', 'accept', 'traffic', *(f'{role}-{index}' for role in ('full', 'race') for index in range(5))))
        rows = [dict(self.jobs[0], id=i, name=name, run_attempt=2, conclusion='skipped' if name == 'Task affected' else conclusion,
                     steps=[], url=f'https://api.github.com/repos/{REPO}/actions/jobs/{i}')
                for i, name in enumerate(names, 101)]
        rows[0]['steps'] = [dict(name=f"task-v1 325 {self.pr['head']['ref']} {HEAD} {'c' * 40} {MERGE} 81 2",
                                 status='completed', conclusion='success')]
        self.jobs = rows
        self.data[JOBS] = [dict(total_count=len(rows), jobs=rows)]

    def test_identity_only_still_blocks_ci_and_lost_receipt_tracks_complete_second_attempt(self):
        self.identity_only()
        self.run_check(1, self.prepare_gh(self.data), self.script.with_name('delivery_check.py'),
                       '--ci-only', '--pr', '325', '--branch', 'main', '--json')
        self.assertEqual(json.loads(self.stdout)['jobs']['Task security'], 'skipped')
        preview = self.retry(1)
        self.assertEqual((preview['reason'], preview['run_attempt']), ('identity_only', 1))
        self.assertTrue(all(line.startswith('GET ') for line in self.requests()))
        self.assertFalse(list((self.root / '.git/relay-delivery').glob('ci-retry-*')))
        self.data['post'] = 'lost'
        pending = dict(self.run_info, status='in_progress', conclusion=None)
        self.data['after'] = dict(sequence=[runs(self.first), runs(pending), runs(self.run_info)])
        self.complete_identity_attempt()
        result = self.retry(0, '--authorized-exclusive', '--apply', preview['digest'])
        self.assertEqual((result['receipt'], result['original'], result['original_reason'], result['run_attempt']),
                         ('unknown', 'success', 'identity_only', 2))
        self.assertEqual(result['stats']['wait_seconds'], 60)
        self.assertEqual(result['jobs']['Task affected'], 'skipped')
        self.assertTrue(all(state == 'success' for key, state in result['jobs'].items() if key != 'Task affected'))
        log = self.requests()
        self.assertEqual([line for line in log if line.startswith('POST ')],
                         [f'POST repos/{REPO}/actions/runs/81/rerun'])
        self.assertEqual(log.count('GET ' + ASSOCIATED), 2)
        self.assertEqual(log.count('GET ' + FIRST_JOBS), 2)

    def test_identity_only_requires_explicit_skips_and_matching_freeze_steps(self):
        self.identity_only()
        initial = self.data[FIRST_JOBS][0]['jobs']
        freeze, security, *others = initial
        for reason, jobs in (
                ('incomplete', [freeze, *others]),
                ('incomplete', initial[:-1]),
                ('incomplete', initial[:-2] + initial[-1:]),
                ('incomplete', [freeze, dict(security, conclusion='success'), *others]),
                ('incomplete', [freeze, dict(security, conclusion='failure'), *others]),
                ('incomplete', [dict(freeze, conclusion='skipped'), security, *others]),
                ('skip_unverified', [dict(freeze, steps=[]), security, *others]),
                ('skip_unverified', [dict(freeze, url=''), security, *others]),
                ('skip_unverified', [dict(freeze, steps=self.jobs[0]['steps']), security, *others]),
                ('skip_unverified', [freeze, dict(security, steps=[dict(conclusion='failure')]), *others]),
                ('skip_unverified', [freeze, security, *others, dict(security, id=99, name='extra', conclusion='failure')]),
                ('unverified', [freeze, dict(security, run_attempt=2), *others])):
            with self.subTest(reason=reason):
                self.data[FIRST_JOBS] = [dict(total_count=len(jobs), jobs=jobs)]
                result = self.retry(2 if reason == 'unverified' else 1)
                self.assertEqual(result['reason'], reason)
                self.assertNotIn('digest', result)
                self.assertTrue(all(line.startswith('GET ') for line in self.requests()))

    def test_identity_only_requires_current_unique_direct_merge_and_trusted_workflow(self):
        exact = self.identity_only()
        workflow = f"repos/{REPO}/contents/{self.run_info['path']}?ref={MERGE}"
        changed = dict(self.data[workflow], content=base64.b64encode(b'other').decode())
        for endpoint, value, reason in (
                (ASSOCIATED, [[]], 'association'),
                (ASSOCIATED, [[self.pr], [dict(self.pr, number=326)]], 'association'),
                (ASSOCIATED, [[dict(self.pr, number=326)]], 'association'),
                (ASSOCIATED, [[dict(self.pr, head=dict(self.pr['head'], ref='reg'))]], 'association'),
                (ASSOCIATED, [[dict(self.pr, merge_commit_sha=HEAD)]], 'association'),
                (ASSOCIATED, [[dict(self.pr, merged_at=None)]], 'association'),
                (workflow, changed, 'skip_unverified'),
                (exact, runs(dict(self.first, event='merge_group')), 'unverified'),
                (exact, runs(dict(self.first, run_attempt=2)), 'incomplete')):
            with self.subTest(endpoint=endpoint, reason=reason):
                old = self.data[endpoint]
                self.data[endpoint] = value
                result = self.retry(2 if reason == 'unverified' else 1)
                self.assertEqual(result['reason'], reason)
                self.assertNotIn('digest', result)
                self.assertTrue(all(line.startswith('GET ') for line in self.requests()))
                self.data[endpoint] = old

    def test_identity_only_rechecks_before_writing(self):
        exact = self.identity_only()
        apply = ('--authorized-exclusive', '--apply', self.retry(1)['digest'])
        incomplete = [dict(total_count=0, jobs=[])]
        for endpoint, changed, reason in (
                (ASSOCIATED, [[]], 'association'),
                (FIRST_JOBS, incomplete, 'skip_unverified'),
                (ROOT, dict(self.data[ROOT], permissions=dict(push=False)), 'authorization'),
                (exact, runs(self.run_info), 'drift'),
                (exact.replace(f'head_sha={MERGE}', 'status=pending'), runs(self.first), 'concurrent')):
            with self.subTest(endpoint=endpoint):
                old = self.data[endpoint]
                self.data[endpoint] = dict(sequence=[runs(self.first) if endpoint == exact else old, changed])
                self.assertEqual(self.retry(1, *apply)['reason'], reason)
                self.assertTrue(all(line.startswith('GET ') for line in self.requests()))
                self.data[endpoint] = old

    def test_identity_only_interrupted_receipt_survives_restart_and_incomplete_second_attempt(self):
        exact = self.identity_only()
        self.data['post'] = 'interrupt'
        apply = ('--authorized-exclusive', '--apply', self.retry(1)['digest'])
        self.run_check(-9, self.prepare_gh(self.data), self.script, 'retry-ci', '--branch', 'main',
                       '--pr', '325', '--merge-sha', MERGE, *apply)
        self.assertEqual(sum(line.startswith('POST ') for line in self.requests()), 1)
        self.assertEqual(self.retry(1, *apply)['reason'], 'reserved')
        self.assertTrue(all(line.startswith('GET ') for line in self.requests()))
        self.complete_identity_attempt()
        for conclusion, state, reason in (('failure', 'success', 'exhausted'), ('success', 'skipped', 'incomplete'),
                                          ('success', 'success', 'verified')):
            self.data[exact] = runs(dict(self.run_info, conclusion=conclusion))
            self.jobs[1]['conclusion'] = state
            if reason == 'verified':
                for job in self.jobs:
                    job['conclusion'] = 'success'
                next(job for job in self.jobs if job['name'] == 'Task affected')['conclusion'] = 'skipped'
            report = self.retry(0 if reason == 'verified' else 1, *apply)
            self.assertEqual((report['reason'], report['original'], report['original_reason'], report['run_attempt']),
                             (reason, 'success', 'identity_only', 2))
            self.assertTrue(all(line.startswith('GET ') for line in self.requests()))

    def test_identity_only_second_attempt_requires_every_python_shard(self):
        exact = self.identity_only()
        self.data['post'] = 'interrupt'
        apply = ('--authorized-exclusive', '--apply', self.retry(1)['digest'])
        self.run_check(-9, self.prepare_gh(self.data), self.script, 'retry-ci', '--branch', 'main',
                       '--pr', '325', '--merge-sha', MERGE, *apply)
        self.complete_identity_attempt()
        for mutation in ('failure', 'skipped', 'in_progress', 'missing'):
            with self.subTest(mutation=mutation):
                rows = self.data[JOBS][0]['jobs']
                shard = next(row for row in rows if row['name'] == 'Python delivery shard (3)')
                if mutation == 'missing':
                    rows.remove(shard)
                    self.data[JOBS][0]['total_count'] -= 1
                else:
                    shard['conclusion'] = mutation
                    if mutation == 'in_progress':
                        shard['status'] = 'in_progress'
                        shard['conclusion'] = None
                self.data[exact] = runs(dict(self.run_info, conclusion='success'))
                self.assertEqual(self.retry(1, *apply)['reason'], 'incomplete')
                self.assertTrue(all(line.startswith('GET ') for line in self.requests()))
                if mutation == 'missing':
                    rows.append(shard)
                    self.data[JOBS][0]['total_count'] += 1
                else:
                    shard.update(status='completed', conclusion='success')

    def test_rerun_rejects_different_repository_id_without_local_reservation(self):
        exact = self.identity_only()
        self.complete_identity_attempt()
        self.data[exact] = runs(self.run_info)
        other = dict(full_name=REPO, id=43)
        self.first.update(repository=other, head_repository=other)
        self.assertEqual(self.retry(2)['reason'], 'unverified')
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))

    def test_green_retry_is_checked_without_any_local_reservation(self):
        exact = self.identity_only()
        self.complete_identity_attempt()
        self.data[exact] = runs(self.run_info)
        for prefix in ('Task regression shard (race-', 'Python delivery shard (', 'Task regression shard ('):
            with self.subTest(prefix=prefix):
                rows = [job for job in self.jobs if not job['name'].startswith(prefix)]
                self.data[JOBS] = [dict(total_count=len(rows), jobs=rows)]
                result = self.retry(1)
                self.assertEqual(result['reason'], 'incomplete')
                self.assertNotIn('digest', result)
                self.run_check(2, self.prepare_gh(self.data), self.script.with_name('delivery_check.py'),
                               '--ci-only', '--pr', '325', '--branch', 'main', '--json')
                self.assertIn('分片', json.loads(self.stdout)['reasons'][0])
                self.assertTrue(all(row.startswith('GET ') for row in self.requests()))

    def test_identity_only_linked_worktrees_share_lock_and_reservation(self):
        self.identity_only()
        self.complete_identity_attempt()
        apply = ('--authorized-exclusive', '--apply', self.retry(1)['digest'])
        other = self.root / 'linked'
        subprocess.run(['git', 'worktree', 'add', '-q', '--orphan', '-b', 'linked', other],
                       cwd=self.root, check=True)
        for folder in ('scripts', '.github'):
            shutil.copytree(self.root / folder, other / folder)
        self.data['post'] = 'hold'
        env = self.prepare_gh(self.data)
        args = ('retry-ci', '--pr', '325', '--branch', 'main', '--merge-sha', MERGE, '--json', *apply)
        script = other / 'scripts' / self.script.name
        with subprocess.Popen([sys.executable, '-I', '-B', self.script, *args], cwd=self.root, env=env,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as first:
            try:
                deadline = time.monotonic() + 10
                while not any(line.startswith('POST ') for line in self.requests()):
                    self.assertIsNone(first.poll())
                    self.assertLess(time.monotonic(), deadline)
                    time.sleep(0.02)
                second = subprocess.run([sys.executable, '-I', '-B', script, *args], cwd=other, env=env,
                                        capture_output=True, text=True, timeout=10)
                self.assertEqual(second.returncode, 1)
                self.assertEqual(json.loads(second.stdout)['reason'], 'concurrent')
            finally:
                (self.root / 'release').touch()
            report, _ = first.communicate(timeout=10)
            self.assertEqual(first.returncode, 0, report)
        # 另一棵树仍只看到首轮时，也必须识别原登记，不能再次发送。
        (self.root / 'fixtures.json').write_text(json.dumps(self.data))
        second = subprocess.run([sys.executable, '-I', '-B', script, *args], cwd=other, env=env,
                                capture_output=True, text=True, timeout=10)
        self.assertEqual(second.returncode, 1)
        self.assertEqual(json.loads(second.stdout)['reason'], 'reserved')
        self.assertEqual(sum(line.startswith('POST ') for line in self.requests()), 1)

    def test_hosted_runner_acquisition_failure_can_rerun_task_main(self):
        self.main_run('failure')
        check = f'repos/{REPO}/check-runs/17'
        job = dict(self.jobs[0], conclusion='failure', run_attempt=1, steps=[], runner_id=0, runner_name='',
                   check_run_url=f'https://api.github.com/{check}', labels=['ubuntu-24.04'])
        self.data[JOBS.replace('attempts/2', 'attempts/1')] = [dict(total_count=1, jobs=[job])]
        self.data[check] = dict(id=17, head_sha=MERGE, app=dict(slug='github-actions'), status='completed',
                                conclusion='failure', output=dict(annotations_count=1))
        self.data[check + '/annotations?per_page=100'] = [[dict(
            path='.github', annotation_level='failure',
            message='The job was not acquired by Runner of type hosted even after multiple attempts')]]
        approval = self.retry(1)
        self.assertEqual(approval['reason'], 'hosted_runner')
        result = self.retry(0, '--apply', approval['digest'], '--authorized-exclusive')
        self.assertEqual(result['original'], 'failure')
        self.assertEqual(result['jobs']['Task identity'], 'success')
        self.assertEqual(sum(line.startswith('POST') for line in self.requests()), 1)

    def test_delayed_effect_after_interruption_is_read_only_even_with_fresh_invocations(self):
        self.data['post'] = 'interrupt'
        apply = ('--apply', self.retry(1)['digest'], '--authorized-exclusive')
        self.run_check(-9, self.prepare_gh(self.data), self.script, 'retry-ci', '--branch', 'reg',
                       '--pr', '325', '--merge-sha', MERGE, *apply)
        self.assertTrue(self.requests()[-1].startswith('POST'))
        self.assertEqual(self.retry(1, *apply)['reason'], 'reserved')
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))
        self.assertEqual(self.retry(1, '--wait', '--timeout-minutes', '1')['reason'], 'timeout')
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))
        self.data[EXACT] = runs(self.run_info)
        self.assertEqual(self.retry(0)['original'], 'cancelled')
        self.assertIn('GET ' + ROOT + '/actions/runs/81/attempts/1', self.requests())
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))

    def test_queued_run_becoming_active_before_send_blocks_retry(self):
        apply = ('--apply', self.retry(1)['digest'], '--authorized-exclusive')
        active = dict(self.first, id=82, head_sha=HEAD, status='in_progress', conclusion=None)
        self.data[RUNS + '&status=in_progress&per_page=100'] = dict(sequence=[runs(), runs(active)])
        self.assertEqual(self.retry(1, *apply)['reason'], 'concurrent')
        requests = self.requests()
        self.assertTrue(all(row.startswith('GET ') for row in requests))
        self.assertIn('status=queued', requests[-2])
        self.assertIn('status=in_progress', requests[-1])

    def test_stale_attempt_or_authorization_change_while_planning_never_posts(self):
        apply = ('--apply', self.retry(1)['digest'], '--authorized-exclusive')
        for key, replacement in (
                (EXACT, dict(sequence=[runs(self.first), runs(dict(self.run_info, conclusion='failure'))])),
                ('user', dict(sequence=[self.data['user'], dict(id=23)])),
                (ROOT + '/pulls/325', dict(sequence=[self.pr, dict(self.pr, merge_commit_sha=HEAD)])),
                (RUNS + '&status=queued&per_page=100', runs(dict(self.run_info, id=82, head_sha=HEAD))),
                (EXACT, runs(dict(self.first, status='in_progress', conclusion=None))),
                (EXACT, runs(dict(self.first, run_attempt=2))),
                (EXACT, runs(dict(self.first, conclusion='failure'))),
                (EXACT, runs(dict(self.first, conclusion='timed_out'))),
                (EXACT, runs(dict(self.first, created_at='2020-01-01T00:00:00Z')))):
            with self.subTest(target=key):
                old = self.data[key]
                self.data[key] = replacement
                self.retry(1, *apply)
                self.assertTrue(all(row.startswith('GET ') for row in self.requests()))
                self.data[key] = old
        self.data[EXACT] = runs(self.run_info)
        self.retry(0, *apply)
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))

    def test_unknown_or_failed_step_on_cancelled_run_blocks_rerun(self):
        failed = dict(self.jobs[0], run_attempt=1, conclusion='failure',
                      steps=[dict(name='private-step', status='completed', conclusion='failure')])
        self.data[JOBS.replace('attempts/2', 'attempts/1')] = [dict(total_count=1, jobs=[failed])]
        for state in ('failure', 'cancelled'):
            self.first.update(conclusion=state)
            result = self.retry(1)
            self.assertNotIn('digest', result)
            self.assertIn('复现', result['next_step'])

    def test_skipped_jobs_and_mixed_attempts_cannot_confirm_rerun(self):
        self.jobs[0]['conclusion'] = 'skipped'
        apply = ('--apply', self.retry(1)['digest'], '--authorized-exclusive')
        self.assertEqual(self.retry(1, *apply)['reason'], 'incomplete')
        self.data[EXACT] = runs(self.run_info)
        self.jobs[0].update(run_attempt=1, conclusion='success')
        self.retry(2, *apply)
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))
        self.jobs[0]['run_attempt'] = 2
        self.run_info['conclusion'] = 'failure'
        self.assertEqual(self.retry(1, *apply)['reason'], 'exhausted')
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))

    def test_write_denied_does_not_retry_or_poll_and_reservation_survives(self):
        self.data['post'] = 'denied'
        apply = ('--apply', self.retry(1)['digest'], '--authorized-exclusive')
        self.assertEqual(self.retry(1, *apply)['reason'], 'denied')
        self.assertTrue(self.requests()[-1].startswith('POST'))
        self.assertEqual(self.retry(1, *apply)['reason'], 'reserved')
        self.assertTrue(all(row.startswith('GET ') for row in self.requests()))

    def test_mismatched_workflow_id_at_final_check_cannot_pass(self):
        changed = dict(self.run_info, workflow_id=77)
        self.data['after'] = dict(sequence=[runs(self.run_info), runs(changed)])
        self.retry(1, '--apply', self.retry(1)['digest'], '--authorized-exclusive')


if __name__ == '__main__':
    unittest.main()
