"""#527 只在内存构造证据；不启用实例或回放。"""
from datetime import datetime, timezone
import json
from pathlib import Path
import sys
import unittest

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'scripts'))
import db_traffic_527 as replay


START = 1800000000000


def iso(ms):
    return datetime.fromtimestamp(ms / 1000, timezone.utc).isoformat()


def relay_trace():
    return [dict(Tick=i//2, Node=i%2, DelayMS=0, Active=1, Calls=1, Loopback=1, Outcome='success',
                 Station=1, Group=1, Endpoint=1, Proxy='', Selection=1, BeganAt=START+i//2*1000,
                 CheckAt=START+i//2*1000+3, SentAt=START+i//2*1000+4, RelayNS=10000000+i, StartWriteNS=1000000, LookupNS=2000000,
                 BeforeSendNS=500000, FinishWriteNS=2000000, RouteWriteNS=500000) for i in range(1192)]


def window(scene='relay'):
    seconds = replay.plan(scene)['Seconds']
    w = dict(AdvancedAt=0, WarmStart=iso(START-120100), Start=iso(START), WarmSeconds=120.02, Seconds=seconds+.03,
             TailMS=30, Initial=[], Final=[], Rounds=[], WarmTrace=[], Trace=[], Plan=replay.plan(scene))
    if scene in ('relay', 'fault'):
        w['Trace'] = relay_trace()
        for row in w['Trace'][:232]:
            w['WarmTrace'].append(dict(row, **{k: row[k]-120100 for k in ('BeganAt','CheckAt','SentAt')}))
        if scene == 'fault':
            w['Trace'] = w['Trace'][:10]
            for i, row in enumerate(w['Trace']):
                for key in ('BeganAt', 'CheckAt', 'SentAt'):
                    row[key] += row['Node']*250
                row.update(Outcome='error' if i < 6 else 'disconnected' if i < 8 else 'success',
                           Group=1 if i < 6 else 2, Loopback=int(i >= 8))
    for node in range(2):
        for station in range(1, 5):
            base = START-(137100 if seconds == 125 else 128100)+((station-1)*2+node)*1000
            emergency = scene == 'fault' and station == 1
            for n in range(1+seconds//300+emergency):
                at = base+n*300000
                if n and emergency:
                    at = START+2020+node*250
                state = dict(Node=node, Station=station, Seq=n+1, Started=at, Completed=at+300, Selection=n+1,
                             Endpoint=1+n%2, Proxy='', Coverage=dict(candidates=402, screened=40, compared=6,
                             requests=54, required=3, common=3))
                w['Rounds'].append(dict(state, Committed=at+305, Due=at if n else 0, Deadline=at+240000,
                                        Headers=120, Catalogs=54, Emergency=False, Complete=True, Early=False, Published=True))
                snap = dict(state, Budget=dict(preset='balanced', minutes=5, screen=40, formal=6, catalog=180),
                            Chosen=True, Blocked=False, Eligible=6, Size=10000, Mode='auto', Status='waiting', Next=at+300000)
                if n and emergency:
                    w['Rounds'][-1].update(Headers=0, Catalogs=18, Emergency=True, Coverage=dict(
                        state['Coverage'], candidates=0, screened=0, compared=2, requests=18))
                    snap['Next'] = base+300000
                if not n:
                    w['Initial'].append(snap.copy())
                if station == 1:
                    for row in w['Trace'][node::2]:
                        if row['SentAt'] >= at+305:
                            row.update(Selection=n+1, Endpoint=1+n%2)
            if seconds == 125:
                snap.update(Mode='direct', Status='cancelled')
            w['Final'].append(snap)
    return w


def report(scene):
    w = window(scene)
    p = w['Plan']
    count = len(w['Trace'])
    w.update(Matched=count, StoppedAt=0, Page=None, Locks=[0, 1], Busy=[0, 0], Timeout=[8000, 8000],
             MainReady=[True]*2, RankingReady=[True]*2, Compression=[[False, True]]*2,
             Go='go-test', MySQL='test', WaitNS=[{'work':[1]}]*2, Scans=[], Nodes=[])
    if scene in ('quiet', 'workspace'):
        w['StoppedAt'] = START-128200
    if scene == 'workspace':
        opened = START-128100

        def both(period):
            return [list(range(opened+period, START+125000, period)) for _ in range(2)]
        w['Page'] = dict(Opened=opened, Closed=START+125050, Changes=both(30000),
                         Beats=both(15000), Quotes=both(60000), Unchanged=[True, True])
    for key, trace in [('Warmup', w['WarmTrace']), ('Work', w['Trace'])]:
        n = len(trace)
        work = dict(History=232 if count and key=='Work' else 0, Terminal=n, TerminalErrors=0, Queued=0,
                    Matched=0, BillingCalls=0, BacklogBefore=0, BacklogAfter=0, BacklogAtStop=0,
                    DrainMS=0, Drained=True, Due=0, Generated=0, GenerationErrors=0, WatchMS=0)
        for op, ms in dict(Relay=10.001132 if n == 1192 else 10.00022, StartWrite=1, FinishWrite=2,
                           RouteWrite=.5, Workspace=0, Subscriptions=0).items():
            work[op] = dict(Started=n if ms else 0, Completed=n if ms else 0, Errors=0, P95MS=ms if n else 0)
        if n == 10:
            work['TerminalErrors'] = 8
            work['Relay'].update(Completed=2, Errors=8, P95MS=10.000009)
        w[key] = work
    zero = dict.fromkeys(replay.db.COUNTS, 0)
    w['Checks'] = dict(zero, SQL=1, Sent=1, Received=1)
    w['Before'] = dict(Questions=0, Received=0, Sent=0, Connections=0, Flush=0, Uptime=0)
    w['After'] = dict(w['Before'], Questions=1, Sent=1, Received=1, Uptime=p['Seconds'])
    for node in range(2):
        due = [r['Started'] for r in w['Rounds'] if r['Node']==node and r['Seq']>1]
        scans = []
        at, hour = START-8000, START+3400000
        while at < START+1000*p['Seconds']:
            nxt = min([at+30000]+[t for t in due if t>at])
            scans.append(dict(At=at, Done=at+1, Next=nxt, Hourly=at>=hour, HourDue=hour, Dirty=False))
            if at>=hour:
                hour=at+3600000
            at=nxt
        w['Scans'].append(scans)
        rows = []
        hourly = int(scene=='idle')
        n = count//2
        for stage, detail, sql in [
            ('sample','',(90 if scene == 'fault' else 750)*len(due)), ('publish','writeEgress',len(due)),
            ('maintenance','hourly',hourly), ('maintenance','readEgress',hourly*4),
            ('queue','',len(scans)-1-hourly), ('candidate','readEgress',4*n), ('before_send','readEgress',n),
            ('observe','readEgress',n-int(scene == 'fault')), ('health','',n), ('route_record','routeSnapshot',4*n),
            ('route_record','routeReason',n), ('peer','',p['Seconds']//5), ('subscription','',p['Seconds']//30),
            ('workspace', '', 8 if scene == 'workspace' else 0), ('page_route', '', 24 if scene == 'workspace' else 0),
            ('lease','',p['Seconds']//30), ('other','',p['Seconds']//30),
        ]:
            if sql:
                rows.append(dict(zero, Pool='ranking' if stage=='other' else 'main', Stage=stage, Detail=detail,
                                 Kind='write' if stage=='publish' else 'read', Business='test', SQL=sql,
                                 Sent=sql, Received=sql*2))
        w['Nodes'].append(dict(Rows=rows, Total={k: sum(r[k] for r in rows) for k in zero}))
    balance(w)
    head = replay.runner.evidence.resolve('HEAD')
    tree = replay.runner.evidence.resolve(head, 'tree')
    return dict(replay.identity('A'), scenario=scene, scale='main', long=p['Long'], arm='A', window=w, head=head,
                commit=head, tree=tree, worktree='clean', formal=True, calibrated=True, run_id='a'*32,
                gomaxprocs=2, mysql_storage='tmpfs', mysql_identity='pass', mysql_inventory='pass', cleanup='pass',
                status='pass', started_at=iso(START-200000), ended_at=iso(START+1000*p['Seconds']+1000),
                mode='db-traffic', seconds=p['Seconds']+201, process_cleanup='pass',
                timing=dict(wait_seconds=1, execution_seconds=p['Seconds']+200, target_seconds=None, delta_seconds=None),
                coordination=dict(status='acquired', heavy=True, experiments=['db-traffic'], wait_seconds=1, cpu_pressure_us=None,
                                  parallel_verification=False, previous_cleanup_unverified=False),
                checkpoints=[dict(commit=head, tree=tree, worktree='clean', policy='enforce', point=k) for k in
                             ['before_selection', 'after_acquire', 'mysql_lifecycle', 'mysql_startup',
                              'mysql_cleanup', 'final']])


def balance(w):
    for node in w['Nodes']:
        node['Total'] = {k: sum(r[k] for r in node['Rows']) for k in replay.db.COUNTS}
    for name, key in [('Questions','SQL'), ('Sent','Received'), ('Received','Sent')]:
        w['After'][name] = w['Checks'][key]+sum(node['Total'][key] for node in w['Nodes'])


class Evidence(unittest.TestCase):
    def test_route_p95_is_per_request_and_not_history_write(self):
        trace = relay_trace()
        p95 = replay.latency(trace, 'A')
        self.assertEqual(p95, dict(Relay=10.001132, StartWrite=1, Route=2.5, FinishWrite=2, RouteWrite=.5))
        trace[0]['BeforeSendNS'] = 0
        with self.assertRaises(ValueError):
            replay.latency(trace, 'A')

    def test_actual_publications_and_common_epoch(self):
        self.assertEqual(replay.timeline(window('idle')), 96)
        self.assertEqual(replay.timeline(window()), 16)
        for change in (
            lambda w: w['Rounds'][0].update(Committed=START-1),
            lambda w: w['Rounds'][1].update(Published=False),
            lambda w: w['Trace'][0].update(BeganAt=START+300),
            lambda w: w['Trace'][0].update(Group=999),
            lambda w: w['Trace'][0].update(BeforeSendNS=3000000),
            lambda w: w['Trace'][-1].update(RelayNS=6000000000),
            lambda w: w['Trace'][400].update(Endpoint=1, Selection=1),
            lambda w: w['Trace'][400].update(Proxy='absent'),
            lambda w: w['Rounds'].pop(),
            lambda w: w.update(TailMS=0),
        ):
            w = window()
            change(w)
            with self.assertRaises(ValueError):
                replay.timeline(w)

    def test_request_stages_must_fit_the_recorded_milliseconds(self):
        r = report('relay')
        for trace in ('WarmTrace', 'Trace'):
            rows = r['window'][trace]
            first = rows[0]
            began = first['BeganAt']
            # 受理、选路、线路写合计 3.5 ms；再复核 0.5 ms，最后须留 2 ms 写终态。
            for change in (dict(CheckAt=began), dict(CheckAt=began+2),
                           dict(SentAt=began+3), dict(SentAt=began+10)):
                rows[0] = dict(first, **change)
                with self.subTest(trace=trace, change=change), self.assertRaises(ValueError):
                    replay.validate(r)
            # 复核和发送可以落在相同毫秒，只要所有阶段能同时放下。
            rows[0] = dict(first, SentAt=began+3, BeforeSendNS=499999)
            replay.validate(r)
            rows[0] = first

    def test_candidate_lookup_includes_prepare_and_backup_before_selection(self):
        w = window('relay')
        for row in w['WarmTrace'] + w['Trace']:
            row.update(RouteWriteNS=0, SelectedAt=row['CheckAt'], Prepares=2, Backups=1,
                       PrepareNS=1000000, BackupNS=500000)
        self.assertEqual(replay.timeline(w), 16)
        # 受理和选路共 3 ms，选定时刻不能早于第 3 ms。
        w['Trace'][0]['SelectedAt'] = START+2
        with self.assertRaises(ValueError):
            replay.timeline(w)

    def test_quiet_checks_phase_not_truncated_hour_count(self):
        from db_traffic_527_a import check_scans
        w = window('quiet')
        scans = [dict(At=START-8000+30001*i, Next=START+22000+30001*i,
                      Done=START-7998+30001*i, Hourly=False, Dirty=False, HourDue=START+3400000)
                 for i in range(5)]
        self.assertEqual(check_scans(w, scans), (4, 0))
        for bad in (scans[:2]+scans[3:], scans[:-1], [dict(s, At=s['At']+8000) for s in scans]):
            with self.assertRaises(ValueError):
                check_scans(w, bad)

    def test_workspace_requires_both_streams_and_minute_checks(self):
        w = report('workspace')['window']
        replay.check_page(w)
        w['Page']['Quotes'][1].pop()
        with self.assertRaises(ValueError):
            replay.check_page(w)

    def test_workspace_cannot_outlive_its_report(self):
        r = report('workspace')
        r['ended_at'] = iso(START+125050)
        r['summary'] = replay.validate(r)
        r['window']['Page']['Closed'] += 1
        r['checksum'] = replay.db.checksum(r)
        with self.assertRaises(ValueError):
            replay.verify(r)

    def test_workspace_rejects_beats_outside_subscription(self):
        r = report('workspace')
        r['ended_at'] = iso(START+130000)
        replay.validate(r)
        page = r['window']['Page']
        for node, extra in enumerate((page['Opened']-1, page['Closed']+2000)):
            beats = page['Beats'][node]
            beats.append(extra)
            beats.sort()
            with self.subTest(node=node), self.assertRaises(ValueError):
                replay.validate(r)
            beats.remove(extra)

    def test_stop_requires_completed_initial_probes(self):
        for scene in ('workspace', 'quiet'):
            w = report(scene)['window']
            w['Rounds'][-1]['Committed'] = w['StoppedAt']+1
            with self.assertRaises(ValueError):
                replay.timeline(w)

    def test_page_sql_counts_must_cover_both_cycles(self):
        for name in ('workspace', 'page_route'):
            r = report('workspace')
            w = r['window']
            row = next(r for r in w['Nodes'][1]['Rows'] if r['Stage'] == name)
            row['SQL'] //= 2
            balance(w)
            with self.assertRaises(ValueError):
                replay.validate(r)

    def test_controls_and_fault_are_independent(self):
        for scene in ('quiet', 'workspace', 'fault'):
            r = report(scene)
            result = replay.validate(r)
            stages = result['stages']
            self.assertEqual(result['T'], sum(stage['Received'] for stage in stages.values()))
            self.assertEqual(result['R'], sum(stages[k]['Received'] for k in
                             (*replay.frozen.FRONT, *replay.frozen.PROBE, 'page_route')))
            self.assertEqual(stages['page_route']['SQL'], 48 if scene == 'workspace' else 0)
            if scene == 'fault':
                self.assertEqual(result['outcomes'], dict(error=6, disconnected=2, success=2))
                r['window']['Trace'][6]['Group'] = 1
            else:
                r['window']['After']['Received'] += 1
            with self.assertRaises(ValueError):
                replay.validate(r)

    def test_consistent_checkpoints_cannot_substitute_a_different_tree(self):
        r = report('quiet')
        r['summary'] = replay.validate(r)
        r['tree'] = r['head']
        for point in r['checkpoints']:
            point['tree'] = r['tree']
        r['checksum'] = replay.db.checksum(r)
        with self.assertRaises(ValueError):
            replay.verify(r)

    def test_execution_covers_warmup_and_window(self):
        sample = report('relay')
        for wait in (801, 200, 80.952):
            sample['coordination']['wait_seconds'] = wait
            sample['timing'] = replay.runner.evidence.timing(sample)
            with self.assertRaisesRegex(ValueError, '预热和测量'):
                replay.validate(sample)
        sample['coordination']['wait_seconds'] = 80.951
        sample['timing'] = replay.runner.evidence.timing(sample)
        replay.validate(sample)

    def test_no_shortcuts_in_formal_receipts(self):
        for change in (
            lambda r: r.update(ended_at=iso(START)),
            lambda r: r.update(run_id=''),
            lambda r: r['checkpoints'][2].update(worktree='dirty'),
            lambda r: r['coordination'].update(previous_cleanup_unverified=True),
            lambda r: r['coordination'].update(experiments=[]),
            lambda r: r['coordination'].update(cpu_pressure_us=-1),
            lambda r: r['timing'].update(wait_seconds=0),
            lambda r: r.update(fixture='ef694fdb3ae54a8933232f2955885732adb702a4182c587b14c9fba839ece33e'),
            lambda r: r['window'].update(AdvancedAt=START),
            lambda r: r['window']['Scans'][0][1].update(Next=START+5000000),
        ):
            r = report('idle')
            change(r)
            with self.assertRaises(ValueError):
                replay.validate(r)

    def test_writes_and_p95(self):
        w = report('relay')['window']
        work, trace = w['Work'], w['Trace']
        work.update(BacklogAtStop=1, DrainMS=20)
        self.assertEqual(replay.check_work(work, trace, 'A', 'relay', 600, 232, False)['Route'], 2.5)
        work['Relay']['P95MS'] = 0
        with self.assertRaises(ValueError):
            replay.check_work(work, trace, 'A', 'relay', 600, 232, False)
        work['Relay']['P95MS'] = 10.001132
        with self.assertRaises(ValueError):
            replay.check_work(work, trace, 'B', 'relay', 600, 232, False)
        work['RouteWrite'] = work['Workspace']
        for row in trace:
            row['RouteWriteNS'] = 0
        self.assertNotIn('RouteWrite', replay.check_work(work, trace, 'B', 'relay', 600, 232, False))

    def test_verify_complete_main_windows(self):
        for scene, rounds, size in [('relay',16,1192), ('idle',96,0)]:
            r = report(scene)
            summary = r['summary'] = replay.validate(r)
            r['checksum'] = replay.db.checksum(r)
            self.assertEqual(replay.verify(json.loads(json.dumps(r)))['terminal'], size)
            self.assertEqual((summary['rounds'], summary['writes']), (rounds, rounds))
            for stage, detail in [('sample',''), ('maintenance','readEgress') if not size else ('before_send','readEgress')]:
                changed = report(scene)
                w = changed['window']
                next(row for row in w['Nodes'][0]['Rows'] if row['Stage']==stage and row['Detail']==detail)['SQL']=1
                balance(w)
                with self.assertRaises(ValueError):
                    replay.validate(changed)
            r['summary']['R'] = 0
            r['checksum'] = replay.db.checksum({k:v for k,v in r.items() if k!='checksum'})
            with self.assertRaises(ValueError):
                replay.verify(r)


if __name__ == '__main__':
    unittest.main()
