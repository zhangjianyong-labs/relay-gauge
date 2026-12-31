"""#495：只读冻结的产品版本，独立回放自动选路与探测，不做跨版判定。"""
import argparse
from collections import Counter, defaultdict
from datetime import datetime
import json
import math
import os
from pathlib import Path
import secrets
import signal
import time
import subprocess
import sys
import tempfile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import db_traffic as db
import run_tests as runner
import runner_coordination

BASE = 'd2e78e82d214286ccf395d2c2b28139b5eca57b6'
FRONT = ('candidate', 'before_send', 'observe', 'health', 'route_record')
PROBE = ('queue', 'schedule', 'sample', 'progress', 'publish', 'maintenance', 'subscription')
OTHER = ('auth', 'request', 'lease', 'peer', 'other', 'unattributed', 'connection')
WORKLOAD = '0cded42ce43670b25d3bb5553d7582bfa4601330870b9afa2668357337c4c538'
FIXTURE = [Path(name).resolve() for name in ('testdata/db_traffic_routes_test.go', 'testdata/dbtraffic/routes.go',
                                            'testdata/db_traffic_rounds_test.go', __file__)]

SCALES = {'main': (4, 200), 'single': (1, 200), 'small': (4, 4), 'direct': (4, 0)}
SCENARIOS = ('relay', 'fault', 'idle', 'quiet')


class RouteFailure(ValueError):
    """Only messages constructed by this runner may reach the terminal."""


def require(ok, message):
    if not ok:
        raise RouteFailure(message)


def measure(window):
    def counts(row):
        require(all(db.nonnegative(row.get(key)) for key in db.COUNTS), '计量计数缺失或非法')
        return {key: row[key] for key in db.COUNTS}

    total = Counter()
    stages = {key: Counter(SQL=0, Sent=0, Received=0) for key in FRONT + PROBE + OTHER}
    require(len(window['Nodes']) == 2, '缺少节点')
    pools = []
    for node in window['Nodes']:
        node_pools = {key: Counter(R=0, T=0, Sent=0, SQL=0) for key in ('main', 'ranking')}
        pools.append(node_pools)
        subtotal = Counter(dict.fromkeys(db.COUNTS, 0))
        for row in node['Rows'] or []:
            require(row['Pool'] in ('main', 'ranking') and row['Stage'] in stages, '未知池或阶段')
            require(row['Business'] not in ('proxy', 'stations') or row['Stage'] in FRONT + PROBE,
                    '代理或站点 SQL 缺少业务归因')
            values = counts(row)
            pool = node_pools[row['Pool']]
            pool.update(SQL=row['SQL'], Sent=row['Sent'], T=row['Received'])
            if row['Stage'] in FRONT + PROBE:
                pool['R'] += row['Received']
            subtotal.update(values)
            stages[row['Stage']].update(values)
        require(dict(subtotal) == counts(node['Total']), '节点与贡献表不一致')
        total.update(subtotal)
    observed = total.copy()
    observed.update(counts(window['Checks']))
    missing = db.gaps(window['Before'], window['After'], observed)
    require(not missing, f'服务端计数缺口：{missing}')
    received = sum(stages[key]['Received'] for key in FRONT + PROBE)
    require(not observed['Failed'], 'SQL 失败')
    for row in stages.values():
        row['Both'] = row['Sent'] + row['Received']
    return dict(R=received, T=total['Received'], sent=total['Sent'], sql=total['SQL'], pools=pools,
                affected=total['Affected'], foreground=sum(stages[key]['Received'] for key in FRONT),
                both=total['Received'] + total['Sent'], stages=stages)


