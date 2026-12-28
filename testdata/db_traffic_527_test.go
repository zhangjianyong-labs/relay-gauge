// 装配到临时导出树，复用冻结的 runRoutes、routeStates、pageEvents。
package relaygauge

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

type publication struct {
	Published                      bool
	Completed, Selection, Endpoint int64
	Proxy                          string
}

type requestEvidence struct {
	BeganAt, CheckAt, SentAt, Selection                                        int64
	RelayNS, StartWriteNS, LookupNS, BeforeSendNS, RouteWriteNS, FinishWriteNS int64
}

type routeScan struct {
	At, Done, Next, HourDue int64
	Dirty, Hourly           bool
}

type windowEvidence struct {
	WarmStart         time.Time
	StoppedAt, TailMS int64
	WaitNS            [2]map[string][]int64
	Scans             [2][]routeScan
	Page              *pageEvidence
	Busy, Timeout     [2]int
}

func observeLookup(up *responses.Upstream, elapsed time.Duration) {
	before := up.BeforeSend
	if before == nil {
		return
	}
	up.BeforeSend = func(ctx context.Context) error {
		item := ctx.Value(routeKey{}).(*routeRequest)
		item.LookupNS = elapsed.Nanoseconds()
		began := time.Now()
		item.CheckAt = began.UnixMilli()
		err := before(ctx)
		item.BeforeSendNS = time.Since(began).Nanoseconds()
		return err
	}
}

func routeProvider(plan routePlan) string {
	if plan.Scenario == "workspace" || plan.Scenario == "quiet" {
		return browserNewAPIProvider
	}
	return "newapi"
}

