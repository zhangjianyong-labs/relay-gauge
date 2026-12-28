"""#527 候选臂。仅适配临时导出树，不改 #495 输入或产品。"""
from collections import Counter
from pathlib import Path

from db_traffic_527_common import millis, patch
from db_traffic_routes import db, require

# 开发绑定：截至 #521 终拒分类与告警去重合流，不是最终产品。
# 由集成方同时更新产品提交、原始负载摘要，复核测点和断言后再开放采集。
BASE = 'e70f544d791c95e6e4ea22ae52ea744f48320858'
WORKLOAD = '797e7c3ba9ef8197980bd0f90683d36a405969215bc8733c31a8f3eedb5c61d0'
FIXTURE = Path('testdata/db_traffic_527_b_test.go')
PAGES = Path('testdata/db_traffic_527_b_pages_test.go')
PROXY = Path('testdata/db_traffic_527_b_proxy_test.go')
FILES = [Path(__file__), FIXTURE, PAGES, PROXY]


def section(path, start, end, replacement=''):
    text = path.read_text()
    require(text.count(start) == text.count(end) == 1 and text.index(start) < text.index(end),
            f'{path.name} 区间锚点不唯一')
    patch(path, (text[text.index(start):text.index(end)], replacement))


def adapt(source):
    package = source / db.TRAFFIC_PACKAGE
    for src in (FIXTURE, PAGES, PROXY):
        with (package / src.name).open('xb') as out:
            out.write(src.read_bytes())
    shared = package / 'db_traffic_527_test.go'
    # 未冻结全量产品前只允许离线构建，避免提前产出貌似正式的报告。
    patch(shared, ('func TestRouteTrafficMySQL(t *testing.T) {',
                   'func TestRouteTrafficMySQL(t *testing.T) {\n t.Fatal("B development binding only")'),
          ('type windowEvidence struct {', 'type windowEvidence struct {\n DailyDue [2]int64; RequestEvents [2][2]uint64; SetupReviews [2]int'),
          ('setupRoutes(w, plan)', 'setupRoutes(w, plan)\n checkSetup(w, &r)'),
          ('r.WarmStart = time.Now()', 'checkDaily(w, &r)\n r.WarmStart = time.Now()'),
          ('type routeScan struct {', 'type routeScan struct {\n Pruned []int64; Swept, Failed bool'))
    patch(package / 'db_traffic_workload_test.go', ('deferPrices(work, db)', ''),
          ('if index==0 {installRanking(t,storage,db)}', ''),
          ("(SELECT COUNT(*) FROM runs WHERE status='error')",
           "(SELECT COUNT(*) FROM runs WHERE status<>'success') + (SELECT COUNT(*) FROM model_fingerprint_runs)"),
          ('&snapshot.generationErrors)', """&snapshot.generationErrors)
           // 四站、三组、两模型各一条建场通过作品，不能只比较完成数差值。
           if err == nil && (snapshot.generated != 4*3*2 || snapshot.generationErrors != 0) {
               work.t.Fatal("unexpected detection rows")
           }"""),
          ("""(SELECT COUNT(*) FROM codex_relay_billing WHERE status IN ('pending','retrying')) +
 (SELECT COUNT(*) FROM generation_jobs WHERE phase<>'finished') +
 (SELECT COUNT(*) FROM auto_pelican_targets WHERE run_id IS NULL)""",
           """(SELECT COUNT(*) FROM codex_relay_billing WHERE status IN ('pending','retrying'))"""))
    fixture = package / 'db_traffic_routes_test.go'
    section(fixture, '// Separate the hourly sweep', 'func routeCheck(')
    section(fixture, 'var n int\n\t\trouteCheck', 'if n == 2*sites', 'n := initialRounds(w)\n')
    # 全新隔离库、无旧程序；建场尚未开放请求，两个节点均须排空。
    patch(fixture, ('migration, err := s.endpointMigration', 'checkCutoverReady(w)\n migration, err := s.endpointMigration'),
          ('WorkersReady: true', 'WritesBlocked: true, Drained: true'),
          ('if len(migration.Stations) != sites', 'if migration.Phase != "active" || len(migration.Stations) != sites'),
          ('for _, h := range w.nodes {\n\t\tfor j := range proxies',
                    'for _, h := range w.nodes {\n routeCheck(t,h.workspace.syncConfig(ctx))\n for j := range proxies'),
          ('for _, h := range w.nodes {\n\t\t\trouteCheck(t, h.workspace.configureEgress',
           '''}
           if plan.Scenario=="workspace" {enableDesktop(w)}
           for _, h := range w.nodes { routeCheck(t,h.workspace.syncConfig(ctx)) }
           for _, site := range migration.Stations {
             id := site.StationID
             for _, h := range w.nodes {
                routeCheck(t, h.workspace.configureEgress'''),
          ('StationID: id, Mode: "auto"', 'StationID: id, Version: liveRoute(w, h.workspace, id).Version, Mode: "auto"'))
    adapt_pages(shared, fixture)
    adapt_requests(fixture, source / 'internal/responses/proxy.go')
    adapt_probes(package)
    adapt_labels(source / 'internal/dbtraffic')


