// 通过临时装配的代理逐笔核对选路、终态和驱动边界，不使用网络或数据库。
package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
	"relaygauge/internal/routeprobe"
)

// 只模拟正常提交。保留真实 SQL 的调用栈分类，不记录语句或参数。
type routeDriver struct {
	labels []dbtraffic.Label
	waits  []string
}

type routeConn struct{ *routeDriver }
type routeResult int64
type routeBarrier struct{ read bool }

func (r routeResult) RowsAffected() (int64, error) { return int64(r), nil }

func (r *routeDriver) Driver() driver.Driver                        { return nil }
func (r *routeDriver) Connect(context.Context) (driver.Conn, error) { return routeConn{r}, nil }
func (routeConn) Close() error                                      { return nil }
func (routeConn) Prepare(string) (driver.Stmt, error)               { return nil, errors.New("unexpected prepare") }
func (routeResult) LastInsertId() (int64, error)                    { return 1, nil }
func (c routeConn) record(ctx context.Context, query string) dbtraffic.Label {
	label := dbtraffic.RouteLabelForTest(ctx, query)
	c.labels = append(c.labels, label)
	return label
}
func (c routeConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	if c.record(ctx, query).Detail == "choice" {
		return routeResult(2), nil
	}
	return routeResult(1), nil
}
func (c routeConn) QueryContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.record(ctx, query).Detail != "barrier" {
		return nil, errors.New("unexpected read")
	}
	return &routeBarrier{}, nil
}
func (*routeBarrier) Columns() []string { return []string{"frozen"} }
func (*routeBarrier) Close() error      { return nil }
func (b *routeBarrier) Next(row []driver.Value) error {
	if b.read {
		return io.EOF
	}
	b.read, row[0] = true, false
	return nil
}
func (c routeConn) Begin() (driver.Tx, error) {
	c.record(context.Background(), "BEGIN")
	return c, nil
}
func (c routeConn) Commit() error {
	c.record(context.Background(), "COMMIT")
	return nil
}
func (c routeConn) Rollback() error {
	return errors.New("unexpected rollback")
}

func offlineRelay(t *testing.T, groups ...int64) (*store, *routeDriver) {
	d := new(routeDriver)
	s := &store{ctx: t.Context(), db: sql.OpenDB(d)}
	t.Cleanup(func() { s.db.Close() })
	var err error
	s.conn, err = s.db.Conn(s.ctx)
	routeCheck(t, err)
	t.Cleanup(func() { s.conn.Close() })
	s.guard = &databaseGuard{ctx: s.ctx, waitObserver: func(kind string, _ time.Duration) { d.waits = append(d.waits, kind) }}
	s.probes.init()
	site := &localEgress{}
	site.StationID, site.Mode, site.Current, site.EndpointID, site.SelectionVersion = 1, "auto", routeprobe.Direct, 1, 1
	site.saved = site.choice()
	site.Routes = map[string]*routeprobe.Route{site.CurrentKey(): {EndpointID: 1, Eligible: true, Tested: time.Now().UnixMilli(), Score: 1}}
	s.probes.sites = map[int64]*localEgress{1: site}
	digest := sha256.Sum256([]byte("fixture"))
	config := &nodeConfig{phase: "active", digest: digest[:], groups: map[int64]nodeGroup{},
		channels:  map[string][]int64{trafficModel: groups},
		endpoints: map[int64][]stationEndpoint{1: {{ID: 1, StationID: 1, Enabled: true, Authorized: true, Verified: true, BaseURL: "https://site.fixture.example/v1"}}}}
	for _, id := range groups {
		config.groups[id] = nodeGroup{groupView: groupView{ID: id, CodexRoutable: true, Models: []string{trafficModel}}, stationID: 1, active: true, key: "traffic-secret"}
	}
	s.config.current.Store(config)
	return s, d
}

// 每个变化只发布新一代，不改动已被请求捕获的配置。
type routeChange func(*nodeConfig)

func changeRoute(s *store, change routeChange) {
	if change == nil {
		return
	}
	c := s.config.current.Load()
	next := *c
	change(&next)
	s.publishRouteConfig(c, &next)
}

type refusalCase struct {
	name                               string
	backup                             bool
	lookup, prepare, retry, selected   routeChange
	disconnect                         string
	failures                           int
	code, prepares, backups, callbacks int
	selection                          int64
	alert                              string
}

