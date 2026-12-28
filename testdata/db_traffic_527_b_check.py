"""仅离线验证 B，须已装配共享脚本、冻结夹具与产品 Git 对象。"""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from db_traffic_527_check import START, balance, iso, replay, report


class Adapter(unittest.TestCase):
    def test_proxy_offline(self):
        env = dict(os.environ, GOPROXY='off', GOSUMDB='off', GOWORK='off', GOTOOLCHAIN='local')
        with tempfile.TemporaryDirectory() as root:
            binary, cwd = replay.build(Path(root), env, {'arm': 'B'})
            result = subprocess.run([binary, '-test.run=^TestRouteBOffline$', '-test.v'],
                                    text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, cwd=cwd, env=env)
            failures = [line for line in result.stdout.splitlines() if 'db_traffic_527_b' in line and '.go:' in line]
            self.assertEqual(result.returncode, 0, failures)
            self.assertTrue('--- PASS: TestRouteBOffline ' in result.stdout)
            for case in ('backlog', 'labels', 'pages', 'budget', 'rejection', 'fault', 'resolution'):
                self.assertTrue(f'--- PASS: TestRouteBOffline/{case} ' in result.stdout, case)
            fixture = (cwd / 'db_traffic_527_test.go').read_text()
            self.assertIn('func TestRouteTrafficMySQL(t *testing.T) {\n\tvar r routeWindow', fixture)
            listing = subprocess.run([binary, '-test.list=^TestRouteTrafficMySQL$'], text=True,
                                     capture_output=True, cwd=cwd, env=env, check=True)
            self.assertEqual(listing.stdout.splitlines().count('TestRouteTrafficMySQL'), 1)

    def test_frozen_sources(self):
        identity = replay.identity('B')
        self.assertEqual(identity['base'], '1a157c8ac06f3a7e0d5a4d4bbdaf3e91e9204008')
        self.assertEqual(identity['workload'], '797e7c3ba9ef8197980bd0f90683d36a405969215bc8733c31a8f3eedb5c61d0')
        self.assertNotEqual(identity['adapter'], replay.identity('A')['adapter'])
        with tempfile.TemporaryDirectory() as root:
            source = replay.db.extract(Path(root), identity['base'], 'B')
            self.assertEqual(replay.db.workload_digest(source), identity['workload'])


