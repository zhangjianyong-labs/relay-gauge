package relaygauge

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
)

// Only the probe scheduler uses the metered connection. Fixture setup uses
// a separate connection; live workbench reads are included in the measurement.
func probeCostStores(t *testing.T) (*store, *store, *dbtraffic.Meter) {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func(pool *sql.DB) *store {
		s, err := connectStore(t.Context(), pool, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.conn.Close() })
		if err := s.verifyDatabase(t.Context(), target); err != nil {
			t.Fatal(err)
		}
		s.nodeID = "probe-cost"
		return s
	}
	fixture := open(db)
	if err := fixture.initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	fixture.ctx = t.Context()
	if err := fixture.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	cfg := preflightTestTarget(t, db)
	cfg.meter = new(dbtraffic.Meter)
	pool, err := cfg.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return fixture, open(pool), cfg.meter
}

func TestSiteProbeCostMySQL(t *testing.T) {
	for _, tc := range []struct{ sites, groups, wakes int }{{1, 1, 1}, {3, 1, 1}, {1, 6, 1}, {1, 1, 12}} {
		t.Run(fmt.Sprintf("sites%d_groups%d_wakes%d", tc.sites, tc.groups, tc.wakes), func(t *testing.T) {
			fixture, s, meter := probeCostStores(t)
			var input StationInput
			for i := range tc.sites {
				input = StationInput{Name: fmt.Sprintf("site%d", i), BaseURL: "https://initial.example.test/v1"}
				for g := range tc.groups {
					input.Groups = append(input.Groups, GroupInput{Name: fmt.Sprintf("group%d", g), Model: "gpt-5", APIKey: "fixture", Multiplier: 1})
				}
				v, err := fixture.saveStation(input)
				if err != nil {
					t.Fatal(err)
				}
				site := v.(stationView)
				input.ID = &site.ID
				for j := range site.Groups {
					input.Groups[j].ID = site.Groups[j].ID
				}
				if err := fixture.configureEgress(egressInput{StationID: site.ID, Mode: "auto"}); err != nil {
					t.Fatal(err)
				}
			}

			s.probes.init()
			var calls, changed atomic.Int64
			s.probes.transport = func(*proxysub.Node) http.RoundTripper {
				return relayTestTransport(func(r *http.Request) (*http.Response, error) {
					calls.Add(1)
					if r.URL.Host == "changed.example.test" {
						changed.Add(1)
					}
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
				})
			}
			s.ctx = t.Context()
			if err := s.syncConfig(t.Context()); err != nil {
				t.Fatal(err)
			}
			meter.Drain()
			s.group.Add(1)
			go s.scheduleProbes()
			t.Cleanup(s.group.Wait)

			round := int64(3 * (1 + tc.groups))
			wait := func(seq int64, due time.Time) {
				t.Helper()
				for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					view, err := s.egressView()
					if err != nil || len(view.Sites) != tc.sites {
						t.Fatalf("egress sites=%d: %v", len(view.Sites), err)
					}
					done := 0
					for _, e := range view.Sites {
						want := int64(1)
						if e.StationID == *input.ID {
							want = seq
						}
						if e.Probe.Status != "waiting" || e.seq != want {
							continue
						}
						checkProbeCostResult(t, e, want, tc.groups, due)
						done++
					}
					if done == tc.sites {
						return
					}
				}
				t.Fatal("probe did not finish")
			}
			check := func(want, fresh int64) {
				t.Helper()
				got := meter.Drain().Total
				n, f := calls.Swap(0), changed.Swap(0)
				t.Logf("SQL=%d sent=%d received=%d requests=%d changed=%d", got.SQL, got.Sent, got.Received, n, f)
				if got.SQL != 0 || got.Sent != 0 || got.Received != 0 || got.Failed != 0 || n != want || f != fresh {
					t.Fatalf("expected %d probes (%d changed) and no database traffic", want, fresh)
				}
			}
			wait(1, time.Time{})
			check(round*int64(tc.sites), 0)
			for range tc.wakes {
				time.Sleep(120 * time.Millisecond / time.Duration(tc.wakes))
				s.probes.wakeUp()
			}
			check(0, 0)
			input.BaseURL = "https://changed.example.test/v1"
			if _, err := s.saveStation(input); err != nil {
				t.Fatal(err)
			}
			wait(2, time.Time{})
			if calls.Swap(0) != round || changed.Swap(0) != round {
				t.Fatal("expected a refresh of only the changed site")
			}
			meter.Drain()
			due := time.Now().Add(300 * time.Millisecond)
			armProbe(s, *input.ID, due)
			wait(3, due)
			check(round, round)
		})
	}
}

