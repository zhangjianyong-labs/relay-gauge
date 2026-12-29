package relaygauge

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/responses"
)

func setupJointRelay(t *testing.T) (*store, string, int64) {
	t.Helper()
	s, db := openRelayTestStore(t)
	const model = "gpt-5.5"
	group := saveCodexFixtureGroup(t, s, "queued", model)
	saveCodexRoutePassingWork(t, s, db, group, model)
	if err := s.saveCodexModelRoute(model, group); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	s.endpointCheck = func(context.Context, string) error { return nil }
	for _, action := range []string{"prepare", "activate"} {
		if _, err := s.endpointMigration(t.Context(), endpointMigrationInput{Action: action, OldStopped: true, OldFenced: true, WritesBlocked: true, Drained: true}); err != nil {
			t.Fatal(err)
		}
	}
	connections, err := s.listRelayConnections()
	if err != nil {
		t.Fatal(err)
	}
	return s, key, connections[0].StationID
}

func TestSiteEgressRecheckMySQL(t *testing.T) {
	s, key, _ := setupJointRelay(t)
	const model = "gpt-5.5"
	// Pause between route selection and the first attempt, as for a queued request.
	queued, err := s.responsesUpstream(key, model)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
		eps, err := s.stationEndpoints(ctx, tx, queued.StationID, true)
		if err != nil {
			return err
		}
		eps[0].Authorized = false
		return s.saveStationEndpoint(ctx, tx, &eps[0])
	}); err != nil {
		t.Fatal(err)
	}
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) { return queued, nil }, nil)
	calls := 0
	proxy.SetTransportOverride(relayTestTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	}))
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5.5"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)
	if w.Code != 503 || calls != 0 {
		t.Fatalf("stale route: status=%d sent=%d", w.Code, calls)
	}
}

func TestSiteEgressStreamOnceMySQL(t *testing.T) {
	s, key, station := setupJointRelay(t)
	h := newHandler(s, false)
	sent := 0
	h.responses.SetTransportOverride(relayTestTransport(func(req *http.Request) (*http.Response, error) {
		sent++
		if req.URL.Host != "queued.fixture.example" || req.URL.Path != "/v1/responses" || req.GetBody != nil {
			t.Fatal("unexpected or replayable upstream")
		}
		// Change the authorization after the upstream accepted this attempt.
		err := s.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
			eps, err := s.stationEndpoints(ctx, tx, station, true)
			if err != nil {
				return err
			}
			eps[0].Authorized = false
			return s.saveStationEndpoint(ctx, tx, &eps[0])
		})
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader("data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"))}, nil
	}))
	call := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"model":"gpt-5.5","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	if w := call("POST", "/v1/responses"); w.Code != 200 || !strings.Contains(w.Body.String(), "response.completed") {
		t.Fatalf("accepted stream did not finish, status %d", w.Code)
	}
	if w := call("GET", "/v1/models"); w.Code != 200 || strings.Contains(w.Body.String(), "gpt-5.5") {
		t.Fatal("revoked endpoint still advertised")
	}
	if w := call("POST", "/v1/responses"); w.Code != 503 || sent != 1 {
		t.Fatalf("revoked route: status=%d sent=%d", w.Code, sent)
	}
}

