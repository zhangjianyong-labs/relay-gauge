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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

func TestEndpointDetectionHistoryMySQL(t *testing.T) {
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "generation.fixture.example" {
			t.Error("wrong generation target")
		}
		writeGenerationStream(w, "<html><svg>pelican</svg></html>")
	})
	first, second, _ := testNodePair(t)
	target := recoveryRelay(t, first, "https://sample.fixture.example", "sample", "gpt-5")
	const legacy = "https://generation.fixture.example/v1"
	if _, err := first.saveStationGenerationURL(target.StationID, legacy); err != nil {
		t.Fatal(err)
	}
	activateTestEndpoints(t, first)
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, second, 1, "success")
	h := newTestHandler(t, second, "details-test", false)
	response := callWeb(h, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/runs/%d/details", work.ID), nil), &http.Cookie{Name: sessionCookie, Value: h.createSession()})
	var details struct {
		endpointHistory
		Mode string `json:"egress_mode"`
	}
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &details) != nil || details.EndpointURL != legacy || details.EndpointID == 0 || details.InstanceID != first.nodeID || details.Mode != "direct" {
		t.Error("missing original execution target")
	}
}

// Seed an already selected pair without scheduling network probes.
func selectUsageEndpoint(s *store, station int64, base string) error {
	return s.configTransaction(context.Background(), configStations|configEgress, func(ctx context.Context, tx *sql.Tx) error {
		e, err := s.readEgress(ctx, tx, station, true)
		if err != nil {
			return err
		}
		e.Locked = true
		list, err := s.stationEndpoints(ctx, tx, station, true)
		if err != nil {
			return err
		}
		for _, ep := range list {
			if ep.BaseURL == base {
				e.EndpointID = ep.ID
				e.SelectionVersion++
				return s.writeEgress(ctx, tx, e)
			}
		}
		id, account, err := s.endpointBinding(ctx, tx, station)
		if err != nil {
			return err
		}
		ep := stationEndpoint{StationID: station, ConnectionID: id, AccountID: account, BaseURL: base, Name: "selected", Enabled: true, Authorized: true, Verified: true, ProbeAllowed: true, Status: "ready", Sources: []string{"manual"}}
		if err := s.saveStationEndpoint(ctx, tx, &ep); err != nil {
			return err
		}
		e.EndpointID = ep.ID
		e.SelectionVersion++
		return s.writeEgress(ctx, tx, e)
	})
}

func TestEndpointRefreshCatalogMySQL(t *testing.T) {
	const primary = "https://sample.fixture.example/v1"
	const alternate = "https://catalog.fixture.example/v1"
	first, second, _ := testNodePair(t)
	target := recoveryRelay(t, first, primary, "sample", "gpt-5")
	activateTestEndpoints(t, first)
	if err := selectUsageEndpoint(first, target.StationID, alternate); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "catalog.fixture.example" || r.URL.Path != "/v1/models" || r.Method != "GET" {
			t.Error("wrong catalog target")
		}
		if calls.Add(1) == 1 {
			fmt.Fprint(w, `{"data":[{"id":"gpt-5-mini"}]}`)
			return
		}
		for _, base := range []string{primary, alternate} {
			if err := selectUsageEndpoint(first, target.StationID, base); err != nil {
				t.Error(err)
			}
		}
		fmt.Fprint(w, `{"data":[{"id":"gpt-5-nano"}]}`)
	})
	h := newTestHandler(t, first, "models-test", false)
	body := fmt.Sprintf(`{"station_id":%d,"group_id":%d,"base_url":%q}`, target.StationID, target.GroupID, primary)
	refresh := func() int {
		return callWeb(h, newWebJSON("/api/models", body), &http.Cookie{Name: sessionCookie, Value: h.createSession()}).Code
	}
	if refresh() != 200 || refresh() == 200 || calls.Load() != 2 {
		t.Error("refresh did not reject a superseded selection")
	}
	state, err := second.state()
	if err != nil {
		t.Fatal(err)
	}
	models := state.(benchmarkState).Stations[0].Groups[0].Models
	if !slices.Contains(models, "gpt-5-mini") || slices.Contains(models, "gpt-5-nano") {
		t.Error("late result replaced current catalog")
	}
}

