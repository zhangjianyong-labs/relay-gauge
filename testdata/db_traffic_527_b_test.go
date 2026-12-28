// 只装配到隔离导出树，复用冻结的 routeClient、routeFinish 和 runRoutes。
package relaygauge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
	"relaygauge/internal/routeprobe"
	"relaygauge/internal/testupstream"
)

// 经实际代理入口，所有传输仅在内存执行；首选拒绝不能漏计或误发。
func TestRouteBOffline(t *testing.T) {
	t.Run("labels", checkRouteLabels)
	t.Run("pages", checkPageHandlers)
	t.Run("backlog", func(t *testing.T) {
		w := &trafficWorkload{}
		a, b := &store{}, &store{}
		w.nodes[0], w.nodes[1] = &benchmarkHandler{workspace: a}, &benchmarkHandler{workspace: b}
		a.pendingTasks = map[int64]runTask{1: {}}
		b.fingerprintPending = map[int64]fingerprintTask{2: {}}
		b.detections.waiting = map[detectionKey]detectionDemand{{}: {}, {fingerprint: true}: {}}
		a.reviews.pending = []*reviewReminder{{id: 1}}
		if n := localBacklog(w); n != 5 {
			t.Fatalf("local backlog = %d, want 5", n)
		}
		a.reviews.pending = nil
		clear(a.pendingTasks)
		clear(b.fingerprintPending)
		clear(b.detections.waiting)
		b.detections.usage = map[detectionKey]*detectionUsage{{}: {successes: 1}}
		if localBacklog(w) != 0 {
			t.Fatal("usage is not pending work")
		}
	})

	upstream, err := testupstream.NewHandler(testupstream.Config{
		DefaultScenario: "stream",
		Models:          []testupstream.ModelRoute{{ID: trafficModel, Scenario: "stream"}},
		Scenarios: map[string]testupstream.Scenario{
			"stream": {Chunks: []string{"ok"}, Usage: testupstream.Usage{InputTokens: 128, OutputTokens: 16, TotalTokens: 144}},
		},
	})
	routeCheck(t, err)
	for _, rejected := range []int{0, 1, 2} {
		item := routeRequest{model: trafficModel}
		var sends, prepares, backups, checks, finishes int
		candidate := func(id int64) responses.Upstream {
			return responses.Upstream{
				EndpointSnapshot: responses.EndpointSnapshot{SelectionVersion: id},
				Transport: &routeTrip{rt: relayTestTransport(func(*http.Request) (*http.Response, error) {
					t.Fatal("unwrapped transport")
					return nil, nil
				})},
				BaseURL: "https://fixture.example/v1",
				Prepare: func(context.Context) error {
					prepares++
					time.Sleep(time.Millisecond)
					if prepares <= rejected {
						return responses.ErrUnavailable
					}
					return nil
				},
				BeforeSend: func(context.Context) error {
					checks++
					time.Sleep(time.Millisecond)
					return nil
				},
			}
		}
		lookup := func(string, string) (responses.Upstream, error) {
			start := time.Now()
			up := candidate(1)
			up.Backup = func() (responses.Upstream, error) {
				backups++
				time.Sleep(time.Millisecond)
				return candidate(2), nil
			}
			return timedRoute(start, up, func(up responses.Upstream) http.RoundTripper {
				return relayTestTransport(func(req *http.Request) (*http.Response, error) {
					if up.SelectionVersion != int64(prepares) {
						t.Fatal("wrong candidate")
					}
					item.checkSelection(t, up)
					sends++
					recorder := httptest.NewRecorder()
					if req.URL.String() != up.BaseURL+"/responses" {
						t.Fatal("unexpected upstream path")
					}
					// 模拟服务端收到的 origin-form 请求，保留 Host，不建监听。
					in := req.Clone(req.Context())
					in.URL.Scheme, in.URL.Host = "", ""
					upstream.ServeHTTP(recorder, in)
					return recorder.Result(), nil
				})
			})
		}
		p := responses.NewProxy(func(string) error { return nil }, lookup, nil)
		p.SetRecorder(func(record responses.RequestRecord) error {
			switch record.WriteStep() {
			case responses.AcceptRequest:
				item.id = record.ID
			case responses.RouteAfterAcceptance:
				item.noteSelection(t, record)
			case responses.FinishAfterRoute:
				finishes++
				if !record.Accepted() || record.ID != item.id || record.Status != "success" ||
					record.RetryAttempt != 1 || record.RetryGroup != "" || record.CodexCLI ||
					record.InputTokens == nil || *record.InputTokens != 128 || record.OutputTokens == nil ||
					*record.OutputTokens != 16 || record.TotalTokens == nil || *record.TotalTokens != 144 {
					t.Error("unexpected terminal snapshot or usage")
				}
			}
			return nil
		})
		ctx := context.WithValue(t.Context(), routeKey{}, &item)
		req := httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":"test","stream":true}`))
		req.Header.Set("Authorization", "Bearer fixture")
		req.Header.Set("Content-Type", "application/json")
		p.ServeHTTP(httptest.NewRecorder(), req)
		want := min(rejected, 1)
		if backups != want || prepares != 1+want || sends != min(1, 2-rejected) || checks != sends || finishes != sends || (item.selected.ID != "") != (sends == 1) {
			t.Fatal("unexpected attempt sequence")
		}
		if item.Prepares != prepares || item.PrepareNS < int64(prepares)*1e6 || item.Backups != backups || item.BackupNS < int64(backups)*1e6 ||
			item.LookupNS < item.PrepareNS+item.BackupNS || item.BeforeSendNS < int64(checks)*1e6 {
			t.Fatal("incomplete route timing")
		}
	}
}

