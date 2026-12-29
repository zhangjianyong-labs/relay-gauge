package relaygauge

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/responses"
)

func TestCodexRouteLocalMySQL(t *testing.T) {
	fixture, _, station := jointFixture(t)
	const model = "gpt-5.5"
	key, _, err := fixture.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	s, meter := meteredJointNode(t, fixture)
	h := responses.NewProxy(s.authorizeCodexKey, s.responsesUpstream, safeRelayTransport)
	noTraffic := func(phase string) {
		t.Helper()
		got := meter.Drain().Total
		if got.SQL != 0 || got.Received != 0 || got.Sent != 0 {
			t.Fatalf("%s: SQL=%d received=%d sent=%d", phase, got.SQL, got.Received, got.Sent)
		}
	}
	meter.Drain()
	for _, path := range []string{"/v1/responses", "/v1/chat/completions"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"gpt-5.5"}`))
		req.Header.Set("Authorization", "Bearer "+key+"invalid")
		got := httptest.NewRecorder()
		h.ServeHTTP(got, req)
		if got.Code != http.StatusUnauthorized {
			t.Fatalf("%s: HTTP %d", path, got.Code)
		}
		noTraffic("invalid key")
	}
	for token, want := range map[string]int{key: http.StatusOK, key + "invalid": http.StatusUnauthorized} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		got := httptest.NewRecorder()
		h.ServeHTTP(got, req)
		if got.Code != want || strings.Contains(got.Body.String(), model) != (want == http.StatusOK) {
			t.Fatalf("model visibility: HTTP %d, want %d", got.Code, want)
		}
		noTraffic("catalog")
	}

	s.probes.transport = func(*proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.5"}]}`))}, nil
		})
	}
	if err := s.configureEgress(egressInput{StationID: station, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	s.group.Add(1)
	go s.scheduleProbes()
	t.Cleanup(s.group.Wait)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		view, err := s.egressView()
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("probe not settled: %v", err)
		}
		if len(view.Sites) == 1 && !view.Sites[0].Probing && view.Sites[0].Probe.CompletedAt != 0 {
			break
		}
	}

	// Meter the route path separately from request persistence. Both the
	// selected route and its normal completion observer must actually run.
	meter.Drain()
	calls, observations := 0, 0
	transport := relayTestTransport(func(r *http.Request) (*http.Response, error) {
		noTraffic("send check")
		calls++
		if r.URL.Host != "joint.fixture.example" || r.Header.Get("Authorization") != "Bearer joint-secret" {
			t.Fatal("unexpected forwarding target")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`)), Request: r}, nil
	})
	h = responses.NewProxy(s.authorizeCodexKey, func(key, model string) (responses.Upstream, error) {
		noTraffic("valid key")
		up, err := s.responsesUpstream(key, model)
		noTraffic("selection")
		if err != nil || up.StationID != station || up.BeforeSend == nil || up.Observe == nil {
			t.Fatalf("missing route or observer: %v", err)
		}
		trip, ok := up.Transport.(*routeTrip)
		if !ok {
			t.Fatal("missing route transport")
		}
		trip.rt = transport
		observe := up.Observe
		up.Observe = func(record responses.RequestRecord, stream bool) {
			observe(record, stream)
			observations++
		}
		return up, nil
	}, safeRelayTransport)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.5"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	got := httptest.NewRecorder()
	h.ServeHTTP(got, req)
	if got.Code != 200 || calls != 1 || observations != 1 {
		t.Fatalf("HTTP %d, attempts=%d observations=%d", got.Code, calls, observations)
	}
	noTraffic("completion")
}

func TestCodexRouteRevalidationMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	const model = "gpt-5.5"
	a := saveCodexFixtureGroup(t, owner, "alpha", model)
	b := saveCodexFixtureGroup(t, owner, "beta", model)
	for _, id := range []int64{a, b} {
		saveCodexRoutePassingWork(t, owner, db, id, model)
	}
	if err := owner.saveCodexModelChannels(model, []int64{a, b}); err != nil {
		t.Fatal(err)
	}
	key, _, err := owner.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	syncPeer := configClient(t, peer)
	syncPeer(syncURL, "{}", 200)
	call := func(path string, want int, host string, selected int64, onSelection func()) {
		t.Helper()
		var sends, selections int
		var id string
		p := responses.NewProxy(peer.authorizeCodexKey, peer.responsesUpstream, safeRelayTransport)
		p.SetRecorder(func(r responses.RequestRecord) error {
			if r.WriteStep() == responses.RouteAfterAcceptance {
				selections++
				if r.GroupID != selected || r.CostSnapshot.StationID != r.StationID || r.RouteSwitched != (selected == b) {
					t.Fatal("选定或计价快照不匹配")
				}
				if onSelection != nil {
					onSelection()
				}
			}
			id = r.ID
			if err := peer.recordCodexRequest(r); err != nil {
				t.Fatal(err)
			}
			return nil
		})
		p.SetTransportOverride(relayTestTransport(func(r *http.Request) (*http.Response, error) {
			sends++
			if host == "" || r.URL.Host != host+".fixture.example" || r.URL.Path != path ||
				r.Header.Get("Authorization") != "Bearer "+strings.TrimSuffix(host, "-new")+"-secret" || r.GetBody != nil {
				t.Fatal("目标、凭据或重放设置不符")
			}
			return nil, io.ErrUnexpectedEOF
		}))
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"gpt-5.5"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		if w.Code != want || sends > 1 || (sends == 1) != (host != "") || selections > 1 || (selections == 1) != (selected != 0) {
			t.Fatalf("HTTP %d want %d; sends=%d selections=%d", w.Code, want, sends, selections)
		}
		records, err := peer.listCodexRequests()
		if err != nil || !slices.ContainsFunc(records, func(r codexRelayRequestView) bool {
			return r.ID == id && r.Status == "error" && r.FinishedAt != nil && (selected == 0 || r.GroupID == selected)
		}) {
			t.Fatal("未记录正确的终态或分组")
		}
	}
	// A legacy route has no endpoint guard, but cannot skip a key change
	// while waiting for the selected route to be recorded.
	call("/v1/responses", 401, "", a, func() {
		if err := peer.revokeCodexKey(); err != nil {
			t.Fatal(err)
		}
	})
	syncOwner := configClient(t, owner)
	syncOwner(syncURL, "{}", 200)
	key, _, err = owner.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	activateTestEndpoints(t, owner)
	peer.endpointCheck = owner.endpointCheck
	syncPeer(syncURL, "{}", 200)
	settings, err := owner.codexRelaySettings()
	if err != nil {
		t.Fatal(err)
	}
	admin := func(group int64) func(string, map[string]any, int) endpointReply {
		t.Helper()
		for _, g := range settings.Groups {
			if g.ID == group {
				return endpointAdmin(t, owner, g.StationID)
			}
		}
		t.Fatal("分组不存在")
		return nil
	}
	change := func(group int64, action string, index int) {
		t.Helper()
		edit := admin(group)
		ep := edit("list", nil, 200).Endpoints[index]
		edit(action, map[string]any{"id": ep.ID, "version": ep.Version}, 200)
	}
	// Delete the original default on the other node. Until the local sync
	// succeeds the peer may still send to it, using only its old credentials.
	prior := safeRelayTransport
	t.Cleanup(func() { safeRelayTransport = prior })
	safeRelayTransport = relayTestTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Host != "alpha-new.fixture.example" {
			t.Fatal("非预期的目录验证")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5.5"}]}`))}, nil
	})
	edit := admin(a)
	row := edit("preview", map[string]any{"addresses": []string{"https://alpha-new.fixture.example/v1"}}, 200).Preview[0]
	edit("authorize", map[string]any{"base_url": row.BaseURL, "review": row.Review}, 200)
	change(a, "default", 1)
	change(a, "delete", 0)
	call("/v1/responses", 502, "alpha", a, nil)
	var checks []string
	peer.endpointCheck = func(_ context.Context, base string) error {
		checks = append(checks, base)
		if len(checks) == 1 {
			syncPeer(syncURL, "{}", 200)
		}
		return nil
	}
	call("/v1/chat/completions", 502, "beta", b, nil)
	if !slices.Equal(checks, []string{"https://alpha.fixture.example/v1", "https://beta.fixture.example/v1"}) {
		t.Fatal("备用地址没有单独复核")
	}
	call("/v1/responses", 502, "alpha-new", a, nil)
	change(a, "revoke", 0)
	syncPeer(syncURL, "{}", 200)
	// The backup is selected, but its group credential changes before send.
	// Neither the old nor the replacement secret may be sent on this request.
	call("/v1/responses", 503, "", b, func() {
		if err := owner.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
			return owner.saveSyncedKey(ctx, tx, b, "replacement-secret")
		}); err != nil {
			t.Fatal(err)
		}
		syncPeer(syncURL, "{}", 200)
	})
	change(b, "revoke", 0)
	checks = nil
	call("/v1/responses", 503, "", 0, nil)
}
