"""#527：离线复核 18 个独立原件，分场景输出配对结果，不做功能或因果判定。"""
from collections import Counter, defaultdict
from datetime import datetime, timedelta
from fractions import Fraction
import json
from pathlib import Path
import re
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
from db_traffic_527_common import check_revision
from db_traffic_routes import RouteFailure, db, require

PRIMARY = ('relay', 'idle')
CONTROLS = ('quiet', 'workspace', 'fault')
METRICS = ('R', 'T', 'sent', 'both', 'sql')


def costs(rows):
    # 仅汇总单窗已对账的贡献表；独立检查连接与服务端净增量另列，绝不加进 T。
    stages = defaultdict(Counter)
    pools = [defaultdict(Counter) for _ in range(2)]
    checks, server = Counter(), Counter()
    for r, summary in rows:
        w = r['window']
        for name, counts in summary['stages'].items():
            stages[name].update({k: counts[k] for k in ('SQL', 'Sent', 'Received', 'Both')})
        for node, group in enumerate(summary['pools']):
            for name, counts in group.items():
                pools[node][name].update({k: counts[k] for k in ('R', 'T', 'Sent', 'SQL')})
        checks.update({k: w['Checks'][k] for k in ('SQL', 'Sent', 'Received', 'Quit')})
        server.update({k: w['After'][k] - w['Before'][k] for k in ('Questions', 'Sent', 'Received')})
    rounds = sum(s['rounds'] for _, s in rows)
    per_round = {name: {k: v / rounds for k, v in counts.items()} for name, counts in stages.items()
                 if rounds and name in ('schedule', 'sample', 'progress', 'publish')}
    return dict(stages=stages, per_round=per_round, pools=pools, checks=checks, server=server)


