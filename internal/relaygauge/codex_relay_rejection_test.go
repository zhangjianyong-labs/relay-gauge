package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relaygauge/internal/responses"
)

func TestCodexRouteRejectionMySQL(t *testing.T) {
	t.Run("ResolutionCancellation", checkRouteResolutionCancellation)
	t.Run("StaleCredential", checkRouteStaleCredential)
	t.Run("ReplacedDuringPreparation", checkRouteReplacedDuringPreparation)
	t.Run("ClosureBeforeSend", checkRouteClosureBeforeSend)
	t.Run("RestoredDuringBackup", checkRouteRestoredDuringBackup)
}

func startRejectionRoute(t *testing.T, s *store, groups ...int64) string {
	t.Helper()
	if err := s.saveCodexModelChannels(qualityModel, groups); err != nil {
		t.Fatal(err)
	}
	activateTestEndpoints(t, s)
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func checkRouteResolutionCancellation(t *testing.T) {
	parallelDatabaseTest(t)
	s, meter := meteredRequestStore(t, newTestDatabase(t))
	group := saveCodexFixtureGroup(t, s, "resolution", qualityModel)
	key := startRejectionRoute(t, s, group)
	meter.Drain()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.endpointCheck = func(ctx context.Context, _ string) error {
		cancel()
		<-ctx.Done()
		return context.DeadlineExceeded
	}
	up, err := s.responsesUpstream(key, qualityModel)
	if err != nil || !errors.Is(up.Prepare(ctx), context.Canceled) {
		t.Error("address check lost caller cancellation")
	}
	s.endpointCheck = func(context.Context, string) error { return context.DeadlineExceeded }
	up, err = s.responsesUpstream(key, qualityModel)
	if err != nil || !errors.Is(up.Prepare(t.Context()), responses.ErrUnavailable) {
		t.Error("address check timeout should reject the target")
	}
	if got := meter.Drain().Total; got.SQL != 0 || got.Received != 0 || got.Sent != 0 {
		t.Fatal("address checks used MySQL")
	}
}

// Drive the real proxy and keep its request records in memory so the meter
// sees only routing and optional outage notification traffic.
func relayRejectionRequest(t *testing.T, s *store, key, model string, onSelection func()) (*httptest.ResponseRecorder, responses.RequestRecord) {
	t.Helper()
	p := responses.NewProxy(s.authorizeCodexKey, s.responsesUpstream, safeRelayTransport)
	p.SetTransportOverride(relayTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("rejected request reached upstream")
		return nil, nil
	}))
	var last responses.RequestRecord
	p.SetRecorder(func(r responses.RequestRecord) error {
		if r.WriteStep() == responses.RouteAfterAcceptance {
			if onSelection == nil {
				t.Fatal("unexpected selection")
			}
			onSelection()
		}
		last = r
		return nil
	})
	req := newWebJSON("/v1/responses", `{"model":"`+model+`"}`)
	req.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != 503 || last.Status != "error" || last.RetryAttempt != 0 {
		t.Fatalf("HTTP %d status=%s attempts=%d", w.Code, last.Status, last.RetryAttempt)
	}
	return w, last
}

func checkRouteStaleCredential(t *testing.T) {
	parallelDatabaseTest(t)
	for _, phase := range []string{"selected", "resolution_failure"} {
		t.Run(phase, func(t *testing.T) {
			s, meter := meteredRequestStore(t, newTestDatabase(t))
			group := saveCodexFixtureGroup(t, s, "changing", qualityModel)
			key := startRejectionRoute(t, s, group)
			rotate := func() {
				if err := s.configTransaction(t.Context(), configStations, func(ctx context.Context, tx *sql.Tx) error {
					return s.saveSyncedKey(ctx, tx, group, "replacement-fixture")
				}); err != nil {
					t.Fatal(err)
				}
				meter.Drain()
			}
			onSelection := rotate
			if phase == "resolution_failure" {
				s.endpointCheck = func(context.Context, string) error {
					rotate()
					return context.DeadlineExceeded
				}
				onSelection = nil
			}
			w, final := relayRejectionRequest(t, s, key, qualityModel, onSelection)
			if !strings.Contains(w.Body.String(), `"relay_unavailable"`) || final.GroupID != group {
				t.Fatal("expected rejection of the original selection")
			}
			next, err := s.responsesUpstream(key, qualityModel)
			if err != nil || next.GroupID != group || next.APIKey != "replacement-fixture" || next.BeforeSend(t.Context()) != nil {
				t.Fatal("new credential not available on the next request")
			}
			if got := meter.Drain().Total; got.SQL != 0 || got.Received != 0 || got.Sent != 0 {
				t.Fatalf("credential change triggered outage traffic: SQL=%d", got.SQL)
			}
		})
	}
}