def build(root, env, report):
    source = db.extract(root, BASE, 'A')
    fixture, labels, rounds, _ = FIXTURE
    report.update(fixture=db.digest_files(FIXTURE), workload=db.workload_digest(source))
    package = source / db.TRAFFIC_PACKAGE
    meter = source / 'internal/dbtraffic'
    replace = {str(package / fixture.name): str(fixture), str(meter / labels.name): str(labels),
               str(package / rounds.name): str(rounds)}

    def overlay(path, *changes):
        content = path.read_text()
        for old, new in changes:
            require(content.count(old) == 1, '冻结源码与计量标记不匹配')
            content = content.replace(old, new)
        copy = root / path.name
        copy.write_text(content)
        replace[str(path)] = str(copy)

    overlay(meter / 'meter.go', ('type Label struct {', 'type Label struct {\n Stage, Detail string'),
            ('for _, category := range categories {',
             'label.Detail = routeStatement(query)\n for _, category := range categories {'))
    overlay(meter / 'mysql.go', ('label.Pool = wire.pool', 'label = routeLabels(label)\n label.Pool = wire.pool'))
    overlay(package / 'db_traffic_workload_test.go', ('work.seed(db)', 'deferPrices(work, db)'),
            ('httptest.NewServer(upstream)', 'httptest.NewServer(receiveRoutes(t,upstream))'),
            ('err = storage.configureRanking', 'if index==0 {installRanking(t,storage,db)}\n err = storage.configureRanking'))
    overlay(package / 'site_probe.go',
            ('res, err := rt.RoundTrip(req)', 'j.samples.sent(key!="")\n res, err := rt.RoundTrip(req)'))
    overlay(package / 'site_probe_scheduler.go',
            ('type probeJob struct {', 'type probeJob struct {\n samples routeSendCounts'),
            ('type probeScheduler struct {', 'type probeScheduler struct {\n routeLog *routeLog'),
            ('s.finishProbe(j, result, time.Now())', 's.routeFinish(j, result, time.Now())'),
            ('s.probeQueue(now, prune, pool)', 's.routeQueue(now, prune, pool)'),
            ('s.nextProbe(id, now)', 's.routeNext(id, now, prune)'))
    overlay_file = root / 'overlay.json'
    overlay_file.write_text(json.dumps(dict(Replace=replace)))
    binary = root / 'routes.test'
    db.compile_test(binary, env, source, flags=('-overlay', overlay_file))
    return binary, package