func TestSiteEgressJointLockMySQL(t *testing.T) {
	s, key, station := setupJointRelay(t)
	const host = "east.fixture.example"
	var alternate stationEndpoint
	if err := s.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
		eps, err := s.stationEndpoints(ctx, tx, station, true)
		if err != nil {
			return err
		}
		alternate = eps[0]
		alternate.ID, alternate.Version = 0, 0
		alternate.Default = false
		alternate.Name = "东线"
		alternate.BaseURL = "https://" + host + "/edge"
		return s.saveStationEndpoint(ctx, tx, &alternate)
	}); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Host != host+":443" {
			t.Error("wrong proxy target")
		}
		attempts.Add(1)
		w.WriteHeader(403)
	}))
	defer proxy.Close()
	v, err := s.createProxyEndpoint(proxyEndpointInput{Name: "controlled", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	node := v.Nodes[0].ID
	s.probes.transport = func(n *proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			if req.Method != "GET" {
				t.Error("unexpected probe")
			}
			if req.Header.Get("Authorization") != "" && (n == nil || req.URL.Host != host) {
				time.Sleep(25 * time.Millisecond)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.5"}]}`))}, nil
		})
	}
	config := func(mode string, version int64) siteEgress {
		t.Helper()
		if err := s.configureEgress(egressInput{StationID: station, Mode: mode, Version: version}); err != nil {
			t.Fatal(err)
		}
		for deadline := time.Now().Add(5 * time.Second); ; {
			view, err := s.egressView()
			if err != nil {
				t.Fatal(err)
			}
			e := view.Sites[0]
			if mode != "auto" || e.Chosen {
				return e
			}
			if time.Now().After(deadline) {
				t.Fatalf("no selection: %s / %s", e.Probe.Status, e.Decision)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	auto := config("auto", 0)
	if auto.EndpointID != alternate.ID || auto.Current != node || auto.EndpointName != "东线" || auto.BackupCount != 3 {
		t.Fatalf("unexpected selection: %s backups=%d", auto.CurrentKey(), auto.BackupCount)
	}
	impact, err := s.endpointSettings(t.Context(), station)
	if err != nil || impact.Backups != 2 {
		t.Fatal("removing the current endpoint would also invalidate its other exit")
	}
	// Only the eighth matching success may wake a local retest. The
	// intervening streaming request must not complete the non-stream window.
	up, err := s.responsesUpstream(key, "gpt-5.5")
	if err != nil || up.Observe == nil {
		t.Fatalf("observation unavailable: %v", err)
	}
	observe := func(ms int, stream bool) {
		now := time.Now()
		up.Observe(responses.RequestRecord{Model: "gpt-5.5", Protocol: "responses", Status: "success", StartedAt: now, FirstByteAt: now.Add(time.Duration(ms) * time.Millisecond)}, stream)
	}
	for _, ms := range []int{1000, 1000, 1000, 1000, 1000, 1500, 1500} {
		observe(ms, false)
	}
	observe(1500, true)
	if view, err := s.egressView(); err != nil || view.Sites[0].CatalogUsed != auto.CatalogUsed {
		t.Fatal("mixed windows triggered retest")
	}
	observe(1500, false)
	for deadline := time.Now().Add(5 * time.Second); ; {
		view, err := s.egressView()
		if err != nil {
			t.Fatal(err)
		}
		e := view.Sites[0]
		if !e.Probing && e.CatalogUsed > auto.CatalogUsed {
			if e.Next != auto.Next || e.CatalogUsed != 18 || e.FormalUsed != 6 || e.Coverage.Compared != 2 || e.Rotation != auto.Rotation {
				t.Fatal("local retest reset regular budget")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slow requests did not trigger local retest")
		}
		time.Sleep(30 * time.Millisecond)
	}
	locked := config("stop", auto.Version)
	if locked.EndpointID != alternate.ID || locked.Current != node || locked.Mode != "fixed" || locked.Probing || len(locked.Routes) != 4 || locked.Budget != auto.Budget {
		t.Fatal("lock lost selection")
	}
	h := newHandler(s, false)
	send := func() int {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5.5"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code
	}
	if status := send(); status != 502 || attempts.Load() != 1 {
		t.Fatalf("proxy sends=%d status=%d", attempts.Load(), status)
	}
	alternate.Enabled = false
	if err := s.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error { return s.saveStationEndpoint(ctx, tx, &alternate) }); err != nil {
		t.Fatal(err)
	}
	h.responses.SetTransportOverride(relayTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("locked route silently fell back")
		return nil, nil
	}))
	if status := send(); status != 503 {
		t.Fatalf("invalid lock status=%d", status)
	}
	view, err := s.egressView()
	if err != nil || !view.Sites[0].Blocked || view.Sites[0].Routes[locked.CurrentKey()].Eligible {
		t.Fatal("disabled locked route advertised as eligible")
	}
	reopened := config("auto", locked.Version)
	if reopened.EndpointID != auto.DefaultEndpointID || reopened.Blocked {
		t.Fatal("reopening did not reselect")
	}
}

// One instance stops before any probe completes. A later change of shared
// default affects its never-enabled peer, not the lock or the channel order.
func TestSiteEgressSharedDefaultMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	order := []int64{}
	for _, host := range []string{"primary", "backup"} {
		group := saveCodexFixtureGroup(t, owner, host, qualityModel)
		saveCodexRoutePassingWork(t, owner, db, group, qualityModel)
		order = append(order, group)
	}
	if err := owner.saveCodexModelChannels(qualityModel, order); err != nil {
		t.Fatal(err)
	}
	owner.endpointCheck = func(context.Context, string) error { return nil }
	peer.endpointCheck = owner.endpointCheck
	for _, action := range []string{"prepare", "activate"} {
		if _, err := owner.endpointMigration(t.Context(), endpointMigrationInput{Action: action, OldStopped: true, OldFenced: true, WritesBlocked: true, Drained: true}); err != nil {
			t.Fatal(err)
		}
	}
	var station int64
	if err := db.QueryRow(`SELECT station_id FROM station_groups WHERE id=?`, order[0]).Scan(&station); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	owner.probes.transport = func(*proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			started <- struct{}{}
			<-req.Context().Done()
			return nil, context.Canceled
		})
	}
	if err := owner.configureEgress(egressInput{StationID: station, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first round was not launched")
	}
	send := func(s *store, want string) {
		configClient(t, s)(syncURL, "{}", 200)
		t.Helper()
		var hits []string
		post := qualityRelay(t, s, func(host string) { hits = append(hits, host) })
		if got := post().Code; got != 200 || len(hits) != 1 || hits[0] != want {
			t.Fatalf("status=%d hits=%v want=%s", got, hits, want)
		}
	}
	send(owner, "primary")
	if err := owner.configureEgress(egressInput{StationID: station, Mode: "stop", Version: 1}); err != nil {
		t.Fatal(err)
	}
	// Persisting preferences alone must not turn a never-enabled peer into a lock.
	if err := peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := peer.readEgress(ctx, tx, station, true)
		if err != nil {
			return err
		}
		e.Budget.Preset = "saving"
		e.Version++
		return peer.writeEgress(ctx, tx, e)
	}); err != nil {
		t.Fatal(err)
	}
	var original stationEndpoint
	if err := peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
		eps, err := peer.stationEndpoints(ctx, tx, station, true)
		if err != nil {
			return err
		}
		original = eps[0]
		original.Default = false
		if err := peer.saveStationEndpoint(ctx, tx, &original); err != nil {
			return err
		}
		next := eps[0]
		next.ID, next.Version = 0, 0
		next.BaseURL = "https://new.fixture.example"
		return peer.saveStationEndpoint(ctx, tx, &next)
	}); err != nil {
		t.Fatal(err)
	}
	send(peer, "new")
	send(owner, "primary")
	original.Authorized = false
	if err := peer.transaction(func(ctx context.Context, tx *sql.Tx) error { return peer.saveStationEndpoint(ctx, tx, &original) }); err != nil {
		t.Fatal(err)
	}
	send(owner, "backup")
	send(peer, "new")
}