def adapt_pages(shared, fixture):
    patch(fixture, ('AccountID: "42"', 'AccountID: routeAccount(plan)'))
    # 保留共享 SSE 订阅、首载和变更检查。B 首次校准历史与处理到期任务在订阅之前。
    patch(shared, ('type pageEvidence struct {', 'type pageEvidence struct {\n Local [2]localPage'),
          ('w.trafficGroup, w.generation.GroupID = 1, 2', 'p.loadPages()\n p.subscribe(ctx)\n return p\n}\n'
           'func (p *routePages) subscribe(ctx context.Context) {\n w:=p.w'),
          ('p.Beats[i] = stream.beats', 'p.Local[i].Ready=stream.revision\n p.Beats[i] = stream.beats'),
          ('paths := w.visits(1)[0]', ''),
          ('p.next = now.Add(30 * time.Second)\n\treturn p', 'p.next = now.Add(15*time.Second)'),
          ('p.Changes[i] = append', 'p.pollHome(i)\n if p.tick%2!=0 {continue}\n p.Changes[i] = append'),
          ('if p.tick%2 == 0 {', 'if p.tick%4 == 0 {\n p.pollDesktop(i)'),
          ('p.next.Add(30 * time.Second)', 'p.next.Add(15*time.Second)'))
    section(shared, 'for _, path := range paths {', 'now := time.Now()',
            'p.recordChanges(i)\n }\n')
    section(shared, 'func (p *routePages) quote(', '// 首载和首次扩展检查')


def adapt_requests(fixture, proxy):
    # 首查出错没有 Prepare，在临时代理原调用之后仅交给失败测点绑定上下文。
    lookup = 'upstream, err := p.lookup(key, input.Model)'
    patch(proxy, ('type Upstream struct {', 'type Upstream struct {\n LookupFailedForTest func(context.Context) `json:"-"`'),
          (lookup, lookup + '\n if err != nil && upstream.LookupFailedForTest != nil { upstream.LookupFailedForTest(ctx) }'))
    # 离线用内存传输，和回环入口共用代理、选路和发送测点。
    patch(fixture, ('h := w.nodes[index]\n\ts := h.workspace\n\tloop, err :=', 'loop, err :='),
          ('lookup := func(key, model string)', """installRouteClient(w,index,loop)
        }
        func installRouteClient(w *trafficWorkload, index int, loop http.RoundTripper) {
            h := w.nodes[index]
            s := h.workspace
            lookup := func(key, model string)"""))
    section(fixture, 'observeLookup(&up, time.Since(began))', 'relayTestTransport(func(r *http.Request)',
            'return timedRoute(began,up,err,func(up responses.Upstream) http.RoundTripper { return ')
    section(fixture, 'var dirty int', '// Bind each HTTP input', 'return w.backlog()+localBacklog(w)\n}\n\n')
    section(fixture, 'SELECT r.id,r.status', 'WHERE r.finished_at IS NOT NULL',
            """SELECT r.id,r.status,r.model,r.node_id,r.station_id,r.group_id,r.endpoint_id,r.endpoint_url,
            COALESCE(r.proxy_node_id,''),r.selection_version FROM codex_relay_requests r """)
    patch(fixture, ('return up, nil', '})'),
          ('type routeReceipt struct {', 'type routeReceipt struct {\n routeTiming'),
          ('type routeRequest struct {', 'type routeRequest struct {\n selected responses.RequestRecord'),
          ('phase = &route', '''var i int
          if _,err:=fmt.Sscanf(record.HTTPRequestID,"route-%d",&i); err!=nil { return err }
          requests[i].noteSelection(t,record)
          return h.workspace.recordCodexRequest(record)'''),
          ('item.Calls++', 'item.checkSelection(w.t,up); item.Calls++'),
          ('WHERE r.finished_at IS NOT NULL', """WHERE r.finished_at IS NOT NULL AND r.finish_id IS NOT NULL AND NOT r.interrupted
            AND r.retry_attempt=1 AND r.retry_group IS NULL AND NOT r.codex_cli
            AND r.route_position=r.group_id AND r.auto_switched=(r.route_position>1)
            AND (r.status<>'success' OR (r.input_tokens=128 AND r.output_tokens=16 AND r.total_tokens=144))"""),
          ('var station, group, endpoint int64', 'var station, group, endpoint, selection int64'),
          ('&base, &proxy)', '&base, &proxy, &selection)'),
          ('proxy == item.proxy', 'proxy == item.proxy && selection == item.Selection'))