func checkRejection(t *testing.T) {
	pause := func(c *nodeConfig) {
		key := c.groups[1].qualityKey(detectionTarget{1, 1, trafficModel}, "manual")
		c.closures = map[qualityKey]qualityClosure{key: {Reason: "manual", Revision: 1, RunID: 1}}
	}
	rotate := func(c *nodeConfig) {
		g := c.groups[1]
		g.credential[0]++
		c.groups = maps.Clone(c.groups)
		c.groups[1] = g
	}
	replace := func(c *nodeConfig) {
		g := c.groups[1]
		g.ID = 3
		c.groups = map[int64]nodeGroup{3: g}
		c.channels = map[string][]int64{trafficModel: {3}}
	}
	move := func(c *nodeConfig) {
		ep := c.endpoints[1][0]
		ep.BaseURL = "https://replacement.fixture.example/v1"
		c.endpoints = map[int64][]stationEndpoint{1: {ep}}
	}
	revoke := func(c *nodeConfig) { c.digest = nil }
	for _, tc := range []refusalCase{
		{name: "lookup_pause", lookup: pause, code: 503, callbacks: 1, alert: "manual"},
		{name: "prepare_pause", prepare: pause, code: 503, prepares: 1, backups: 1, callbacks: 1, alert: "manual"},
		{name: "address", failures: 1, code: 503, prepares: 1, backups: 1, callbacks: 1, alert: "technical"},
		{name: "both_addresses", backup: true, failures: 2, code: 503, prepares: 2, backups: 1, callbacks: 1, alert: "technical"},
		{name: "restored_during_backup", backup: true, retry: rotate, failures: 2, code: 503, prepares: 2, backups: 1, callbacks: 1},
		{name: "address_rotated", prepare: rotate, failures: 1, code: 503, prepares: 1, backups: 1},
		{name: "address_moved", prepare: move, failures: 1, code: 503, prepares: 1, backups: 1},
		{name: "new_group", backup: true, prepare: replace, code: 503, prepares: 1, backups: 1},
		{name: "revoked", backup: true, prepare: revoke, code: 401, prepares: 1},
		{name: "prepare_cancel", backup: true, disconnect: "prepare", failures: 1, prepares: 1},
		{name: "final_cancel", backup: true, disconnect: "selected", prepares: 1, selection: 1},
		{name: "final_pause", selected: pause, code: 503, prepares: 1, selection: 1, callbacks: 1, alert: "manual"},
		{name: "final_has_backup", backup: true, selected: pause, code: 503, prepares: 1, selection: 1, callbacks: 1},
		{name: "final_rotated", selected: rotate, code: 503, prepares: 1, selection: 1, callbacks: 1},
		{name: "final_revoked", backup: true, selected: revoke, code: 401, prepares: 1, selection: 1},
		{name: "backup_sent", backup: true, failures: 1, code: 400, prepares: 2, backups: 1, selection: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ids := []int64{1}
			if tc.backup {
				ids = append(ids, 2)
			}
			s, d := offlineRelay(t, ids...)
			changeRoute(s, tc.lookup)
			tc.request(t, s)
			d.check(t, tc.alert)
			// 故障周期内仍调用终拒回调，但不再执行告警事务。
			if tc.alert == "technical" {
				tc.request(t, s)
				d.check(t, "")
			}
		})
	}
}

