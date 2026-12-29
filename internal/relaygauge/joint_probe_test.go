package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/proxysub"
)

func jointFixture(t *testing.T, extra ...string) (*store, *store, int64) {
	t.Helper()
	s, peer, db := testNodePair(t)
	s.endpointCheck = func(context.Context, string) error { return nil }
	group := saveCodexFixtureGroup(t, s, "joint", append([]string{"gpt-5.5"}, extra...)...)
	saveCodexRoutePassingWork(t, s, db, group, "gpt-5.5")
	if err := s.saveCodexModelRoute("gpt-5.5", group); err != nil {
		t.Fatal(err)
	}
	if _, err := s.endpointMigration(t.Context(), endpointMigrationInput{Action: "prepare"}); err != nil {
		t.Fatal(err)
	}
	report, err := s.endpointMigration(t.Context(), endpointMigrationInput{Action: "activate", OldStopped: true, OldFenced: true, WritesBlocked: true, Drained: true})
	if err != nil {
		t.Fatal(err)
	}
	configClient(t, peer)(syncURL, "{}", 200)
	return s, peer, report.Stations[0].StationID
}

func TestJointBudgetHTTPMySQL(t *testing.T) {
	s, peer, station := jointFixture(t)
	h := newHandler(s, false)
	h.sessions["test"] = time.Now().Add(time.Hour)
	call := func(save bool, status, want int) {
		t.Helper()
		body := fmt.Sprintf(`{"station_id":%d,"config_version":0,"save":%t,"budget":{"preset":"custom","minutes":4,"screen":12,"formal":3,"catalog":28}}`, station, save)
		req := httptest.NewRequest("POST", "/api/probe-budget", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "test"})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != status {
			t.Fatalf("budget HTTP %d want %d", w.Code, status)
		}
		if status == 200 {
			var result struct{ Headers, Requests, Combinations int }
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Headers != 3 || result.Requests != 3*want || result.Combinations != want {
				t.Fatalf("unexpected per-station preview: %+v", result)
			}
		}
	}
	call(false, 200, 1)
	// The group is still active, but unavailable for probing. An empty
	// available set must not become the migration wildcard.
	setUnavailable := func(unavailable bool) {
		t.Helper()
		if _, err := s.db.ExecContext(t.Context(), `UPDATE relay_group_bindings b JOIN station_groups g ON g.id=b.group_id SET b.unavailable=? WHERE g.station_id=?`, unavailable, station); err != nil {
			t.Fatal(err)
		}
	}
	setUnavailable(true)
	configClient(t, s)(syncURL, "{}", 200)
	call(false, 200, 0)
	setUnavailable(false)
	configClient(t, s)(syncURL, "{}", 200)
	call(true, 200, 1)
	call(true, 400, 0)
	view, err := s.egressView()
	if err != nil {
		t.Fatal(err)
	}
	other, err := peer.egressView()
	if err != nil {
		t.Fatal(err)
	}
	if view.Sites[0].Budget.Catalog != 28 || other.Sites[0].Budget.Preset == "custom" {
		t.Fatal("saving a budget must affect only this station and instance")
	}
}

