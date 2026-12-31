package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

func TestEndpointDiscoveryMySQL(t *testing.T) {
	db, _ := openRelayTestStore(t)
	c := saveRelaySyncTestStation(t, db, relayConnection{Name: "合成站", Provider: "sub2api", AccountID: "42", PanelURL: "https://panel.example", BaseURL: "https://panel.example/v1", Session: []byte(`{}`)}, "11")
	activateTestEndpoints(t, db)
	service := newRelayService(db)
	h := &benchmarkHandler{workspace: db, relay: service, sessions: map[string]time.Time{"session": time.Now().Add(time.Hour)}}
	gateway := "https://A.example/"
	status := 200
	service.oauth.client.Transport = relayTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "GET" || req.URL.String() != "https://panel.example/api/v1/settings/public" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" {
			t.Fatal("discovery must only read public settings without credentials")
		}
		body := fmt.Sprintf(`{"code":0,"data":{"backend_mode_enabled":false,"api_base_url":%q,"server_address":"https://not-a-gateway.example"}}`, gateway)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	type view struct {
		Conflict  bool
		Status    string
		Pending   int
		Last      int64 `json:"last_valid"`
		Endpoints []stationEndpoint
	}
	call := func(action string, e stationEndpoint) view {
		t.Helper()
		req := newWebJSON("/api/endpoint-discovery", fmt.Sprintf(`{"action":%q,"station_id":%d,"id":%d,"version":%d}`, action, c.StationID, e.ID, e.Version))
		resp := callWeb(h, req, &http.Cookie{Name: sessionCookie, Value: "session"})
		var v view
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &v) != nil {
			t.Fatalf("%s: HTTP %d", action, resp.Code)
		}
		return v
	}
	discover := func() view { return call("discover", stationEndpoint{}) }
	first := discover()
	if first.Status != "single" || first.Pending != 1 || first.Last == 0 || len(first.Endpoints) != 2 {
		t.Fatalf("expected one supplemental gateway, got %+v", first)
	}
	a := first.Endpoints[1]
	if a.BaseURL != "https://a.example/v1" || a.Default || a.Authorized || a.Verified || a.Enabled || a.Status != "pending" {
		t.Fatalf("unexpected candidate: %+v", a)
	}
	gateway = "https://a.example/v1"
	if v := discover(); len(v.Endpoints) != 2 || v.Endpoints[1].ID != a.ID {
		t.Fatal("duplicate gateway")
	}
	gateway = "https://b.example/custom"
	v := discover()
	if v.Pending != 2 || len(v.Endpoints) != 3 || !v.Endpoints[0].Default || !v.Endpoints[0].Authorized || v.Endpoints[2].BaseURL != gateway {
		t.Fatal("single value change replaced existing target")
	}
	status = 503
	if failed := discover(); failed.Status != "failed" || failed.Last != v.Last || failed.Pending != 2 {
		t.Fatal("lost valid evidence after failure")
	}

	status = 200
	gateway = "https://a.example"
	call("ignore", a)
	ignored := discover()
	if ignored.Pending != 1 || ignored.Endpoints[1].Status != "ignored" {
		t.Fatal("rediscovery undid ignore")
	}
	restored := call("unignore", ignored.Endpoints[1])
	if restored.Pending != 2 || restored.Endpoints[1].Authorized || restored.Endpoints[1].Enabled {
		t.Fatal("unignore authorized the target")
	}

	status = 200
	gateway = "https://a.example"
	evidence := func(account, address string, code int) view {
		t.Helper()
		req := newWebJSON("/api/endpoint-discovery", fmt.Sprintf(`{"action":"discover","station_id":%d,"extension":{"origin":"https://panel.example","official_account_id":%q,"source":"api_base_url","gateway":%q}}`, c.StationID, account, address))
		resp := callWeb(h, req, &http.Cookie{Name: sessionCookie, Value: "session"})
		var v view
		if resp.Code != code || json.Unmarshal(resp.Body.Bytes(), &v) != nil {
			t.Fatalf("extension HTTP %d", resp.Code)
		}
		return v
	}
	evidence("43", "https://foreign.example", 400)
	if x := evidence("42", "https://127.0.0.1", 200); x.Pending != 2 || x.Status != "partial" {
		t.Fatal("unsafe evidence was trusted")
	}
	x := evidence("42", "https://c.example", 200)
	if x.Pending != 3 || x.Status != "partial" || !x.Conflict {
		t.Fatal("conflicting singletons must produce a reviewable union")
	}
	if x := evidence("42", "https://C.example/v1", 200); x.Pending != 3 {
		t.Fatal("same identity and address duplicated")
	}
	status = 503
	if x := evidence("42", "https://a.example", 200); x.Pending != 3 || len(x.Endpoints[1].Sources) != 2 {
		t.Fatal("extension evidence lost when server failed")
	}

	// An adapter must attest the semantics of an empty inventory, not just
	// return an empty slice. A conflicting login report vetoes withdrawals.
	inventory := gatewayInventory{Source: "official:test", Status: "complete", Addresses: []string{c.BaseURL}}
	service.inventory = func(context.Context, string) gatewayInventory { return inventory }
	if v := discover(); v.Status != "complete" || !v.Endpoints[0].Authorized {
		t.Fatal("official inventory lost same-address migration")
	}
	inventory.Addresses = nil
	if v := discover(); v.Status != "partial" || !v.Endpoints[0].Authorized {
		t.Fatal("ambiguous empty inventory revoked authorization")
	}
	inventory.ExplicitEmpty = true
	if v := evidence("42", c.BaseURL, 200); !v.Conflict || !v.Endpoints[0].Authorized {
		t.Fatal("conflicting inventory revoked authorization")
	}
	if e := discover().Endpoints[0]; e.Status != "removed" || e.Authorized || e.Verified || e.ProbeAllowed {
		t.Fatal("unambiguous withdrawal did not suspend default")
	}
	inventory.Addresses = []string{c.BaseURL}
	if e := discover().Endpoints[0]; e.Status != "removed" || e.Authorized {
		t.Fatal("rediscovery restored permission")
	}
}