def wait_stats(windows):
    samples = defaultdict(list)
    for w in windows:
        for node in w['WaitNS']:
            for kind, values in node.items():
                require(kind in ('main', 'ranking', 'work'), '未知等待类别')
                samples[kind].extend(values)
    return {k: dict(count=len(v), sum=sum(v), p95=sorted(v)[(95*len(v)-1)//100])
            for k, v in samples.items() if v}


def totals(rows):
    result = {k: sum(s[k] for _, s in rows) for k in
              ('R', 'T', 'sent', 'both', 'sql', 'foreground', 'writes', 'affected', 'waits', 'rounds', 'terminal')}
    windows = [r['window'] for r, _ in rows]
    # Go 实测到纳秒；按原值合计，阈值不依赖展示精度。
    result['seconds'] = float(sum(Fraction(str(w['Seconds'])) for w in windows))
    result['attempts'] = sum(t['Calls'] for w in windows for t in w['Trace'])
    started = sum(w['Work']['Relay']['Started'] for w in windows)
    result['lost'] = started - result['terminal']
    result['retries'] = result['attempts'] - started
    result['app_quit'] = sum(c.get('Quit', 0) for _, s in rows for c in s['stages'].values())
    result['delivered'] = sum(t['Loopback'] for w in windows for t in w['Trace'])
    result['outcomes'] = {k: sum(s['outcomes'].get(k, 0) for _, s in rows)
                          for k in ('success', 'error', 'disconnected')}
    result['wait_ns'] = wait_stats(windows)
    result['normalized'] = {k: float(rate(result, k)) for k in METRICS}
    return result


def rate(total, key):
    if total['terminal']:
        return Fraction(1000 * total[key], total['terminal'])
    return 3600 * total[key] / Fraction(str(total['seconds']))


def changes(scene, a, b):
    result = {}
    for k in METRICS:
        before, after = rate(a, k), rate(b, k)
        result[k] = dict(delta=float(after - before))
        if before:
            result[k]['reduction'] = float(1 - after / before)
            if scene in PRIMARY and k in ('R', 'T'):
                target = before / 5 if k == 'R' else before
                result[k].update(met=after <= target if k == 'R' else after < target,
                                 gap=float(max(0, after - target)))
    return result


def paired(scene, left, right):
    order = left[0]['arm'] + right[0]['arm']
    arms = {}
    common = ('Relay', 'StartWrite', 'Route', 'FinishWrite') if left[1]['terminal'] else ()
    for r, summary in (left, right):
        arm = r['arm']
        p95 = summary['p95_ms']
        keys = (*common, 'RouteWrite') if common and arm == 'A' else common
        require(set(p95) == set(keys) and all(v > 0 for v in p95.values()), '缺少可比 P95')
        backlog = {k: r['window']['Work'][k] for k in
                   ('BacklogBefore', 'BacklogAtStop', 'BacklogAfter', 'DrainMS')}
        arms[arm] = dict(totals([(r, summary)]), checksum=r['checksum'], p95_ms=p95, backlog=backlog)
        if scene == 'idle':
            # 每节点第一行是开窗前的参照，不计为本窗工作。
            scans = [node[1:] for node in r['window']['Scans']]
            if arm == 'A':
                cleanup = dict(hourly_sql_scans=[sum(s['Hourly'] for s in node) for node in scans])
            else:
                cleanup = dict(traffic_sweeps=[sum(s['Swept'] for s in node) for node in scans],
                               station_prunes=[sum(len(s['Pruned'] or []) for s in node) for node in scans])
            arms[arm]['cleanup'] = cleanup
    a, b = arms['A'], arms['B']
    increase = {k: Fraction(str(b['p95_ms'][k])) / Fraction(str(a['p95_ms'][k])) - 1 for k in common}
    return dict(order=order, **arms, change=changes(scene, a, b),
                p95_increase={k: float(v) for k, v in increase.items()},
                p95_review=[k for k, v in increase.items() if v > Fraction(1, 10)])


def summarize(scene, rows):
    arms = {}
    for arm in 'AB':
        group = [row for row in rows if row[0]['arm'] == arm]
        arms[arm] = dict(totals(group), **costs(group))
    a, b = arms['A'], arms['B']
    pairs = [paired(scene, left, right) for left, right in zip(rows[::2], rows[1::2])]
    review = ['P95'] if any(p['p95_review'] for p in pairs) else []
    if any(arm['stages']['unattributed']['SQL'] or arm['stages']['unattributed']['Both'] for arm in (a, b)):
        review.append('存在未归因成本')
    change = changes(scene, a, b)
    verdict = '独立对照'
    if scene in PRIMARY:
        for k in ('R', 'T'):
            if any(p['change'][k].get('met') != change[k].get('met') for p in pairs):
                review.append(k + ' 波动需加测')
        if not a['R'] or not a['T']:
            verdict = '不可判定'
        elif review:
            verdict = '待复查'
        else:
            verdict = '达标' if change['R']['met'] and change['T']['met'] else '未达标'
    unit = 'per_1000_terminals' if a['terminal'] else 'per_hour'
    result = dict(**arms, unit=unit, pairs=pairs, review=review, change=change, verdict=verdict)
    if scene == 'idle':
        result['difference'] = 'A 每节点一次小时 SQL 清理；B 随本机扫描逐站内存清理。非等价任务，不能据降幅认定小时清理达标。'
    elif scene == 'workspace':
        result['difference'] = 'B 另有首页实时指标和已订阅桌面增量检查，A 保留历史轨迹；差额不是等价查询收益。'
    return result


def timestamp(value):
    time = datetime.fromisoformat(value)
    require(time.tzinfo is not None, '时间缺少时区')
    return time


def workload(w):
    # 只对齐固定输入、实际工作量和结果。调度耗时、并发峰值和同分选优可不同。
    trace = ('Node', 'Tick', 'Station', 'Group', 'Calls', 'Loopback', 'Outcome')
    probes = ('Node', 'Station', 'Seq', 'Emergency', 'Headers', 'Catalogs')
    return db.checksum([w['Plan'], sorted(tuple(r[k] for k in probes) for r in w['Rounds']),
                        *[[tuple(r[k] for k in trace) for r in w[name]] for name in ('WarmTrace', 'Trace')]])


def versions(reports):
    first = reports[0]
    check_revision(first)
    arms = {}
    for r in reports:
        w = r['window']
        require(r['contract'] == '527-v1' and r['arm'] in ('A', 'B')
                and all(r[k] and r[k] == first[k] for k in ('head', 'tree', 'fixture', 'instrument', 'mysql_storage'))
                and all(w[k] and w[k] == first['window'][k] for k in ('Go', 'MySQL', 'Compression')),
                '跨窗夹具或环境不一致')
        for k, size in [('base', 40), ('head', 40), ('tree', 40), ('run_id', 32), ('checksum', 64),
                        ('adapter', 64), ('workload', 64), ('fixture', 64), ('instrument', 64)]:
            require(len(r[k]) == size and re.fullmatch('[0-9a-f]+', r[k]), '版本或摘要非法')
        frozen = {k: r[k] for k in ('base', 'adapter', 'workload')}
        require(arms.setdefault(r['arm'], frozen) == frozen, '同臂版本不一致')
    require(len(arms) == 2 and arms['A']['base'] != arms['B']['base'], '需要两个不同产品版本')
    return dict(head=first['head'], tree=first['tree'], fixture=first['fixture'], instrument=first['instrument'], **arms)


def compare(reports, verify):
    """verify 是共享单窗复核入口，必须返回重算的摘要。"""
    require(len(reports) == 18, '需要 18 个独立窗口')
    verified = []
    for index, r in enumerate(reports, 1):
        try:
            verified.append((r, verify(r)))
        except Exception:
            raise RouteFailure(f'第 {index} 个原件未通过单窗复核，业务错误按失败处理') from None
    for key in ('run_id', 'checksum'):
        require(len({r[key] for r in reports}) == len(reports), '重复窗口或原件')
    frozen = versions(reports)
    groups = defaultdict(list)
    end = None
    for r, summary in sorted(verified, key=lambda row: timestamp(row[0]['started_at'])):
        scene, w = r['scenario'], r['window']
        require(scene in PRIMARY + CONTROLS and r['scale'] == 'main'
                and r['long'] is (scene != 'fault'), '场景、规模或长窗标识异常')
        begin = timestamp(r['started_at'])
        require(end is None or end <= begin, '独立窗口重叠')
        end = timestamp(r['ended_at'])
        require(begin <= timestamp(w['WarmStart']) < timestamp(w['Start'])
                and timestamp(w['Start']) + timedelta(seconds=w['Seconds']) <= end + timedelta(milliseconds=1),
                '采样不在原件时间范围内')
        groups[scene].append((r, summary))
    for scene in PRIMARY + CONTROLS:
        order = ''.join(r['arm'] for r, _ in groups[scene])
        require(order == 'ABBAAB' if scene in PRIMARY else order in ('AB', 'BA'), '缺窗或配对顺序不符')
        require(len({workload(r['window']) for r, _ in groups[scene]}) == 1, '场景内工作量不等价')
    return dict(versions=frozen, scenarios={scene: summarize(scene, rows) for scene, rows in groups.items()})


def main(paths):
    require(len(paths) == 18, '请传入五个场景的 18 个独立原件路径')
    reports = []
    for index, path in enumerate(paths, 1):
        try:
            reports.append(json.loads(Path(path).read_text(encoding='utf-8')))
        except (OSError, ValueError):
            raise RouteFailure(f'第 {index} 个原件无法读取') from None
    from db_traffic_527 import verify
    print(json.dumps(compare(reports, verify), ensure_ascii=False, allow_nan=False, indent=2))


if __name__ == '__main__':
    try:
        main(sys.argv[1:])
    except RouteFailure as exc:
        sys.exit(f'不可判定：{exc}')
    except Exception:
        # 输入可能含私有环境、路径或异常文本。
        sys.exit('不可判定：复核依赖或原件不完整')