func TestJointProbeMySQL(t *testing.T) {
	s, _, station := jointFixture(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected live proxy request") }))
	defer proxy.Close()
	v, err := s.createProxyEndpoint(proxyEndpointInput{Name: "controlled", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	var headers, catalogs atomic.Int64
	var version, tested int64
	s.probes.transport = func(node *proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			if !req.Close || req.Method != "GET" || req.URL.Host != "joint.fixture.example" {
				t.Error("unexpected target or connection reuse")
			}
			models := `{"data":[{"id":"gpt-5.5"},{"id":"gpt-5"}]}`
			if req.Header.Get("Authorization") == "" {
				headers.Add(1)
				if node != nil {
					time.Sleep(10 * time.Millisecond)
				}
			} else {
				if req.URL.Path != "/v1/models" || req.Header.Get("Authorization") != "Bearer joint-secret" {
					t.Error("unexpected directory request")
				}
				catalogs.Add(1)
				if node == nil {
					models = `{"data":[{"id":"gpt-5"}]}`
				}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(models))}, nil
		})
	}
	if err := s.configureEgress(egressInput{StationID: station, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		view, err := s.egressView()
		if err != nil {
			t.Fatal(err)
		}
		site := view.Sites[0]
		if !site.Probing && site.Probe.CompletedAt != 0 {
			if site.Current != v.Nodes[0].ID || site.EndpointID == 0 || site.Coverage.Common != 1 || site.Coverage.Compared != 2 || site.Coverage.Requests != 6 || headers.Load() != 6 || catalogs.Load() < 6 || catalogs.Load() > 12 {
				t.Fatalf("expected complete coverage to beat fast headers, coverage=%+v headers=%d catalogs=%d", site.Coverage, headers.Load(), catalogs.Load())
			}
			if g := site.Routes[site.CurrentKey()].Groups[0]; !g.Changed || !g.Stale {
				t.Fatal("disagreeing exits cannot publish their union as an endpoint directory")
			}
			version, tested = site.Version, site.Comparison.TestedAt
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("round not published, status=%s", site.Probe.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	settings, err := s.codexRelaySettings()
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.Groups) != 1 || !slices.Contains(settings.Groups[0].Models, "gpt-5.5") || slices.Contains(settings.Groups[0].Models, "gpt-5") {
		t.Fatal("sampling must not add models to the shared directory")
	}

	// Reducing the budget below two complete triples must not republish old
	// evidence as fresh or clear the previously confirmed missing model.
	h := newHandler(s, false)
	h.sessions["test"] = time.Now().Add(time.Hour)
	body := fmt.Sprintf(`{"station_id":%d,"config_version":%d,"save":true,"budget":{"preset":"custom","minutes":4,"screen":12,"formal":3,"catalog":5}}`, station, version)
	req := httptest.NewRequest("POST", "/api/probe-budget", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: "test"})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("budget HTTP %d", w.Code)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		view, err := s.egressView()
		if err != nil {
			t.Fatal(err)
		}
		site := view.Sites[0]
		if site.Probe.Status == "budget" {
			if site.Current != v.Nodes[0].ID || site.Comparison.TestedAt != tested || !site.Routes[site.CurrentKey()].Eligible || site.Coverage.Requests != 0 || catalogs.Load() > 12 {
				t.Fatal("an incomplete round must leave the old ranking intact")
			}
			for _, r := range site.Routes {
				if r.Name == "直连" && !r.Missing {
					t.Fatal("an incomplete round cleared a confirmed model gap")
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no budget notice; status=%s", site.Probe.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestJointRevokeMySQL(t *testing.T) {
	s, peer, station := jointFixture(t)
	var first, second stationEndpoint
	if err := s.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
		list, err := s.stationEndpoints(ctx, tx, station, true)
		if err != nil {
			return err
		}
		first, second = list[0], list[0]
		second.ID, second.Default, second.BaseURL = 0, false, "https://second.fixture.example/v1"
		return s.saveStationEndpoint(ctx, tx, &second)
	}); err != nil {
		t.Fatal(err)
	}
	var revoked atomic.Bool
	started, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	s.probes.transport = func(*proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			if revoked.Load() {
				if req.URL.Host != "second.fixture.example" {
					t.Error("probe sent to revoked endpoint")
				}
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			} else if req.URL.Host == "second.fixture.example" {
				time.Sleep(20 * time.Millisecond)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.5"}]}`))}, nil
		})
	}
	if err := s.configureEgress(egressInput{StationID: station, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		view, err := s.egressView()
		if err != nil {
			t.Fatal(err)
		}
		site := view.Sites[0]
		if !site.Probing && site.BackupCount == 1 && site.EndpointID == first.ID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no backup: status=%s", site.Probe.Status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	configClient(t, peer)(syncURL, "{}", 200)
	if err := peer.modifyEndpoint(t.Context(), endpointAction{Action: "revoke", StationID: station, ID: first.ID, Version: first.editVersion()}); err != nil {
		t.Fatal(err)
	}
	if v, err := s.egressView(); err != nil || v.Sites[0].EndpointID != first.ID {
		t.Fatal("peer change replaced local selection before sync")
	}
	revoked.Store(true)
	configClient(t, s)(syncURL, "{}", 200)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("no follow-up probe")
	}
	view, err := s.egressView()
	if err != nil {
		t.Fatal(err)
	}
	if site := view.Sites[0]; site.Blocked || site.EndpointID != second.ID {
		t.Fatal("revocation must select a rechecked backup before follow-up network I/O")
	}
}

func TestJointCatalogFreshnessMySQL(t *testing.T) {
	s, _, station := jointFixture(t)
	var count atomic.Int32
	s.probes.transport = func(*proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			body := ""
			if req.Header.Get("Authorization") != "" {
				body = fmt.Sprintf(`{"data":[{"id":"gpt-5.5"},{"id":"gpt-5.%d"}]}`, count.Add(1))
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
	}
	if err := s.configureEgress(egressInput{StationID: station, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		view, err := s.egressView()
		if err != nil {
			t.Fatal(err)
		}
		site := view.Sites[0]
		if !site.Probing && site.Probe.CompletedAt != 0 {
			r := site.Routes[site.CurrentKey()]
			if !r.Eligible || len(r.Groups) != 1 || !r.Groups[0].Changed || !r.Groups[0].Stale {
				t.Fatal("fresh local coverage must not freshen a stale directory without a quorum")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("round not published")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestJointRouteDemandMySQL(t *testing.T) {
	s, _, station := jointFixture(t)
	s.probes.transport = func(*proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.5"}]}`))}, nil
		})
	}
	if err := s.configureEgress(egressInput{StationID: station, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	var version int64
	for round := 0; round < 2; round++ {
		deadline := time.Now().Add(5 * time.Second)
		for {
			v, err := s.egressView()
			if err != nil {
				t.Fatal(err)
			}
			site := v.Sites[0]
			if !site.Probing && site.Version > version && site.Comparison.Comparable {
				version = site.Version
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("demand change did not initiate a new round %d", round)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if round == 0 {
			if err := s.deleteResponsesRoute("gpt-5.5"); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestJointNewDemandMySQL(t *testing.T) {
	s, _, station := jointFixture(t, "gpt-6.3-astra")
	client, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	var alt stationEndpoint
	if err := s.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
		list, err := s.stationEndpoints(ctx, tx, station, true)
		if err != nil {
			return err
		}
		alt = list[0]
		alt.ID, alt.Default, alt.BaseURL = 0, false, "https://more.fixture.example/v1"
		return s.saveStationEndpoint(ctx, tx, &alt)
	}); err != nil {
		t.Fatal(err)
	}
	var hold atomic.Bool
	release := make(chan struct{})
	defer func() {
		if hold.Load() {
			close(release)
		}
	}()
	s.probes.transport = func(*proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			if hold.Load() {
				select {
				case <-release:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			body := `{"data":[{"id":"gpt-5.5"}]}`
			if req.URL.Host == "more.fixture.example" {
				time.Sleep(20 * time.Millisecond)
				body = `{"data":[{"id":"gpt-5.5"},{"id":"gpt-6.3-astra"}]}`
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
	}
	configVersion := func() int64 {
		t.Helper()
		config, err := s.workConfig(t.Context(), s.db)
		if err != nil {
			t.Fatal(err)
		}
		return config.(map[string]any)["config"].(int64)
	}
	before := configVersion()
	if err := s.configureEgress(egressInput{StationID: station, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	wait := func(alternate bool) siteEgress {
		for deadline := time.Now().Add(5 * time.Second); ; {
			v, err := s.egressView()
			if err != nil {
				t.Fatal(err)
			}
			e := v.Sites[0]
			if e.Chosen && !e.Probing && (e.EndpointID == alt.ID) == alternate {
				return e
			}
			if time.Now().After(deadline) {
				t.Fatalf("selection did not settle: %s", e.Probe.Status)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	e := wait(false)
	if configVersion() != before+1 {
		t.Fatal("sampling must not publish a workbench configuration change")
	}
	group := e.Routes[e.CurrentKey()].Groups[0].ID
	const extra = "gpt-6.3-astra"
	saveCodexRoutePassingWork(t, s, s.db, group, extra)
	hold.Store(true)
	if err := s.saveCodexModelRoute(extra, group); err != nil {
		t.Fatal(err)
	}
	before = configVersion()
	list, err := s.responsesUpstream(client, "")
	if err != nil || !slices.Equal(list.Models, []string{"gpt-5.5"}) {
		t.Fatal("peer catalog leaked into local admission or existing model was lost")
	}
	if _, err := s.responsesUpstream(client, extra); err == nil {
		t.Fatal("unconfirmed model was routable")
	}
	hold.Store(false)
	close(release)
	wait(true)
	if up, err := s.responsesUpstream(client, extra); err != nil || up.EndpointID != alt.ID {
		t.Fatal("new model was not admitted after local confirmation")
	}
	if configVersion() != before {
		t.Fatal("unchanged catalog published another workbench version")
	}
}