// 直接对导出产品中的完整 SQL 字面量执行计量分类；不执行语句。
func checkRouteLabels(t *testing.T) {
	for _, test := range []struct{ file, prefix, detail, kind, business string }{
		{"codex_request_write.go", "INSERT INTO codex_relay_requests\n", "accept", "write", "requests"},
		{"codex_request_write.go", "UPDATE codex_relay_requests SET\n", "finish", "write", "requests"},
		{"site_egress.go", "INSERT INTO station_egress_settings(", "choice", "write", "proxy"},
		{"endpoint_activation.go", "SELECT phase='frozen'", "barrier", "read", "unattributed"},
		{"../dbtraffic/mysql.go", "SET NAMES", "names", "control", "connection"},
		{"db_connections_guard.go", "SELECT @@server_uuid", "target", "read", "connection"},
		{"db_connections_guard.go", "SELECT database_id, key_check", "identity", "read", "connection"},
	} {
		raw, err := os.ReadFile(test.file)
		routeCheck(t, err)
		quote := "`"
		if test.business == "connection" {
			quote = "\""
		}
		anchor := quote + test.prefix
		_, tail, found := strings.Cut(string(raw), anchor)
		suffix, _, closed := strings.Cut(tail, quote)
		if !found || !closed || strings.Contains(tail, anchor) {
			t.Fatalf("missing or ambiguous SQL for %s", test.detail)
		}
		label := dbtraffic.RouteLabelForTest(t.Context(), test.prefix+suffix)
		if label.Detail != test.detail || label.Kind != test.kind || label.Business != test.business {
			t.Errorf("unexpected SQL label for %s", test.detail)
		}
	}
}

type routeTiming struct {
	SelectedAt          int64
	Prepares, Backups   int
	PrepareNS, BackupNS int64
}

// Prepare 内的两次本地复核、地址检查和至多一次备用重建属于选路；
// 仅真正发出前的最后复核单列。备用也必须在 routeTrip 下方替换传输。
func timedRoute(start time.Time, up responses.Upstream, bind func(responses.Upstream) http.RoundTripper) (responses.Upstream, error) {
	var item *routeRequest
	wrap := func(candidate responses.Upstream) (responses.Upstream, error) {
		trip, ok := candidate.Transport.(*routeTrip)
		prepare, before := candidate.Prepare, candidate.BeforeSend
		if !ok || prepare == nil || before == nil {
			return responses.Upstream{}, responses.ErrUnavailable
		}
		trip.rt = bind(candidate)
		candidate.Prepare = func(ctx context.Context) error {
			item = ctx.Value(routeKey{}).(*routeRequest)
			item.Prepares++
			began := time.Now()
			err := prepare(ctx)
			item.PrepareNS += time.Since(began).Nanoseconds()
			item.LookupNS = time.Since(start).Nanoseconds()
			return err
		}
		candidate.BeforeSend = func(ctx context.Context) error {
			began := time.Now()
			item.CheckAt = began.UnixMilli()
			err := before(ctx)
			item.BeforeSendNS = time.Since(began).Nanoseconds()
			// checkCurrent 成功要求实读选择版本及端点、配置全部匹配。
			if err == nil {
				item.Selection = candidate.SelectionVersion
			}
			return err
		}
		return candidate, nil
	}
	if backup := up.Backup; backup != nil {
		up.Backup = func() (responses.Upstream, error) {
			item.Backups++
			began := time.Now()
			next, err := backup()
			item.BackupNS = time.Since(began).Nanoseconds()
			if err != nil {
				return next, err
			}
			return wrap(next)
		}
	}
	return wrap(up)
}

