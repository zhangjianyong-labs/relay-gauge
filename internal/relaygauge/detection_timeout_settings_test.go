package relaygauge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestValidateDetectionTimeoutSettings(t *testing.T) {
	tests := []struct {
		name     string
		settings detectionTimeoutSettings
		valid    bool
	}{
		{"defaults", defaultDetectionTimeoutSettings, true},
		{"minimums", detectionTimeoutSettings{Total: time.Minute, Idle: 10 * time.Second}, true},
		{"maximums", detectionTimeoutSettings{Total: time.Hour, Idle: 10 * time.Minute}, true},
		{"total too short", detectionTimeoutSettings{Total: time.Minute - time.Millisecond, Idle: 2 * time.Minute}, false},
		{"total too long", detectionTimeoutSettings{Total: time.Hour + time.Millisecond, Idle: 2 * time.Minute}, false},
		{"idle too short", detectionTimeoutSettings{Total: 10 * time.Minute, Idle: 10*time.Second - time.Millisecond}, false},
		{"idle too long", detectionTimeoutSettings{Total: 10 * time.Minute, Idle: 10*time.Minute + time.Millisecond}, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateDetectionTimeoutSettings(test.settings)
			if (err == nil) != test.valid {
				t.Fatalf("validateDetectionTimeoutSettings(%+v) error = %v, valid = %v", test.settings, err, test.valid)
			}
		})
	}
}

func TestDetectionTimeoutSettingsAPIAuthorizationAndValidation(t *testing.T) {
	store := &stubHTTPStore{}
	h := newHandler(nil, false)
	h.store = store
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	if response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/detection-timeout-settings", nil), nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated read status = %d", response.Code)
	}
	if response := callWeb(h, newWebJSON("/api/detection-timeout-settings", `{"total_timeout_ms":60000,"idle_timeout_ms":10000}`), cookie); response.Code != http.StatusOK {
		t.Fatalf("save minimum settings status = %d: %s", response.Code, response.Body)
	}
	if response := callWeb(h, newWebJSON("/api/detection-timeout-settings", `{"total_timeout_ms":59999,"idle_timeout_ms":10000}`), cookie); response.Code != http.StatusBadRequest {
		t.Fatalf("save invalid settings status = %d: %s", response.Code, response.Body)
	}
	if response := callWeb(h, newWebJSON("/api/detection-timeout-settings", `{"total_timeout_ms":9223372036854775,"idle_timeout_ms":10000}`), cookie); response.Code != http.StatusBadRequest {
		t.Fatalf("save overflowing settings status = %d: %s", response.Code, response.Body)
	}
}

func TestWorkspaceSettingsAPIRequiresAdminAndSavesProxyAndTimeoutsTogether(t *testing.T) {
	store := &stubHTTPStore{workspace: workspaceSettings{NodeName: "node-a", NodeIDShort: "01234567"}}
	h := newHandler(nil, false)
	h.store = store
	if response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/workspace-settings", nil), nil); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated read status = %d", response.Code)
	}
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	if response := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/workspace-settings", nil), cookie); response.Code != http.StatusOK {
		t.Fatalf("read status = %d: %s", response.Code, response.Body.String())
	} else {
		var settings workspaceSettings
		if err := json.Unmarshal(response.Body.Bytes(), &settings); err != nil || settings.NodeName != "node-a" || settings.NodeIDShort != "01234567" {
			t.Fatalf("read workspace identity = %+v, %v", settings, err)
		}
	}
	if response := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"http://127.0.0.1:7890","total_timeout_ms":600000,"idle_timeout_ms":120000}`), cookie); response.Code != http.StatusOK {
		t.Fatalf("save status = %d: %s", response.Code, response.Body.String())
	}
	if store.workspace.ProxyURL != "http://127.0.0.1:7890" || store.workspace.Detection != detectionTimeoutSettingsResponse(defaultDetectionTimeoutSettings) {
		t.Fatalf("saved workspace settings = %+v", store.workspace)
	}
	if response := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"http://user:secret@127.0.0.1:7890","total_timeout_ms":600000,"idle_timeout_ms":120000}`), cookie); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid proxy status = %d: %s", response.Code, response.Body.String())
	}
	if response := callWeb(h, newWebJSON("/api/station-upstream-proxy", `{"station_id":7,"enabled":true}`), cookie); response.Code != http.StatusGone {
		t.Fatalf("legacy station proxy API status = %d: %s", response.Code, response.Body.String())
	}
	if store.stationProxyID != 0 || store.stationProxyOn {
		t.Fatalf("legacy station proxy snapshot was modified = %d, %v", store.stationProxyID, store.stationProxyOn)
	}
}

func TestDetectionTimeoutSettingsPersistMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	target := pelicanTestTarget(t, a, func(w http.ResponseWriter, r *http.Request) {
		t.Error("timeout test reached the real clock upstream")
		w.WriteHeader(400)
	})
	configClient(t, b)(syncURL, "{}", 200)
	check := func(s *store, want detectionTimeoutSettings) {
		t.Helper()
		if got, err := s.loadDetectionTimeoutSettings(); err != nil || got != want {
			t.Fatalf("%s loaded limits = %+v, want %+v: %v", s.nodeID, got, want, err)
		}
		// Hold dispatch until the actual admitted task has run against a virtual clock.
		s.queueMu.Lock()
		s.pelicanSlots = 0
		s.queueMu.Unlock()
		ids, err := s.startDetectionRun(target)
		if err != nil || len(ids) != 1 {
			t.Fatalf("enqueue detection: %v", err)
		}
		s.queueMu.Lock()
		task := s.pendingTasks[ids[0]]
		s.queueMu.Unlock()
		checkDetectionTimeouts(t, task, want)
		if err := s.cancelGeneration(ids[0]); err != nil {
			t.Fatal(err)
		}
		for {
			changed, _ := s.workbench.watch()
			if len(s.localDetections()["runs"].([]runView)) == 0 {
				break
			}
			select {
			case <-changed:
			case <-time.After(5 * time.Second):
				t.Fatal("queued fixture did not drain")
			}
		}
	}
	if initial, err := a.loadDetectionTimeoutSettings(); err != nil || initial != defaultDetectionTimeoutSettings {
		t.Fatalf("initial detection timeouts = %+v, %v", initial, err)
	}
	first := detectionTimeoutSettings{Total: time.Minute, Idle: 10 * time.Second}
	second := detectionTimeoutSettings{Total: 90 * time.Second, Idle: 20 * time.Second}
	if saved, err := a.saveDetectionTimeoutSettings(first); err != nil || saved != first {
		t.Fatalf("saved detection timeouts = %+v, %v", saved, err)
	}
	check(a, first)
	check(b, defaultDetectionTimeoutSettings)
	configClient(t, b)("/api/detection-timeout-settings", `{"total_timeout_ms":90000,"idle_timeout_ms":20000}`, 200)
	check(b, second)
	check(a, first)
	for i, node := range []*store{a, b} {
		want := []detectionTimeoutSettings{first, second}[i]
		configClient(t, node)(syncURL, "{}", 200)
		check(node, want)
		node.close()
		check(openQualityNode(t, db, node.nodeID), want)
	}
}

func checkDetectionTimeouts(t *testing.T, task runTask, want detectionTimeoutSettings) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			kind  string
			limit time.Duration
		}{
			{"idle_timeout", want.Idle}, {"timeout", want.Total},
		} {
			transport := fingerprintStreamTarget(func(ctx context.Context, _ int, w io.Writer) {
				if tc.kind == "idle_timeout" {
					<-ctx.Done()
					return
				}
				for {
					select {
					case <-ctx.Done():
						return
					case <-time.After(4 * time.Second):
						if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
							return
						}
					}
				}
			}).Transport
			started := time.Now()
			_, metrics, err := generateWithTransport(t.Context(), task, nil, transport)
			if err == nil || metrics.FailureKind != tc.kind || time.Since(started) != tc.limit {
				t.Fatalf("%s: got %s after %v, want %s after %v", task.owner.nodeID, metrics.FailureKind, time.Since(started), tc.kind, tc.limit)
			}
		}
	})
}