// Advance only the fixture deadline, leaving real timers, dispatch, transport
// and workbench observation in place.
func armProbe(s *store, station int64, due time.Time) {
	s.probes.mu.Lock()
	s.probes.sites[station].Next = due.UnixMilli()
	s.probes.sites[station].RegularUntil = due.UnixMilli()
	s.probes.mu.Unlock()
	s.probes.invalidate(false)
}

func checkProbeCostResult(t *testing.T, e siteEgress, want int64, groups int, due time.Time) {
	t.Helper()
	r := e.Routes["direct"]
	if e.seq != want || e.Version != min(want, 2) || e.Probe.Status != "waiting" || e.Probe.CompletedAt < e.Probe.StartedAt {
		t.Fatalf("site %d: seq=%d want=%d version=%d status=%s", e.StationID, e.seq, want, e.Version, e.Probe.Status)
	}
	if !e.Chosen || e.Blocked || e.Current != "direct" || !e.Comparison.Comparable || e.Comparison.TestedAt != e.Probe.CompletedAt ||
		r == nil || r.Tested < e.Probe.StartedAt || r.Score <= 0 || len(r.Groups) != groups {
		t.Fatalf("site %d: missing current direct route scores", e.StationID)
	}
	for _, g := range r.Groups {
		if g.Successes != 3 || g.Score <= 0 {
			t.Fatal("missing group samples")
		}
	}
	if want == 3 && (e.Probe.StartedAt < due.UnixMilli() || e.Probe.StartedAt > due.Add(time.Second).UnixMilli()) {
		t.Fatal("probe did not start within one second of its deadline")
	}
	if want > 1 && e.Next-e.Probe.StartedAt != (5*time.Minute).Milliseconds() {
		t.Fatal("lost five-minute cadence")
	}
}

func meteredJointNode(t *testing.T, owner *store) (*store, *dbtraffic.Meter) {
	t.Helper()
	cfg := preflightTestTarget(t, owner.db)
	meter := new(dbtraffic.Meter)
	cfg.meter = meter
	pool, err := cfg.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	s, err := connectStore(t.Context(), pool, bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.conn.Close() })
	if err := s.verifyDatabase(t.Context(), cfg.Target); err != nil {
		t.Fatal(err)
	}
	s.nodeID = "probe-second"
	s.probes.init()
	s.ctx = t.Context()
	s.endpointCheck = owner.endpointCheck
	if err := s.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	return s, meter
}

// Observe only the metered node's connection; a separate connection records
// actual row updates, including accidental rewrites of the same selection.
func TestJointChoiceCostMySQL(t *testing.T) {
	t.Run("endpoint", func(t *testing.T) { testJointChoiceCost(t, false) })
	t.Run("exit", func(t *testing.T) { testJointChoiceCost(t, true) })
}

