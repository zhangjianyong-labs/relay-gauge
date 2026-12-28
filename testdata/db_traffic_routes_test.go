package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/logging"
	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
	"relaygauge/internal/testupstream"
)

// Separate the hourly sweep from the same scheduler's light queue reads.
// These wrappers forward all inputs unchanged, including coincident deadlines.
func (s *store) routeQueue(now time.Time, prune, pool bool) ([]int64, map[int64]bool, time.Time, error) {
	if prune {
		return s.pruneQueue(now, pool)
	}
	return s.probeQueue(now, false, pool)
}

func (s *store) pruneQueue(now time.Time, pool bool) ([]int64, map[int64]bool, time.Time, error) {
	return s.probeQueue(now, true, pool)
}

func (s *store) routeNext(id int64, now time.Time, prune bool) (*probeJob, time.Time, error) {
	if prune {
		return s.pruneSite(id, now)
	}
	return s.nextProbe(id, now)
}

func (s *store) pruneSite(id int64, now time.Time) (*probeJob, time.Time, error) {
	return s.nextProbe(id, now)
}

func installRanking(t *testing.T, s *store, db *sql.DB) {
	routeCheck(t, s.initialize(t.Context()))
	rankingMigration(t, db, "install")
}

func deferPrices(w *trafficWorkload, db *sql.DB) {
	_, err := db.Exec("UPDATE official_price_sync_runs SET next_at=UTC_TIMESTAMP(6)+INTERVAL 1 DAY,fill=0 WHERE id=1")
	routeCheck(w.t, err)
}

func routeCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal("route fixture operation failed")
	}
}