func TestEndpointSyncCatalogMySQL(t *testing.T) {
	const primary = "https://sample.fixture.example/v1"
	const alternate = "https://catalog.fixture.example/tenant"
	first, second, _ := testNodePair(t)
	session, _ := json.Marshal(relayprotocol.Session{AccountID: "sync", AccessToken: fakeRelayAccess})
	c, err := first.saveRelayConnection(relayConnection{Provider: "sub2api", PanelURL: "https://sample.fixture.example", BaseURL: primary, Name: "sync", AccountID: "sync", Session: session})
	if err != nil {
		t.Fatal(err)
	}
	panel := &relayScenario{t: t, keys: map[string][]relayprotocol.Key{}, models: map[string][]string{}}
	for _, name := range []string{"one", "two"} {
		panel.groups = append(panel.groups, relayprotocol.Group{ID: name, Name: name, Multiplier: 2})
		panel.keys[name] = []relayprotocol.Key{{ID: name, Name: "relaygauge-local", GroupID: name, Usable: true}}
		key := "fixture-secret-" + name
		panel.models[key] = []string{"gpt-5"}
		_, err := first.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: name, RemoteKeyID: name, Name: name, Model: "gpt-5", Models: []string{"gpt-5"}, APIKey: key, Multiplier: 1, StableID: true})
		if err != nil {
			t.Fatal(err)
		}
	}
	c, err = first.loadRelayConnection(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	activateTestEndpoints(t, first)
	if err := selectUsageEndpoint(first, c.StationID, alternate); err != nil {
		t.Fatal(err)
	}
	var calls, discoveries atomic.Int32
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() == "https://sample.fixture.example/api/v1/settings/public" {
			discoveries.Add(1)
			if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
				t.Error("unexpected discovery request")
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.URL.Host != "catalog.fixture.example" || r.URL.Path != "/tenant/models" || r.Method != "GET" {
			t.Error("wrong catalog target")
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"gpt-5-mini"}]}`)
	})
	service := newRelayService(first)
	service.factory = func(string, string) (relayprotocol.Protocol, error) { return panel, nil }
	results, err := service.syncRelayConnection(&relaySyncJob{}, c)
	if err != nil || discoveries.Load() != 1 || calls.Load() != 2 || len(results) != 2 || results[0].Status != "failed" || results[1].Status != "multiplier_changed" {
		t.Fatal("catalog failure should not roll back other groups")
	}
	state, err := second.state()
	if err != nil {
		t.Fatal(err)
	}
	groups := state.(benchmarkState).Stations[0].Groups
	if !slices.Contains(groups[0].Models, "gpt-5") || !slices.Contains(groups[1].Models, "gpt-5-mini") {
		t.Error("missing preserved or refreshed models")
	}
}

func TestEndpointFingerprintSwitchMySQL(t *testing.T) {
	const primary = "https://sample.fixture.example/v1"
	const alternate = "https://sampling.fixture.example/v1"
	first, second, db := testNodePair(t)
	if _, err := db.Exec(`REPLACE INTO official_model_prices(model,data) VALUES ('gpt-5-mini','{"model":"gpt-5-mini","version":"synthetic","active":{"input":"1","cached":"0.5","output":"5"}}')`); err != nil {
		t.Fatal(err)
	}
	if err := first.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	target := recoveryRelay(t, first, primary, "sample", "gpt-5-mini")
	activateTestEndpoints(t, first)
	configClient(t, second)(syncURL, "{}", 200)
	second.endpointCheck = first.endpointCheck
	upstream := fingerprintUpstream{steps: make(chan fingerprintReply, 1)}
	upstream.steps <- fingerprintReply{question: 1, count: 296, model: target.Model}
	var calls atomic.Int32
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			if r.URL.Host != "sample.fixture.example" {
				t.Error("wrong work target")
			}
			writeGenerationStream(w, "<html><svg>pelican</svg></html>")
			return
		}
		if r.URL.Host != "sampling.fixture.example" {
			t.Error("wrong sampling target")
		}
		upstream.serve(t)(w, r)
		for _, base := range []string{primary, alternate} {
			if err := selectUsageEndpoint(second, target.StationID, base); err != nil {
				t.Error(err)
			}
		}
	})
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, second, 1, "success")
	if err := selectUsageEndpoint(second, target.StationID, alternate); err != nil {
		t.Fatal(err)
	}
	pkg := releaseFixture(t, "change")
	second.fingerprintPackage = testFingerprintPackage()
	second.fingerprintRunner = configuredFingerprintRunnerWithPreflight(pkg.Directory, pkg.Digest, second.validateFingerprintTask)
	if _, err := second.startFingerprintRun(work.ID, "fe5a5aa6-9047-4b22-9c30-c340d5710003"); err != nil {
		t.Fatal(err)
	}
	run, result := fingerprintHistoryAt(t, first, work.ID, "error")
	if calls.Load() != 2 || len(result.Questions) != 2 || !result.Questions[0].Completed || valueOrEmpty(result.Questions[0].EstimateUSD) != "0.00033" || result.Questions[1].Sent || len(result.Ranking) != 0 {
		t.Fatal("changed selection mixed samples or lost usage")
	}
	var source, sample endpointHistory
	if json.Unmarshal(run.SourceRoute, &source) != nil || json.Unmarshal(run.SamplingRoute, &sample) != nil || source.InstanceID != first.nodeID || source.EndpointURL != primary || sample.InstanceID != second.nodeID || sample.EndpointURL != alternate || sample.SelectionVersion != 1 {
		t.Error("missing distinct immutable histories")
	}
}

func TestEndpointRequestHistoryMySQL(t *testing.T) {
	const primary = "https://historical.fixture.example/v1"
	const alternate = "https://alternate.fixture.example/tenant"
	const model = "gpt-6.3-astra"
	s, peer, db := testNodePair(t)
	target := recoveryRelay(t, s, primary, "historical", model)
	saveCodexRoutePassingWork(t, s, db, target.GroupID, model)
	if err := s.saveCodexModelRoute(model, target.GroupID); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	activateTestEndpoints(t, s)
	if err := selectUsageEndpoint(s, target.StationID, alternate); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.URL.String() != alternate+"/responses" {
			t.Error("unexpected forwarding target")
		}
		if err := selectUsageEndpoint(s, target.StationID, primary); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"completed","output":[]}`)
	})
	h := newHandler(s, false)
	req := newWebJSON("/v1/responses", `{"model":"gpt-6.3-astra","input":[]}`)
	req.Header.Set("Authorization", "Bearer "+key)
	if result := callWeb(h, req, nil); result.Code != 200 || calls.Load() != 1 {
		t.Fatalf("request HTTP %d calls=%d", result.Code, calls.Load())
	}
	get := historyReader(t, peer)
	var page struct{ Requests []requestSummary }
	get("/api/codex/requests?summary=1", false, 200, &page)
	if len(page.Requests) != 1 {
		t.Fatal("missing request history")
	}
	var detail codexRelayRequestView
	get("/api/codex/requests?id="+page.Requests[0].ID, false, 200, &detail)
	if detail.endpointHistory != page.Requests[0].endpointHistory || detail.EndpointURL != alternate || detail.InstanceID != s.nodeID || detail.EndpointName != "selected" || detail.EndpointID == 0 || detail.EndpointVersion == 0 || detail.SelectionVersion != 1 || detail.EgressMode != "direct" {
		t.Fatal("history did not retain the original instance and endpoint")
	}
	payload, err := json.Marshal(detail)
	if err != nil || strings.Contains(string(payload), `"fixture"`) || strings.Contains(string(payload), key) {
		t.Fatal("request history exposed credentials")
	}
}

func TestEndpointRetryCredentialRotationMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	fixture := newRequestRetryFixture(t, entry, 1, 2, nil)
	station := fixture.station(t, "rotate")
	target := detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
	setPelicanTestRoutes(t, entry, target)
	if err := entry.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := entry.enqueueGenerationRuns([]RunTarget{{StationID: station.ID, GroupID: target.GroupID}}, target.Model, -1); err != nil {
		t.Fatal(err)
	}
	fixture.waitRetries(t, 1)
	for _, key := range []string{"replacement", "fixture"} {
		if _, err := entry.saveStation(StationInput{ID: &station.ID, Name: station.Name, BaseURL: station.BaseURL, Model: "gpt-5", APIKey: key}); err != nil {
			close(fixture.release)
			t.Fatal(err)
		}
	}
	close(fixture.release)
	waitRequestRetryResults(t, entry, map[string]string{"gpt-5": "error"})
	fixture.checkCalls(t, map[string]int{"gpt-5": 2})
}

func TestEndpointClientModelsMySQL(t *testing.T) {
	first, peer, db := testNodePair(t)
	target := recoveryRelay(t, first, "https://shared.fixture.example/v1", "shared", qualityModel, "gpt-5-mini")
	if err := first.saveCodexModelRoute(qualityModel, target.GroupID); err != nil {
		t.Fatal(err)
	}
	activateTestEndpoints(t, first)
	peer.endpointCheck = first.endpointCheck
	if err := peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
		e, err := peer.readEgress(ctx, tx, target.StationID, true)
		if err != nil {
			return err
		}
		e.Locked = true
		e.Blocked = true
		return peer.writeEgress(ctx, tx, e)
	}); err != nil {
		t.Fatal(err)
	}
	key, _, err := first.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	configClient(t, peer)(syncURL, "{}", 200)
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("unexpected catalog request")
		w.WriteHeader(503)
	})
	check := func(entry *store, visible bool, code string) {
		t.Helper()
		h := newHandler(entry, false)
		useQualityUpstream(h, func(string) { t.Error("unexpected forwarding") })
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		res := callWeb(h, req, nil)
		var list struct {
			Models []struct{ Slug string }
		}
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &list) != nil {
			t.Fatalf("models HTTP %d", res.Code)
		}
		if visible && (len(list.Models) != 1 || list.Models[0].Slug != qualityModel) || !visible && len(list.Models) != 0 {
			t.Fatal("catalog must exclude locally unavailable or closed channels")
		}
		if visible {
			return
		}
		req = newWebJSON("/v1/responses", `{"model":"gpt-5.5","input":[]}`)
		req.Header.Set("Authorization", "Bearer "+key)
		if result := callWeb(h, req, nil); result.Code != 503 || !strings.Contains(result.Body.String(), code) {
			t.Fatalf("expected forwarding rejection, HTTP %d", result.Code)
		}
	}
	// The unreviewed model is listed only where its endpoint is available.
	check(first, true, "")
	check(peer, false, "relay_unavailable")
	work := saveCodexRouteTestWork(t, db, target.GroupID, qualityModel, "2026-12-08T01:00:00Z")
	if err := first.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	configClient(t, peer)(syncURL, "{}", 200)
	check(first, false, "relay_quality_unavailable")
	check(peer, false, "relay_unavailable")
	restoreManualRoute(t, first, target.GroupID)
	configClient(t, peer)(syncURL, "{}", 200)
	check(first, true, "")
	check(peer, false, "relay_unavailable")
}