func TestEndpointImportMySQL(t *testing.T) {
	db, _ := openRelayTestStore(t)
	activateTestEndpoints(t, db)
	s := newRelayService(db)
	const origin = "https://panel.example"
	const gateway = "https://gateway.example/custom"
	requests := 0
	old := safeRelayTransport
	t.Cleanup(func() { safeRelayTransport = old })
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		requests++
		if r.Method != "GET" || r.URL.String() != gateway+"/models" || r.Header.Get("Authorization") != "Bearer fixture-group-key" {
			t.Fatal("sent outside approved gateway")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
	})
	s.oauth.client.Transport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != origin+"/api/v1/settings/public" || r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected public request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"backend_mode_enabled":false,"api_base_url":"https://second.example"}}`))}, nil
	})
	proof, err := db.sealBrowserDiscovery(browserRelayDiscovery{SiteID: "sub2api", Origin: origin, Gateway: gateway, Name: "合成站"}, "session")
	if err != nil {
		t.Fatal(err)
	}
	rate, usable := 0.1, true
	in := browserRelayRequest{SiteID: "sub2api", workspaceSession: "session", DiscoveryProof: proof, CrossConfirmed: true, OfficialAccountID: "42", AccountID: browserAccountID("sub2api", "42"), Groups: []browserRelayGroup{{ID: "2", OfficialID: "2", Name: "合成组", Multiplier: &rate}}, GroupIDs: []string{"2"}, Keys: []browserRelayKey{}}
	call := func(action string) browserRelayResponse {
		t.Helper()
		raw, err := s.browserRelay(t.Context(), action, in)
		if err != nil {
			t.Fatal(err)
		}
		return raw.(browserRelayResponse)
	}
	review := call("prepare")
	if len(review.Create) != 0 || review.EndpointReview == nil || review.EndpointReview.BaseURL != gateway {
		t.Fatal("legacy cross confirmation authorized first import")
	}
	in.EndpointApproval = review.EndpointReview
	changed, err := db.sealBrowserDiscovery(browserRelayDiscovery{SiteID: "sub2api", Origin: origin, Gateway: "https://changed.example/v1", Name: "合成站"}, "session")
	if err != nil {
		t.Fatal(err)
	}
	in.DiscoveryProof = changed
	if updated := call("prepare"); updated.EndpointReview == nil || updated.EndpointReview.BaseURL != "https://changed.example/v1" || len(updated.Create) != 0 {
		t.Fatal("stale approval used across changed declaration")
	}
	in.DiscoveryProof = proof
	review = call("prepare")
	if review.EndpointReview == nil {
		t.Fatal("stale revision authorized bootstrap")
	}
	in.EndpointApproval = review.EndpointReview
	plan := call("prepare")
	if len(plan.Create) != 1 || requests != 0 {
		t.Fatal("approved plan missing")
	}
	in.ConnectionID = plan.ConnectionID
	in.Keys = []browserRelayKey{{ID: "17", Name: plan.Create[0].Name, GroupID: "2", Usable: &usable}}
	in.PreparedKey = &browserRelayPreparedKey{ID: "17", Name: plan.Create[0].Name, GroupID: "2", Secret: "fixture-group-key"}
	in.EndpointApproval = nil
	if call("sync").EndpointReview == nil || requests != 0 {
		t.Fatal("legacy sync bypassed authorization")
	}
	in.EndpointApproval = review.EndpointReview
	saved := call("sync")
	if saved.StationID == 0 || requests != 1 {
		t.Fatalf("approved gateway import failed: %+v", saved.Results)
	}
	v, err := s.endpointDiscovery(t.Context(), endpointDiscoveryInput{Action: "status", StationID: saved.StationID})
	if err != nil || len(v.Endpoints) != 2 || !v.Endpoints[0].Default || !v.Endpoints[0].Authorized || !v.Endpoints[0].Verified || !v.Endpoints[0].ProbeAllowed || v.Pending != 1 || v.Endpoints[1].Authorized {
		t.Fatalf("wrong first import permissions: %+v %v", v, err)
	}
	// Once bound, an old extension must use the current authorized route,
	// including the declared path, not the newly discovered candidate.
	in.EndpointApproval = nil
	in.PreparedKey = nil
	if again := call("sync"); requests != 2 || len(again.Results) != 1 || !again.Results[0].OK {
		t.Fatal("existing sync did not use approved route")
	}
	in.EndpointApproval = review.EndpointReview
	// Old extensions repeat their original discovery proof, even after a
	// withdrawal. Neither the proof nor a stale bootstrap approval is enough.
	inventory := gatewayInventory{Source: "official:test", Status: "complete", Addresses: []string{gateway}}
	s.inventory = func(context.Context, string) gatewayInventory { return inventory }
	for range 2 {
		if _, err := s.endpointDiscovery(t.Context(), endpointDiscoveryInput{Action: "discover", StationID: saved.StationID}); err != nil {
			t.Fatal(err)
		}
		inventory.Addresses, inventory.ExplicitEmpty = nil, true
	}
	for _, action := range []string{"sync", "prepare"} {
		if _, err := s.browserRelay(t.Context(), action, in); err != pausedEndpointImport || requests != 2 {
			t.Fatalf("legacy %s after withdrawal: %v", action, err)
		}
	}
}

func TestPersonalEndpointReviewMySQL(t *testing.T) {
	db, sqlDB := openRelayTestStore(t)
	activateTestEndpoints(t, db)
	s := newRelayService(db)
	old := safeRelayTransport
	t.Cleanup(func() { safeRelayTransport = old })
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://personal.example/v1/models" || r.Header.Get("Authorization") != "Bearer sk-fixture-group-key" {
			t.Error("unexpected gateway or credential")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
	})
	var name string
	mockPersonal(t, s, func(r *http.Request) (int, string) {
		advanceMockImportTime(t, sqlDB, r)
		meta := fmt.Sprintf(`{"id":17,"name":%q,"group":"test","status":1,"expired_time":-1,"unlimited_quota":true}`, name)
		switch r.URL.Path {
		case "/api/user/self":
			return 200, `{"success":true,"data":{"id":42}}`
		case "/api/user/self/groups":
			return 200, `{"success":true,"data":{"test":{"ratio":1}}}`
		case "/api/token/":
			if r.Method == "POST" {
				var input struct{ Name string }
				if json.NewDecoder(r.Body).Decode(&input) != nil || !relayprotocol.IsDedicatedKey(input.Name) {
					t.Error("invalid dedicated key")
				}
				name = input.Name
				return 200, `{"success":true}`
			}
			if name == "" {
				return 200, `{"success":true,"data":{"page":1,"page_size":100,"total":0,"items":[]}}`
			}
			return 200, `{"success":true,"data":{"page":1,"page_size":100,"total":1,"items":[` + meta + `]}}`
		case "/api/token/17":
			return 200, `{"success":true,"data":` + meta + `}`
		case "/api/token/17/key":
			return 200, `{"success":true,"data":{"key":"fixture-group-key"}}`

		}
		return 0, ""
	})
	in := accessRequest{Address: "https://personal.example", Token: "nap_fixture"}
	result, err := s.accessAction(t.Context(), "save", in)
	if err != nil {
		t.Fatal(err)
	}
	in.EndpointApproval, _ = result.(map[string]any)["endpoint_review"].(*endpointApproval)
	if in.EndpointApproval == nil || name != "" {
		t.Fatal("token verification is not gateway approval")
	}
	if _, err = s.accessAction(t.Context(), "save", in); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		state, err := s.relaySyncStatus("")
		if err != nil {
			t.Fatal(err)
		}
		if state["status"] != "completed" {
			continue
		}
		views := state["newapi_access"].([]accessView)
		if len(views) != 1 || views[0].StationID == 0 {
			t.Fatal("no station after approved import")
		}
		v, err := s.endpointDiscovery(t.Context(), endpointDiscoveryInput{Action: "status", StationID: views[0].StationID})
		if err != nil || v.Status != "unsupported" || len(v.Endpoints) != 1 || !v.Endpoints[0].Authorized {
			t.Fatal("New API should only have the approved initial endpoint", err)
		}
		return
	}
	t.Fatal("token import timed out")
}

func TestEndpointSyncDiscoveryMySQL(t *testing.T) {
	db, _ := openRelayTestStore(t)
	c := saveRelaySyncTestStation(t, db, relayConnection{Name: "合成站", Provider: "sub2api", AccountID: "42", PanelURL: "https://panel.example", BaseURL: "https://panel.example/v1", Session: []byte(`{"AccessToken":"fixture-panel-session"}`)}, "11")
	activateTestEndpoints(t, db)
	s := newRelayService(db)
	scenario := &relayScenario{t: t, groups: []relayprotocol.Group{{ID: "11", Name: "已导入组", Ineligible: true}}}
	s.factory = func(string, string) (relayprotocol.Protocol, error) { return scenario, nil }
	calls := 0
	s.oauth.client.Transport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path != "/api/v1/settings/public" || r.Header.Get("Authorization") != "" {
			t.Fatal("unexpected discovery request")
		}
		code := 200
		if calls > 1 {
			code = 503
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"backend_mode_enabled":false,"api_base_url":"https://new.example"}}`))}, nil
	})
	for _, want := range []string{"single", "failed"} {
		if _, err := s.syncRelayConnectionContext(t.Context(), &relaySyncJob{}, c); err != nil {
			t.Fatal(err)
		}
		v, err := s.endpointDiscovery(t.Context(), endpointDiscoveryInput{Action: "status", StationID: c.StationID})
		if err != nil || v.Status != want || v.Pending != 1 || !v.Endpoints[0].Authorized {
			t.Fatalf("sync discovery, got %s %v", v.Status, err)
		}
	}
	if calls != 2 || len(scenario.createIDs) > 0 {
		t.Fatal("unexpected extra synchronization")
	}
}

