"""#527 A 专有标记和旧任务断言，只操作临时导出的源码。"""
from pathlib import Path

from db_traffic_527_common import millis, patch
from db_traffic_routes import BASE, WORKLOAD, FRONT, PROBE, db, require


def check_scans(w, scans):
    start = millis(w['Start'])
    end = start + w['Seconds']*1000
    control = w['Plan']['Scenario'] in ('quiet', 'workspace')
    require(scans and scans[0]['At'] <= scans[0]['Done'] < start and scans[-1]['Next'] >= end-1,
            '没有开窗前扫描或漏掉末次到期')
    require(all(s['At'] < s['Next'] <= s['At']+30000 for s in scans), '队列下一次到期异常')
    if control:
        require(6000 <= start-scans[0]['At'] <= 15000, '停探扫描贴边')
    for prev, row in zip(scans, scans[1:]):
        due = prev['Next']
        require(start <= row['At'] <= row['Done'] <= end+1 and prev['Done'] <= row['At']
                and row['At'] <= due+1000 and (row['Dirty'] or row['At'] >= due), '扫描时刻异常')
        require(row['HourDue'] == (prev['At']+3600000 if prev['Hourly'] else prev['HourDue'])
                and row['Hourly'] == (row['At'] >= row['HourDue']), '小时调度异常')
    hourly = sum(int(r['Hourly']) for r in scans[1:])
    require(hourly == int(w['Plan']['Scenario'] == 'idle'), '漏掉小时清理或额外清理')
    if control:
        require(len(scans) == 5 and all(s['Next'] == s['At']+30000 and not s['Dirty'] for s in scans),
                '停探队列相位或次数异常')
    return len(scans)-1-hourly, hourly


FILES = [Path(__file__), Path('testdata/db_traffic_527_a_test.go')]


def adapt(source):
    package = source / db.TRAFFIC_PACKAGE
    (package / FILES[1].name).write_bytes(FILES[1].read_bytes())
    # 这些输入不带同组重试元数据。独立终态核对必须同时匹配实际尝试行。
    patch(package / 'db_traffic_routes_test.go',
          ('WHERE r.finished_at IS NOT NULL', '''JOIN codex_relay_request_attempts a ON a.request_id=r.id
          WHERE r.finished_at IS NOT NULL AND a.retry_attempt=1 AND a.retry_group IS NULL'''))
    patch(package / 'site_probe.go',
          ('res, err := rt.RoundTrip(req)', 'j.samples.sent(key!="")\n res, err := rt.RoundTrip(req)'))
    patch(package / 'site_probe_scheduler.go',
          ('type probeJob struct {', 'type probeJob struct {\n samples routeSendCounts; publication publication'),
          ('type probeScheduler struct {', 'type probeScheduler struct {\n routeLog *routeLog; scans []routeScan'),
          ('s.finishProbe(j, result, time.Now())', 's.routeFinish(j, result, time.Now())'),
          ('s.probeQueue(now, prune, pool)', 's.routeQueue(now, prune, pool)'),
          ('s.nextProbe(id, now)', 's.routeNext(id, now, prune)'),
          ('prune := now.Sub(lastPrune)', 'hourDue := lastPrune.Add(time.Hour); prune := now.Sub(lastPrune)'),
          ('return next, err\n\t})\n}\nfunc (s *store) nextProbe',
           '''p.noteScan(now, next, hourDue, dirty, prune)
           return next, err
           })
           }
           func (s *store) nextProbe'''))
    patch(package / 'joint_scheduler.go',
          ('return changed, s.writeEgress(ctx, tx, *e)', '''err := s.writeEgress(ctx, tx, *e)
          if err == nil && out.complete { j.publication = publishedRoute(e) }
          return changed, err'''))
    patch(package / 'db_traffic_rounds_test.go',
          ('Node: log.node,', 'publication: j.publication, Node: log.node,'),
          ('r.Endpoint, r.Chosen', 'r.Selection = e.SelectionVersion; r.Endpoint, r.Chosen'))
    patch(package / 'site_egress_forward.go',
          ('return s.relayStationTransaction', 'item, _ := ctx.Value(routeKey{}).(*routeRequest); return s.relayStationTransaction'),
          ('if !current.allowsModel', 'if item != nil { item.Selection = current.selectionVersion }; if !current.allowsModel'))
    patch(source / 'internal/dbtraffic/routes.go',
          ('case "responsesUpstream":', '''case "workbenchRead", "workbenchSession":
              label.Stage = "workspace"
              if label.Business == "stations" || label.Business == "proxy" { label.Stage = "page_route" }
          case "quoteStatuses":
              label.Stage = "page_route"
          case "responsesUpstream":'''))


def check(w):
    p = w['Plan']
    require(len(w['Scans']) == 2, '扫描节点不全')
    for i, node in enumerate(w['Nodes']):
        rows = node['Rows'] or []

        def sql(stage, detail=None):
            return sum(r['SQL'] for r in rows if r['Stage'] == stage and (detail is None or r['Detail'] == detail))

        scans = w['Scans'][i]
        queue, hourly = check_scans(w, scans)
        require(sql('queue') == queue and sql('maintenance', 'hourly') == hourly
                and sql('maintenance', 'readEgress') == 4*hourly, '队列或逐站小时清理不符')
        rounds = [r for r in w['Rounds'] if r['Node'] == i and r['Seq'] > 1]
        require(all(any(s['At'] == r['Started'] for s in scans[1:]) for r in rounds), '探测启动与队列不符')
        require(sql('sample') == sum(4*r['Headers']+5*r['Catalogs'] for r in rounds)
                and sql('publish', 'writeEgress') == len(rounds), '逐样本复核或发布写入不符')
        n = w['Matched']//2
        require(all(r['Pool'] == 'main' for r in rows if r['Stage'] in FRONT+PROBE)
                and sql('candidate', 'readEgress') == 4*n and sql('before_send', 'readEgress') == n
                and sql('route_record', 'routeSnapshot') == 4*n and sql('route_record', 'routeReason') == n
                and sql('observe', 'readEgress') == n-int(p['Scenario'] == 'fault')
                and sql('health') >= n, '旧版线路阶段不符')
        if p['Long']:
            ticks = p['Seconds']//30
            require(ticks-1 <= sql('subscription') <= ticks+1 and ticks-1 <= sql('lease') <= ticks+1
                    and p['Seconds']//5-1 <= sql('peer') <= p['Seconds']//5+1
                    and sum(r['SQL'] for r in rows if r['Pool'] == 'ranking') >= ticks-1
                    and w['WaitNS'][i].get('work'), '缺少后台、租约或等待测点')
        if p['Scenario'] == 'workspace':
            # 每次变化查询含会话检查。核价含事务首尾、时钟、列表和每站两次读取。
            require(sql('workspace') >= 4*2 and sql('page_route') >= 2*(4+2*p['Sites']),
                    '旧版工作台检查不完整')