func (tc refusalCase) request(t *testing.T, s *store) {
	t.Helper()
	item := routeRequest{model: trafficModel}
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), routeKey{}, &item))
	defer cancel()
	checks, sends := 0, 0
	s.endpointCheck = func(context.Context, string) error {
		checks++
		if checks == 1 {
			changeRoute(s, tc.prepare)
		} else {
			changeRoute(s, tc.retry)
		}
		if tc.disconnect == "prepare" {
			cancel()
		}
		if checks <= tc.failures {
			return context.DeadlineExceeded
		}
		return nil
	}
	p := offlineProxy(t, s, func(*http.Request) (*http.Response, error) {
		sends++
		// 实际发出后的错误不是选路终拒。
		return &http.Response{StatusCode: 400, Body: http.NoBody}, nil
	})
	out, final := sendOffline(t, ctx, s, p, &item, func() {
		changeRoute(s, tc.selected)
		if tc.disconnect == "selected" {
			cancel()
		}
	})
	if item.id == "" || final.ID != item.id || !final.Accepted() || final.RetryAttempt != sends || item.Calls != sends ||
		item.Prepares != tc.prepares || checks != tc.prepares || item.Backups != tc.backups || item.UnavailableCalls != tc.callbacks ||
		item.LookupNS <= 0 || item.LookupNS < item.PrepareNS+item.BackupNS || (item.BackupNS > 0) != (tc.backups > 0) {
		t.Fatalf("unexpected attempt: checks=%d prepares=%d backups=%d callbacks=%d sends=%d", checks, item.Prepares, item.Backups, item.UnavailableCalls, sends)
	}
	if tc.selection != 0 {
		if item.FinalChecks != 1 || item.BeforeSendNS <= 0 || item.selected.GroupID != tc.selection || item.Position != int(tc.selection) ||
			final.WriteStep() != responses.FinishAfterRoute || final.GroupID != tc.selection || final.RouteReason == "" || final.RouteReason != item.selected.RouteReason {
			t.Fatal("final check lost original selection")
		}
	} else if item.FinalChecks != 0 || item.BeforeSendNS != 0 || item.SelectedAt != 0 || final.WriteStep() != responses.StandaloneSnapshot {
		t.Fatal("unexpected selection")
	}
	if tc.disconnect != "" {
		if final.Status != "disconnected" || sends != 0 || out.Body.Len() != 0 {
			t.Fatal("disconnect treated as rejection")
		}
		return
	}
	if out.Code != tc.code || final.Status != "error" || (tc.code == 400) != (sends == 1) || sends > 1 {
		t.Fatalf("unexpected response: code=%d status=%s sends=%d", out.Code, final.Status, sends)
	}
	if tc.code == 503 {
		quality := tc.alert == "manual"
		if quality != (final.Error == responses.ErrQualityUnavailable.Error()) ||
			quality != strings.Contains(out.Body.String(), `"relay_quality_unavailable"`) ||
			!quality && !strings.Contains(out.Body.String(), `"relay_unavailable"`) ||
			(quality && tc.selection == 0) != strings.Contains(final.RouteReason, `"status":"paused"`) {
			t.Fatal("unexpected rejection reason")
		}
	}
}

func offlineProxy(t *testing.T, s *store, loop relayTestTransport) *responses.Proxy {
	w := &trafficWorkload{t: t}
	w.nodes[0] = &benchmarkHandler{workspace: s}
	installRouteClient(w, 0, loop)
	return w.nodes[0].responses
}

func sendOffline(t *testing.T, ctx context.Context, s *store, p *responses.Proxy, item *routeRequest, selected func()) (*httptest.ResponseRecorder, responses.RequestRecord) {
	var final responses.RequestRecord
	p.SetRecorder(func(r responses.RequestRecord) error {
		switch r.WriteStep() {
		case responses.AcceptRequest:
			item.id = r.ID
		case responses.RouteAfterAcceptance:
			item.noteSelection(t, r)
			if selected != nil {
				selected()
			}
		default:
			final = r
		}
		return s.recordCodexRequest(r)
	})
	req := httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":"test"}`))
	req.Header.Set("Authorization", "Bearer fixture")
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	p.ServeHTTP(out, req)
	return out, final
}

func addAlternateEndpoint(s *store) {
	site := s.probes.sites[1]
	site.Routes[routeprobe.RouteKey(routeprobe.Direct, 2)] = &routeprobe.Route{EndpointID: 2, Eligible: true, Score: 2, Tested: time.Now().UnixMilli()}
	changeRoute(s, func(c *nodeConfig) {
		ep := c.endpoints[1][0]
		ep.ID, ep.BaseURL = 2, "https://backup.fixture.example/v1"
		c.endpoints = map[int64][]stationEndpoint{1: {c.endpoints[1][0], ep}}
	})
}

