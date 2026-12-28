"""#527 跨窗规则的离线合成反例，不生成采样原件。"""
from datetime import datetime, timedelta, timezone
import json
from pathlib import Path
import subprocess
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'scripts'))
from db_traffic_527_compare import compare
from db_traffic_routes import runner


def verified(report):
    # 合成的是单窗复核接口的输出，不替代真实原件校验。
    if report['status'] != 'pass':
        raise ValueError('private-failure')
    return report['summary']


def sample(index, scene, arm, seconds, terminal, rounds):
    start = datetime(2026, 1, 1, tzinfo=timezone.utc) + timedelta(hours=2*index)
    a = arm == 'A'
    received = 11920 if a else 2384
    if scene == 'idle':
        received = (36000, 72000, 108000)[(index-6)//2] if a else 7200
        seconds += (index-6)//2 * .5 if a else 0
    trace = []
    for i in range(terminal):
        fault = scene == 'fault' and i < 8
        outcome = ('error' if i < 6 else 'disconnected') if fault else 'success'
        trace.append(dict(Node=i%2, Tick=i//2, Station=1, Group=2 if scene == 'fault' and i >= 6 else 1,
                          Calls=1, Loopback=int(not fault), Outcome=outcome, Proxy='private-choice'))
    probes = [dict(Node=i%2, Station=i//2%4+1, Seq=i//8+1, Headers=120, Catalogs=54,
                   Emergency=scene == 'fault' and i >= 8) for i in range(8+rounds)]
    work = dict(Relay=dict(Started=terminal), BacklogBefore=0, BacklogAtStop=1, BacklogAfter=0, DrainMS=10)
    window = dict(Go='go1.26', MySQL='8.4', Compression=[[False, True]]*2,
                  WarmStart=(start+timedelta(seconds=30)).isoformat(),
                  Start=(start+timedelta(seconds=150)).isoformat(), Seconds=seconds,
                  Plan=dict(Scenario=scene, Seconds=3600 if scene == 'idle' else seconds, Warmup=120), Work=work,
                  WarmTrace=[], Trace=trace, Rounds=probes, WaitNS=[dict(main=[100, 200]), {}],
                  Before=dict(Questions=0, Sent=0, Received=0),
                  After=dict(Questions=11, Sent=received+210, Received=110),
                  Checks=dict(SQL=1, Sent=10, Received=10, Quit=0))
    if scene == 'idle':
        # 首行是开窗前的参照，不能算作本窗清理；B 也有只唤醒而未扫描的一拍。
        window['Scans'] = [[dict(Hourly=True), dict(Hourly=True)] if a else [
            dict(Swept=True, Pruned=[1, 2, 3, 4]), dict(Swept=False, Pruned=None),
            *[dict(Swept=True, Pruned=[1, 2, 3, 4]) for _ in range(i+1)]] for i in range(2)]
    p95 = dict(Relay=10, StartWrite=2, Route=1, FinishWrite=3) if terminal else {}
    if terminal and a:
        p95['RouteWrite'] = 1
    pool = dict(R=received//2, T=received//2+100, SQL=5, Sent=50)
    summary = dict(R=received, T=received+200, foreground=0, sent=100, both=received+300, sql=10,
                   writes=4, affected=20, waits=1, terminal=terminal, rounds=rounds, p95_ms=p95,
                   outcomes=(dict(success=2, error=6, disconnected=2) if scene == 'fault'
                             else dict(success=terminal) if terminal else {}),
                   pools=[dict(main=pool, ranking=dict(R=0, T=0, SQL=0, Sent=0)) for _ in range(2)],
                   stages=dict(sample=dict(SQL=8, Sent=80, Received=received, Both=received+80),
                               other=dict(SQL=2, Sent=20, Received=200, Both=220),
                               unattributed=dict(SQL=0, Sent=0, Received=0, Both=0)))
    return dict(arm=arm, scenario=scene, status='pass', scale='main', long=scene != 'fault',
                contract='527-v1', run_id=f'{index:032x}', checksum=f'{index:064x}',
                started_at=start.isoformat(), ended_at=(start+timedelta(seconds=seconds+160)).isoformat(),
                base=arm.lower()*40, fixture='d'*64, instrument='e'*64, mysql_storage='tmpfs',
                adapter=arm.lower()*64, workload='1'*64, window=window, summary=summary)


class ComparisonTests(unittest.TestCase):
    def setUp(self):
        head = runner.evidence.resolve('HEAD')
        tree = runner.evidence.resolve(head, 'tree')
        self.batch = []
        for scene, seconds, terminal, rounds in [('relay', 600, 1192, 16), ('idle', 3600, 0, 96),
                                                ('quiet', 125, 0, 0), ('workspace', 125, 0, 0),
                                                ('fault', 9, 10, 2)]:
            for arm in 'ABBAAB' if scene in ('relay', 'idle') else 'AB':
                row = sample(len(self.batch), scene, arm, seconds, terminal, rounds)
                self.batch.append(dict(row, head=head, tree=tree))

    def test_sum_then_normalize_each_scene(self):
        result = compare(self.batch[::-1], verified)
        scenes = result['scenarios']
        self.assertNotIn('private-choice', json.dumps(result, allow_nan=False))
        relay, idle = scenes['relay'], scenes['idle']
        self.assertEqual(relay['A']['terminal'], 3576)
        self.assertEqual(relay['A']['normalized']['R'], 10000)
        self.assertAlmostEqual(relay['change']['R']['reduction'], .8)
        self.assertEqual(idle['A']['rounds'], 288)
        self.assertEqual(idle['A']['seconds'], 10801.5)
        self.assertAlmostEqual(idle['A']['normalized']['R'], 216000*3600/10801.5)
        self.assertEqual(idle['B']['normalized']['T'], 7400)
        self.assertEqual([p['order'] for p in relay['pairs']], ['AB', 'BA', 'AB'])
        for scene in ('relay', 'idle'):
            self.assertEqual(scenes[scene]['verdict'], '达标')
        for scene in ('quiet', 'workspace', 'fault'):
            self.assertEqual(scenes[scene]['verdict'], '独立对照')
        self.assertEqual(scenes['fault']['A']['terminal'], 10)

    def test_cleanup_is_not_an_equivalent_hourly_task(self):
        idle = compare(self.batch, verified)['scenarios']['idle']
        for pair in idle['pairs']:
            self.assertEqual(pair['A']['cleanup'], dict(hourly_sql_scans=[1, 1]))
            self.assertEqual(pair['B']['cleanup'], dict(traffic_sweeps=[1, 2], station_prunes=[4, 8]))
        self.assertIn('非等价', idle['difference'])

    def test_require_independent_complete_ordered_windows(self):
        rows = self.batch
        for bad in (rows[:-1], rows+[rows[0]], rows[:3]+rows[4:],
                    [dict(r, scenario='quiet') if i == 14 else r for i, r in enumerate(rows)]):
            with self.assertRaises(ValueError):
                compare(bad, verified)
        for key, value in [('run_id', rows[12]['run_id']), ('checksum', rows[3]['checksum']),
                           ('started_at', rows[0]['started_at']), ('ended_at', rows[1]['started_at']),
                           ('ended_at', rows[3]['ended_at']), ('long', False), ('arm', 'A'),
                           ('scale', 'single'), ('status', 'fail')]:
            with self.subTest(key=key), self.assertRaises(ValueError):
                compare([rows[0], dict(rows[1], **{key: value}), *rows[2:]], verified)
        # AB, AB, AB 不是规定的三对，不能按臂分桶后重新配对。
        rows[2]['arm'], rows[3]['arm'] = 'A', 'B'
        rows[2]['base'], rows[3]['base'] = rows[3]['base'], rows[2]['base']
        rows[2]['adapter'], rows[3]['adapter'] = rows[3]['adapter'], rows[2]['adapter']
        with self.assertRaises(ValueError):
            compare(rows, verified)

    def test_consistently_wrong_revision_across_all_windows(self):
        for key in ('head', 'tree'):
            with self.subTest(key=key), self.assertRaises(ValueError):
                compare([dict(r, **{key: '0'*40}) for r in self.batch], verified)

    def test_frozen_inputs_and_load_match_across_all_pairs(self):
        rows = self.batch
        for key in ('contract', 'base', 'head', 'tree', 'fixture', 'instrument', 'workload', 'adapter', 'mysql_storage'):
            with self.subTest(key=key), self.assertRaises(ValueError):
                compare([*rows[:-1], dict(rows[-1], **{key: '0'*len(rows[-1][key])})], verified)
        with self.assertRaises(ValueError):
            compare([dict(r, base='a'*40) for r in rows], verified)
        w = rows[4]['window']
        for record, key in [(w, 'Go'), (w, 'MySQL'), (w, 'Compression'), (w['Plan'], 'Warmup'),
                            (w['Trace'][1], 'Calls'), (w['Trace'][-1], 'Outcome'),
                            (w['Rounds'][-1], 'Catalogs')]:
            old, record[key] = record[key], 0
            with self.subTest(key=key), self.assertRaises(ValueError):
                compare(rows, verified)
            record[key] = old
        w['Trace'][0]['Proxy'] = 'other-winner'
        w['Rounds'].reverse()
        self.assertEqual(compare(rows, verified)['scenarios']['relay']['verdict'], '达标')

    def test_review_p95_per_pair_only_above_ten_percent(self):
        self.batch[1]['summary']['p95_ms']['Relay'] = 11
        self.batch[2]['summary']['p95_ms']['Route'] = 1.100001
        self.batch[5]['summary']['p95_ms']['Route'] = .5
        relay = compare(self.batch, verified)['scenarios']['relay']
        self.assertEqual(relay['verdict'], '待复查')
        self.assertEqual(relay['review'], ['P95'])
        first, second, last = relay['pairs']
        self.assertEqual(first['p95_review'], [])
        self.assertEqual(second['p95_review'], ['Route'])
        self.assertAlmostEqual(second['p95_increase']['Route'], .100001)
        self.assertEqual(last['A']['p95_ms']['RouteWrite'], 1)
        self.assertNotIn('RouteWrite', last['p95_increase'])
        del self.batch[1]['summary']['p95_ms']['FinishWrite']
        with self.assertRaises(ValueError):
            compare(self.batch, verified)

    def test_strict_t_and_zero_baseline_are_not_improvements(self):
        for r in self.batch[:6]:
            r['summary']['T'] = 12120
        relay = compare(self.batch, verified)['scenarios']['relay']
        self.assertEqual(relay['verdict'], '未达标')
        self.assertEqual(relay['change']['T']['delta'], 0)
        self.assertFalse(relay['change']['T']['met'])
        for r in self.batch[:6]:
            r['summary']['R'] = 0
        relay = compare(self.batch, verified)['scenarios']['relay']
        self.assertNotIn('reduction', relay['change']['R'])
        self.assertEqual(relay['verdict'], '不可判定')
        self.batch[12]['summary']['R'] = 0
        quiet = compare(self.batch, verified)['scenarios']['quiet']
        self.assertEqual(quiet['change']['R'], {'delta': 2384*3600/125})

    def test_do_not_hide_pair_that_flips_the_result(self):
        self.batch[1]['summary']['R'] += 1
        self.batch[2]['summary']['R'] -= 2
        relay = compare(self.batch, verified)['scenarios']['relay']
        self.assertTrue(relay['change']['R']['met'])
        self.assertFalse(relay['pairs'][0]['change']['R']['met'])
        self.assertEqual(relay['review'], ['R 波动需加测'])
        self.assertEqual(relay['verdict'], '待复查')

    def test_keep_costs_and_reconciliation_separate(self):
        item = self.batch[0]['summary']['stages']
        item['other'], item['unattributed'] = item['unattributed'], item['other']
        scenes = compare(self.batch, verified)['scenarios']
        relay, fault = scenes['relay'], scenes['fault']
        self.assertNotEqual(relay['verdict'], '达标')
        self.assertEqual(relay['A']['stages']['unattributed']['Both'], 220)
        a = scenes['idle']['A']
        self.assertEqual(a['pools'][1]['main']['R'], 108000)
        self.assertEqual(a['stages']['sample']['SQL'], 24)
        self.assertEqual(a['per_round']['sample']['Received'], 750)
        self.assertEqual(a['server']['Sent'], 216630)
        self.assertEqual(a['checks']['Received'], 30)
        self.assertEqual((a['waits'], a['writes'], a['affected']), (3, 12, 60))
        self.assertEqual(a['wait_ns']['main']['sum'], 900)
        self.assertEqual(a['wait_ns']['main']['p95'], 200)
        self.assertEqual(fault['A']['outcomes']['disconnected'], 2)
        self.assertEqual(fault['A']['attempts'], 10)
        self.assertEqual(fault['A']['delivered'], 2)
        self.assertEqual((fault['A']['lost'], fault['A']['retries']), (0, 0))
        self.assertEqual(a['sql'] + a['app_quit'] + a['checks']['SQL'] + a['checks']['Quit'],
                         a['server']['Questions'])
        self.assertEqual(fault['pairs'][0]['B']['backlog']['BacklogAtStop'], 1)
        self.assertEqual(fault['pairs'][0]['B']['backlog']['DrainMS'], 10)

    def test_do_not_print_private_inputs_on_failure(self):
        entry = Path(__file__).resolve().parents[1] / 'scripts' / 'db_traffic_527_compare.py'
        run = subprocess.run([sys.executable, '-I', '-B', entry, *(['private-path.json']*18)],
                             cwd=entry.parents[1], capture_output=True, text=True)
        self.assertNotEqual(run.returncode, 0)
        self.assertEqual(run.stdout, '')
        self.assertNotIn('private-path', run.stderr)
        self.assertIn('不可判定', run.stderr)
        self.batch[8]['status'] = 'fail'
        with self.assertRaisesRegex(ValueError, '第 9 个') as exc:
            compare(self.batch, verified)
        self.assertNotIn('private-failure', str(exc.exception))


if __name__ == '__main__':
    unittest.main()