func (item *routeRequest) noteSelection(t *testing.T, record responses.RequestRecord) {
	if item.id == "" || item.id != record.ID || item.SelectedAt != 0 || item.CheckAt != 0 || item.Calls != 0 {
		t.Error("unexpected selection")
	}
	item.SelectedAt = time.Now().UnixMilli()
	item.selected = record
}

func (item *routeRequest) checkSelection(t *testing.T, up responses.Upstream) {
	r := item.selected
	if item.SelectedAt == 0 || r.ID == "" || r.ID != item.id || r.Model != item.model || r.StationID != up.StationID || r.GroupID != up.GroupID ||
		r.EndpointSnapshot != up.EndpointSnapshot || r.EndpointURL != up.BaseURL || r.ProxyNodeID != up.ProxyNodeID || r.SelectionVersion != item.Selection {
		t.Error("selection differs from send")
	}
}

// 仅适用于夹具新建的隔离库，切换标记不能替代旧库的停写、隔离和排空证明。
func checkCutoverReady(w *trafficWorkload) {
	target := w.nodes[0].workspace.target
	var marked bool
	routeCheck(w.t, w.check.QueryRowContext(w.t.Context(),
		"SELECT database_id=? FROM independent_node_cutover WHERE id=1", target.DatabaseID).Scan(&marked))
	for _, h := range w.nodes {
		if !marked || h.workspace.target != target || h.workspace.localMigrationBusy() || h.relay.localSyncBusy() {
			w.t.Fatal("cutover identity or local drain not confirmed")
		}
	}
}

func localBacklog(w *trafficWorkload) int {
	n := 0
	for _, h := range w.nodes {
		s := h.workspace
		s.queueMu.Lock()
		n += len(s.pendingTasks) + len(s.fingerprintPending) + len(s.detections.waiting)
		s.queueMu.Unlock()
		s.reviews.mu.Lock()
		n += len(s.reviews.pending)
		s.reviews.mu.Unlock()
	}
	return n
}

func initialRounds(w *trafficWorkload) int {
	n := 0
	for _, h := range w.nodes {
		p := &h.workspace.probes
		p.mu.Lock()
		busy := len(p.jobs) > 0
		p.mu.Unlock()
		if busy {
			return 0
		}
		log := p.routeLog
		log.Lock()
		n += len(log.rounds)
		log.Unlock()
	}
	return n
}

func liveRoute(w *trafficWorkload, s *store, id int64) siteEgress {
	p := &s.probes
	p.mu.Lock()
	defer p.mu.Unlock()
	site := p.sites[id]
	if site == nil || site.pending() {
		w.t.Fatal("missing or pending route")
	}
	return site.clone()
}

func publishedRoute(e *siteEgress) publication {
	r := publication{Published: e.Chosen && !e.Blocked && e.Probe.Status == "waiting", Completed: e.Probe.CompletedAt, Selection: e.SelectionVersion, Endpoint: e.EndpointID}
	if e.Current != routeprobe.Direct {
		if chosen := e.Routes[e.CurrentKey()]; chosen != nil {
			r.Proxy = chosen.Name
		} else {
			r.Published = false
		}
	}
	return r
}

// 数据库只存重启组合。轮次、状态、选择版本和覆盖取自实际运行的节点，
// 不要求未切换时把最新轮次或版本回写到检查点。
func routeStates(w *trafficWorkload) []routeState {
	var out []routeState
	for i, h := range w.nodes {
		s := h.workspace
		rows, err := w.check.Query(`SELECT station_id,config_version,mode,blocked,COALESCE(current_proxy_node_id,'direct'),snapshot
 FROM station_egress_settings WHERE node_id=? ORDER BY station_id`, s.nodeID)
		routeCheck(w.t, err)
		defer rows.Close()
		for rows.Next() {
			r := routeState{Node: i}
			var raw []byte
			var saved routeprobe.State
			var exit string
			routeCheck(w.t, rows.Scan(&r.Station, &r.Version, &r.Mode, &r.Blocked, &exit, &raw))
			routeCheck(w.t, json.Unmarshal(raw, &saved))
			e := liveRoute(w, s, r.Station)
			if e.Mode != r.Mode || e.Version != r.Version || e.Blocked != r.Blocked || saved.Blocked != e.Blocked ||
				e.Current != exit || saved.Current != exit || e.EndpointID != saved.EndpointID || saved.SelectionVersion > e.SelectionVersion {
				w.t.Fatal("checkpoint differs from live choice")
			}
			r.Seq, r.Selection, r.Chosen, r.Endpoint, r.Proxy = e.seq, e.SelectionVersion, e.Chosen, e.EndpointID, publishedRoute(&e).Proxy
			r.Started, r.Completed, r.Status = e.Probe.StartedAt, e.Probe.CompletedAt, e.Probe.Status
			r.Next, r.Size, r.Coverage, r.Budget = e.Next, len(raw), e.Coverage, e.Budget
			for _, route := range e.Routes {
				if route.Eligible && !route.Removed && route.Until == 0 {
					r.Eligible++
				}
			}
			out = append(out, r)
		}
		routeCheck(w.t, rows.Err())
		rows.Close()
	}
	return out
}

