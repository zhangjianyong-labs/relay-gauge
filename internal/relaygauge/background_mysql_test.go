package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/proxysub"
	"relaygauge/internal/responses"
)

func meteredScheduler(t *testing.T) (*store, *dbtraffic.Meter) {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{8}, 32)
	config := preflightTestTarget(t, db)
	config.Target = enrollTestDatabase(t, db, key)
	meter := new(dbtraffic.Meter)
	config.meter = meter
	pool, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	s, err := startTestStoreOnNode(t, pool, config.Target, key, "background")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s, meter
}

func TestBackgroundIdleMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	newHandler(s, false)
	time.Sleep(500 * time.Millisecond)
	meter.Drain()
	time.Sleep(2400 * time.Millisecond)
	if got := meter.Drain().Total; got.SQL > 1 {
		t.Fatalf("empty queues did work before peer discovery: %d SQL, %d bytes", got.SQL, got.Sent+got.Received)
	}
}

func TestBackgroundProbeCacheMySQL(t *testing.T) {
	for _, tc := range []struct{ sites, groups, wakes int }{{1, 1, 1}, {3, 1, 1}, {1, 6, 1}, {1, 1, 12}} {
		t.Run(fmt.Sprintf("sites%d_groups%d_wakes%d", tc.sites, tc.groups, tc.wakes), func(t *testing.T) {
			s, meter := meteredScheduler(t)
			var requests atomic.Int64
			s.probes.transport = func(*proxysub.Node) http.RoundTripper {
				return relayTestTransport(func(r *http.Request) (*http.Response, error) {
					requests.Add(1)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
				})
			}
			cost := func(label string) dbtraffic.Counts {
				t.Helper()
				got := meter.Drain().Total
				t.Logf("%s: SQL=%d failed=%d bytes=%d requests=%d", label, got.SQL, got.Failed, got.Sent+got.Received, requests.Load())
				return got
			}
			checkStable := func(label string, want int64) {
				t.Helper()
				got := cost(label)
				if got.SQL != 0 || got.Failed != 0 || got.Sent != 0 || got.Received != 0 {
					t.Fatalf("%s: unchanged route should have no database traffic", label)
				}
				if n := requests.Load(); n != want {
					t.Fatalf("%s: got %d requests, want %d", label, n, want)
				}
			}
			meter.Drain()
			var input StationInput
			var id int64
			for i := range tc.sites {
				input = StationInput{Name: fmt.Sprintf("probe%d", i), BaseURL: "https://probe.example.test/v1"}
				for g := range tc.groups {
					input.Groups = append(input.Groups, GroupInput{Name: fmt.Sprintf("group%d", g), Model: "gpt-5", APIKey: "fixture", Multiplier: 1})
				}
				v, err := s.saveStation(input)
				if err != nil {
					t.Fatal(err)
				}
				site := v.(stationView)
				id = site.ID
				for j := range site.Groups {
					input.Groups[j].ID = site.Groups[j].ID
				}
				if err := s.configureEgress(egressInput{StationID: id, Mode: "auto"}); err != nil {
					t.Fatal(err)
				}
			}
			wait := func(count int64) {
				t.Helper()
				for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(15 * time.Millisecond) {
					if requests.Load() < count {
						continue
					}
					v, err := s.egressView()
					if err != nil {
						t.Fatal(err)
					}
					completed := 0
					for _, e := range v.Sites {
						if e.Probe.Status == "waiting" {
							completed++
						}
					}
					if completed == tc.sites {
						return
					}
				}
				t.Fatalf("expected %d simulated requests, got %d", count, requests.Load())
			}
			round := int64(3 * (1 + tc.groups))
			first := round * int64(tc.sites)
			wait(first)
			time.Sleep(150 * time.Millisecond)
			cost("enable")
			for range tc.wakes {
				s.probes.wakeUp()
				time.Sleep(15 * time.Millisecond)
			}
			checkStable("not due", first)
			input.ID = &id
			input.Groups[0].APIKey = "changed-fixture"
			if _, err := s.saveStation(input); err != nil {
				t.Fatal(err)
			}
			wait(first + round)
			if requests.Load() != first+round {
				t.Fatal("config update probed unrelated sites")
			}
			cost("change")
			// Move just the next five-minute boundary into this short window.
			view, err := s.egressView()
			if err != nil {
				t.Fatal(err)
			}
			var current siteEgress
			for _, site := range view.Sites {
				if site.StationID == id {
					current = site
				}
			}
			if d := time.Until(time.UnixMilli(current.Next)); d < 295*time.Second || d > 300*time.Second {
				t.Fatalf("period after change: %v", d)
			}
			due := time.Now().Add(400 * time.Millisecond)
			armProbe(s, id, due)
			wait(first + 2*round)
			if late := time.Since(due); late < -time.Millisecond || late > time.Second {
				t.Fatalf("periodic refresh: offset=%v requests=%d", late, requests.Load())
			}
			checkStable("due", first+2*round)
			s.observeTrip(trafficKey{station: id, version: current.Version}, egressSnapshot{selectionVersion: current.SelectionVersion}, &routeTrip{status: 500}, false, 0)
			wait(first + 3*round)
			checkStable("early", first+3*round)
		})
	}
}

