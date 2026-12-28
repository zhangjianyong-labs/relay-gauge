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
)

// Both endpoints qualify via the same proxy, neither qualifies via direct.
// Reject CONNECT after selection so every actual forwarding attempt is visible.
func TestSiteCombinationFailoverMySQL(t *testing.T) {
	old := safeRelayTransport
	safeRelayTransport = relayTestTransport(func(*http.Request) (*http.Response, error) {
		t.Error("unqualified direct fallback")
		return nil, errRelayAddress
	})
	t.Cleanup(func() { safeRelayTransport = old })
	s, db := openRelayTestStore(t)
	const model = "gpt-5.5"
	group := saveCodexFixtureGroup(t, s, "primary", model)
	saveCodexRoutePassingWork(t, s, db, group, model)
	if err := s.saveCodexModelRoute(model, group); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	s.endpointCheck = func(context.Context, string) error { return nil }
	if _, err = s.endpointMigration(t.Context(), endpointMigrationInput{Action: "prepare"}); err != nil {
		t.Fatal(err)
	}
	report, err := s.endpointMigration(t.Context(), endpointMigrationInput{Action: "activate", OldStopped: true, OldFenced: true, WritesBlocked: true, Drained: true})
	if err != nil || len(report.Stations) != 1 {
		t.Fatal("activate", err)
	}
	station := report.Stations[0]
	alt := stationEndpoint{StationID: station.StationID, Name: "backup", BaseURL: "https://backup.fixture.example/v1", Sources: []string{"manual"}, Status: "ready", Enabled: true, Authorized: true, Verified: true, ProbeAllowed: true}
	if err := s.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
		conn, account, err := s.endpointBinding(ctx, tx, alt.StationID)
		if err != nil {
			return err
		}
		alt.ConnectionID, alt.AccountID = conn, account
		return s.saveStationEndpoint(ctx, tx, &alt)
	}); err != nil {
		t.Fatal(err)
	}
	var primary, backup, backupCatalog atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" {
			t.Error("expected CONNECT")
		}
		switch r.Host {
		case "primary.fixture.example:443":
			primary.Add(1)
		case "backup.fixture.example:443":
			backup.Add(1)
		default:
			t.Error("unexpected target")
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer proxy.Close()
	if _, err = s.createProxyEndpoint(proxyEndpointInput{Name: "controlled", URL: proxy.URL}); err != nil {
		t.Fatal(err)
	}
	s.probes.transport = func(n *proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "GET" {
				t.Error("expected a read-only probe")
			}
			body := `{"data":[{"id":"gpt-5.5"}]}`
			if n == nil {
				body = `{"data":[{"id":"other"}]}`
			} else if r.URL.Host == "backup.fixture.example" && r.Header.Get("Authorization") != "" {
				backupCatalog.Add(1)
				time.Sleep(10 * time.Millisecond)
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
	}
	if err = s.configureEgress(egressInput{StationID: alt.StationID, Mode: "auto"}); err != nil {
		t.Fatal(err)
	}
	wait := func(check func(siteEgress) bool) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			view, err := s.egressView()
			if err != nil {
				t.Fatal(err)
			}
			if len(view.Sites) == 1 && check(view.Sites[0]) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("expected station selection was not published")
	}
	wait(func(e siteEgress) bool { return e.Chosen && e.EndpointID == station.DefaultID && !e.Blocked })
	h := newHandler(s, false)
	call := func(want int) {
		t.Helper()
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5.5"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("status %d, want %d", w.Code, want)
		}
	}
	for range 3 {
		call(502)
	}
	if primary.Load() != 3 || backup.Load() != 0 {
		t.Fatal("premature failover or replay")
	}
	wait(func(e siteEgress) bool {
		return !e.Blocked && e.EndpointID == alt.ID && backupCatalog.Load() > 3 && !e.Probing
	})
	for range 3 {
		call(502)
	}
	call(503)
	if primary.Load() != 3 || backup.Load() != 3 {
		t.Fatal("retried generation or sent after all qualified routes failed")
	}
}
