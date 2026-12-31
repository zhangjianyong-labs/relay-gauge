package relaygauge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAutomaticDetectionPendingMySQL(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		threshold, cooldown, validity int
		successes, releaseMinute      int
		nextStatus                    int
		want                          string
	}{
		{"raise threshold", 3, 15, 120, 2, 20, 200, "count"},
		{"extend cooldown", 2, 30, 120, 2, 30, 400, "count"},
		{"extend validity", 2, 15, 180, 1, 180, 400, "expired"},
		{"keep only expiry", 3, 15, 120, 2, 120, 0, "expired"},
		{"keep only renewed count", 2, 60, 180, 2, 120, 0, "count"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			s, _ := openRelayTestStore(t)
			start := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
			setPelicanTestClock(t, start, s)
			var works, rounds atomic.Int32
			blocked, resume := make(chan struct{}), make(chan struct{})
			target := pelicanTestTarget(t, s, func(w http.ResponseWriter, r *http.Request) {
				if works.Add(1) == 2 {
					close(blocked)
					select {
					case <-resume:
						http.Error(w, "fixture", http.StatusBadGateway)
					case <-r.Context().Done():
					}
					return
				}
				writeGenerationStream(w, "<html><svg>fixture</svg></html>")
			})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			s.queueMu.Lock()
			s.fingerprintCatalogMu.Lock()
			s.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{"gpt-5", "gpt-5.4"}, Calibrated: true}
			s.fingerprintRunner = func(context.Context, fingerprintTask) (fingerprintResult, error) {
				rounds.Add(1)
				return syntheticFingerprint(true), nil
			}
			s.fingerprintCatalogMu.Unlock()
			s.queueMu.Unlock()
			settings := func(threshold, cooldown, validity int) {
				t.Helper()
				p := fpOverview(t, s).Policy
				autoSettingsAPI(t, s, fmt.Sprintf(`,"auto_pelican_enabled":true,"auto_pelican_pending_limit":false,
					"auto_pelican_request_threshold":%d,"auto_pelican_cooldown_minutes":%d,
					"auto_pelican_validity_minutes":%d`, threshold, cooldown, validity))
				p.Enabled, p.SuccessThreshold, p.CooldownMinutes, p.ValidityMinutes = true, threshold, cooldown, validity
				if err := s.applyFingerprintPolicy(fingerprintPolicyChange{Policy: p, Confirmed: true}); err != nil {
					t.Fatal(err)
				}
			}
			settings(2, 15, 120)
			reviewBusinessRequest(t, s, target, 400)
			waitDetectionDrain(t, s)
			if works.Load() != 1 || rounds.Load() != 1 {
				t.Fatal("missing first detection")
			}

			// A manual failure releases the group without satisfying either demand.
			setPelicanTestClock(t, start.Add(20*time.Minute), s)
			if _, err := s.startDetectionRun(target); err != nil {
				t.Fatal(err)
			}
			select {
			case <-blocked:
			case <-time.After(5 * time.Second):
				t.Fatal("manual detection did not start")
			}
			for range tc.successes {
				reviewBusinessRequest(t, s, target, 200)
			}
			var reasons []string
			if tc.successes == 2 {
				reasons = append(reasons, "count")
			}
			if tc.releaseMinute >= 120 {
				setPelicanTestClock(t, start.Add(120*time.Minute), s)
				reviewBusinessRequest(t, s, target, 400)
				reasons = append(reasons, "expired")
			}
			pending := s.localDetections()["pelican_demands"].([]pelicanDemand)
			fp := fpOverview(t, s).Targets[0]
			if len(pending) != 1 || !slices.Equal(pending[0].Reasons, reasons) || fp.Successes != int64(tc.successes) || fp.WaitingMS == 0 {
				t.Fatalf("expected both demands before the change: %v", reasons)
			}
			// Even if the new deadline has passed by the time settings change,
			// waiting for the group is not another use.
			setPelicanTestClock(t, start.Add(time.Duration(tc.releaseMinute)*time.Minute), s)
			settings(tc.threshold, tc.cooldown, tc.validity)
			release()
			waitDetectionDrain(t, s)
			if tc.nextStatus != 0 {
				fp = fpOverview(t, s).Targets[0]
				if works.Load() != 2 || rounds.Load() != 1 || fp.Successes != int64(tc.successes) || fp.WaitingMS != 0 {
					t.Fatalf("stale demand: works=%d rounds=%d successes=%d", works.Load(), rounds.Load(), fp.Successes)
				}
				reviewBusinessRequest(t, s, target, tc.nextStatus)
				waitDetectionDrain(t, s)
			}
			work := waitPelicanWorks(t, s, 3, "success")
			fp = fpOverview(t, s).Targets[0]
			history, err := s.fingerprintHistory(fingerprintHistoryQuery{})
			if err != nil || len(history.Runs) != 2 {
				t.Fatalf("fingerprint rounds=%d: %v", len(history.Runs), err)
			}
			var decision fingerprintDecision
			if err := json.Unmarshal(history.Runs[0].Decision, &decision); err != nil {
				t.Fatal(err)
			}
			if works.Load() != 3 || rounds.Load() != 2 || fp.Successes != 0 ||
				!slices.Equal(work.PelicanReasons, []string{tc.want}) || !slices.Equal(decision.Triggers, []string{tc.want}) {
				t.Fatalf("want only %s, got pelican=%v fingerprint=%v successes=%d", tc.want, work.PelicanReasons, decision.Triggers, fp.Successes)
			}
		})
	}
}

// Observe the stable accepting node in the other node's shared history.
// The two first-use requests fail so neither contributes to the 200 successes.
func TestAutomaticDetectionPelicanOwnerMySQL(t *testing.T) {
	a, b, _ := testNodePair(t)
	at := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, at, a, b)
	var calls atomic.Int32
	target := pelicanTestTarget(t, a, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeGenerationStream(w, "<html><svg>fixture</svg></html>")
	})
	autoSettingsAPI(t, a, `,"auto_pelican_enabled":true,"auto_pelican_pending_limit":false`)
	if err := b.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := func(owner, peer *store, total int, reason string) {
		t.Helper()
		waitDetectionDrain(t, owner)
		work := waitPelicanWorks(t, peer, total, "success")
		if work.Endpoint.InstanceID != owner.nodeID || !slices.Equal(work.PelicanReasons, []string{reason}) || calls.Load() != int32(total) {
			t.Fatalf("wrong owner, reason or call count at work %d: %v, calls=%d", total, work.PelicanReasons, calls.Load())
		}
	}
	reviewBusinessRequest(t, a, target, 400)
	check(a, b, 1, "first")
	reviewBusinessRequest(t, b, target, 400)
	check(b, a, 2, "first")
	setPelicanTestClock(t, at.Add(20*time.Minute), a, b)
	add := func(s *store, count, wantCalls int) {
		t.Helper()
		for range count {
			reviewBusinessRequest(t, s, target, 200)
		}
		waitDetectionDrain(t, s)
		if calls.Load() != int32(wantCalls) {
			t.Fatalf("unexpected detection before 200 successes: calls=%d", calls.Load())
		}
	}
	add(a, 100, 2)
	add(b, 100, 2)
	add(a, 99, 2)
	reviewBusinessRequest(t, a, target, 200)
	check(a, b, 3, "count")
	add(b, 99, 3)
	reviewBusinessRequest(t, b, target, 200)
	check(b, a, 4, "count")
}

func waitDetectionDrain(t *testing.T, s *store) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); s.localMigrationBusy(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("detection queue did not drain")
		}
	}
}
