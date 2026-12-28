package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/relaytransport"
	"relaygauge/internal/routeprobe"
)

func activateTestEndpoints(t *testing.T, s *store) {
	t.Helper()
	s.endpointCheck = func(context.Context, string) error { return nil }
	for _, action := range []string{"prepare", "activate"} {
		if _, err := s.endpointMigration(t.Context(), endpointMigrationInput{Action: action, OldStopped: true, OldFenced: true, WorkersReady: true}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEndpointMigrationMySQL(t *testing.T) {
	s, peer, db := testNodePair(t)
	groupID := saveCodexFixtureGroup(t, s, "primary", "gpt-5.5")
	connections, err := s.listRelayConnections()
	if err != nil {
		t.Fatal(err)
	}
	id := connections[0].StationID
	if _, err = s.saveStationGenerationURL(id, "https://PRIMARY.fixture.example/v1/chat/completions"); err != nil {
		t.Fatal(err)
	}
	s.endpointCheck = func(ctx context.Context, base string) error { return nil }
	var stableID int64
	for range 2 {
		if _, err = s.endpointMigration(t.Context(), endpointMigrationInput{Action: "prepare"}); err != nil {
			t.Fatal(err)
		}
		err = peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
			active, err := peer.endpointsActive(ctx, tx)
			if err != nil {
				return err
			}
			if active {
				t.Fatal("prepare must not activate mixed versions")
			}
			endpoints, err := peer.stationEndpoints(ctx, tx, id, false)
			if err != nil {
				return err
			}
			if len(endpoints) != 1 {
				t.Fatal("equivalent targets not merged")
			}
			e := endpoints[0]
			if e.ID <= 0 || stableID != 0 && e.ID != stableID || !e.Enabled || !e.Default || !e.Authorized || !e.Verified || !e.ProbeAllowed || !slices.Contains(e.Sources, "generation") || e.BaseURL != "https://primary.fixture.example/v1" {
				t.Fatal("default did not retain its identity and permissions")
			}
			stableID = e.ID
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	call := migrationClient(t, s)
	view := call("", 200)
	if len(view.Stations) != 1 || view.Stations[0].DefaultID != stableID || view.Stations[0].StaleCatalogs != 1 {
		t.Fatal("prepared endpoint and old catalog missing from preview")
	}
	call(`{"action":"check_rollback"}`, 200)
	call(`{"action":"activate"}`, 400)
	activate := `{"action":"activate","old_stopped":true,"old_fenced":true,"workers_ready":true}`
	s.serviceNodes = []serviceNode{{ID: s.nodeID}, {ID: "missing"}}
	call(activate, 400)
	s.serviceNodes = []serviceNode{{ID: s.nodeID}, {ID: peer.nodeID}}
	if _, err = db.Exec(`UPDATE relay_sync_batch SET state='{"Status":"running"}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	call(activate, 400)
	if _, err = db.Exec(`UPDATE relay_sync_batch SET state='' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if view = call(activate, 200); view.Phase != "active" {
		t.Fatal("activation not shared")
	}
	if err = peer.saveGroupModels(id, groupID, connections[0].BaseURL, "primary-secret", []string{"gpt-5.5"}); err != errConfigConflict {
		t.Fatalf("未同步的目录保存应拒绝，得到 %v", err)
	}
	configClient(t, peer)(syncURL, "{}", 200)
	if err = peer.saveGroupModels(id, groupID, connections[0].BaseURL, "primary-secret", []string{"gpt-5.5"}); err != nil {
		t.Fatal(err)
	}
	if call("", 200).Stations[0].StaleCatalogs != 0 {
		t.Fatal("refreshed catalog still stale")
	}
	if _, err = peer.saveStationGenerationURL(id, "https://new.fixture.example"); err == nil {
		t.Fatal("legacy write bypassed endpoint authorization")
	}
	call(`{"action":"check_rollback"}`, 400)
	call(`{"action":"freeze"}`, 200)
	call(`{"action":"check_rollback"}`, 200)
	if err := peer.configureEgress(egressInput{StationID: id, Mode: "direct"}); err == nil {
		t.Fatal("frozen peer accepted new routing configuration")
	}
	revoke := func() error {
		return peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
			list, err := peer.stationEndpoints(ctx, tx, id, true)
			if err != nil {
				return err
			}
			e := list[0]
			e.Authorized = false
			return peer.saveStationEndpoint(ctx, tx, &e)
		})
	}
	if revoke() == nil {
		t.Fatal("endpoint writes not frozen")
	}
	call(`{"action":"resume"}`, 200)
	if err := revoke(); err != nil {
		t.Fatal(err)
	}
	call(`{"action":"freeze"}`, 200)
	call(`{"action":"check_rollback"}`, 400)
	if view = call("", 200); view.Phase != "frozen" {
		t.Fatal("unsafe rollback did not stay frozen")
	}
	call(`{"action":"resume"}`, 200)
	// Re-adding the same URL cannot recover an abandoned endpoint's identity.
	if err = peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
		endpoints, err := peer.stationEndpoints(ctx, tx, id, true)
		if err != nil {
			return err
		}
		old, replacement := endpoints[0], endpoints[0]
		old.Status = "deleted"
		if err := peer.saveStationEndpoint(ctx, tx, &old); err != nil {
			return err
		}
		replacement.ID = 0
		replacement.Authorized = true
		return peer.saveStationEndpoint(ctx, tx, &replacement)
	}); err != nil {
		t.Fatal(err)
	}
	call(`{"action":"freeze"}`, 200)
	call(`{"action":"check_rollback"}`, 400)
}

func migrationClient(t *testing.T, s *store) func(string, int) endpointMigrationReport {
	t.Helper()
	h := newHandler(s, false)
	h.sessions["test"] = time.Now().Add(time.Hour)
	return func(body string, want int) endpointMigrationReport {
		t.Helper()
		method := "POST"
		if body == "" {
			method = "GET"
		}
		r := httptest.NewRequest(method, "/api/endpoint-migration", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "test"})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("migration HTTP %d; want %d", w.Code, want)
		}
		if strings.Contains(w.Body.String(), "fixture.example") || strings.Contains(w.Body.String(), "secret") {
			t.Fatal("migration report exposed private input")
		}
		var v endpointMigrationReport
		if want == 200 {
			if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
				t.Fatal(err)
			}
		}
		return v
	}
}