def candidate(scene):
    r = report(scene)
    r.update(replay.identity('B'), arm='B')
    w = r['window']
    w['SetupReviews'] = [24, 24]
    w['DailyDue'] = [START + 8*3600000 + 1800000]*2  # 北京时间 16:00 起算
    w['RequestEvents'] = [[len(w['WarmTrace'])//2, (len(w['WarmTrace'])+w['Matched'])//2] for _ in range(2)]
    if scene == 'workspace':
        page = w['Page']
        page['Local'] = [
            dict(Node=node, Ready=10+i, Revision=10+i, Requests=0, Reviews=24*(1-i), Subscribed=True,
                 Independent=True, LiveRevision=0, PeriodRevision=0, Prices=i,
                 Authorized=page['Opened']-10, Cursor=7, Latest=7, Judged=24, InitialQuotes=4*i,
                 Rates=[dict(At=t, AsOf=t, RPM=0, TPM=0) for t in page['Beats'][i]],
                 Desktop=[dict(At=t, After=7, Cursor=7) for t in page['Quotes'][i]])
            for i, node in enumerate(('node-a', 'node-b'))]
    for key in ('Warmup', 'Work'):
        w[key]['RouteWrite'] = dict(w[key]['Workspace'])
    for item in w['Trace'] + w['WarmTrace']:
        item.update(SelectedAt=item['CheckAt'], RouteWriteNS=0, PrepareNS=500000, Prepares=1, Backups=0, BackupNS=0,
                    Position=item['Group'], Switched=item['Group'] > 1, FinalChecks=1, UnavailableCalls=0)
    periods = {}
    for row in w['Rounds']:
        key = row['Node'], row['Station']
        if not row['Emergency']:
            periods[key] = row['Started'] + 300000
        row.update(Reserved=dict(preset='', minutes=0, screen=0, formal=0, catalog=0) if row['Emergency']
                   else dict(preset='balanced', minutes=5, screen=40, formal=6, catalog=180),
                   EmergencyReserved=18 if row['Emergency'] else 0, RegularUntil=periods[key],
                   ScreenUsed=40, FormalUsed=6, CatalogUsed=54, EmergencyUsed=18 if row['Emergency'] else 0)
    n = w['Matched']//2
    for i, node in enumerate(w['Nodes']):
        scans = w['Scans'][i]
        turns = [r for r in w['Rounds'] if r['Node'] == i and r['Seq'] > 1]
        changed = len(turns)
        stopped = scene in ('quiet', 'workspace')
        deadlines = [r['Started'] for r in turns if not r['Emergency']]
        deadlines += [r['Next'] for r in w['Final'] if r['Node'] == i]
        completions = {r['Committed']+1 for r in turns}
        scans.extend(dict(At=t, Done=t+1) for t in completions)
        scans.sort(key=lambda row: row['At'])
        for row in scans:
            at = row['At']
            dirty = at in completions or any(r['Started'] == at and r['Emergency'] for r in turns)
            swept = stopped or dirty or at in deadlines
            row.update(Hourly=False, HourDue=0, Dirty=dirty, Failed=False, Swept=swept,
                       Next=0 if stopped else min(t for t in deadlines if t > at),
                       Pruned=[1, 2, 3, 4] if swept and not stopped else None)
        w['WaitNS'][i] = dict(main=[1]*(2*n), work=[1]*changed)
        stage = 'observe' if scene == 'fault' else 'publish'
        node['Rows'] = []
        for label, detail, kind, business, sql, affected in (
            ('request', 'accept', 'write', 'requests', n, n),
            ('route_record', 'finish', 'write', 'requests', n, n),
            ('request', '', 'control', 'transaction', n*2, 0),
            (stage, 'choice', 'write', 'proxy', changed, 2*changed),
            (stage, 'barrier', 'read', 'unattributed', changed, 0),
            (stage, '', 'control', 'transaction', 2*changed, 0),
        ):
            if sql:
                node['Rows'].append(dict(dict.fromkeys(replay.db.COUNTS, 0), Pool='main', Stage=label,
                                         Detail=detail, Business=business, Kind=kind, SQL=sql, Affected=affected,
                                         Sent=sql, Received=sql*2, Turns=sql))
    balance(w)
    return r


class Window(unittest.TestCase):
    def test_verify_all_scenes(self):
        for scene in replay.SECONDS:
            with self.subTest(scene=scene):
                r = candidate(scene)
                r['summary'] = replay.validate(r)
                r['checksum'] = replay.db.checksum(r)
                self.assertNotIn('RouteWrite', replay.verify(r)['p95_ms'])

    def test_no_switch_no_sql(self):
        r = candidate('idle')
        w = r['window']
        for row in w['Rounds'] + w['Final']:
            row.update(Endpoint=1, Selection=1)
        for i, node in enumerate(w['Nodes']):
            node['Rows'] = []
            w['WaitNS'][i] = {}
        balance(w)
        self.assertEqual(replay.validate(r)['sql'], 0)

    def test_setup_review_not_a_selection_gate(self):
        r = candidate('quiet')
        for counts in ([24, 0], [23, 25], [24, 24.0]):
            r['window']['SetupReviews'] = counts
            with self.subTest(counts=counts), self.assertRaisesRegex(ValueError, '评审'):
                replay.validate(r)

    def test_node_events(self):
        for scene in ('workspace', 'fault', 'relay'):
            r = candidate(scene)
            events = r['window']['RequestEvents']
            for phase in range(2):
                events[0][phase] += 1
                events[1][phase] -= 1
                with self.subTest(scene=scene, phase=phase), self.assertRaisesRegex(ValueError, '事件'):
                    replay.validate(r)
                events[0][phase] -= 1
                events[1][phase] += 1

    def test_zero_sql_requires_real_page_work(self):
        r = candidate('workspace')
        for node in r['window']['Nodes']:
            node['Rows'] = None
        r['window']['WaitNS'] = [{}, {}]
        self.assertEqual(replay.validate(r)['sql'], 0)
        for change in (
            lambda a, b: b.update(a),
            lambda a, b: a.update(Subscribed=False),
            lambda a, b: b.update(Authorized=START),
            lambda a, b: a.update(Authorized=0),
            lambda a, b: b.update(Cursor=0),
            lambda a, b: b.update(Ready=a['Ready']),
            lambda a, b: a.update(Requests=1),
            lambda a, b: b.update(Reviews=24),
            lambda a, b: a.update(Independent=False),
            lambda a, b: a.update(PeriodRevision=1),
            lambda a, b: b.update(LiveRevision=None),
            lambda a, b: b.update(Prices=False),
            lambda a, b: b.update(InitialQuotes=0),
            lambda a, b: b.update(Judged=0),
            lambda a, b: a['Rates'].pop(),
            lambda a, b: b['Rates'][1].update(At=b['Rates'][0]['At']),
            lambda a, b: b['Rates'][9].update(AsOf=START),
            lambda a, b: b['Rates'][7].update(RPM=False),
            lambda a, b: a['Rates'][8].update(TPM=1),
            lambda a, b: b['Desktop'].pop(0),
            lambda a, b: a['Desktop'][2].update(After=0),
            lambda a, b: b['Desktop'][2].update(Cursor=8),
            lambda a, b: a['Desktop'][1].update(At=START),
        ):
            r = candidate('workspace')
            change(*r['window']['Page']['Local'])
            with self.subTest(change=change), self.assertRaises(ValueError):
                replay.validate(r)

    def test_daily_schedule(self):
        for offset in (8*3600000, 8*3600000+1200000):
            # 北京跨日、同日撞上 00:30。只复核 B 边界，保留真实的下次到期值。
            w = candidate('idle')['window']
            w.update(WarmStart=iso(START+offset-120100), Start=iso(START+offset))
            with self.subTest(offset=offset), self.assertRaisesRegex(ValueError, '日统计'):
                replay.adapter('B').check(w)

    def test_position_and_terminal_rejection(self):
        for change in (dict(Position=1), dict(Switched=False), dict(UnavailableCalls=1)):
            r = candidate('fault')
            r['window']['Trace'][6].update(change)
            with self.subTest(change=change), self.assertRaisesRegex(ValueError, '选路'):
                replay.validate(r)

    def test_final_check_once_without_alert_sql(self):
        for trace, count in [('WarmTrace', 0), ('Trace', 2), ('Trace', True)]:
            r = candidate('fault')
            r['window'][trace][0]['FinalChecks'] = count
            with self.subTest(trace=trace, count=count), self.assertRaisesRegex(ValueError, '选路'):
                replay.validate(r)
        r = candidate('fault')
        w = r['window']
        rows = w['Nodes'][0]['Rows']
        rows.append(dict(rows[0], Stage='health', Detail='route_alert', Business='workspace'))
        balance(w)
        with self.assertRaisesRegex(ValueError, '业务 SQL'):
            replay.validate(r)

    def test_prepare_and_rebuild(self):
        r = candidate('relay')
        row = r['window']['Trace'][0]
        row.update(Prepares=2, Backups=1, BackupNS=250000)
        self.assertEqual(replay.validate(r)['p95_ms']['Route'], 2.5)
        for change in (dict(Prepares=1), dict(BackupNS=0), dict(PrepareNS=2000000),
                       dict(Backups=2, Prepares=3), dict(PrepareNS=0)):
            with self.subTest(change=change), self.assertRaises(ValueError):
                r['window']['Trace'][0] = dict(row, **change)
                replay.validate(r)

    def test_round_accounting(self):
        for scene, change in (
            ('idle', dict(CatalogUsed=180)), ('idle', dict(RegularUntil=START)),
            ('idle', dict(FormalUsed=5)), ('idle', dict(ScreenUsed=39)),
            ('idle', dict(EmergencyReserved=False)), ('idle', dict(EmergencyUsed=1)),
            ('fault', dict(EmergencyReserved=30)), ('fault', dict(EmergencyUsed=0)),
            ('fault', dict(CatalogUsed=72)), ('fault', dict(RegularUntil=START+302020)),
        ):
            r = candidate(scene)
            r['window']['Rounds'][1].update(change)
            with self.subTest(scene=scene, change=change), self.assertRaisesRegex(ValueError, '预算'):
                replay.validate(r)
        r = candidate('idle')
        r['window']['Rounds'][6]['Reserved']['catalog'] = 54
        with self.assertRaisesRegex(ValueError, '预算'):
            replay.validate(r)

    def test_scheduler_cleanup(self):
        for change in (dict(Pruned=[1, 2, 3, 3]), dict(Pruned=None), dict(Swept=False), dict(Failed=True)):
            r = candidate('idle')
            next(row for row in r['window']['Scans'][0] if row['Swept']).update(change)
            with self.subTest(change=change), self.assertRaises(ValueError):
                replay.validate(r)
        for change in (dict(Pruned=[1]), dict(Swept=False), dict(Next=START+125000)):
            r = candidate('quiet')
            r['window']['Scans'][1][-1].update(change)
            with self.subTest(change=change), self.assertRaises(ValueError):
                replay.validate(r)

    def test_idle_deadlines_and_completion_wakes(self):
        for mutation in ('missing', 'delayed', 'deadline'):
            r = candidate('idle')
            scans = r['window']['Scans'][0]
            row = next(s for s in scans if s['Dirty'])
            if mutation == 'missing':
                scans.remove(row)
            elif mutation == 'delayed':
                row.update(At=row['At']+1001, Done=row['Done']+1001)
            else:
                row['Next'] += 1
            with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                replay.validate(r)

    def test_bindings(self):
        for name in ('base', 'workload', 'adapter', 'instrument', 'fixture'):
            r = candidate('quiet')
            r[name] = '0'*len(r[name])
            with self.subTest(field=name), self.assertRaises(ValueError):
                replay.validate(r)

    def test_connection_sql_per_pool(self):
        r = candidate('quiet')
        w = r['window']
        rows = w['Nodes'][0]['Rows']
        for pool in ('main', 'ranking'):
            for detail, kind in (('', 'connect'), ('names', 'control'), ('target', 'read'), ('identity', 'read')):
                rows.append(dict(dict.fromkeys(replay.db.COUNTS, 0), Pool=pool, Stage='connection', Detail=detail,
                                 Business='connection', Kind=kind, Connect=int(not detail), SQL=int(bool(detail)),
                                 Sent=1, Received=2, Turns=1))
        w['After']['Connections'] = 2
        balance(w)
        self.assertEqual(replay.validate(r)['sql'], 6)
        for index, change in [(0, dict(Received=0)), (0, dict(Turns=0)), (2, dict(Detail='names')),
                              (3, dict(Pool='ranking')), (1, dict(BatchRows=1)),
                              (6, dict(Stage='other', Business='routing', Detail=''))]:
            old = rows[index]
            rows[index] = dict(old, **change)
            balance(w)
            with self.subTest(change=change), self.assertRaises(ValueError):
                replay.validate(r)
            rows[index] = old

    def test_mixed_finish_counts_once_as_route_history(self):
        r = candidate('fault')
        w = r['window']
        result = replay.validate(r)
        self.assertEqual(result['stages']['route_record']['SQL'], w['Matched'])
        self.assertEqual(result['foreground'], sum(row['Received'] for node in w['Nodes'] for row in node['Rows']
                                                   if row['Detail'] == 'finish' or row['Stage'] == 'observe'))
        for node in w['Nodes']:
            next(row for row in node['Rows'] if row['Detail'] == 'finish')['Stage'] = 'request'
        with self.assertRaises(ValueError):
            replay.validate(r)

    def test_connection_bytes_not_business(self):
        r = candidate('workspace')
        w = r['window']
        rows = w['Nodes'][0]['Rows']
        close = dict(dict.fromkeys(replay.db.COUNTS, 0), Pool='ranking', Stage='connection', Detail='',
                     Business='connection', Kind='close', Close=1, Quit=1, Sent=5)
        rows.append(close)
        balance(w)
        w['After']['Questions'] += 1
        self.assertEqual(replay.validate(r)['stages']['connection']['Sent'], 5)
        # 同样能与服务端配平，但不能把旧轮询或不完整的建连藏在连接字节里。
        read = dict(close, Kind='read', Detail='target', SQL=1, Quit=0, Close=0, Turns=1, Received=1)
        for mutation in (dict(close, Kind='ping'), read,
                         dict(read, Stage='workspace', Business='lease', Detail='')):
            rows[0] = mutation
            balance(w)
            w['After']['Questions'] += mutation['Quit']
            with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                replay.validate(r)

    def test_reject_balanced_counterexamples(self):
        for change in (
            lambda w: w['DailyDue'].pop(),
            lambda w: w['DailyDue'].__setitem__(0, 0),
            lambda w: w['WarmTrace'][0].update(Prepares=0),
            lambda w: w['Trace'][0].update(RouteWriteNS=False),
            lambda w: w['Trace'][0].update(SelectedAt=w['Trace'][0]['CheckAt']-.5),
            lambda w: w['Trace'][0].update(SelectedAt=w['Trace'][0]['BeganAt']),
            lambda w: w['Trace'][0].update(SelectedAt=w['Trace'][0]['SentAt']),
            lambda w: w['Nodes'][0]['Rows'][0].update(Affected=0),
            lambda w: w['Nodes'][0]['Rows'][1].update(Detail='accept'),
            lambda w: w['Nodes'][0]['Rows'][2].update(Stage='lease'),
            lambda w: w['Nodes'][0]['Rows'].pop(3),
            lambda w: w['WaitNS'][0]['main'].pop(),
            lambda w: w['WaitNS'][0]['main'].append(1),
            lambda w: w['WaitNS'][1].update(ranking=[1]),
            lambda w: w['WaitNS'][0].update(other=[1]),
            lambda w: w['Nodes'][0]['Rows'][0].update(BatchRows=2),
            lambda w: w['Scans'][1].clear(),
            lambda w: w['Scans'][0][0].update(At=START-1, Done=START+1),
            lambda w: w['Scans'][0].append(dict(w['Scans'][0][-1], At=START+600000, Done=START+600050)),
            lambda w: w['Scans'][0][0].update(Dirty=True),
            lambda w: w['Scans'][0].pop(1),
            lambda w: w['Scans'][0][2].update(Hourly=True),
            lambda w: w['Scans'][0][-1].update(Next=START+599000),
            lambda w: w['Scans'][0][1].update(Next=0),
            lambda w: w['Scans'][0][1].update(Swept=True, Pruned=[1, 2, 3, 4]),
        ):
            r = candidate('relay')
            change(r['window'])
            balance(r['window'])
            with self.subTest(change=change), self.assertRaises(ValueError):
                replay.validate(r)


if __name__ == '__main__':
    unittest.main()