// 除观察者外，边界上不能另有活跃前台会话。仍以逐池收发对账为准。
func busySessions(t *testing.T, o trafficObserver) int {
	const query = `SELECT COUNT(*) FROM performance_schema.threads
    WHERE TYPE='FOREGROUND' AND PROCESSLIST_ID <> CONNECTION_ID()
    AND PROCESSLIST_COMMAND NOT IN ('Sleep','Daemon')`
	deadline := time.Now().Add(100 * time.Millisecond)
	for {
		var n int
		routeCheck(t, o.QueryRowContext(t.Context(), query).Scan(&n))
		if n == 0 || time.Now().After(deadline) {
			return n
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRouteTrafficMySQL(t *testing.T) {
	var r routeWindow
	routeCheck(t, json.Unmarshal([]byte(os.Getenv("ROUTE_PLAN")), &r.Plan))
	plan := r.Plan
	meters := [2]*dbtraffic.Meter{{}, {}}
	var waits [2]poolWaits
	observer := newTrafficObserver(t)
	w := newTrafficWorkloadWithPools(t, meters, defaultTrafficPolicy(t), &waits)
	defer w.close()
	setupRoutes(w, plan)
	r.Go = runtime.Version()
	routeCheck(t, w.check.QueryRow("SELECT SUBSTRING_INDEX(VERSION(),'-',1),@@SESSION.wait_timeout").Scan(&r.MySQL, &r.Timeout[0]))
	routeCheck(t, observer.QueryRowContext(t.Context(), "SELECT @@SESSION.wait_timeout").Scan(&r.Timeout[1]))
	if min(r.Timeout[0], r.Timeout[1]) < plan.Seconds+plan.Warmup+60 {
		t.Fatal("insufficient observer lifetime")
	}
	r.Initial = routeStates(w)
	control := plan.Scenario == "quiet" || plan.Scenario == "workspace"
	if control {
		stopRoutes(w, r.Initial)
		r.StoppedAt = time.Now().UnixMilli()
	}
	for i, h := range w.nodes {
		routeClient(w, i)
		s := h.workspace
		r.Compression[i] = [2]bool{negotiatedCompression(t, s.db), negotiatedCompression(t, s.rankingDB)}
	}
	var pages *routePages
	if plan.Scenario == "workspace" {
		pages = openRoutePages(w)
		defer pages.cancel()
	}
	if control {
		time.Sleep(8 * time.Second)
	}
	before := w.snapshot()
	r.WarmStart = time.Now()
	r.Warmup, r.WarmTrace, _ = runRoutes(w, plan, routeWarmup, before, r.WarmStart, pages)
	r.WarmSeconds = time.Since(r.WarmStart).Seconds()
	before = w.snapshot()
	checkArm(w, &r, true)
	var checkID uint64
	routeCheck(t, w.check.QueryRow("SELECT CONNECTION_ID()").Scan(&checkID))
	observer.waitForCheckIdle(t, checkID)
	w.checkMeter.Drain()
	r.Busy[0] = busySessions(t, observer)
	if r.Busy[0] != 0 {
		t.Fatal("busy at opening boundary")
	}
	r.Locks[0] = routeLocks(t, observer)
	r.Before = observer.snapshot(t)
	for i, m := range meters {
		for _, row := range m.Drain().Rows {
			if row.SQL > 0 && row.Received > 0 && row.Sent > 0 {
				if row.Pool == "ranking" {
					r.RankingReady[i] = true
				}
				if row.Pool == "main" {
					r.MainReady[i] = true
				}
			}
		}
		waits[i].swap(make(map[string][]int64))
	}
	// 同一原点用于记录、发令、停发和排空，独立尾检不另起计时。
	r.Start = time.Now()
	r.Work, r.Trace, r.Matched = runRoutes(w, plan, routeSample, before, r.Start, pages)
	observer.waitForCheckIdle(t, checkID)
	r.Busy[1] = busySessions(t, observer)
	elapsed := time.Since(r.Start)
	r.Seconds = elapsed.Seconds()
	r.TailMS = elapsed.Milliseconds() - int64(plan.Seconds)*1000
	for i, m := range meters {
		r.Nodes[i] = m.Drain()
		r.WaitNS[i] = waits[i].swap(nil)
	}
	r.Checks = w.checkMeter.Drain().Total
	r.After = observer.snapshot(t)
	r.Locks[1] = routeLocks(t, observer)
	if pages != nil {
		r.Page = pages.close()
	}
	checkArm(w, &r, false)
	r.Final = routeStates(w)
	for _, h := range w.nodes {
		log := h.workspace.probes.routeLog
		log.Lock()
		r.Rounds = append(r.Rounds, log.rounds...)
		log.Unlock()
	}
	data, err := json.Marshal(r)
	routeCheck(t, err)
	t.Logf("ROUTE_WINDOW %s", data)
}

type pageEvidence struct {
	Opened, Closed         int64
	Changes, Quotes, Beats [2][]int64
	Unchanged              [2]bool
}

type routePages struct {
	pageEvidence
	w                *trafficWorkload
	cancel           context.CancelFunc
	streams          sync.WaitGroup
	next             time.Time
	tick             int
	versions, quotes [2][]byte
}

type routeStream struct {
	pageEvents
	beats  []int64
	opened chan struct{}
}

func (s *routeStream) Flush() {
	first, revision := !s.ready, s.revision
	s.pageEvents.Flush()
	if !first && revision != s.revision {
		s.invalid = true
	}
	if first && s.ready {
		close(s.opened)
	} else {
		s.beats = append(s.beats, time.Now().UnixMilli())
	}
}

func openRoutePages(w *trafficWorkload) *routePages {
	ctx, cancel := context.WithCancel(w.t.Context())
	p := &routePages{w: w, cancel: cancel}
	w.t.Cleanup(cancel)
	w.trafficGroup, w.generation.GroupID = 1, 2
	paths := w.visits(1)[0]
	for i, h := range w.nodes {
		stream := &routeStream{pageEvents: pageEvents{ResponseRecorder: httptest.NewRecorder(), changes: make(chan uint64, 1)}, opened: make(chan struct{})}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/workbench/events", nil)
		req.AddCookie(w.cookies[i])
		p.streams.Go(func() {
			h.ServeHTTP(stream, req)
			p.Beats[i] = stream.beats
			p.Unchanged[i] = ctx.Err() != nil && stream.Code == 200 && stream.ready && !stream.invalid && !stream.changed && stream.Body.Len() == 0
		})
		select {
		case <-stream.opened:
		case <-time.After(2 * time.Second):
			w.t.Fatal("missing workbench stream")
		}
		for _, path := range paths {
			data := p.read(i, httptest.NewRequest(http.MethodGet, path, nil))
			if path == "/api/workbench/changes" {
				if !w.validRead(path, data, i) {
					w.t.Fatal("missing page versions")
				}
				p.versions[i] = data
			}
		}
		p.quotes[i] = p.quote(i)
	}
	now := time.Now()
	p.Opened = now.UnixMilli()
	p.next = now.Add(30 * time.Second)
	return p
}

func (p *routePages) read(i int, req *http.Request) []byte {
	res := callWeb(p.w.nodes[i], req, p.w.cookies[i])
	if res.Code != 200 || !json.Valid(res.Body.Bytes()) {
		p.w.t.Fatal("invalid workbench response")
	}
	return res.Body.Bytes()
}

func (p *routePages) quote(i int) []byte {
	data := p.read(i, newWebJSON("/api/relay/quotes/check", "{}"))
	var rows []struct {
		Station                           int64 `json:"station_id"`
		Ready, Running, Personal, Overdue bool
	}
	routeCheck(p.w.t, json.Unmarshal(data, &rows))
	seen := map[int64]bool{}
	for _, q := range rows {
		if q.Ready || q.Running || q.Personal || q.Overdue || q.Station <= 0 {
			p.w.t.Fatal("unexpected quote task")
		}
		seen[q.Station] = true
	}
	if len(rows) != 4 || len(seen) != 4 {
		p.w.t.Fatal("missing browser stations")
	}
	return data
}

// 首载和首次扩展检查不计入窗口；预热与采样之间不重置订阅或定时器。
func (p *routePages) watch(start time.Time, seconds int) {
	if p == nil {
		return
	}
	end := start.Add(time.Duration(seconds) * time.Second)
	for p.next.Before(end) {
		time.Sleep(time.Until(p.next))
		p.tick++
		for i := range p.w.nodes {
			p.Changes[i] = append(p.Changes[i], time.Now().UnixMilli())
			data := p.read(i, httptest.NewRequest(http.MethodGet, "/api/workbench/changes", nil))
			if !bytes.Equal(data, p.versions[i]) {
				p.w.t.Error("workbench changed")
			}
			if p.tick%2 == 0 {
				p.Quotes[i] = append(p.Quotes[i], time.Now().UnixMilli())
				if !bytes.Equal(p.quote(i), p.quotes[i]) {
					p.w.t.Error("quote state changed")
				}
			}
		}
		p.next = p.next.Add(30 * time.Second)
	}
}

func (p *routePages) close() *pageEvidence {
	p.cancel()
	p.streams.Wait()
	p.Closed = time.Now().UnixMilli()
	return &p.pageEvidence
}