def adapt_probes(package):
    rounds = package / 'db_traffic_rounds_test.go'
    text, marker, _ = rounds.read_text().partition('// Independent reads')
    require(marker, '缺少探测快照边界')
    rounds.write_text(text)
    patch(rounds, ('"context"\n\t"database/sql"\n\t"encoding/json"', ''),
          ('type routeRound struct {', 'type routeRound struct {\n routeBudget'),
          ('Node: log.node,', 'publication:j.publication, routeBudget:j.accounting, Node: log.node,'))
    patch(package / 'site_probe.go', ('res, err := rt.RoundTrip(req)',
                                     'j.samples.sent(key!=""); res, err := rt.RoundTrip(req)'))
    patch(package / 'site_probe_scheduler.go',
          ('type probeJob struct {', 'type probeJob struct {\n samples routeSendCounts; publication publication; accounting routeBudget'),
          ('type probeScheduler struct {', '''type probeScheduler struct {
           routeLog *routeLog
           scans []routeScan
           running bool
           pruned []int64'''),
          ('runBackground(s.ctx, p.wake, func() (time.Time, error)',
           'runBackground(s.ctx, p.wake, func() (due time.Time, scanErr error)'),
          ('var workers sync.WaitGroup', 'p.setRunning(true); defer p.setRunning(false); var workers sync.WaitGroup'),
          ('dirty := p.dirty', '''dirty := p.dirty
           swept := false
           p.pruned=nil
           defer func(){p.noteScan(now,due,dirty,swept,scanErr)}()'''),
          ('for _, id := range ids {', 'swept = true; for _, id := range ids {'),
          ('e.Prune(now)', 'e.Prune(now); s.probes.pruned=append(s.probes.pruned,e.StationID)'),
          ('s.finishProbe(j, result, time.Now())', 's.routeFinish(j, result, time.Now())'),
          ('s.finishJoint(e, j, site.inputs, result, now)',
           's.finishJoint(e, j, site.inputs, result, now); j.publication=publishedRoute(e); j.accounting=settledBudget(e,j)'))


def adapt_labels(meter):
    # 只把实际建连时必需的三个固定语句归连接；仍逐池与 Connect 次数核对。
    patch(meter / 'meter.go',
          ('func classify(', '''func RouteLabelForTest(ctx context.Context, query string) Label {
              var wire socket
              wire.start(classify(ctx, query))
              return wire.label
          }
          func classify('''),
          ('verb, _, _ := strings.Cut(query, " ")', '''
    switch query {
    case "set names utf8mb4":
        return Label{Business:"connection", Kind:"control", Detail:"names"}
    case "select @@server_uuid, database(), current_user()":
        return Label{Business:"connection", Kind:"read", Detail:"target"}
    case "select database_id, key_check from relaygauge_database_identity where id = 1":
        return Label{Business:"connection", Kind:"read", Detail:"identity"}
    }
    verb, _, _ := strings.Cut(query, " ")'''))
    # 终态 UPDATE 混写线路历史，和 A 一样整条归 R，不按字段摊分。
    patch(meter / 'routes.go',
          ('if label.Detail == "routeSnapshot"', 'if label.Detail == "finish" || label.Detail == "routeSnapshot"'),
          # 终拒回调定义在 selectRelay 内。不能让外层闭包把通知事务覆盖成候选查询。
          ('case "responsesUpstream":', '''case "workbenchRead","workbenchSession":
                label.Stage="workspace"
                if label.Business=="stations" || label.Business=="proxy" {label.Stage="page_route"}
            case "quoteStatuses":
                label.Stage="page_route"
            case "notifyRelayUnavailable":
                label.Stage, label.Detail = "health", "route_alert"
                return label
            case "responsesUpstream","selectRelay":'''),
          ('case strings.HasPrefix(query, "insert into codex_relay_request_routes',
           '''case strings.HasPrefix(query,"insert into codex_relay_requests\\n"):
        return "accept"
    case strings.HasPrefix(query,"update codex_relay_requests set\\n"):
        return "finish"
    case strings.HasPrefix(query,"insert into station_egress_settings("):
        return "choice"
    case query=="select phase='frozen' from endpoint_migration where id=1 for share":
        return "barrier"
    case strings.HasPrefix(query, "insert into codex_relay_request_routes'''))


