"""通过隔离 CLI 和模拟 gh 的请求序列核对交付传输统计与写后确认。"""

import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from gh_fixture import GitHubFixture
from test_delivery_check import ROOT, REPO, MERGE, HEAD, EXACT, JOBS, NAMES, SINCE_MERGE, runs


class DeliveryFixture(GitHubFixture):
    def setUp(self):
        super().setUp()
        self.pr = dict(number=325, base=dict(repo=dict(full_name=REPO), ref='reg'),
                       merged_at='2026-01-01T00:00:00Z', head=dict(sha=HEAD), body_html='<p>Refs #320</p>',
                       state='closed', merged=True, draft=False, merge_commit_sha=MERGE, commits=1)
        self.run_info = dict(id=81, run_attempt=2, repository=dict(full_name=REPO), event='push',
                             head_branch='reg', head_sha=MERGE, path='.github/workflows/ci.yml',
                             status='completed', conclusion='success')
        self.jobs = [dict(id=i, name=name, head_sha=MERGE, run_id=81, run_attempt=2,
                          head_branch='reg', status='completed', conclusion='success')
                     for i, name in enumerate(NAMES, 1)]
        self.data = {ROOT: {'full_name': REPO}, ROOT + '/pulls/325': self.pr,
                     ROOT + '/branches/reg': {'name': 'reg', 'commit': {'sha': MERGE}},
                     EXACT: runs(self.run_info), JOBS: [dict(total_count=4, jobs=self.jobs)]}

    def prepare_batch(self):
        scripts = self.root / 'scripts'
        scripts.mkdir()
        subprocess.run(['git', 'init', '-q'], cwd=self.root, check=True)
        for name in ('issue_check', 'delivery_stats', 'delivery_check', 'delivery_graph', 'delivery_batch'):
            shutil.copy(Path(__file__).with_name(name + '.py'), scripts)
        scanner = scripts / 'check-sensitive.sh'
        scanner.write_text(f'#!{sys.executable} -I\nimport sys\nassert sys.argv[1] == "snapshot"\nprint("private-scan")\n')
        scanner.chmod(0o700)
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.plan = Path(folder.name) / 'plan.json'
        self.script = scripts / 'delivery_batch.py'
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

    def init(self, *, timeout=10):
        self.run_check(0, self.prepare_gh(self.data), self.script, self.plan, '--init', '320', '325', '--json',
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


if __name__ == '__main__':
    unittest.main()