func TestBackgroundRankingMySQL(t *testing.T) {
	s, other, db := testNodePair(t)
	s.rankingDB = db
	day := beijingDay(time.Now()).Add(-72 * time.Hour)
	for _, node := range []*store{s, other} {
		if err := node.recordCodexRequest(responses.RequestRecord{ID: node.nodeID, Model: "gpt-5", Protocol: "responses", StartedAt: day, Status: "success", FinishedAt: day.Add(time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec("DELETE FROM codex_daily_state"); err != nil {
		t.Fatal(err)
	}
	s.startRankingWorker()
	waitDailyReady(t, db, 3)
	now := time.Now().UTC()
	if err := s.recordCodexRequest(responses.RequestRecord{ID: "today", StartedAt: now, Status: "error", FinishedAt: now}); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err := db.QueryRow(`SELECT COUNT(*)=3 AND SUM(node_id=? AND start_day=? AND complete)=1
 AND SUM(node_id=? AND start_day=? AND complete)=1 AND SUM(node_id=? AND start_day=? AND complete)=1
 FROM codex_daily_state`, s.nodeID, dayName(day), other.nodeID, dayName(day), s.nodeID, dayName(day.Add(48*time.Hour))).Scan(&valid); err != nil || !valid {
		t.Fatal("expected both owners' history and the local empty day", err)
	}
	if err := db.QueryRow("SELECT SUM(requests)=2 FROM codex_daily_stats").Scan(&valid); err != nil || !valid {
		t.Fatal("expected both owners' historical requests", err)
	}
}

func waitDailyReady(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		var n int
		if err := db.QueryRow("SELECT COUNT(*) FROM codex_daily_state WHERE complete AND published_revision=revision").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == want {
			return
		}
	}
	t.Fatal("missing completed node-days")
}

// "requests" includes schema checks as well as actual request reads. Observe
// the startup statements on their way to the real, metered MySQL connection.
type startupReadConnector struct {
	driver.Connector
	cutover, schema, recovery, rates atomic.Int64
}

type startupReadConn struct {
	dbtraffic.MySQLConn
	reads *startupReadConnector
}

func (c *startupReadConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &startupReadConn{conn.(dbtraffic.MySQLConn), c}, nil
}

func (c *startupReadConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	switch {
	case strings.Contains(q, "information_schema.tables") && strings.Contains(q, "'independent_node_cutover'"):
		c.reads.cutover.Add(1)
	case strings.Contains(q, localRunning):
		c.reads.recovery.Add(1)
	case strings.Contains(q, "r.status='success' AND r.finished_at BETWEEN") && strings.Contains(q, codexNodeScopeSQL):
		c.reads.rates.Add(1)
	}
	return c.MySQLConn.QueryContext(ctx, q, args)
}

func (c *startupReadConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(q, "FROM codex_relay_requests LIMIT 0") {
		c.reads.schema.Add(1)
	}
	return c.MySQLConn.ExecContext(ctx, q, args)
}

func TestBackgroundRecoveryMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{8}, 32)
	settings := preflightTestTarget(t, db)
	target := enrollTestDatabase(t, db, key)
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr = "unix", settings.Socket
	cfg.DBName, cfg.User, cfg.Passwd = settings.Database, settings.User, settings.Password
	cfg.InterpolateParams, cfg.ParseTime = true, true
	meter := new(dbtraffic.Meter)
	connector, err := meter.Connector(t.Context(), cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	reads := &startupReadConnector{Connector: connector}
	pool := sql.OpenDB(reads)
	defer pool.Close()
	s, err := startTestStoreOnNode(t, pool, target, key, "background")
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()

	var total int64
	for _, row := range meter.Drain().Rows {
		if row.Business == "requests" && row.Kind == "read" {
			total += row.SQL
		}
	}
	cutover, schema := reads.cutover.Load(), reads.schema.Load()
	recovery, rates := reads.recovery.Load(), reads.rates.Load()
	// The cutover metadata read no longer names the requests table.
	if total != 3 || cutover != 1 || schema != 1 || recovery != 1 || rates != 1 {
		t.Fatalf("empty startup: %d request reads, want 3; cutover=%d schema=%d recovery=%d rates=%d, want one each", total, cutover, schema, recovery, rates)
	}
	time.Sleep(time.Second)
	if got := meter.Drain().Total.SQL; got != 0 {
		t.Fatalf("idle after startup: %d SQL", got)
	}
}

func TestBackgroundPriceDeadlineMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	attempts := make(chan time.Time, 2)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case attempts <- time.Now():
		default:
		}
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	view, err := s.createProxyEndpoint(proxyEndpointInput{Name: "fixture", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.configurePrices(&view.Nodes[0].ID, false); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err = db.Exec("UPDATE official_price_sync_runs SET lease_until=UTC_TIMESTAMP()+INTERVAL 1 DAY WHERE id=1"); err != nil {
		t.Fatal(err)
	}
	// Set a near local deadline without waiting for a wall-clock minute.
	s.priceState.mu.Lock()
	s.priceState.plan = priceSchedule{true, "03:00"}
	s.priceState.next = start.Add(600 * time.Millisecond)
	s.priceState.mu.Unlock()
	s.group.Add(1)
	go s.schedulePrices()
	select {
	case when := <-attempts:
		if when.Sub(start) < 590*time.Millisecond {
			t.Fatal("price claimed early")
		}
	case <-time.After(1600 * time.Millisecond):
		t.Fatal("missed scheduled check")
	}
	select {
	case <-attempts:
		t.Fatal("skipped price-specific retry delay")
	case <-time.After(350 * time.Millisecond):
	}
}

func TestBackgroundSubscriptionMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	attempts := make(chan time.Time, 3)
	s.proxySubscriptionFetcher = func(context.Context, string) ([]byte, error) {
		select {
		case attempts <- time.Now():
		default:
		}
		return nil, io.ErrUnexpectedEOF
	}
	v, err := s.createProxySubscription(t.Context(), proxySubscriptionInput{Name: "fixture", URL: "https://proxy.example.test/sub"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-attempts:
	default:
		t.Fatal("missing initial fetch")
	}
	id := v.Subscriptions[0].ID
	start := time.Now()
	if _, err = db.Exec(`UPDATE proxy_subscriptions SET last_refresh_at=UTC_TIMESTAMP(3)-INTERVAL 6 HOUR+INTERVAL 500000 MICROSECOND WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err = s.updateProxySubscription(t.Context(), id, proxySubscriptionInput{Name: "fixture", AutoRefreshHours: 6}); err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-attempts:
		if at.Sub(start) < 490*time.Millisecond {
			t.Fatal("subscription refreshed early")
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("missed new refresh deadline")
	}
	select {
	case <-attempts:
		t.Fatal("persisted failure should advance deadline")
	case <-time.After(250 * time.Millisecond):
	}
}

func TestBackgroundUnroutedRecoveryMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	if _, err := s.db.Exec(`INSERT INTO pelican_recovery_plans(station_id,group_id,model,phase,due_at)
 VALUES(1,1,'gpt-5','waiting',UTC_TIMESTAMP(3))`); err != nil {
		t.Fatal(err)
	}
	autoSettingsAPI(t, s, `,"auto_pelican_enabled":true`)
	time.Sleep(500 * time.Millisecond)
	meter.Drain()
	time.Sleep(1500 * time.Millisecond)
	if got := meter.Drain().Total; got.SQL > 1 {
		t.Fatalf("unrouted plan repeatedly scanned: %d SQL", got.SQL)
	}
}