def check(w):
    # 初始库使用节点默认的北京时间 00:30。跨日失效和到期汇总须另计。
    warm = millis(w['WarmStart'])
    end = millis(w['Start']) + int(w['Seconds']*1000)
    day = 86400000
    midnight = warm - (warm + 8*3600000) % day
    due = midnight + 1800000
    if due <= warm:
        due += day
    require(end < min(midnight + day, due) and db.same_record(w['DailyDue'], [due, due]), '日统计期限或自然日异常')
    require(db.same_record(w.get('SetupReviews'), [24, 24]), '建场评审与双节点配置不符')
    # 本机首次终态推进 requests，失败和断连也在内，不以双节点合计代替。
    before = Counter(item['Node'] for item in w['WarmTrace'])
    after = before + Counter(item['Node'] for item in w['Trace'])
    require(db.same_record(w.get('RequestEvents'), [[before[i], after[i]] for i in range(2)]),
            '节点终态事件与轨迹不符')
    if w['Plan']['Scenario'] == 'workspace':
        check_pages(w, warm, millis(w['Start']), end)
    for trace in (w['Trace'], w['WarmTrace']):
        for item in trace:
            # 合成组按新库 ID 依次保存。故障发生在实际发送后，不是选路终拒。
            fields = ('Position', 'Switched', 'FinalChecks', 'UnavailableCalls')
            require(db.same_record([item.get(k) for k in fields], [item['Group'], item['Group'] > 1, 1, 0]),
                    '选路顺序、切组、终检或终拒回调不符')
            count, backups = item['Prepares'], item['Backups']
            prepare, backup = item['PrepareNS'], item['BackupNS']
            require(all(db.nonnegative(v) for v in (count, backups, prepare, backup))
                    and count == 1 + backups and backups <= 1 and prepare > 0
                    and (backup > 0) == bool(backups) and prepare + backup <= item['LookupNS']
                    and db.nonnegative(item['SelectedAt']) and db.nonnegative(item['RouteWriteNS'])
                    and item['BeganAt'] <= item['SelectedAt'] <= item['CheckAt'],
                    '选定事件、准备或备用重建不符')
    require(len(w['Scans']) == 2, '缺少调度节点')
    for i, node in enumerate(w['Nodes']):
        rounds = [r for r in w['Rounds'] if r['Node'] == i]
        changes = Counter()
        previous = {}
        for row in rounds:
            old = previous.get(row['Station'])
            previous[row['Station']] = row
            check_budget(row, old)
            if old is None:
                continue
            changed = (row['Endpoint'], row['Proxy']) != (old['Endpoint'], old['Proxy'])
            require(row['Selection'] == old['Selection'] + changed, '组合切换与选择版本不符')
            if changed:
                changes['observe' if row['Emergency'] else 'publish'] += 1
        check_scans(w, w['Scans'][i], rounds)
        n = w['Matched']//2
        waits = w['WaitNS'][i]
        require(set(waits) <= {'main', 'work', 'ranking'} and not waits.get('ranking')
                and len(waits.get('main', [])) == 2*n and len(waits.get('work', [])) == sum(changes.values()),
                '请求借用或切换写锁等待次数异常')
        check_sql(node['Rows'] or [], n, changes)


