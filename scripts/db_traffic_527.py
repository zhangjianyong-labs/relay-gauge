"""#527：单个隔离窗口的采集与离线复核。"""
import argparse
from collections import Counter
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import time

sys.path.insert(0, str(Path(__file__).resolve().parent))
import db_traffic_routes as frozen
from db_traffic_527_common import check_revision, millis, prepare
from db_traffic_routes import RouteFailure, db, require, runner, runner_coordination


def latency(trace, arm):
    if not trace:
        return {}
    samples = {name: [] for name in ('Relay', 'StartWrite', 'Route', 'FinishWrite')}
    if arm == 'A':
        samples['RouteWrite'] = []
    for item in trace:
        lookup, check = item['LookupNS'], item['BeforeSendNS']
        require(all(type(x) is int and x > 0 for x in (lookup, check)), '缺少实际选路耗时')
        if arm == 'B':
            require(item['RouteWriteNS'] == 0, '意外第三写')
        for name, values in samples.items():
            ns = lookup + check if name == 'Route' else item[name+'NS']
            require(type(ns) is int and 0 < ns <= item['RelayNS'], '请求耗时非法')
            values.append(ns)
        require(sum(values[-1] for name, values in samples.items() if name != 'Relay') <= item['RelayNS'],
                '阶段耗时超过请求')
    return {name: sorted(values)[(95*len(values)-1)//100] / 1e6 for name, values in samples.items()}


SECONDS = dict(relay=600, idle=3600, quiet=125, workspace=125, fault=9)


def plan(scene):
    require(scene in SECONDS, '未知窗口')
    return dict(Scenario=scene, Sites=4, Proxies=200, Long=scene != 'fault', Warmup=120, Seconds=SECONDS[scene])


def selected(row):
    return row['Selection'], row['Endpoint'], row['Proxy']


def check_request_timing(row):
    # UnixMilli 向下取整；任意两点的差值误差严格小于 1 ms。
    # 同时核对分段和累计边界，不能让相邻阶段各借用一次取整余量。
    ms = 1_000_000
    check = (row['CheckAt'] - row['BeganAt']) * ms
    sent = (row['SentAt'] - row['BeganAt']) * ms
    # B 的准备与备用重建已在 LookupNS 内，选定后才复核；A 复核前另有线路写。
    selected_at = (row.get('SelectedAt', row['CheckAt']) - row['BeganAt']) * ms
    ready = row['StartWriteNS'] + row['LookupNS'] + row['RouteWriteNS']
    review = row['BeforeSendNS']
    latest_send = row['RelayNS'] - row['FinishWriteNS']
    require(ready < selected_at + ms and selected_at <= check
            and review < sent - check + ms and ready + review < sent + ms
            and check + review < latest_send + ms and sent < latest_send + ms,
            '请求阶段耗时与复核、发送或终态时刻不符')


def timeline(w):
    p = w['Plan']
    scene = p['Scenario']
    warm, start = millis(w['WarmStart']), millis(w['Start'])
    require(w['AdvancedAt'] == 0, '禁止平移到期')
    require(120 <= w['WarmSeconds'] <= 121 and -1 <= start-warm-w['WarmSeconds']*1000 <= 1000
            and 0 <= w['TailMS'] <= 1000 and 0 <= w['Seconds']-p['Seconds'] <= 1
            and abs((w['Seconds']-p['Seconds'])*1000-w['TailMS']) <= 1, '预热、起点或尾检异常')
    # 两个辅助窗共享停探语义，不修改原件。
    control = scene in ('quiet', 'workspace')
    count = frozen.check_rounds(w, dict(p, Scenario='quiet') if control else p)
    proxies = {''} | {f'p{i:03d}' for i in range(p['Proxies'])}
    initial = []
    routes = [[], []]
    for first, last in zip(w['Initial'], w['Final']):
        series = [r for r in w['Rounds'] if (r['Node'], r['Station']) == (first['Node'], first['Station'])]
        initial.append(series[0])
        if first['Station'] == 1:
            node = first['Node']
            routes[node] = series
            if scene == 'fault':
                require(w['Trace'][4+node]['SentAt'] <= series[1]['Started']
                        and first['Endpoint'] != last['Endpoint'], '故障与紧急探测或切换不符')
        if control:
            require(selected(last) == selected(first), '停探后组合变化')
        for r in series:
            require(r['Published'] is True and r['Started'] <= r['Completed'] <= r['Committed']
                    and r['Selection'] > 0 and r['Endpoint'] > 0 and r['Proxy'] in proxies, '轮次未实际发布')
        for a, b in zip(series, series[1:]):
            require(a['Committed'] < b['Started'] and b['Selection'] >= a['Selection']
                    and (a['Selection'] != b['Selection'] or selected(a) == selected(b)), '选择版本异常')
        for state, row in [(first, series[0])] + ([] if control else [(last, series[-1])]):
            require(selected(state) == selected(row) and state['Completed'] == row['Completed'], '发布与持久快照不符')
    ordered = sorted(initial, key=lambda r: (r['Station'], r['Node']))
    ready = w['StoppedAt'] if control else warm
    require(0 <= ready-ordered[-1]['Started'] <= 32000 and all(r['Committed'] <= ready for r in ordered)
            and all(500 <= b['Started']-a['Started'] <= 2000 for a, b in zip(ordered, ordered[1:])),
            '初轮未错峰或未在预热前完成')
    for trace, origin, seconds in ((w['WarmTrace'], warm, 120), (w['Trace'], start, p['Seconds'])):
        for i, row in enumerate(trace):
            tick, node = divmod(i, 2)
            fault = scene == 'fault' and origin == start
            due = origin + tick*1000 + (250*node if fault else 0)
            require((row['Tick'], row['Node']) == (tick, node) and 0 <= row['DelayMS'] <= 250
                    and abs(row['BeganAt']-due-row['DelayMS']) <= 1
                    and due <= row['BeganAt'] <= row['CheckAt'] <= row['SentAt'] < origin+seconds*1000
                    and row['BeganAt'] < origin+(seconds-4)*1000
                    and row['BeganAt']+row['RelayNS']/1e6 <= origin+seconds*1000+1,
                    '发令、复核、发送或排空时刻不符')
            check_request_timing(row)
            require(row['Station'] == 1 and row['Group'] == (2 if fault and tick >= 3 else 1), '非预期站组')
            # Completed 为测量结束时刻，Committed 在提交返回后采集。复核与提交
            # 重叠时按实读版本消歧，不把毫秒相同误判为严格先后。
            series = routes[node]
            require(any(selected(row) == selected(r) and r['Completed'] <= row['SentAt']
                        and (j+1 == len(series) or series[j+1]['Committed'] >= row['CheckAt'])
                        for j, r in enumerate(series)), '实选组合或选择版本不符')
    return count


def adapter(arm):
    require(arm in ('A', 'B'), '未知臂')
    if arm == 'A':
        import db_traffic_527_a as target
    else:
        try:
            import db_traffic_527_b as target
        except ModuleNotFoundError:
            raise RouteFailure('B 臂适配尚未就绪') from None
    return target


def build(root, env, report):
    target = adapter(report['arm'])
    source = db.extract(root, target.BASE, report['arm'])
    require(db.workload_digest(source) == target.WORKLOAD, '工作负载不符')
    prepare(source)
    target.adapt(source)
    binary = root / 'routes.test'
    db.compile_test(binary, env, source)
    return binary, source / db.TRAFFIC_PACKAGE


def check_page(w):
    scene = w['Plan']['Scenario']
    warm, start = millis(w['WarmStart']), millis(w['Start'])
    end = start + int(w['Seconds']*1000)
    if scene in ('workspace', 'quiet'):
        require(8000 <= warm-w['StoppedAt'] <= 15000, '停探保护间隔异常')
    else:
        require(w['StoppedAt'] == 0, '意外停探')
    page = w['Page']
    if scene != 'workspace':
        require(page is None, '混入工作台')
        return
    require(w['StoppedAt'] <= page['Opened'] <= warm-8000 and page['Closed'] >= end
            and page['Unchanged'] == [True, True], '工作台未连续打开或有变化')
    for key, period in [('Changes', 30000), ('Quotes', 60000), ('Beats', 15000)]:
        require(len(page[key]) == 2, '缺少工作台节点')
        for times in page[key]:
            require(all(page['Opened'] <= t <= page['Closed'] for t in times), '工作台事件越过开闭边界')
            for lo, hi in [(warm, warm+120000), (start, end)]:
                require(sum(lo <= t < hi for t in times) == 120000//period, '缺少工作台检查')
            if key == 'Beats':
                require(all(14000 <= b-a <= 16000 for a, b in zip(times, times[1:])), '订阅中断')
            else:
                require(len(times) == 240000//period and all(
                    0 <= t-page['Opened']-i*period <= 1000 for i, t in enumerate(times, 1)), '工作台时序异常')


def check_work(work, trace, arm, scene, seconds, history, warm):
    size = (seconds-4)*2 if scene in ('fault', 'relay') else 0
    failed = 8 if scene == 'fault' and not warm else 0
    require(len(trace) == size and work['Terminal'] == size and work['History'] == history
            and work['TerminalErrors'] == failed, '终态与排程不符')
    for i, row in enumerate(trace):
        expected = 'success' if i >= failed else ('error' if i < 6 else 'disconnected')
        require(1 <= row['Active'] <= 16 and row['Calls'] == 1 and row['Outcome'] == expected
                and row['Loopback'] == int(expected == 'success'), '并发、尝试或终态不符')
    p95 = latency(trace, arm)
    for name in db.OPERATIONS:
        count = size if name in p95 else 0
        errors = failed if name == 'Relay' else 0
        op = work[name]
        require((op['Started'], op['Completed'], op['Errors']) == (count, count-errors, errors)
                and op['P95MS'] == p95.get(name, 0), '操作次数或 P95 不符')
    require(all(work[k] == 0 for k in ('Queued', 'Matched', 'BillingCalls', 'BacklogBefore', 'BacklogAfter',
                                       'Due', 'Generated', 'GenerationErrors', 'WatchMS'))
            and work['Drained'] is True and db.nonnegative(work['BacklogAtStop'])
            and 0 <= work['DrainMS'] <= 4000, '意外工作、未排空或积压')
    return p95


def identity(arm):
    import db_traffic_527_common as common
    target = adapter(arm)
    fixture = db.digest_files(frozen.FIXTURE)
    require(fixture == '4808f99c36c71e8983d34e4c6f6487e46e77c8fa13f86941797dfdfac9d68d4f', '冻结夹具不符')
    shared = [__file__, common.__file__, common.SHARED, *sorted(db.FULL_RUNNER_PATHS)]
    return dict(contract='527-v1', base=target.BASE, workload=target.WORKLOAD, fixture=fixture,
                instrument=db.digest_files(shared), adapter=db.digest_files(target.FILES))


def measure(w):
    # 复用 #495 逐池、逐节点、服务端核算。新增两类在相同 R/T 口径内
    # 临时并入旧阶段，核算后原样分列；不改原件或 #495 的全局分类。
    aliases = {'workspace': 'other', 'page_route': 'schedule'}
    extra = {k: Counter(dict.fromkeys((*db.COUNTS, 'Both'), 0)) for k in aliases}
    nodes, writes = [], 0
    for node in w['Nodes']:
        rows = []
        for row in node['Rows'] or []:
            name = row['Stage']
            if name in aliases:
                require(w['Plan']['Scenario'] == 'workspace', '非页面窗口出现页面流量')
                extra[name].update({key: row[key] for key in db.COUNTS})
                extra[name]['Both'] += row['Sent'] + row['Received']
                row = dict(row, Stage=aliases[name])
            rows.append(row)
            if row['Kind'] == 'write':
                writes += row['SQL']
        nodes.append(dict(node, Rows=rows))
    result = frozen.measure(dict(w, Nodes=nodes))
    stages = result['stages']
    for name, parent in aliases.items():
        stages[parent].subtract(extra[name])
        stages[name] = extra[name]
    result['writes'] = writes
    return result


def validate(report):
    arm, scene, w = report['arm'], report['scenario'], report['window']
    p = plan(scene)
    require(all(report[key] == value for key, value in identity(arm).items())
            and report['long'] is p['Long'] and report['scale'] == 'main' and db.same_record(p, w['Plan']),
            '版本、测点或场景不符')
    check_revision(report)
    frozen.check_timing(report)
    points = ['before_selection', 'after_acquire', 'mysql_lifecycle', 'mysql_startup', 'mysql_cleanup', 'final']
    require(report['formal'] is True and report['head'] == report['commit'] and report['worktree'] == 'clean'
            and all(re.fullmatch('[0-9a-f]{40}', report[k]) for k in ('commit', 'tree'))
            and report['checkpoints'] == [dict(point=k, policy='enforce', commit=report['head'], tree=report['tree'],
                                               worktree='clean') for k in points], '工作树或版本变化')
    require(re.fullmatch('[0-9a-f]{32}', report['run_id']) and report['gomaxprocs'] == 2
            and millis(report['started_at']) <= min(r['Started'] for r in w['Rounds'])
            and millis(report['ended_at']) >= millis(w['Start']) + int(w['Seconds']*1000), '运行编号、环境或时序异常')
    require(report['coordination']['status'] == 'acquired' and report['coordination']['parallel_verification'] is False
            and report['coordination']['previous_cleanup_unverified'] is False
            and report['calibrated'] is True and report['mysql_storage'] in ('tmpfs', '磁盘')
            and all(report[k] == 'pass' for k in ('cleanup', 'mysql_identity', 'mysql_inventory', 'process_cleanup')),
            '校准、独占或清理未确认')
    require(w['MainReady'] == w['RankingReady'] == [True, True] and w['Compression'] == [[False, True]]*2
            and w['Go'] and w['MySQL'] and w['Busy'] == [0, 0] and len(w['Timeout']) == 2
            and min(w['Timeout']) >= p['Seconds']+180 and w['Checks']['SQL'] > 0
            and 0 <= w['Locks'][0] <= w['Locks'][1] and len(w['WaitNS']) == 2
            and all(db.nonnegative(ns) for node in w['WaitNS'] for samples in node.values() for ns in samples),
            '连接、边界或等待证据不完整')
    check_work(w['Warmup'], w['WarmTrace'], arm, scene, 120, 0, True)
    p95 = check_work(w['Work'], w['Trace'], arm, scene, p['Seconds'], len(w['WarmTrace']), False)
    require(w['Matched'] == len(w['Trace']), '独立终态核对不符')
    rounds = timeline(w)
    check_page(w)
    if scene == 'workspace':
        require(w['Page']['Closed'] <= millis(report['ended_at']), '工作台关闭晚于原件结束')
    result = measure(w)
    adapter(arm).check(w)
    result.update(p95_ms=p95, rounds=rounds, terminal=w['Matched'], waits=w['Locks'][1]-w['Locks'][0],
                  outcomes=dict(Counter(row['Outcome'] for row in w['Trace'])))
    if scene in ('relay', 'idle'):
        factor = 1000 / w['Matched'] if scene == 'relay' else 3600 / w['Seconds']
        result['normalized'] = {k: result[k]*factor for k in ('R', 'T')}
    return result


def verify(report):
    require(report['status'] == 'pass' and db.same_record(validate(report), report['summary']), '窗口或汇总不符')
    require(report['checksum'] == db.checksum({k: v for k, v in report.items() if k != 'checksum'}), '校验和不符')
    return report['summary']


def collect(arm, scene, path, wait_seconds=None):
    parent = path.parent.resolve(strict=True)
    require(not parent.is_relative_to(Path.cwd()) and not parent.stat().st_mode & 0o077, '需要仓库外已有私有目录')
    p = plan(scene)
    env = runner.test_environment(os.environ, 'db-traffic')
    env.update(GOPROXY='off', GOSUMDB='off', GOTOOLCHAIN='local', GOWORK='off', GOMAXPROCS='2',
               RELAYGAUGE_TEST_INTERPOLATE='1', ROUTE_PLAN=json.dumps(p))
    slot = frozen.sampling_slot(wait_seconds)
    started = time.monotonic()
    report = dict(arm=arm, scenario=scene, scale='main', long=p['Long'], status='fail',
                  mode=slot.mode, run_id=secrets.token_hex(16), started_at=runner.timestamp(), gomaxprocs=2,
                  selection=None, formal=True, checkpoints=[], evidence=dict(reasons=[]), cleanup='not_started')
    with path.open('x') as out:
        os.fchmod(out.fileno(), 0o600)
        try:
            runner.evidence.checkpoint(report, 'before_selection')
            report.update(head=report['commit'], **identity(arm))
            with (runner_coordination.coordinate(slot, report, runner.select_tests),
                  runner.child_scope(report), tempfile.TemporaryDirectory() as directory):
                require(not report['coordination']['previous_cleanup_unverified'], '先核实遗留运行和清理')
                binary, package = build(Path(directory).resolve(), env, report)
                with runner.database(slot.mode, env, report):
                    frozen.invoke(binary, package, env, 'TestDBTrafficMySQL', report)
                    report['calibrated'] = True
                    frozen.invoke(binary, package, env, 'TestRouteTrafficMySQL', report)
            runner.evidence.checkpoint(report, 'final')
            frozen.finish_timing(report, started)
            report['summary'] = validate(report)
            report['status'] = 'pass'
        except (Exception, KeyboardInterrupt) as exc:
            report['failure'] = str(exc) if isinstance(exc, RouteFailure) else type(exc).__name__
            if report.get('coordination', {}).get('status') in ('busy', 'timeout', 'changed'):
                raise RouteFailure(str(exc)) from None
            raise
        finally:
            frozen.finish_timing(report, started)
            report['checksum'] = db.checksum(report)
            json.dump(report, out, indent=2)
    return report['summary']


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument('--scenario', choices=SECONDS)
    mode.add_argument('--verify', type=Path, help='离线重算 #527 原件')
    parser.add_argument('--arm', choices=('A', 'B'), help='采样默认 A')
    parser.add_argument('--report', type=Path, help='仓库外私有目录中的新文件')
    runner_coordination.add_wait_option(parser)
    args = parser.parse_args()
    if args.verify:
        require(args.wait_seconds is None and not args.report and not args.arm, '复核不能指定采样参数')
        summary = verify(json.loads(args.verify.read_text()))
    else:
        require(args.report, '需要 --report')
        summary = collect(args.arm or 'A', args.scenario, args.report, args.wait_seconds)
    print('单窗通过', {k: summary[k] for k in ('R', 'T', 'sql', 'terminal', 'rounds')})


if __name__ == '__main__':
    try:
        main()
    except KeyboardInterrupt:
        sys.exit(130)
    except (ValueError, KeyError, TypeError, IndexError, AttributeError, OverflowError,
            OSError, subprocess.SubprocessError, RuntimeError) as exc:
        sys.exit(str(exc) if isinstance(exc, RouteFailure) else '测量或报告不完整：' + type(exc).__name__)