func stopRoutes(w *trafficWorkload, rows []routeState) {
	for _, r := range rows {
		routeCheck(w.t, w.nodes[r.Node].workspace.configureEgress(egressInput{StationID: r.Station, Version: r.Version, Mode: "stop"}))
	}
}

func (p *probeScheduler) setRunning(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.running = on
}

func (p *probeScheduler) noteScan(at, next time.Time, dirty, swept bool, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	row := routeScan{At: at.UnixMilli(), Done: time.Now().UnixMilli(), Dirty: dirty, Swept: swept, Failed: err != nil, Pruned: p.pruned}
	if !next.IsZero() {
		row.Next = next.UnixMilli()
	}
	p.scans = append(p.scans, row)
}

// 在预热前由独立检查池确认两节点都完成了启动补算。不移动到期时间。
func checkDaily(w *trafficWorkload, r *routeWindow) {
	now := time.Now()
	end := now.Add(time.Duration(r.Plan.Warmup+r.Plan.Seconds+3) * time.Second)
	for i, h := range w.nodes {
		s := h.workspace
		c, err := s.currentConfig()
		routeCheck(w.t, err)
		due := nextDailyRun(now, c.dailyTime)
		if !s.rankingSummary || s.summaryWorkerDisabled || !due.After(end) || beijingDay(now) != beijingDay(end) {
			w.t.Fatal("invalid daily schedule for window")
		}
		r.DailyDue[i] = due.UnixMilli()
		var ready bool
		routeCheck(w.t, w.check.QueryRowContext(w.t.Context(),
			"SELECT complete AND published_revision=revision FROM codex_daily_state WHERE node_id=? AND start_day=?",
			s.nodeID, dayName(beijingDay(now).Add(-24*time.Hour))).Scan(&ready))
		if !ready {
			w.t.Fatal("daily startup incomplete")
		}
	}
}

func checkArm(w *trafficWorkload, r *routeWindow, opening bool) {
	for i, h := range w.nodes {
		s := h.workspace
		c, err := s.currentConfig()
		routeCheck(w.t, err)
		if s.nodeID != [2]string{"node-a", "node-b"}[i] || s.ctx.Err() != nil ||
			s.guard == nil || s.guard.target != s.target || s.guard.ctx.Err() != nil {
			w.t.Fatal("invalid node or database session")
		}
		phase := 0
		if !opening {
			phase = 1
		}
		s.workbench.mu.Lock()
		r.RequestEvents[i][phase] = s.workbench.requests
		s.workbench.mu.Unlock()
		s.daily.mu.Lock()
		busy := len(s.daily.writers)+len(s.daily.builds) != 0
		s.daily.mu.Unlock()
		if busy || nextDailyRun(r.WarmStart, c.dailyTime).UnixMilli() != r.DailyDue[i] {
			w.t.Fatal("daily boundary changed")
		}
		if c.effectivePriceSchedule().Enabled {
			w.t.Fatal("unexpected external price schedule")
		}
		select {
		case <-s.lost():
			w.t.Fatal("lost session")
		default:
		}
		p := &s.probes
		p.mu.Lock()
		ready := p.running && len(p.jobs) == 0 && len(p.scans) > 0
		if !opening {
			// 与 A 同口径：前一条调度和窗内全部唤醒，避免把造数和关窗检查算进来。
			scans := p.scans
			for len(scans) > 1 && scans[1].At < r.Start.UnixMilli() {
				scans = scans[1:]
			}
			end := r.Start.Add(time.Duration(r.Seconds * float64(time.Second))).UnixMilli()
			for len(scans) > 0 && scans[len(scans)-1].At > end {
				scans = scans[:len(scans)-1]
			}
			r.Scans[i] = append([]routeScan(nil), scans...)
		}
		p.mu.Unlock()
		if !ready {
			w.t.Fatal("inactive or busy scheduler")
		}
	}
}