def invoke(binary, package, env, test, report):
    result = subprocess.run([binary, '-test.v', '-test.run=^' + test + '$', '-test.timeout=70m'],
                            env=env, cwd=package, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    for line in result.stdout.splitlines():
        if 'ROUTE_WINDOW ' in line:
            report['window'] = json.loads(line.split('ROUTE_WINDOW ', 1)[1])
    if result.returncode or '--- PASS: ' + test + ' (' not in result.stdout:
        for line in result.stdout.splitlines():
            if '_test.go:' in line and 'ROUTE_WINDOW ' not in line:
                number = line.split('_test.go:', 1)[1].split(':', 1)[0]
                if number.isdecimal():
                    print('夹具失败行号', number, file=sys.stderr)
        raise RouteFailure(f'未完成 {test}')


def plan(scenario, scale, long):
    require(scenario in SCENARIOS and scale in SCALES and type(long) is bool, '场景不符')
    require(not long or (scale == 'main' and scenario != 'fault'), '长窗仅限主规模非故障场景')
    require(scenario != 'fault' or scale == 'main', '故障注入仅适用于主规模')
    sites, proxies = SCALES[scale]
    seconds = {'fault': 9, 'idle': 13, 'quiet': 32}.get(scenario, 8)
    if long:
        seconds = 600 if scenario == 'relay' else 3600
    return dict(Scenario=scenario, Sites=sites, Proxies=proxies, Long=long,
                Warmup=120 if long else 5, Seconds=seconds)


def check_work(work, trace, scenario, seconds, history, *, warmup):
    size = (seconds - 4) * 2 if scenario in ('relay', 'fault') else 0
    outcomes = ['success'] * size
    if scenario == 'fault' and not warmup:
        outcomes[:8] = ['error'] * 6 + ['disconnected'] * 2
    failed = size - outcomes.count('success')
    require(len(trace) == size and work['History'] == history and work['Terminal'] == size
            and work['TerminalErrors'] == failed, '终态与排程不符')
    for i, item in enumerate(trace):
        require((item['Tick'], item['Node']) == divmod(i, 2) and 0 <= item['DelayMS'] <= 250
                and 1 <= item['Active'] <= 16 and item['Calls'] == 1 and item['Outcome'] == outcomes[i]
                and item['Loopback'] == int(outcomes[i] == 'success') and item['Endpoint'] > 0
                and item['Station'] == 1 and item['Group'] > 0, '发起、选路、发送或终态错误')
    for name in db.OPERATIONS:
        count = 0 if name in ('Workspace', 'Subscriptions') else size
        errors = failed if name == 'Relay' else 0
        row = work[name]
        require((row['Started'], row['Completed'], row['Errors']) == (count, count - errors, errors)
                and math.isfinite(row['P95MS']) and row['P95MS'] >= 0, '工作量或延迟缺失')
    require(all(work[k] == 0 for k in ('Queued', 'Matched', 'BillingCalls', 'BacklogBefore', 'BacklogAfter',
                                       'Due', 'Generated', 'GenerationErrors', 'WatchMS'))
            and work['Drained'] is True and db.nonnegative(work['BacklogAtStop'])
            and 0 <= work['DrainMS'] <= 4000, '意外工作、未排空或积压')
    return size


def check_rounds(w, p):
    scenario = p['Scenario']
    normal = (12 if p['Long'] else 1) if scenario == 'idle' else 0
    if scenario == 'relay' and p['Long']:
        normal = 2
    start = round(datetime.fromisoformat(w['Start']).timestamp() * 1000)
    stop = start + round(w['Seconds'] * 1000)
    if scenario == 'idle' and not p['Long']:
        require(0 <= start - w['AdvancedAt'] <= 1000, '到期平移与窗口起点不符')
    candidates = 2 * (1 + p['Proxies'])
    compared = min(6, candidates)
    coverage = dict(candidates=candidates, screened=min(40, candidates), compared=compared,
                    requests=9 * compared, required=3, common=3)
    budget = dict(preset='balanced', minutes=5, screen=40, formal=6, catalog=180)
    rounds = defaultdict(list)
    for row in w['Rounds']:
        rounds[row['Node'], row['Station']].append(row)
    keys = [(i, j + 1) for i in range(2) for j in range(p['Sites'])]
    require(set(rounds) == set(keys), '缺少站点或节点')
    for phase in ('Initial', 'Final'):
        require([(r['Node'], r['Station']) for r in w[phase]] == keys, '快照不完整')

    for key, first, last in zip(keys, w['Initial'], w['Final']):
        node, station = key
        fault = scenario == 'fault' and station == 1
        series = rounds[key]
        require(len(series) == 1 + normal + fault and first['Seq'] == 1 and last['Seq'] == len(series),
                '缺少到期、紧急探测或额外轮次')
        for seq, r in enumerate(series, 1):
            emergency = fault and seq > 1
            require(r['Seq'] == seq and r['Complete'] is True and not r['Early'] and r['Emergency'] == emergency
                    and r['Deadline'] == r['Started'] + 240000
                    and r['Started'] <= r['Committed'] <= r['Deadline'], '探测未完成或超时')
            require(r['Committed'] < start if seq == 1 else start <= r['Started'] <= r['Committed'] <= stop,
                    '探测跨越窗口边界')
            if seq > 1 and not emergency:
                if p['Long']:
                    due = series[seq - 2]['Started'] + 300000
                else:
                    due = w['AdvancedAt'] + 2000 + (node * p['Sites'] + station - 1) * 1000
                require(r['Due'] == due and 0 <= r['Started'] - due <= 1000, '常规周期异常')
            expect = dict(coverage, candidates=0, screened=0, compared=2, requests=18) if emergency else coverage
            require(r['Coverage'] == expect and r['Headers'] == 3 * expect['screened']
                    and r['Catalogs'] == expect['requests'], '预算、覆盖或实际发送不符')
        for state, r in ((first, series[0]), (last, series[-1])):
            require(state['Size'] > 0 and state['Chosen'] and not state['Blocked'] and state['Endpoint'] > 0
                    and state['Coverage'] == coverage and state['Budget'] == budget and state['Eligible'] > 0,
                    '快照或候选不符')
            if state is last and scenario == 'quiet':
                require(state['Mode'] in ('fixed', 'direct') and state['Status'] == 'cancelled', '未停止探测')
            else:
                require(state['Mode'] == 'auto' and state['Status'] == 'waiting'
                        and state['Started'] == r['Started'] <= state['Completed'] <= r['Committed']
                        and state['Next'] == series[0 if state is first else normal]['Started'] + 300000, '发布结果与轮次不符')

        def selected(row):
            return row['Endpoint'], row['Proxy']

        if station == 1 and w['Trace']:
            require(all(selected(item) == selected(first) for item in w['WarmTrace'][node::2]), '预热路线错误')
            if fault:
                require(selected(first) != selected(last), '故障未切换')
            if not p['Long']:
                for item in w['Trace'][node::2]:
                    expect = last if fault and item['Tick'] >= 3 else first
                    require(selected(item) == selected(expect), '实际组合错误')
    return len(w['Rounds']) - len(keys)


def finish_timing(report, started):
    if 'timing' not in report:
        report.update(ended_at=runner.timestamp(), seconds=round(time.monotonic() - started, 3))
        report['timing'] = runner.evidence.timing(report)


def check_timing(report):
    state = report['coordination']
    require(report['mode'] == 'db-traffic' and state['heavy'] is True and state['experiments'] == ['db-traffic']
            and runner.evidence.pressure_recorded(state)
            and runner.evidence.duration(report['seconds']) and runner.evidence.duration(state['wait_seconds'])
            and state['wait_seconds'] <= report['seconds']
            and db.same_record(report['timing'], runner.evidence.timing(report)), '实验隔离或计时不符')
    window = report['window']
    # 总时长和排队时间各自按毫秒舍入，两者之差最多相差一毫秒。
    require(report['timing']['execution_seconds'] + 0.001000001 >= window['WarmSeconds'] + window['Seconds'],
            '执行时间未覆盖预热和测量')


def sampling_slot(wait_seconds):
    signal.signal(signal.SIGTERM, runner.interrupt)
    signal.signal(signal.SIGHUP, runner.interrupt)
    return argparse.Namespace(mode='db-traffic', preflight=False, parallel_verification=False, wait_seconds=wait_seconds)


def validate(report):
    check_timing(report)
    p = plan(report['scenario'], report['scale'], report['long'])
    w = report['window']
    require(report['fixture'] == db.digest_files(FIXTURE) and report['workload'] == WORKLOAD, '夹具摘要不符')
    require(report['base'] == BASE and db.same_record(p, w['Plan']) and report['calibrated'] is True
            and all(report[k] == 'pass' for k in ('cleanup', 'mysql_identity', 'mysql_inventory')), '版本或环境不符')
    require(report['coordination']['status'] == 'acquired'
            and report['coordination']['parallel_verification'] is False
            and report['process_cleanup'] == 'pass', '重型名额或进程清理未确认')
    require(w['MainReady'] == w['RankingReady'] == [True, True] and w['Compression'] == [[False, True]] * 2
            and 0 <= w['Locks'][0] <= w['Locks'][1] and w['Checks']['SQL'] > 0, '连接或锁计数不符')
    require(p['Warmup'] <= w['WarmSeconds'] <= p['Warmup'] + 1
            and p['Seconds'] <= w['Seconds'] <= p['Seconds'] + 1, '窗口时长不符')
    history = check_work(w['Warmup'], w['WarmTrace'], p['Scenario'], p['Warmup'], 0, warmup=True)
    size = check_work(w['Work'], w['Trace'], p['Scenario'], p['Seconds'], history, warmup=False)
    require(size == w['Matched'], '独立终态核对不符')
    rounds = check_rounds(w, p)
    summary = measure(w)
    for node in w['Nodes']:
        rows = node['Rows'] or []

        def sql(stage, detail=None):
            return sum(row['SQL'] for row in rows if row['Stage'] == stage
                       and (detail is None or detail == row['Detail']))

        require(all(r['Pool'] == 'main' for r in rows if r['Stage'] in FRONT + PROBE), '旧版业务池变化')
        require(sql('maintenance', 'hourly') == int(p['Seconds'] == 3600), '小时清理次数异常')
        if p['Seconds'] >= 32:
            require(sql('subscription') and sql('peer'), '缺少后台订阅扫描或实例检查')
        if p['Scenario'] == 'quiet':
            # The hourly sweep replaces one ordinary 30-second queue read.
            require(sql('queue') + sql('maintenance', 'hourly') == p['Seconds'] // 30,
                    '静置探测队列检查次数异常')
        if p['Long']:
            require(sql('lease') and any(r['Pool'] == 'ranking' and r['SQL'] for r in rows), '缺少后台扫描或租约')
        require(sql('candidate', 'readEgress') == p['Sites'] * size // 2
                and sql('before_send', 'readEgress') == size // 2
                and sql('route_record', 'routeSnapshot') == 4 * size // 2
                and sql('route_record', 'routeReason') == size // 2
                and sql('observe', 'readEgress') == size // 2 - int(p['Scenario'] == 'fault')
                and sql('health') >= size // 2, '候选、发送、观测或历史归因不符')
        require(sql('publish', 'writeEgress') == rounds // 2 and (sql('sample') > 0) == (rounds > 0),
                '未核实探测发布写入')
    summary.update(rounds=rounds, terminal=size, waits=w['Locks'][1] - w['Locks'][0],
                   outcomes=dict(Counter(row['Outcome'] for row in w['Trace'])))
    if size or p['Long']:
        factor = 1000 / size if size else 3600 / w['Seconds']
        summary['normalized'] = {k: summary[k] * factor for k in ('R', 'T')}
    return summary


def verify(report):
    require(report['status'] == 'pass' and db.same_record(validate(report), report['summary']), '窗口未通过或汇总不符')
    require(report['checksum'] == db.checksum({k: v for k, v in report.items() if k != 'checksum'}), '校验和不符')


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument('--scenario', choices=SCENARIOS)
    mode.add_argument('--verify', type=Path, help='离线重算已有报告')
    parser.add_argument('--scale', choices=SCALES, default='main')
    parser.add_argument('--long', action='store_true', help='正式时间轴；默认只做分段诊断')
    parser.add_argument('--report', type=Path)
    runner_coordination.add_wait_option(parser)
    args = parser.parse_args()
    if args.verify:
        require(args.wait_seconds is None and not args.report and not args.long and args.scale == 'main', '离线检查不能指定采样参数')
        report = json.loads(args.verify.read_text())
        verify(report)
        print('复核通过', {k: report['summary'][k] for k in ('R', 'T', 'sql', 'terminal', 'rounds')})
        return
    require(args.report, '需要 --report')
    parent = args.report.parent.resolve(strict=True)
    require(not parent.is_relative_to(Path.cwd()) and not parent.stat().st_mode & 0o077, '需要仓库外已有私有目录')
    env = runner.test_environment(os.environ, 'db-traffic')
    env.update(GOPROXY='off', GOTOOLCHAIN='local', GOWORK='off', RELAYGAUGE_TEST_INTERPOLATE='1')
    slot = sampling_slot(args.wait_seconds)
    started = time.monotonic()
    report = dict(base=BASE, scenario=args.scenario, scale=args.scale, long=args.long, status='fail',
                  mode=slot.mode, run_id=secrets.token_hex(16), started_at=runner.timestamp(),
                  selection=None, formal=False, checkpoints=[], evidence=dict(reasons=[]), cleanup='not_started')
    env['ROUTE_PLAN'] = json.dumps(plan(args.scenario, args.scale, args.long))
    with args.report.open('x') as out:
        os.fchmod(out.fileno(), 0o600)
        try:
            runner.evidence.checkpoint(report, 'before_selection')
            with (runner_coordination.coordinate(slot, report, runner.select_tests),
                  runner.child_scope(report), tempfile.TemporaryDirectory() as directory):
                binary, package = build(Path(directory).resolve(), env, report)
                with runner.database('db-traffic', env, report):
                    invoke(binary, package, env, 'TestDBTrafficMySQL', report)
                    report['calibrated'] = True
                    invoke(binary, package, env, 'TestRouteTrafficMySQL', report)
            finish_timing(report, started)
            report['summary'] = validate(report)
            report['status'] = 'pass'
        except (Exception, KeyboardInterrupt) as exc:
            report['failure'] = str(exc) if isinstance(exc, RouteFailure) else type(exc).__name__
            if report.get('coordination', {}).get('status') in ('busy', 'timeout', 'changed'):
                raise RouteFailure(str(exc)) from None
            raise
        finally:
            finish_timing(report, started)
            report['checksum'] = db.checksum(report)
            json.dump(report, out, indent=2)


if __name__ == '__main__':
    try:
        main()
    except KeyboardInterrupt:
        sys.exit(130)
    except (ValueError, KeyError, TypeError, IndexError, OSError, subprocess.SubprocessError, RuntimeError) as exc:
        sys.exit(str(exc) if isinstance(exc, RouteFailure) else '测量或报告不完整：' + type(exc).__name__)