func TestEndpointDeclaredPathMySQL(t *testing.T) {
	db, _ := openRelayTestStore(t)
	activateTestEndpoints(t, db)
	s := newRelayService(db)
	const gateway = "https://custom.example/api/custom"
	s.oauth.client.Transport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		code, body := 404, ""
		if r.URL.Path == "/api/v1/settings/public" {
			code, body = 200, `{"code":0,"data":{"backend_mode_enabled":false,"api_base_url":"`+gateway+`"}}`
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	result, err := s.browserRelayDiscover(t.Context(), "https://panel.example", "session")
	if err != nil || result.Gateway != gateway || result.Proof == "" {
		t.Fatalf("custom gateway not preserved, status %s: %v", result.Status, err)
	}
}

func TestEndpointBatchDiscoveryMySQL(t *testing.T) {
	db, _ := openRelayTestStore(t)
	const origin = "https://panel.example"
	c := saveRelaySyncTestStation(t, db, relayConnection{Name: "合成站", Provider: browserSub2APIProvider, AccountID: browserAccountID("sub2api", "42"), PanelURL: origin, BaseURL: origin + "/v1", Session: []byte(`{}`)}, "11")
	activateTestEndpoints(t, db)
	s := newRelayService(db)
	calls := 0
	s.oauth.client.Transport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != origin+"/api/v1/settings/public" || r.Header.Get("Authorization") != "" {
			t.Fatal("batch discovery used management or model credentials")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{"backend_mode_enabled":false,"api_base_url":"https://new.example"}}`))}, nil
	})
	start, err := s.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "page"})
	if err != nil {
		t.Fatal(err)
	}
	claim := relaySyncBrowserClaim{JobID: start["job_id"].(string), Owner: "page", BrowserParallel: true}
	defer s.releaseBrowserStation(batchBrowserStationKey(claim.JobID, claim.Owner, c.ID), "")
	for range 2 {
		got, err := s.claimBrowserSync(claim)
		if err != nil || got["task"] == nil {
			t.Fatal("browser station was not claimed", err)
		}
		claim.ConnectionID = c.ID
	}
	v, err := s.endpointDiscovery(t.Context(), endpointDiscoveryInput{Action: "status", StationID: c.StationID})
	if err != nil || calls != 1 || v.Status != "single" || v.Pending != 1 {
		t.Fatal("batch must discover once, even without extension evidence", err)
	}
}
