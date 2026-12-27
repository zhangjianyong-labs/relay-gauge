package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/routeprobe"
	"relaygauge/internal/testupstream"
)

func TestSiteEgressEndpointEndToEndMySQL(t *testing.T) {
	t.Setenv("RELAYGAUGE_TEST_INTERPOLATE", "1")
	// Both endpoints serve the requested model. Only the second covers the
	// other model in use, so the first is not a fallback even for this call.
	const common, required = "gpt-5.5", "gpt-5.6-sol"
	gateway := func(reply string, models ...string) http.Handler {
		t.Helper()
		cfg := testupstream.Config{
			APIKeys:         []string{"original-secret"},
			DefaultScenario: "text",
			Scenarios:       map[string]testupstream.Scenario{"text": {Chunks: []string{reply}}},
		}
		for _, model := range models {
			cfg.Models = append(cfg.Models, testupstream.ModelRoute{ID: model, Scenario: "text"})
		}
		h, err := testupstream.NewHandler(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	original, second := gateway("original reply", common), gateway("second reply", common, required)
	var posts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
		}
		switch r.Host {
		case "original.fixture.example":
			original.ServeHTTP(w, r)
		case "second.fixture.example":
			second.ServeHTTP(w, r)
		default:
			t.Error("unexpected upstream")
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(upstream.Close)
	transport, err := testupstream.NewLoopbackTransport(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	prior := safeRelayTransport
	safeRelayTransport = transport
	t.Cleanup(func() { safeRelayTransport = prior })
	s, db := openRelayTestStore(t)
	s.endpointCheck = func(context.Context, string) error { return nil }
	s.probes.transport = func(*proxysub.Node) http.RoundTripper { return transport }
	group := saveCodexFixtureGroup(t, s, "original", common, required)
	for _, model := range []string{common, required} {
		saveCodexRoutePassingWork(t, s, db, group, model)
		if err := s.saveCodexModelRoute(model, group); err != nil {
			t.Fatal(err)
		}
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}

	migrate := migrationClient(t, s)
	migrate(`{"action":"prepare"}`, 200)
	report := migrate(`{"action":"activate","old_stopped":true,"old_fenced":true,"workers_ready":true}`, 200)
	if len(report.Stations) != 1 || report.Stations[0].DefaultID == 0 {
		t.Fatal("missing migrated default")
	}
	station := report.Stations[0]
	admin := endpointAdmin(t, s, station.StationID)
	const base = "https://second.fixture.example/v1"
	rows := admin("preview", map[string]any{"addresses": []string{base}}, 200).Preview
	if len(rows) != 1 || rows[0].BaseURL != base || rows[0].Review == "" {
		t.Fatal("second endpoint not reviewable")
	}
	admin("authorize", map[string]any{"base_url": base, "review": rows[0].Review}, 200)
	items := admin("list", nil, 200).Endpoints
	i := slices.IndexFunc(items, func(e stationEndpoint) bool { return e.BaseURL == base })
	if i < 0 || !items[i].Verified || !items[i].Enabled {
		t.Fatal("second endpoint not verified and enabled")
	}
	alt := items[i]

	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	const path = "/api/site-egress"
	read := func(req *http.Request) siteEgress {
		t.Helper()
		w := callWeb(h, req, cookie)
		var view egressView
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &view) != nil || len(view.Sites) != 1 {
			t.Fatalf("%s site egress: HTTP %d", req.Method, w.Code)
		}
		return view.Sites[0]
	}
	before := read(httptest.NewRequest("GET", path, nil))
	if before.EndpointID != station.DefaultID {
		t.Fatal("verification replaced the migrated route")
	}
	site := read(newWebJSON(path, fmt.Sprintf(`{"station_id":%d,"mode":"auto","proxy_node_id":"","config_version":%d}`, station.StationID, before.Version)))
	for deadline := time.Now().Add(5 * time.Second); site.Probe.CompletedAt == 0; {
		if time.Now().After(deadline) {
			t.Fatalf("no comparison published: %s", site.Probe.Status)
		}
		time.Sleep(20 * time.Millisecond)
		site = read(httptest.NewRequest("GET", path, nil))
	}
	old := site.Routes[site.Comparison.Current]
	if site.Coverage.Compared != 2 || old == nil || old.EndpointID != station.DefaultID || !old.Missing || site.EndpointID != alt.ID || posts.Load() != 0 {
		t.Fatalf("expected catalog-only switch from incomplete default to second endpoint; compared=%d posts=%d", site.Coverage.Compared, posts.Load())
	}

	forward := func() *httptest.ResponseRecorder {
		req := newWebJSON("/v1/responses", `{"model":"`+common+`","input":"fixture"}`)
		req.Header.Set("Authorization", "Bearer "+key)
		return callWeb(h, req, nil)
	}
	if w := forward(); w.Code != 200 || !strings.Contains(w.Body.String(), "second reply") || posts.Load() != 1 {
		t.Fatalf("expected one generation on second endpoint: HTTP %d posts=%d", w.Code, posts.Load())
	}
	admin("revoke", map[string]any{"id": alt.ID, "version": alt.Version}, 200)
	if w := forward(); w.Code != 503 || posts.Load() != 1 {
		t.Fatalf("revoked route or incomplete default reused: HTTP %d posts=%d", w.Code, posts.Load())
	}
}

func TestSiteEgressMigratedProbeRetainsPauseAndDeadline(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	deadline, until := now.Add(20*time.Second), now.Add(time.Minute).UnixMilli()
	e := siteEgress{Mode: "auto", State: routeprobe.State{
		Current: routeprobe.Direct, EndpointID: 1, Next: deadline.UnixMilli(),
		Probe:  routeprobe.ProbeStatus{Phase: "迁移后待复测"},
		Routes: map[string]*routeprobe.Route{"proxy": {Until: until, Score: time.Millisecond}},
	}}
	in := probeInputs{joint: true, fingerprint: "joint", endpoints: map[int64]stationEndpoint{1: {ID: 1}, 2: {ID: 2}},
		nodes: map[string]*proxysub.Node{routeprobe.Direct: nil, "proxy": {Name: "proxy"}}}
	e.resetInputs(in, now)
	if r := e.Routes[routeprobe.RouteKey("proxy", 1)]; r == nil || r.Until != until || r.Score != 0 {
		t.Fatal("legacy pause lost or performance score inherited")
	}
	if r := e.Routes[routeprobe.RouteKey("proxy", 2)]; r == nil || r.Until != 0 {
		t.Fatal("pause leaked to a different endpoint")
	}
	if job, next := new(store).nextJoint(&e, in, nil, now); job != nil || !next.Equal(deadline) {
		t.Fatal("first joint rebuild bypassed staggered deadline")
	}
	in.frozen = true
	if job, _ := new(store).nextJoint(&e, in, nil, deadline); job != nil || e.Next != deadline.UnixMilli() {
		t.Fatal("rollback freeze started or rescheduled a due probe")
	}
	in.frozen = false
	if job, _ := new(store).nextJoint(&e, in, nil, deadline); job == nil {
		t.Fatal("due migration probe did not resume after unfreezing")
	}
}

func TestSiteEgressMigratedCompatibilityRetainsRoute(t *testing.T) {
	now := time.Now()
	e := siteEgress{Mode: "auto", State: routeprobe.State{EndpointID: 7, Current: "proxy", Routes: map[string]*routeprobe.Route{"proxy": {Name: "proxy"}}}}
	in := probeInputs{joint: true, compatibility: 7, nodes: map[string]*proxysub.Node{"proxy": {}}, fingerprint: "compatibility"}
	e.resetInputs(in, now)
	job, _ := new(store).nextJoint(&e, in, nil, now)
	if job != nil || e.Blocked || e.CurrentKey() != "proxy@7" || e.Mode != "auto" || e.Next != 0 {
		t.Fatal("compatibility must keep the original route and switch, without joint measurement")
	}
}

func TestSiteEgressResolutionFailureIsLocal(t *testing.T) {
	const key = "direct@1"
	s := &store{endpointCheck: func(context.Context, string) error { return relaytransport.ErrUnavailable }}
	state := routeprobe.State{Current: routeprobe.Direct, EndpointID: 1, Routes: map[string]*routeprobe.Route{key: {EndpointID: 1}}}
	budget, _ := state.Budget.Resolve()
	in := probeInputs{joint: true, targets: []routeprobe.Target{{ID: 1, Required: true}}, groups: []probeGroup{{id: 1, key: "fixture"}}, endpoints: map[int64]stationEndpoint{1: {ID: 1, BaseURL: "https://offline.fixture.example/v1"}}}
	j := &probeJob{db: s, ctx: t.Context(), inputs: in, current: key, state: state, regular: budget, started: time.Now()}
	result := s.probes.measure(j)
	if healthy, observed := result.health[key]; !result.complete || healthy || !observed {
		t.Fatal("a failed DNS lookup must produce a route observation, not invalidate the comparison")
	}
}

func TestSiteEgressNewDemandNeedsLocalCoverage(t *testing.T) {
	now := time.Now()
	e := siteEgress{Mode: "auto", State: routeprobe.State{Current: routeprobe.Direct, EndpointID: 1}}
	in := probeInputs{joint: true, fingerprint: "first", qualification: "old", targets: []routeprobe.Target{{ID: 7, Required: true, Models: []string{"existing"}}}, nodes: map[string]*proxysub.Node{routeprobe.Direct: nil}, endpoints: map[int64]stationEndpoint{1: {ID: 1}}}
	e.resetInputs(in, now)
	for _, stage := range []string{"before rebuild", "budget insufficient"} {
		snap := egressSnapshot{admitted: e.Routes[e.CurrentKey()].Admitted}
		if !snap.allowsModel(7, "existing") || snap.allowsModel(7, "new") || snap.allowsModel(8, "existing") {
			t.Fatalf("%s: shared directory bypassed local coverage", stage)
		}
		in.fingerprint, in.qualification = "second", "new"
		in.targets[0].Models = []string{"existing", "new"}
		e.resetInputs(in, now)
	}
}