func testJointChoiceCost(t *testing.T, switchExit bool) {
	owner, _, id := jointFixture(t)
	var first, other stationEndpoint
	if err := owner.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
		list, err := owner.stationEndpoints(ctx, tx, id, true)
		if err != nil {
			return err
		}
		first, other = list[0], list[0]
		if switchExit {
			return nil
		}
		other.ID, other.Default, other.BaseURL = 0, false, "https://other.fixture.example/v1"
		return owner.saveStationEndpoint(ctx, tx, &other)
	}); err != nil {
		t.Fatal(err)
	}
	if err := selectUsageEndpoint(owner, id, first.BaseURL); err != nil {
		t.Fatal(err)
	}
	s, meter := meteredJointNode(t, owner)
	var proxyID string
	if switchExit {
		proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected live proxy request") }))
		defer proxy.Close()
		v, err := s.createProxyEndpoint(proxyEndpointInput{Name: "controlled", URL: proxy.URL})
		if err != nil {
			t.Fatal(err)
		}
		proxyID = v.Nodes[0].ID
	}
	const primary, alternate, unavailable = 0, 1, -1
	var headers, catalogs [2]atomic.Int64
	var preferred atomic.Int64
	s.probes.transport = func(node *proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			i := int64(primary)
			if req.URL.Host == "other.fixture.example" || node != nil {
				i = alternate
			}
			if switchExit && (req.URL.Host != "joint.fixture.example" || node != nil && node.ID != proxyID) {
				t.Error("unexpected probe target")
			}
			body := ""
			if req.Header.Get("Authorization") == "" {
				headers[i].Add(1)
			} else {
				catalogs[i].Add(1)
				body = `{"data":[{"id":"gpt-5"}]}`
				if i == preferred.Load() {
					body = `{"data":[{"id":"gpt-5.5"}]}`
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
	}
	if err := s.configureEgress(egressInput{StationID: id, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	admin := rankingTestAdmin(t, owner.db)
	defer admin.Close()
	for _, q := range []string{
		"CREATE TABLE probe_writes(node_id CHAR(32),from_direct BOOLEAN,proxy_id CHAR(64),prior_endpoint BIGINT,endpoint BIGINT)",
		`CREATE TRIGGER audit_choice AFTER UPDATE ON station_egress_settings FOR EACH ROW
		 INSERT INTO probe_writes VALUES(NEW.node_id,OLD.current_proxy_node_id IS NULL AND NOT OLD.blocked,IF(NEW.blocked,NULL,NEW.current_proxy_node_id),
		 JSON_EXTRACT(CONVERT(OLD.snapshot USING utf8mb4),'$.endpoint_id'),JSON_EXTRACT(CONVERT(NEW.snapshot USING utf8mb4),'$.endpoint_id'))`,
	} {
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	meter.Drain()
	s.group.Add(1)
	go s.scheduleProbes()
	t.Cleanup(s.group.Wait)
	round := func(target int64, changes int, stable bool, wantCatalogs int64) {
		t.Helper()
		want, proxy := first.ID, ""
		switch target {
		case alternate:
			want, proxy = other.ID, proxyID
		case unavailable:
			want = 0
		}
		var n, bad int
		for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			// A regular round can briefly show waiting before its emergency
			// comparison starts. Count both routes before reading status.
			sampled := catalogs[0].Load() >= wantCatalogs && catalogs[1].Load() >= wantCatalogs
			view, err := s.egressView()
			if err != nil {
				t.Fatal(err)
			}
			e := view.Sites[0]
			// The view changes before persistChoice returns. Wait for the worker
			// to read the commit reply before draining this round's traffic.
			s.probes.mu.Lock()
			_, running := s.probes.jobs[id]
			s.probes.mu.Unlock()
			if sampled && !running && !e.Probing && e.Probe.Status == "waiting" && e.Probe.CompletedAt != 0 &&
				e.Blocked == (want == 0) && (want == 0 || e.EndpointID == want) {
				// Completion observation is in the same accounting window.
				if snap, err := s.siteEgressNode(t.Context(), nil, id); err == nil {
					if want == 0 || snap.endpointID != want || snap.id != proxy || e.Current != cmp.Or(proxy, "direct") {
						t.Fatal("stale selected endpoint or exit")
					}
					s.observeTrip(trafficKey{station: id, version: snap.version}, snap, &routeTrip{}, true, time.Millisecond)
				} else if want != 0 || !errors.Is(err, relaytransport.ErrNoRoute) {
					t.Fatal(err)
				}
				if err := admin.QueryRow("SELECT COUNT(*),COALESCE(SUM(node_id<>?),0) FROM probe_writes", s.nodeID).Scan(&n, &bad); err != nil {
					t.Fatal(err)
				}
				if n > changes || bad != 0 {
					t.Fatalf("unexpected writes=%d other=%d", n, bad)
				}
				if n == changes {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("selection not settled: want=%d writes=%d decision=%s blocked=%t endpoint=%d status=%s catalogs=%d/%d want=%d each", want, changes, e.Decision, e.Blocked, e.EndpointID, e.Probe.Status, catalogs[0].Load(), catalogs[1].Load(), wantCatalogs)
			}
		}
		for i := range headers {
			h, c := headers[i].Swap(0), catalogs[i].Swap(0)
			if h != 3 || c != wantCatalogs {
				t.Fatalf("target %d: headers=%d catalogs=%d, want 3 and %d", i, h, c, wantCatalogs)
			}
		}
		got := meter.Drain().Total
		t.Logf("cumulative writes=%d SQL=%d sent=%d received=%d", n, got.SQL, got.Sent, got.Received)
		if !stable && got.SQL == 0 {
			t.Fatal("meter missed the selection update")
		}
		if got.Failed != 0 || stable && (got.SQL != 0 || got.Sent != 0 || got.Received != 0) {
			t.Fatalf("endpoint=%d stable=%t SQL=%d failed=%d sent=%d received=%d", want, stable, got.SQL, got.Failed, got.Sent, got.Received)
		}
	}
	round(primary, 0, true, 3)
	repeat := func(target int64, changes int, stable bool, catalogs int64) {
		t.Helper()
		preferred.Store(target)
		armProbe(s, id, time.Now().Add(100*time.Millisecond))
		round(target, changes, stable, catalogs)
	}
	repeat(primary, 0, true, 3)
	repeat(alternate, 1, false, 6)
	repeat(alternate, 1, true, 3)
	if switchExit {
		var matches int
		if err := admin.QueryRow(`SELECT COUNT(*) FROM probe_writes
			WHERE from_direct AND proxy_id=? AND prior_endpoint=? AND endpoint=?`, proxyID, first.ID, first.ID).Scan(&matches); err != nil || matches != 1 {
			t.Fatalf("expected one direct-to-proxy update on the same endpoint, got %d: %v", matches, err)
		}
	} else {
		repeat(unavailable, 2, false, 3) // both endpoints still in the one-minute retry cooldown
		repeat(unavailable, 2, true, 3)
		repeat(primary, 3, false, 6)
	}
	var endpoint int64
	if err := admin.QueryRow(`SELECT JSON_EXTRACT(CONVERT(snapshot USING utf8mb4),'$.endpoint_id') FROM station_egress_settings
		WHERE node_id=? AND station_id=? AND current_proxy_node_id IS NULL AND NOT blocked`, owner.nodeID, id).Scan(&endpoint); err != nil || endpoint != first.ID {
		t.Fatal("peer selection changed")
	}
}

// A completed request can invalidate the active route during measurement.
// A failed checkpoint and a late success must not revive that selection.
func TestSiteEgressFailedCheckpointMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	input := StationInput{Name: "blocked", BaseURL: "https://blocked.fixture.example/v1", Groups: []GroupInput{{Name: "sample", Model: "gpt-5", APIKey: "fixture", Multiplier: 1}}}
	v, err := s.saveStation(input)
	if err != nil {
		t.Fatal(err)
	}
	id := v.(stationView).ID
	held, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var calls atomic.Int64
	s.probes.transport = func(*proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(r *http.Request) (*http.Response, error) {
			if calls.Add(1) == 6 {
				close(held)
				<-release
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
		})
	}
	if err := s.configureEgress(egressInput{StationID: id, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-time.After(4 * time.Second):
		t.Fatal("expected last directory request")
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec("CREATE TRIGGER refuse_choice BEFORE UPDATE ON station_egress_settings FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'"); err != nil {
		t.Fatal(err)
	}
	snap, err := s.siteEgressNode(t.Context(), nil, id)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		s.observeTrip(trafficKey{station: id, version: snap.version}, snap, &routeTrip{err: relaytransport.ErrUnavailable}, false, 0)
	}
	stored := func() bool {
		t.Helper()
		var blocked bool
		if err := db.QueryRow("SELECT blocked FROM station_egress_settings WHERE node_id=? AND station_id=?", s.nodeID, id).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		return blocked
	}
	if stored() {
		t.Fatal("failed checkpoint was committed")
	}
	if err := s.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec("DROP TRIGGER refuse_choice"); err != nil {
		t.Fatal(err)
	}
	resume()
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if _, err := s.siteEgressNode(t.Context(), nil, id); !errors.Is(err, relaytransport.ErrNoRoute) {
			t.Fatal("old pair reactivated")
		}
		view, err := s.egressView()
		if err != nil || !view.Sites[0].Blocked || view.Sites[0].Chosen {
			t.Fatal("late result replaced the failed selection")
		}
		if stored() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("missing conditional retry")
		}
	}
}
