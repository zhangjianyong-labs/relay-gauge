"""仅离线验证 B，须已装配共享脚本、冻结夹具与产品 Git 对象。"""
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parent))
from db_traffic_527_check import balance, replay, report


class Adapter(unittest.TestCase):
    def test_proxy_offline(self):
        env = dict(os.environ, GOPROXY='off', GOSUMDB='off', GOWORK='off', GOTOOLCHAIN='local')
        with tempfile.TemporaryDirectory() as root:
            binary, cwd = replay.build(Path(root), env, {'arm': 'B'})
            result = subprocess.check_output([binary, '-test.run=^TestRouteBOffline$', '-test.v'],
                                             text=True, stderr=subprocess.STDOUT, cwd=cwd, env=env)
            self.assertIn('--- PASS: TestRouteBOffline ', result)

    def test_frozen_sources(self):
        identity = replay.identity('B')
        self.assertEqual(len(identity['base']), 40)
        self.assertNotEqual(identity['adapter'], replay.identity('A')['adapter'])
        with tempfile.TemporaryDirectory() as root:
            source = replay.db.extract(Path(root), identity['base'], 'B')
            self.assertEqual(replay.db.workload_digest(source), identity['workload'])


def candidate(scene):
    r = report(scene)
    r.update(replay.identity('B'), arm='B')
    w = r['window']
    for key in ('Warmup', 'Work'):
        w[key]['RouteWrite'] = dict(w[key]['Workspace'])
    for item in w['Trace'] + w['WarmTrace']:
        item.update(SelectedAt=item['CheckAt'], RouteWriteNS=0, PrepareNS=500000, Prepares=1, Backups=0, BackupNS=0)
    n = w['Matched']//2
    for i, node in enumerate(w['Nodes']):
        scans = w['Scans'][i]
        for row in scans:
            row.update(Hourly=False, HourDue=0, Next=0, Pruned=0)
        for turn in w['Rounds']:
            if turn['Node'] != i or turn['Seq'] == 1:
                continue
            wake = next(row for row in scans if row['At'] == turn['Started'])
            wake.update(Pruned=4, Next=turn['Started']+300000)
        changed = sum(row['Pruned'] > 0 for row in scans)
        w['WaitNS'][i] = dict(main=[1]*(2*n), work=[1]*changed)
        stage = 'observe' if scene == 'fault' else 'publish'
        node['Rows'] = []
        for label, detail, kind, business, sql, affected in (
            ('request', 'accept', 'write', 'requests', n, n),
            ('request', 'finish', 'write', 'requests', n, n),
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
        for node in w['Nodes']:
            node['Rows'] = []
        balance(w)
        self.assertEqual(replay.validate(r)['sql'], 0)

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

    def test_bindings(self):
        for name in ('base', 'workload', 'adapter', 'instrument', 'fixture'):
            r = candidate('quiet')
            r[name] = '0'*len(r[name])
            with self.subTest(field=name), self.assertRaises(ValueError):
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
        for mutation in (dict(Kind='ping'), dict(Kind='read', Detail='target', SQL=1, Quit=0),
                         dict(Stage='workspace', Business='lease', Kind='read', SQL=1, Quit=0)):
            rows[0] = dict(close, **mutation)
            with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                replay.validate(r)

    def test_reject_balanced_counterexamples(self):
        for change in (
            lambda w: w['WarmTrace'][0].update(Prepares=0),
            lambda w: w['Trace'][0].update(SelectedAt=w['Trace'][0]['BeganAt']),
            lambda w: w['Trace'][0].update(SelectedAt=w['Trace'][0]['SentAt']),
            lambda w: w['Nodes'][0]['Rows'][0].update(Affected=0),
            lambda w: w['Nodes'][0]['Rows'][1].update(Detail='accept'),
            lambda w: w['Nodes'][0]['Rows'][2].update(Stage='lease'),
            lambda w: w['Nodes'][0]['Rows'].pop(3),
            lambda w: w['WaitNS'][0]['main'].pop(),
            lambda w: w['Scans'][1].clear(),
            lambda w: w['Scans'][0].pop(1),
            lambda w: w['Scans'][0][2].update(Hourly=True),
            lambda w: next(row for row in w['Scans'][0] if row['Pruned']).update(Pruned=0),
        ):
            r = candidate('relay')
            change(r['window'])
            balance(r['window'])
            with self.subTest(change=change), self.assertRaises(ValueError):
                replay.validate(r)


if __name__ == '__main__':
    unittest.main()
