"""只在临时源码中装配 #495 输入及 #527 共享观测点。"""
from datetime import datetime, timedelta, timezone
from pathlib import Path
import shutil

from db_traffic_routes import FIXTURE, RouteFailure, db, require, runner

SHARED = Path('testdata/db_traffic_527_test.go')


def check_revision(report):
    # 只解析本地冻结入口，不把原件内容当作 Git 参数。
    try:
        revision = runner.evidence.git('rev-parse', 'HEAD', 'HEAD^{tree}').splitlines()
    except RuntimeError:
        raise RouteFailure('无法核实本地冻结版本') from None
    require(revision == [report['head'], report['tree']], '原件与本地冻结提交或树不符')


def millis(value):
    ts = datetime.fromisoformat(value)
    require(ts.tzinfo is not None, '时间缺少时区')
    return (ts - datetime(1970, 1, 1, tzinfo=timezone.utc)) // timedelta(milliseconds=1)


def patch(path, *changes):
    text = path.read_text()
    for old, new in changes:
        require(text.count(old) == 1, f'{path.name} 测点锚点不唯一')
        text = text.replace(old, new)
    path.write_text(text)


def prepare(source):
    package = source / db.TRAFFIC_PACKAGE
    meter = source / 'internal/dbtraffic'
    fixture, labels, rounds, _ = FIXTURE
    for src in (fixture, rounds, labels, SHARED):
        dest = (meter if src == labels else package) / src.name
        require(not dest.exists(), '测试文件重名')
        shutil.copyfile(src, dest)
    patch(meter / 'meter.go', ('type Label struct {', 'type Label struct {\n Stage, Detail string'),
          ('for _, category := range categories {',
           'label.Detail = routeStatement(query)\n for _, category := range categories {'))
    patch(meter / 'mysql.go', ('label.Pool = wire.pool', 'label = routeLabels(label)\n label.Pool = wire.pool'))
    patch(package / 'db_traffic_workload_test.go', ('work.seed(db)', 'deferPrices(work, db)'),
          ('httptest.NewServer(upstream)', 'httptest.NewServer(receiveRoutes(t,upstream))'),
          ('err = storage.configureRanking', 'if index==0 {installRanking(t,storage,db)}\n err = storage.configureRanking'),
          ('record(start time.Time, ok bool) {', 'record(start time.Time, ok bool) int64 {'),
          ('times.errors++\n\t}', 'times.errors++\n\t}\n return elapsed.Nanoseconds()'))
    patch(package / rounds.name, ('type routeRound struct {', 'type routeRound struct {\n publication'),
          ('type routeState struct {', 'type routeState struct {\n Selection int64'))

    # 保留原夹具的真实回环、逐笔核对及发令循环，入口另置。
    path = package / fixture.name
    before, marker, _ = path.read_text().partition('func TestRouteTrafficMySQL(')
    require(marker, '未找到冻结入口')
    path.write_text(before)
    patch(path, ('"os"\n\t"runtime"', ''),
          ('"encoding/json"', ''), ('"relaygauge/internal/dbtraffic"', ''),
          ('type routeWindow struct {', 'type routeWindow struct {\n windowEvidence'),
          ('type routeReceipt struct {', 'type routeReceipt struct {\n requestEvidence'),
          ('Provider: "newapi"', 'Provider: routeProvider(plan)'),
          ('up, err := s.responsesUpstream(key, model)', '''began := time.Now()
          up, err := s.responsesUpstream(key, model)
          observeLookup(&up, time.Since(began))'''),
          ('item.Calls++', 'item.SentAt = time.Now().UnixMilli(); item.Calls++'),
          ('before trafficSnapshot)', 'before trafficSnapshot, start time.Time, pages *routePages)'),
          ('start := time.Now()\n\tfor tick', 'pages.watch(start, seconds)\n for tick'),
          ('phase.record(start, err == nil)', '''elapsed := phase.record(start, err == nil)
          var index int
          if _, e := fmt.Sscanf(record.HTTPRequestID, "route-%d", &index); e != nil { return e }
          item := &requests[index]
          if item.id != record.ID { t.Error("request association changed") }
          switch phase {
          case &accept: item.StartWriteNS = elapsed
          case &route: item.RouteWriteNS = elapsed
          case &finish: item.FinishWriteNS = elapsed
          }'''),
          ('item.DelayMS =', 'item.BeganAt = began.UnixMilli(); item.DelayMS ='),
          ('relay.record(began, ok)', 'item.RelayNS = relay.record(began, ok)'))

    # 只复用页面回放的 SSE 解码器，避免带入它的造数和混合窗口。
    views = Path(db.VIEW_SOURCE).read_text()
    with (package / SHARED.name).open('a') as out:
        for start, end in [('func pageSnapshot(', '// Count completed business actions'),
                           ('type pageEvents struct', 'func (v *pageViewer) subscribe(')]:
            out.write('\n' + views[views.index(start):views.index(end)])