func TestEndpointDetectionAdmissionMySQL(t *testing.T) {
	started, release := make(chan struct{}, workerCount), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	var sampled atomic.Int32
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Host, "hold-"):
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		case r.URL.Host == "new.fixture.example":
			sampled.Add(1)
		default:
			t.Error("queued work used stale permission or wrong route")
		}
		writeGenerationStream(w, "<html><svg>pelican</svg></html>")
	})
	entry, _ := openRelayTestStore(t)
	defer resume()
	var blockers []detectionTarget
	for i := range workerCount {
		name := fmt.Sprintf("hold-%d", i)
		blockers = append(blockers, recoveryRelay(t, entry, "https://"+name+".fixture.example/v1", name, "gpt-5"))
	}
	manual := recoveryRelay(t, entry, "https://manual.fixture.example/v1", "manual", "gpt-5")
	automatic := recoveryRelay(t, entry, "https://auto.fixture.example/v1", "auto", "gpt-5-mini")
	setPelicanTestRoutes(t, entry, automatic)
	setCountThreshold(t, entry, 1)
	activateTestEndpoints(t, entry)
	for _, blocker := range blockers {
		if _, err := entry.startDetectionRun(blocker); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("worker did not start")
		}
	}
	if _, err := entry.startDetectionRun(manual); err != nil {
		t.Fatal(err)
	}
	if err := entry.recordCodexRequest(countBusinessRecord("queued", automatic)); err != nil {
		t.Fatal(err)
	}
	if err := selectUsageEndpoint(entry, automatic.StationID, "https://new.fixture.example/v1"); err != nil {
		t.Fatal(err)
	}
	for _, allowed := range []bool{false, true} {
		if err := entry.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
			list, err := entry.stationEndpoints(ctx, tx, manual.StationID, true)
			if err != nil {
				return err
			}
			ep := list[0]
			ep.Authorized = allowed
			return entry.saveStationEndpoint(ctx, tx, &ep)
		}); err != nil {
			t.Fatal(err)
		}
	}
	state, err := entry.state()
	if err != nil {
		t.Fatal(err)
	}
	waiting := state.(benchmarkState)
	if len(waiting.Runs) != workerCount+1 || len(waiting.PelicanDemands) != 1 || waiting.PelicanDemands[0].detectionTarget != automatic || !slices.Equal(waiting.PelicanDemands[0].Reasons, []string{"first", "count"}) {
		t.Fatal("full slots must leave one merged demand without creating an automatic run")
	}
	resume()
	work := waitPelicanWorks(t, entry, workerCount+2, "success")
	if work.Endpoint.EndpointURL != "https://new.fixture.example/v1" || !slices.Equal(work.PelicanReasons, []string{"first", "count"}) {
		t.Fatal("automatic work must freeze the admitted endpoint and retain both triggers")
	}
	state, err = entry.state()
	if err != nil {
		t.Fatal(err)
	}
	runs := state.(benchmarkState).Runs
	if sampled.Load() != 1 || runs[1].StationID != manual.StationID || runs[1].Status != "error" || runs[0].StationID != automatic.StationID {
		t.Fatal("manual work revived or automatic work did not resolve at admission")
	}
}

func TestEndpointLateDetectionMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	target := recoveryRelay(t, s, "https://start.fixture.example/v1", "start", "gpt-5")
	setPelicanTestRoutes(t, s, target)
	setCountThreshold(t, s, 200)
	activateTestEndpoints(t, s)
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		if err := selectUsageEndpoint(s, target.StationID, "https://new.fixture.example/v1"); err != nil {
			t.Error(err)
		}
		writeGenerationStream(w, "<html><svg>pelican</svg></html>")
	})
	if _, err := s.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, s, 1, "success")
	if work.Endpoint.EndpointURL != "https://start.fixture.example/v1" {
		t.Fatal("late work lost its historical target")
	}
	if err := s.pelicanChannelSelected(target); err != nil {
		t.Fatal(err)
	}
	// The successful work is still fresh for this station, group and model.
	// Selecting the new route must not enqueue another first-use generation.
	waitPelicanWorks(t, s, 1, "success")
}