func checkRouteReplacedDuringPreparation(t *testing.T) {
	parallelDatabaseTest(t)
	s, meter := meteredRequestStore(t, newTestDatabase(t))
	a := saveCodexFixtureGroup(t, s, "original", qualityModel)
	b := saveCodexFixtureGroup(t, s, "backup", qualityModel)
	c := saveCodexFixtureGroup(t, s, "replacement", qualityModel)
	key := startRejectionRoute(t, s, a, b)
	checks := 0
	s.endpointCheck = func(context.Context, string) error {
		checks++
		if err := s.saveCodexModelChannels(qualityModel, []int64{c}); err != nil {
			t.Fatal(err)
		}
		meter.Drain()
		return nil
	}
	w, _ := relayRejectionRequest(t, s, key, qualityModel, nil)
	if checks != 1 || !strings.Contains(w.Body.String(), `"relay_unavailable"`) {
		t.Fatal("old request used a replacement outside its original route")
	}
	next, err := s.responsesUpstream(key, qualityModel)
	if err != nil || next.GroupID != c || next.BeforeSend(t.Context()) != nil {
		t.Fatal("replacement not available on the next request")
	}
	if got := meter.Drain().Total; got.SQL != 0 || got.Received != 0 || got.Sent != 0 {
		t.Fatalf("route replacement triggered outage traffic: SQL=%d", got.SQL)
	}
}

func checkRouteClosureBeforeSend(t *testing.T) {
	parallelDatabaseTest(t)
	for _, phase := range []string{"preparing", "selected", "selected_with_backup"} {
		t.Run(phase, func(t *testing.T) {
			s, db := openRelayTestStore(t)
			first := saveCodexFixtureGroup(t, s, "first", qualityModel)
			second := saveCodexFixtureGroup(t, s, "second", qualityModel)
			key := startRejectionRoute(t, s, first, second)
			if phase != "selected_with_backup" {
				freezeCodexRouteForTest(t, s, qualityModel, second)
			}
			work := saveCodexRouteTestWork(t, db, first, qualityModel, "2026-12-08T00:00:00Z")
			closeFirst := func() {
				if err := s.saveDetectionJudgment(work, "fail"); err != nil {
					t.Fatal(err)
				}
			}
			onSelection := closeFirst
			if phase == "preparing" {
				s.endpointCheck = func(context.Context, string) error { closeFirst(); return nil }
				onSelection = nil
			}
			w, final := relayRejectionRequest(t, s, key, qualityModel, onSelection)
			feed, err := s.notificationFeed(0, 0, "exceptions")
			if err != nil {
				t.Fatal(err)
			}
			if phase == "selected_with_backup" {
				if len(feed.Items) != 0 || !strings.Contains(w.Body.String(), `"relay_unavailable"`) {
					t.Fatal("final veto is not a model outage when another route exists")
				}
				return
			}
			if !strings.Contains(w.Body.String(), `"relay_quality_unavailable"`) || final.Error != responses.ErrQualityUnavailable.Error() ||
				len(feed.Items) != 1 || feed.Items[0].Event != "quality_paused" || feed.Items[0].Run.ID != work {
				t.Fatal("expected a quality rejection and a matching alert")
			}
			if phase == "preparing" && !strings.Contains(final.RouteReason, `"status":"paused"`) {
				t.Fatal("lost quality closure in the rejected backup snapshot")
			}
		})
	}
}

func checkRouteRestoredDuringBackup(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	first := saveCodexFixtureGroup(t, s, "first", qualityModel)
	second := saveCodexFixtureGroup(t, s, "second", qualityModel)
	key := startRejectionRoute(t, s, first, second)
	work := saveCodexRouteTestWork(t, db, first, qualityModel, "2026-12-08T00:00:00Z")
	checks := 0
	s.endpointCheck = func(context.Context, string) error {
		checks++
		if checks == 1 {
			if err := s.saveDetectionJudgment(work, "fail"); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	_, final := relayRejectionRequest(t, s, key, qualityModel, func() {
		restoreManualRoute(t, s, first)
		freezeCodexRouteForTest(t, s, qualityModel, second)
	})
	if checks != 2 || final.GroupID != second {
		t.Fatal("expected a single independently checked backup")
	}
	next, err := s.responsesUpstream(key, qualityModel)
	if err != nil || next.GroupID != first || next.BeforeSend(t.Context()) != nil {
		t.Fatal("restored primary not available to new requests")
	}
	if feed, err := s.notificationFeed(0, 0, "exceptions"); err != nil || len(feed.Items) != 0 {
		t.Fatal("a restored primary must not be counted as a technical failure")
	}
}

func TestCodexRouteFingerprintRejectionMySQL(t *testing.T) {
	s, _, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	if err := s.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	fpToggle(t, s, true)
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	sample := fingerprintManualSampler(t, s, s, db, target)
	sample(1, 1)
	var evidence int64
	closeOnSelection := func() { evidence = sample(2, 1).AffectingRunID }
	for _, onSelection := range []func(){closeOnSelection, nil} {
		w, final := relayRejectionRequest(t, s, key, target.Model, onSelection)
		if evidence == 0 || !strings.Contains(w.Body.String(), `"relay_quality_unavailable"`) || final.Error != responses.ErrQualityUnavailable.Error() {
			t.Fatal("expected the same fingerprint pause at final check and next lookup")
		}
		feed, err := s.notificationFeed(0, 0, "exceptions")
		if err != nil {
			t.Fatal(err)
		}
		pauses := 0
		for _, item := range feed.Items {
			switch item.Event {
			case "fingerprint_paused":
				pauses++
				if item.Run.ID != evidence {
					t.Fatal("pause linked to another fingerprint run")
				}
			case "route_unavailable", "quality_paused":
				t.Fatal("unexpected technical or manual alert")
			}
		}
		if pauses != 1 {
			t.Fatalf("expected one fingerprint pause, got %d", pauses)
		}
	}
}