func setupRoutes(w *trafficWorkload, plan routePlan) {
	t := w.t
	ctx := t.Context()
	s := w.nodes[0].workspace
	for i, h := range w.nodes {
		h.workspace.probes.routeLog = &routeLog{node: i}
		h.workspace.endpointCheck = func(context.Context, string) error { return nil }
		h.workspace.probes.transport = func(node *proxysub.Node) http.RoundTripper {
			return relayTestTransport(func(req *http.Request) (*http.Response, error) {
				if node != nil {
					time.Sleep(4 * time.Millisecond)
				} else {
					time.Sleep(time.Millisecond)
				}
				const data = `{"data":[{"id":"gpt-5.5"},{"id":"gpt-6.2-astra"}]}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data))}, nil
			})
		}
	}
	sites, proxies := plan.Sites, plan.Proxies
	var groups []int64
	models := []string{trafficModel, trafficSlow}
	for i := range sites {
		name := fmt.Sprintf("site%d", i)
		url := "https://" + name + ".fixture.example"
		c, err := s.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: url, BaseURL: url + "/v1", Name: name, AccountID: "42", Session: []byte("{}")})
		routeCheck(t, err)
		for j := range 3 {
			alias := fmt.Sprintf("group%d", j)
			g, err := s.saveRelayGroup(ctx, relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: alias, RemoteKeyID: alias + "-id", Name: alias, Model: trafficModel, Models: models, APIKey: "traffic-secret", Multiplier: 1, StableID: true})
			routeCheck(t, err)
			groups = append(groups, g.ID)
			for _, model := range models {
				saveCodexRoutePassingWork(t, s, w.check, g.ID, model)
			}
		}
	}
	for _, model := range models {
		routeCheck(t, s.saveCodexModelChannels(model, groups))
	}
	key, _, err := s.issueCodexKey()
	routeCheck(t, err)
	w.clientKey = key
	_, err = s.endpointMigration(ctx, endpointMigrationInput{Action: "prepare"})
	routeCheck(t, err)
	migration, err := s.endpointMigration(ctx, endpointMigrationInput{Action: "activate", OldStopped: true, OldFenced: true, WorkersReady: true})
	routeCheck(t, err)
	if len(migration.Stations) != sites {
		t.Fatal("unexpected station count")
	}
	for _, h := range w.nodes {
		for j := range proxies {
			_, err := h.workspace.createProxyEndpoint(proxyEndpointInput{Name: fmt.Sprintf("p%03d", j), URL: fmt.Sprintf("http://127.0.0.1:%d", 30000+j)})
			routeCheck(t, err)
		}
	}
	for i, site := range migration.Stations {
		// Offset both nodes and stations, including the first regular deadlines.
		id := site.StationID
		routeCheck(t, s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			list, err := s.stationEndpoints(ctx, tx, id, true)
			if err != nil {
				return err
			}
			if len(list) != 1 {
				return fmt.Errorf("unexpected endpoint count")
			}
			alt := list[0]
			alt.ID, alt.Default, alt.BaseURL = 0, false, fmt.Sprintf("https://alt%d.fixture.example/v1", i)
			return s.saveStationEndpoint(ctx, tx, &alt)
		}))
		for _, h := range w.nodes {
			routeCheck(t, h.workspace.configureEgress(egressInput{StationID: id, Mode: "auto"}))
			time.Sleep(time.Second)
		}
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		var n int
		routeCheck(t, w.check.QueryRow(`SELECT COUNT(*) FROM station_egress_settings WHERE sequence_no=1 AND JSON_EXTRACT(CONVERT(snapshot USING utf8mb4),'$.probe.completed_at')>0 AND NOT blocked`).Scan(&n))
		if n == 2*sites {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("initial probes incomplete")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

type routePlan struct {
	Scenario                        string
	Sites, Proxies, Warmup, Seconds int
	Long                            bool
}

type routeWindow struct {
	databaseTrafficWindow
	WarmSeconds      float64
	Initial, Final   []routeState
	Rounds           []routeRound
	RankingReady     [2]bool
	Compression      [2][2]bool
	MySQL, Go        string
	Plan             routePlan
	WarmTrace, Trace []routeReceipt
	Matched          int
	Locks            [2]int64
}

type routeReceipt struct {
	Node, Tick, Active, Calls, Loopback int
	Station, Group, Endpoint            int64
	Proxy                               string
	DelayMS                             int64
	Outcome                             string
}

type routeRequest struct {
	routeReceipt
	id, model, base, proxy string
	inject                 bool
	cancel                 context.CancelFunc
}

type routeKey struct{}

// Count deliveries at the server, independently of attempts at the adapter.
// The test-only correlation header never goes outside the loopback pair.
var deliveries sync.Map

func receiveRoutes(t *testing.T, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Fixture-Request")
		if _, duplicate := deliveries.LoadOrStore(id, "https://"+r.Host+r.URL.Path); duplicate || id == "" {
			t.Error("unexpected loopback delivery")
		}
		next.ServeHTTP(w, r)
	})
}

// Inject only below routeTrip so the real status and transport error reach
// the completion observer. No request may fall through to the public network.
func routeClient(w *trafficWorkload, index int) {
	h := w.nodes[index]
	s := h.workspace
	loop, err := testupstream.NewLoopbackTransport(w.upstream.URL)
	routeCheck(w.t, err)
	lookup := func(key, model string) (responses.Upstream, error) {
		up, err := s.responsesUpstream(key, model)
		if err != nil {
			return up, err
		}
		trip, ok := up.Transport.(*routeTrip)
		if !ok {
			return responses.Upstream{}, responses.ErrUnavailable
		}
		trip.rt = relayTestTransport(func(r *http.Request) (*http.Response, error) {
			item := r.Context().Value(routeKey{}).(*routeRequest)
			item.Calls++
			item.base = strings.TrimSuffix(r.URL.String(), "/responses")
			item.Station, item.Group, item.Endpoint, item.proxy = up.StationID, up.GroupID, up.EndpointID, up.ProxyNodeID
			if item.base != up.BaseURL || r.Header.Get("Authorization") != "Bearer traffic-secret" {
				w.t.Error("unexpected relay target")
			}
			if up.ProxyNodeID != "" {
				item.Proxy = up.ProxyName
			}
			if item.inject {
				switch item.Tick {
				case 0, 1, 2:
					return nil, relaytransport.ErrUnavailable
				case 3:
					item.cancel()
					return nil, context.Canceled
				}
			}
			r.Header.Set("X-Fixture-Request", item.id)
			return loop.RoundTrip(r)
		})
		return up, nil
	}
	h.responses = responses.NewProxy(s.authorizeCodexKey, lookup, nil)
	h.responses.SetLiveObserver(h.activeRequests.update)
}

func routeBacklog(w *trafficWorkload) int {
	var dirty int
	routeCheck(w.t, w.check.QueryRow("SELECT COUNT(*) FROM ("+rankingPendingSQL+") pending_routes").Scan(&dirty))
	return w.backlog() + dirty
}

// Bind each HTTP input to its accepted ID and compare against the independent
// persisted record, including the actual endpoint, proxy and number of sends.
func matchRoutes(w *trafficWorkload, requests []routeRequest, history int) int {
	t := w.t
	byID := make(map[string]*routeRequest)
	for i := range requests {
		item := &requests[i]
		byID[item.id] = item
	}
	rows, err := w.check.Query(`SELECT r.id,r.status,r.model,n.node_id,s.station_id,r.group_id,ep.endpoint_id,ep.base_url,COALESCE(e.proxy_node_id,'')
 FROM codex_relay_requests r JOIN codex_relay_request_nodes n ON n.request_id=r.id
 JOIN codex_relay_request_stations s ON s.request_id=r.id JOIN codex_request_endpoints ep ON ep.request_id=r.id
 JOIN codex_relay_request_egress e ON e.request_id=r.id WHERE r.finished_at IS NOT NULL`)
	routeCheck(t, err)
	defer rows.Close()
	matched, total := 0, 0
	for rows.Next() {
		var id, status, model, node, base, proxy string
		var station, group, endpoint int64
		routeCheck(t, rows.Scan(&id, &status, &model, &node, &station, &group, &endpoint, &base, &proxy))
		total++
		item := byID[id]
		if item != nil && item.Calls == 1 && item.Outcome == status && item.model == model &&
			node == w.nodes[item.Node].workspace.nodeID && station == item.Station && group == item.Group &&
			endpoint == item.Endpoint && base == item.base && proxy == item.proxy {
			delete(byID, id)
			matched++
		}
	}
	routeCheck(t, rows.Err())
	if total != history+len(requests) || matched != len(requests) || len(byID) != 0 {
		t.Errorf("terminal rows=%d matched=%d expected=%d", total, matched, len(requests))
	}
	return matched
}

func runRoutes(w *trafficWorkload, scenario string, seconds, history int) (trafficWork, []routeReceipt, int) {
	t := w.t
	count := 0
	if scenario == "relay" || scenario == "fault" {
		count = seconds - 4
	}
	requests := make([]routeRequest, 2*count)
	var relay, accept, route, finish trafficTimings
	var active [2]atomic.Int32
	var pending sync.WaitGroup
	for _, h := range w.nodes {
		h.responses.SetRecorder(func(record responses.RequestRecord) error {
			phase := &finish
			switch record.WriteStep() {
			case responses.AcceptRequest:
				phase = &accept
				var i int
				if _, err := fmt.Sscanf(record.HTTPRequestID, "route-%d", &i); err != nil {
					return err
				}
				requests[i].id = record.ID
			case responses.RouteAfterAcceptance:
				phase = &route
			}
			start := phase.begin()
			err := h.workspace.recordCodexRequest(record)
			phase.record(start, err == nil)
			return err
		})
	}
	result := trafficWork{BacklogBefore: routeBacklog(w), History: history}
	start := time.Now()
	for tick := range count {
		at := start.Add(time.Duration(tick) * time.Second)
		time.Sleep(time.Until(at))
		for node, model := range []string{trafficModel, trafficSlow} {
			scheduled := at
			if scenario == "fault" && history > 0 && node == 1 {
				scheduled = at.Add(250 * time.Millisecond)
			}
			pending.Go(func() {
				time.Sleep(time.Until(scheduled))
				i := tick*2 + node
				item := &requests[i]
				item.model = model
				item.inject = scenario == "fault" && history > 0
				item.Node, item.Tick = node, tick
				ctx := context.WithValue(t.Context(), routeKey{}, item)
				ctx, item.cancel = context.WithCancel(ctx)
				defer item.cancel()
				req := httptest.NewRequestWithContext(logging.WithRequestID(ctx, fmt.Sprintf("route-%d", i)), "POST", "/v1/responses",
					strings.NewReader(`{"model":"`+model+`","input":"synthetic prompt","stream":true}`))
				req.Header.Set("Authorization", "Bearer "+w.clientKey)
				req.Header.Set("Content-Type", "application/json")
				item.Active = int(active[node].Add(1))
				defer active[node].Add(-1)
				if item.Active > 16 {
					t.Error("overload")
					return
				}
				began := relay.begin()
				item.DelayMS = began.Sub(scheduled).Milliseconds()
				response := callWeb(w.nodes[node], req, nil)
				ok := response.Code == 200 && bytes.Contains(response.Body.Bytes(), []byte(`"response.completed"`))
				switch {
				case ok:
					item.Outcome = "success"
				case response.Code == 502:
					item.Outcome = "error"
				case ctx.Err() != nil:
					item.Outcome = "disconnected"
				}
				relay.record(began, ok)
			})
		}
	}
	end := start.Add(time.Duration(seconds) * time.Second)
	if count > 0 {
		stop := end.Add(-4 * time.Second)
		time.Sleep(time.Until(stop))
		result.BacklogAtStop = routeBacklog(w)
		pending.Wait()
		for routeBacklog(w) > 0 && time.Now().Before(end) {
			time.Sleep(25 * time.Millisecond)
		}
		result.DrainMS = time.Since(stop).Milliseconds()
	}
	time.Sleep(time.Until(end))
	result.BacklogAfter = routeBacklog(w)
	result.Drained = result.BacklogAfter == 0
	result.Relay, result.StartWrite, result.RouteWrite, result.FinishWrite = relay.summary(), accept.summary(), route.summary(), finish.summary()
	result.BillingCalls = w.billingCalls.Swap(0)
	snapshot := w.snapshot()
	result.Queued, result.Matched = snapshot.queued, snapshot.matched
	result.Terminal, result.TerminalErrors = snapshot.terminal-history, snapshot.failed
	trace := make([]routeReceipt, len(requests))
	for i, item := range requests {
		if target, ok := deliveries.LoadAndDelete(item.id); ok {
			if target != item.base+"/responses" {
				t.Error("received wrong route")
			}
			item.Loopback++
		}
		trace[i] = item.routeReceipt
	}
	deliveries.Range(func(_, _ any) bool { t.Error("unmatched delivery"); return false })
	return result, trace, matchRoutes(w, requests, history)
}

func routeLocks(t *testing.T, o trafficObserver) int64 {
	var count int64
	routeCheck(t, o.QueryRowContext(t.Context(), "SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME='Innodb_row_lock_waits'").Scan(&count))
	return count
}

func TestRouteTrafficMySQL(t *testing.T) {
	var r routeWindow
	routeCheck(t, json.Unmarshal([]byte(os.Getenv("ROUTE_PLAN")), &r.Plan))
	plan := r.Plan
	meters := [2]*dbtraffic.Meter{{}, {}}
	observer := newTrafficObserver(t)
	w := newTrafficWorkload(t, meters)
	defer w.close()
	setupRoutes(w, plan)
	r.Go = runtime.Version()
	routeCheck(t, w.check.QueryRow("SELECT SUBSTRING_INDEX(VERSION(),'-',1)").Scan(&r.MySQL))
	r.Initial = routeStates(w)
	if plan.Scenario == "quiet" {
		for _, row := range r.Initial {
			routeCheck(t, w.nodes[row.Node].workspace.configureEgress(egressInput{StationID: row.Station, Version: row.Version, Mode: "stop"}))
		}
	}
	for i := range w.nodes {
		routeClient(w, i)
		s := w.nodes[i].workspace
		r.Compression[i] = [2]bool{negotiatedCompression(t, s.db), negotiatedCompression(t, s.rankingDB)}
	}
	start := time.Now()
	r.Warmup, r.WarmTrace, _ = runRoutes(w, plan.Scenario, plan.Warmup, 0)
	r.WarmSeconds = time.Since(start).Seconds()
	if plan.Scenario == "idle" && !plan.Long {
		advanceRoutes(w, r.Initial)
	}
	var checkID uint64
	routeCheck(t, w.check.QueryRow("SELECT CONNECTION_ID()").Scan(&checkID))
	observer.waitForCheckIdle(t, checkID)
	w.checkMeter.Drain()
	r.Locks[0] = routeLocks(t, observer)
	r.Before = observer.snapshot(t)
	for i, m := range meters {
		for _, row := range m.Drain().Rows {
			if row.Pool == "ranking" && row.SQL > 0 && row.Received > 0 && row.Sent > 0 {
				r.RankingReady[i] = true
			}
			if row.Pool == "main" && row.SQL > 0 && row.Received > 0 && row.Sent > 0 {
				r.MainReady[i] = true
			}
		}
	}
	r.Start = time.Now()
	r.Work, r.Trace, r.Matched = runRoutes(w, plan.Scenario, plan.Seconds, r.Warmup.Terminal)
	observer.waitForCheckIdle(t, checkID)
	r.Seconds = time.Since(r.Start).Seconds()
	for i, m := range meters {
		r.Nodes[i] = m.Drain()
		select {
		case <-w.nodes[i].workspace.lost():
			t.Error("lost session")
		default:
		}
	}
	r.Checks = w.checkMeter.Drain().Total
	r.After = observer.snapshot(t)
	r.Locks[1] = routeLocks(t, observer)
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