// 解析失败也会进入 observeTrip。第三次故障允许同组换目标，
// 但必须在原请求内完成一次备用准备，不得把切换写入归给候选查询。
func checkResolutionSwitch(t *testing.T) {
	s, d := offlineRelay(t, 1)
	addAlternateEndpoint(s)
	s.endpointCheck = func(_ context.Context, base string) error {
		if base == "https://site.fixture.example/v1" {
			return relaytransport.ErrUnavailable
		}
		return nil
	}
	p := offlineProxy(t, s, func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Body: http.NoBody}, nil
	})
	for tick, extra := range []string{"technical", "", "switch"} {
		item := routeRequest{model: trafficModel}
		ctx := context.WithValue(t.Context(), routeKey{}, &item)
		out, final := sendOffline(t, ctx, s, p, &item, nil)
		if item.Backups != 1 || final.Status != "error" {
			t.Fatal("unexpected resolution attempts")
		}
		if tick < 2 {
			if out.Code != 503 || item.Prepares != 1 || item.UnavailableCalls != 1 || item.Calls != 0 || final.RetryAttempt != 0 {
				t.Fatal("unexpected send on failed resolution")
			}
		} else if out.Code != 400 || item.Prepares != 2 || item.FinalChecks != 1 || item.UnavailableCalls != 0 || item.Calls != 1 ||
			final.RetryAttempt != 1 || final.GroupID != 1 || final.EndpointID != 2 || item.Selection != 2 || item.Switched {
			t.Fatal("unexpected automatic endpoint replacement")
		}
		d.check(t, extra)
	}
}

// 与冻结故障轨迹共用 routeTrip 下方的三次失败和一次断开注入。
// 只验证本机选路、观察与写入；不启动探测任务或模拟轮次提交。
func checkFaultSwitch(t *testing.T) {
	s, d := offlineRelay(t, 1, 2)
	addAlternateEndpoint(s)
	s.endpointCheck = func(context.Context, string) error { return nil }
	delivered := 0
	p := offlineProxy(t, s, func(*http.Request) (*http.Response, error) {
		delivered++
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`))}, nil
	})
	for tick, status := range []string{"error", "error", "error", "disconnected", "success"} {
		item := routeRequest{model: trafficModel, inject: true}
		item.Tick = tick
		ctx, cancel := context.WithCancel(context.WithValue(t.Context(), routeKey{}, &item))
		item.cancel = cancel
		_, final := sendOffline(t, ctx, s, p, &item, nil)
		cancel()
		want := int64(1)
		if tick >= 3 {
			want = 2
		}
		if final.Status != status || final.RetryAttempt != 1 || final.GroupID != want || final.EndpointID != want || item.Selection != want ||
			item.Prepares != 1 || item.FinalChecks != 1 || item.Calls != 1 || item.Backups != 0 || item.UnavailableCalls != 0 ||
			delivered != max(0, tick-3) {
			t.Fatalf("unexpected fault path at tick %d: status=%s group=%d endpoint=%d", tick, final.Status, final.GroupID, final.EndpointID)
		}
		if tick == 2 {
			d.check(t, "switch")
		} else {
			d.check(t, "")
		}
	}
}

// 每笔主池受理和终态两次借用；告警或切换事务另用工作连接。
func (d *routeDriver) check(t *testing.T, extra string) {
	t.Helper()
	waits := []string{"main"}
	want := []dbtraffic.Label{{Stage: "request", Detail: "accept", Kind: "write", Business: "requests"}}
	if extra == "switch" {
		waits = append(waits, "work")
		control := dbtraffic.Label{Stage: "observe", Kind: "control", Business: "transaction"}
		want = append(want, control,
			dbtraffic.Label{Stage: "observe", Kind: "read", Business: "unattributed", Detail: "barrier"},
			dbtraffic.Label{Stage: "observe", Kind: "write", Business: "proxy", Detail: "choice"}, control)
	} else if extra != "" {
		waits = append(waits, "work")
		for _, business := range map[string][]string{
			"manual":    {"transaction", "routing", "workspace", "transaction"},
			"technical": {"transaction", "workspace", "fingerprint", "transaction"},
		}[extra] {
			kind := "write"
			if business == "transaction" {
				kind = "control"
			}
			want = append(want, dbtraffic.Label{Stage: "health", Detail: "route_alert", Kind: kind, Business: business})
		}
	}
	control := dbtraffic.Label{Stage: "request", Kind: "control", Business: "transaction"}
	want = append(want, control, dbtraffic.Label{Stage: "route_record", Detail: "finish", Kind: "write", Business: "requests"}, control)
	if !slices.Equal(d.waits, append(waits, "main")) || !slices.Equal(d.labels, want) {
		t.Fatalf("unexpected waits=%v labels=%v", d.waits, d.labels)
	}
	d.waits, d.labels = nil, nil
}