def check_budget(row, old):
    # 冻结夹具已核发送量和覆盖；另核每一轮实际预留、返还和账期。
    emergency = row['Emergency']
    reserved = (dict(preset='', minutes=0, screen=0, formal=0, catalog=0) if emergency else
                dict(preset='balanced', minutes=5, screen=40, formal=6, catalog=180))
    extra = 18 if emergency else 0
    until = old['RegularUntil'] if emergency else row['Started'] + 300000
    fields = ('Reserved', 'EmergencyReserved', 'RegularUntil', 'ScreenUsed', 'FormalUsed', 'CatalogUsed', 'EmergencyUsed')
    require(db.same_record([row.get(k) for k in fields], [reserved, extra, until, 40, 6, 54, extra]),
            '探测预算预留、账期或结算不符')


def check_pages(w, warm, start, end):
    page = w['Page']
    local = page.get('Local')
    require(isinstance(local, list) and len(local) == 2, '缺少本机页面证据')
    for i, node in enumerate(local):
        # 只有建场节点提交过 24 次评审；另一节点同步配置不继承评审事件和核价时钟。
        require(node['Node'] == ('node-a', 'node-b')[i] and node['Subscribed'] is True
                and node.get('Independent') is True and db.nonnegative(node.get('Prices'))
                and db.same_record([node.get('LiveRevision'), node.get('PeriodRevision')], [node['Requests']]*2)
                and all(db.nonnegative(node[k]) for k in ('Authorized', 'Cursor', 'Ready', 'Revision', 'Latest'))
                and w['StoppedAt'] <= node['Authorized'] <= page['Opened']
                and node['Cursor'] == node['Latest'] == local[0]['Cursor']
                and node['Ready'] == node['Revision'] > 0 and len(page['Beats'][i]) == 16
                and page['Unchanged'][i] is True
                and db.same_record([node[k] for k in ('Requests', 'Reviews', 'Judged', 'InitialQuotes')],
                                   [0, 24*(1-i), 24, 4*i]), '本机事件、核价或订阅初始状态异常')
        for key, period in [('Rates', 15000), ('Desktop', 60000)]:
            samples = node[key]
            times = [item['At'] for item in samples]
            require(len(times) == 240000//period and all(
                db.nonnegative(t) and 0 <= t-page['Opened']-tick*period <= 1000
                for tick, t in enumerate(times, 1)), '页面刷新时序不符')
            for lo, hi in ((warm, warm+120000), (start, end)):
                require(sum(lo <= t < hi for t in times) == 120000//period, '漏测页面刷新')
        for item in node['Rates']:
            require(db.nonnegative(item['AsOf']) and 0 <= item['AsOf']-item['At'] <= 1000
                    and db.same_record([item['RPM'], item['TPM']], [0, 0]), '首页指标不符')
        for item in node['Desktop']:
            require(db.same_record([item['After'], item['Cursor']], [node['Cursor']]*2), '桌面增量游标不符')


def check_scans(w, scans, rounds):
    start = millis(w['Start'])
    end = start + int(w['Seconds']*1000)
    # 本版本 runBackground 最多睡 30 秒。实际清理是随本地调度逐站 Prune，
    # 没有 A 的整点数据库扫描，不能用虚构的小时任务补齐。
    require(scans and scans[0]['Done'] < start and end-31000 <= scans[-1]['At'] <= scans[-1]['Done'] <= end+1,
            '调度未覆盖窗口')
    stopped = w['Plan']['Scenario'] in ('quiet', 'workspace')
    launches = set()
    wakes = []
    periods = {r['Station']: r['RegularUntil'] for r in rounds if r['Seq'] == 1}
    started = sorted((r for r in rounds if r['Seq'] > 1), key=lambda r: r['Started'], reverse=True)
    busy_until = 0
    for i, row in enumerate(scans):
        at, due = row['At'], row['Next']
        swept = row['Swept']
        require(all(db.nonnegative(row[k]) for k in ('At', 'Done', 'Next'))
                and at <= row['Done'] <= at+1000 and (not due or due >= at)
                and row['Hourly'] is False and row['HourDue'] == 0 and row['Failed'] is False
                and type(swept) is bool and type(row['Dirty']) is bool, '本地调度证据异常')
        # 只有实际扫描才清理十分钟流量记录，并依次清理全部自动站点的历史。
        require((not row['Dirty'] or swept) and (not stopped or (swept and not due))
                and db.same_record(row['Pruned'], [1, 2, 3, 4] if swept and not stopped else None),
                '调度清理与实际站点不符')
        if swept and not stopped:
            launches.add(at)
            if row['Dirty']:
                wakes.append(row)
        if w['Plan']['Scenario'] == 'idle':
            # 并发轮次可能临时从下一期限计算中排除；空闲稳定时必须取四站最早期限。
            while started and started[-1]['Started'] <= at:
                turn = started.pop()
                periods[turn['Station']] = turn['RegularUntil']
                busy_until = max(busy_until, turn['Committed']+1000)
            require(due == min(periods.values()) or
                    (at <= busy_until and (not due or due in periods.values())), '空闲调度期限不符')
        if i:
            last = scans[i-1]
            deadline = min(last['At']+30000, last['Next'] or last['At']+30000)
            require(start <= at and last['Done'] <= at <= deadline+1000, '漏调度或调度超时')
            require(swept == (row['Dirty'] or at >= last['Next']) and (swept or due == last['Next']),
                    '提前扫描或跳过到期清理')
    require(not scans[-1]['Next'] or scans[-1]['Next'] > end, '关窗前仍有调度到期')
    for r in rounds:
        if r['Seq'] > 1:
            require(r['Started'] in launches, '轮次缺少到期调度和本地清理')
            # 完成后删除任务再 invalidate；多次唤醒可合并，取锁前已记 At。
            require(any(wake['At'] <= r['Committed']+1000 and wake['Done'] >= r['Committed'] for wake in wakes),
                    '轮次提交后缺少本地清理唤醒')


def check_sql(rows, requests, changes):
    expected = Counter()
    expected['request', 'accept', 'write', 'requests'] = requests
    expected['route_record', 'finish', 'write', 'requests'] = requests
    expected['request', '', 'control', 'transaction'] = 2*requests
    for stage, n in changes.items():
        expected[stage, 'choice', 'write', 'proxy'] = n
        expected[stage, 'barrier', 'read', 'unattributed'] = n
        expected[stage, '', 'control', 'transaction'] = 2*n
    actual = Counter()
    connections = Counter()
    for row in rows:
        stage, detail, kind, business = (row[key] for key in ('Stage', 'Detail', 'Kind', 'Business'))
        n = row['SQL']
        require(not row['Prepare'] and not row['Failed'] and not row['BatchRows'], '意外预编译、批写或 SQL 失败')
        wire = row['Connect'], row['Ping'], row['Close'], row['Quit']
        if not n:
            require(stage == business == 'connection' and not detail and not row['Affected'] and row['Sent']
                    and ((kind == 'connect' and row['Connect'] and not any(wire[1:])
                          and row['Received'] and row['Turns'] >= row['Connect'])
                         or (kind == 'ping' and row['Ping'] and sum(wire) == row['Ping']
                             and row['Received'] and row['Turns'] == row['Ping'])
                         or (kind == 'close' and row['Quit'] and wire == (0, 0, row['Quit'], row['Quit'])
                             and not row['Received'] and not row['Turns'])),
                    '未知连接流量')
            connections[row['Pool'], 'connect'] += row['Connect']
            continue
        require(not any(wire) and row['Sent'] and row['Received'] and row['Turns'] == n, 'SQL 传输不符')
        if stage == 'connection':
            require(business == 'connection' and not row['Affected']
                    and (kind, detail) in {('control', 'names'), ('read', 'target'), ('read', 'identity')},
                    '连接阶段混入业务 SQL')
            connections[row['Pool'], detail] += n
            continue
        key = stage, detail, kind, business
        affected = {'choice': 2, 'accept': 1, 'finish': 1}.get(detail, 0)
        require(row['Pool'] == 'main' and key in expected and row['Affected'] == n*affected,
                '非预期业务 SQL 或写入')
        actual[key] += n
    require(actual == expected, '受理、终态、切换或事务次数不符')
    for pool in ('main', 'ranking'):
        require(all(connections[pool, key] == connections[pool, 'connect']
                    for key in ('names', 'target', 'identity')), '连接身份核验次数不符')
