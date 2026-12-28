"""用四个主规模短窗做离线反例测试。只在内存改变副本，不改写证据。"""
from copy import deepcopy
import json
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'scripts'))
import db_traffic_routes as routes


class RouteTrafficTests(unittest.TestCase):
    def reject(self, scenario, edit):
        report = deepcopy(self.reports[scenario])
        edit(report['window'])
        # Recheck the evidence itself, not just the checksum or saved summary.
        with self.assertRaises(ValueError):
            routes.validate(report)

    def test_coordination(self):
        for change in (dict(status='not_required'), dict(parallel_verification=True)):
            report = deepcopy(self.reports['relay'])
            report['coordination'].update(change)
            with self.assertRaisesRegex(ValueError, '重型'):
                routes.validate(report)

    def test_accounting(self):
        self.reject('relay', lambda w: w['After'].update(Sent=w['After']['Sent'] + 1))
        self.reject('relay', lambda w: w['After'].update(Uptime=w['Before']['Uptime'] - 1))
        self.reject('relay', lambda w: w['Checks'].pop('Sent'))
        self.reject('relay', lambda w: w['Nodes'][0]['Total'].update(SQL=1))
        for change in (dict(Stage='unknown'), dict(Pool='ranking'), dict(Stage='other')):
            def change_candidate(w):
                next(row for row in w['Nodes'][0]['Rows'] if row['Stage'] == 'candidate'
                     and row['Detail'] == 'readEgress').update(change)
            self.reject('relay', change_candidate)

        def unclassified_proxy(w):
            next(row for row in w['Nodes'][0]['Rows'] if row['Stage'] == 'other').update(Business='proxy')
        self.reject('idle', unclassified_proxy)
        altered = deepcopy(self.reports['relay'])
        altered['checksum'] = '0' * 64
        with self.assertRaises(ValueError):
            routes.verify(altered)
        altered = deepcopy(self.reports['idle'])
        altered['summary']['R'] = 0
        with self.assertRaises(ValueError):
            routes.verify(altered)

    def test_route_reason(self):
        def omit_reason(w):
            next(row for row in w['Nodes'][0]['Rows'] if row['Detail'] == 'routeReason')['Stage'] = 'request'
        for scenario in ('relay', 'fault'):
            self.reject(scenario, omit_reason)

    def test_workload(self):
        for phase in ('Warmup', 'Work'):
            for field in ('Generated', 'GenerationErrors'):
                self.reject('idle', lambda w: w[phase].update({field: 1}))
        self.reject('relay', lambda w: w['Trace'].pop())
        self.reject('relay', lambda w: w['WarmTrace'][0].update(DelayMS=1000))
        self.reject('relay', lambda w: w['Trace'][0].update(Active=17))
        self.reject('relay', lambda w: w['Work'].update(Terminal=7))
        self.reject('relay', lambda w: w['Work'].update(BacklogAfter=1))
        self.reject('fault', lambda w: w['Trace'][0].update(Loopback=1))
        self.reject('fault', lambda w: w['Trace'][6].update(Outcome='error'))
        self.reject('fault', lambda w: w['Trace'][-1].update(Endpoint=0))

    def test_fault_phase_independent_of_history(self):
        w = self.reports['fault']['window']
        routes.check_work(dict(w['Warmup'], History=2), w['WarmTrace'], 'fault', 5, 2, warmup=True)
        routes.check_work(dict(w['Work'], History=0), w['Trace'], 'fault', 9, 0, warmup=False)

    def test_quiet_queue(self):
        # Keep the node totals and both server deltas consistent.
        for node in (0, 1):
            def omit_scan(w):
                rows = w['Nodes'][node]['Rows']
                row = next(r for r in rows if r['Stage'] == 'queue')
                rows.remove(row)
                for k in routes.db.COUNTS:
                    w['Nodes'][node]['Total'][k] -= row[k]
                for server, client in [('Questions', 'SQL'), ('Sent', 'Received'), ('Received', 'Sent')]:
                    w['After'][server] -= row[client]
            self.reject('quiet', omit_scan)

    def test_due_schedule(self):
        def bunch_at_end(w):
            started = int(routes.datetime.fromisoformat(w['Start']).timestamp() * 1000) + 11000
            for row in w['Rounds']:
                if row['Seq'] == 2:
                    row.update(Started=started, Committed=started + 100, Deadline=started + 240000)
            for state in w['Final']:
                state.update(Started=started, Completed=started + 100, Next=started + 300000)
        self.reject('idle', bunch_at_end)
        self.reject('idle', lambda w: w['Rounds'][-1].update(Due=w['Rounds'][-1]['Started'] + 1))
        self.reject('idle', lambda w: w['Rounds'][-1].update(Deadline=w['Rounds'][-1]['Started'] + 100))

    def test_rounds_and_deadlines(self):
        self.reject('idle', lambda w: w['Rounds'].pop())
        self.reject('idle', lambda w: w['Rounds'][-1].update(Headers=0))
        self.reject('idle', lambda w: w['Rounds'][-1].update(Complete=False))
        self.reject('idle', lambda w: w['Final'][0].update(Seq=1))
        self.reject('idle', lambda w: w['Initial'][0]['Budget'].update(screen=1))
        self.reject('idle', lambda w: w['Rounds'][-1].update(Committed=w['Rounds'][-1]['Started'] + 240001))
        self.assertEqual(routes.plan('idle', 'main', True)['Seconds'], 3600)
        plan = routes.plan('relay', 'main', True)
        self.assertEqual((plan['Warmup'], 2 * (plan['Seconds'] - 4)), (120, 1192))


    def test_long_schedule_arithmetic(self):
        # Synthetic timestamps exercise the verifier only. No report is created.
        p = routes.plan('idle', 'main', True)
        w = deepcopy(self.reports['idle']['window'])
        w['Seconds'] = p['Seconds']
        w['Rounds'] = []
        for first, last in zip(w['Initial'], w['Final']):
            for index in range(13):
                started = first['Started'] + index * 300000
                committed = first['Completed'] + index * 300000
                w['Rounds'].append(dict(Node=first['Node'], Station=first['Station'], Seq=index + 1,
                                        Due=started if index else 0, Deadline=started + 240000,
                                        Started=started, Committed=committed, Complete=True, Early=False,
                                        Emergency=False, Coverage=first['Coverage'], Headers=120, Catalogs=54))
            last.update(Seq=13, Started=started, Completed=committed, Next=started + 300000)
        self.assertEqual(routes.check_rounds(w, p), 96)
        w['Rounds'][3]['Started'] -= 1
        w['Rounds'][3]['Deadline'] -= 1
        with self.assertRaisesRegex(ValueError, '常规周期异常'):
            routes.check_rounds(w, p)
        w['Rounds'][3]['Started'] += 1
        w['Rounds'][3]['Deadline'] += 1
        w['Rounds'].pop()
        with self.assertRaisesRegex(ValueError, '缺少到期'):
            routes.check_rounds(w, p)


if __name__ == '__main__':
    RouteTrafficTests.reports = {}
    for path in sys.argv[1:]:
        source = json.loads(Path(path).read_text())
        routes.verify(source)
        if source['long'] or source['scale'] != 'main':
            sys.exit('需要主规模短窗报告')
        RouteTrafficTests.reports[source['scenario']] = source
    if set(RouteTrafficTests.reports) != set(routes.SCENARIOS):
        sys.exit('请传入 relay、idle、fault、quiet 报告')
    unittest.main(argv=sys.argv[:1])