func TestEndpointMigrationExceptionsMySQL(t *testing.T) {
	s, peer, db := testNodePair(t)
	saveCodexFixtureGroup(t, s, "primary", "gpt-5.5")
	saveCodexFixtureGroup(t, s, "conflict", "gpt-5.5")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE relay_connections SET base_url='https://other.fixture.example' WHERE base_url LIKE '%conflict.%'`)
	exec(`INSERT INTO station_generation_settings(station_id,base_url) SELECT id, IF(base_url LIKE '%primary.%', 'https://generation.fixture.example','https://secret@bad.fixture.example') FROM stations`)
	for _, base := range []string{"https://secret@bad.fixture.example", "https://offline.fixture.example", "http://127.0.0.1", "https://shared.fixture.example", "https://SHARED.fixture.example/v1"} {
		exec(`INSERT INTO stations(name,base_url,model,api_key) VALUES('fixture',?,'','')`, base)
	}
	s.endpointCheck = func(ctx context.Context, base string) error {
		if strings.Contains(base, "offline") {
			return relaytransport.ErrUnavailable
		}
		if strings.Contains(base, "secret") {
			t.Fatal("unsafe URL passed to resolver")
		}
		return nil
	}
	call := migrationClient(t, s)
	check := func(v endpointMigrationReport) {
		t.Helper()
		want := []string{"ready", "conflict", "unsafe", "unreachable", "local", "duplicate", "duplicate"}
		if len(v.Stations) != len(want) {
			t.Fatal("incomplete inventory")
		}
		for i, item := range v.Stations {
			if item.Status != want[i] || (item.DefaultID != 0) != (i == 0 || i >= 4) {
				t.Fatalf("station %d: unexpected permissions or status %s", i, item.Status)
			}
		}
		if v.Stations[0].Generation != "pending" || !v.Stations[0].LegacyDetection || v.Stations[1].Generation != "unsafe" {
			t.Fatal("generation exceptions missing")
		}
	}
	configClient(t, s)(syncURL, "{}", 200)
	prepared := call(`{"action":"prepare"}`, 200)
	check(prepared)
	// Stored settings of a stopped installation must survive a shared cutover.
	// The physical proxy column is authoritative, even with a stale JSON copy.
	for _, i := range []int{0, 4} {
		exec(`INSERT INTO station_egress_settings(node_id,station_id,mode,current_proxy_node_id,blocked,config_version,sequence_no,due_at,fingerprint,snapshot)
   VALUES('offline',?,'auto','removed',0,1,1,0,'old','{"current":"direct"}')`, prepared.Stations[i].StationID)
	}
	call(`{"action":"check_rollback"}`, 400)
	check(call(`{"action":"activate","old_stopped":true,"old_fenced":true,"workers_ready":true}`, 200))
	report := call("", 200)
	check(report)
	if err := peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
		offline := &store{nodeID: "offline"}
		for _, i := range []int{0, 4} {
			e, err := offline.readEgress(ctx, tx, report.Stations[i].StationID, false)
			if err != nil {
				return err
			}
			if e.Mode != "auto" || e.Current != "removed" || !e.Blocked || (e.Next != 0) != (i == 0) {
				t.Fatal("invalid proxy lost or ineligible station scheduled")
			}
		}
		for i, item := range report.Stations {
			list, err := peer.stationEndpoints(ctx, tx, item.StationID, false)
			if err != nil {
				return err
			}
			if i == 0 && (len(list) != 2 || !list[1].LegacyGeneration || list[1].Authorized || list[1].Enabled || list[1].ProbeAllowed) {
				t.Fatal("legacy detection permission changed")
			}
			if i >= 4 && (len(list) != 1 || !list[0].Compatibility || list[0].ProbeAllowed) {
				t.Fatal("compatibility exception expanded")
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEndpointMigrationEgressMySQL(t *testing.T) {
	s, peer, db := testNodePair(t)
	saveCodexFixtureGroup(t, s, "primary", "gpt-5.5")
	conns, err := s.listRelayConnections()
	if err != nil {
		t.Fatal(err)
	}
	id := conns[0].StationID
	proxy := httptest.NewServer(http.NotFoundHandler())
	defer proxy.Close()
	pool, err := s.createProxyEndpoint(proxyEndpointInput{Name: "controlled", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	node := pool.Nodes[0].ID
	if err = s.configureEgress(egressInput{StationID: id, Mode: "fixed", ProxyID: node}); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Minute).UnixMilli()
	if err = peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := peer.readEgress(ctx, tx, id, true)
		if err != nil {
			return err
		}
		e.Routes[routeprobe.Direct] = &routeprobe.Route{Until: until, Tested: time.Now().UnixMilli(), Score: time.Second}
		e.fingerprint = "legacy"
		return peer.writeEgress(ctx, tx, e)
	}); err != nil {
		t.Fatal(err)
	}
	s.endpointCheck = func(context.Context, string) error { return nil }
	call := migrationClient(t, s)
	call(`{"action":"prepare"}`, 200)
	endpoint := call(`{"action":"activate","old_stopped":true,"old_fenced":true,"workers_ready":true}`, 200).Stations[0].DefaultID
	view, err := s.egressView()
	if err != nil {
		t.Fatal(err)
	}
	if e := view.Sites[0]; e.Current != node || e.Mode != "fixed" || e.Blocked || e.EndpointID != endpoint || e.Next != 0 {
		t.Fatal("lost fixed proxy")
	}
	var e siteEgress
	if err = peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		e, err = peer.readEgress(ctx, tx, id, false)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pause := false
	for _, r := range e.Routes {
		pause = pause || r.Until == until && r.Tested == 0
	}
	if !pause || !e.Blocked || e.Mode != "direct" || e.Current != routeprobe.Direct || e.EndpointID != endpoint || e.Next != 0 {
		t.Fatal("peer lost old pause or reused old qualification")
	}
	call(`{"action":"freeze"}`, 200)
	call(`{"action":"check_rollback"}`, 200)
	call(`{"action":"resume"}`, 200)
	// A pause stored under a joint key is invisible to the legacy reader.
	if _, err = db.Exec(`UPDATE station_egress_settings SET snapshot=JSON_SET(CONVERT(snapshot USING utf8mb4),'$.routes',JSON_OBJECT(?,JSON_OBJECT('until',?))) WHERE node_id=?`, fmt.Sprintf("direct@%d", endpoint), until, peer.nodeID); err != nil {
		t.Fatal(err)
	}
	call(`{"action":"freeze"}`, 200)
	call(`{"action":"check_rollback"}`, 400)
}
