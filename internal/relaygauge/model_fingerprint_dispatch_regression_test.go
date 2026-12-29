package relaygauge

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func startFingerprintMismatchFixture(t *testing.T, rounds int) (*store, *store, detectionTarget, time.Time) {
	t.Helper()
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, now, one, two)
	fpToggle(t, one, true)
	batch, err := one.startFingerprintBatch(fingerprintBatchInput{
		SubmissionID: "72d94f3e-58c5-4762-afce-6b68fc243af3", Rounds: rounds, Confirmed: true,
		Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[rounds-1], "success")
	return one, two, target, now
}

func TestFingerprintRunnerWithdrawsDamagedCopyMySQL(t *testing.T) {
	local := releaseFixture(t, "runner")
	var sent atomic.Int32
	mockRecoveryGeneration(t, func(w http.ResponseWriter, req *http.Request) {
		if sent.Add(1) != 1 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Invalidate the read-only copy while the first answer is in flight.
		if err := os.Chmod(local.Directory, 0700); err != nil {
			t.Error("could not invalidate local copy")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"type":"response.output_text.delta","delta":%q}`+"\n\n", numberSequence(296))
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","model":"gpt-5-mini"}}`+"\n\n")
	})
	owner, peer, db := testNodePair(t)
	verifyBuiltinFixture(t, owner, local)
	verifyBuiltinFixture(t, peer, releaseFixture(t, local.Version))
	target := recoveryRelay(t, owner, "https://runner.fixture.example", "runner", "gpt-5-mini")
	work := insertReviewableWork(t, db, target.StationID, target.GroupID, "direct")
	if _, err := owner.startFingerprintRun(work, "9321993e-7a0d-4846-8c26-22ab21c9bf09"); err != nil {
		t.Fatal(err)
	}
	_, result := fingerprintHistoryAt(t, peer, work, "error")
	if sent.Load() != 1 || len(result.Questions) != 2 || !result.Questions[0].Completed || result.Questions[1].Sent {
		t.Fatal("runner did not stop between questions")
	}
	if _, err := owner.startFingerprintRun(work, "384a5ca3-a9cb-48a0-a552-8820b85b14c5"); !errors.Is(err, errFingerprintDisabled) {
		t.Fatal("damaged local copy admitted another run")
	}
	if !releaseRequest(t, peer, "", 200).Enabled {
		t.Fatal("a damaged copy blocked the healthy peer")
	}
}

func TestFingerprintReviewDeadlineMySQL(t *testing.T) {
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	// Place the first mismatch just short of the five-minute review deadline.
	deadline := time.Now().Truncate(time.Second).Add(3 * time.Second)
	setPelicanTestClock(t, deadline.Add(-5*time.Minute), one, two)
	fpToggle(t, one, true)
	batch, err := one.startFingerprintBatch(fingerprintBatchInput{
		SubmissionID: "72d94f3e-58c5-4762-afce-6b68fc243af3", Rounds: 1, Confirmed: true,
		Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[0], "success")
	view := fpOverview(t, one).Targets[0]
	if view.Mismatches != 1 || view.NextMS != deadline.UnixMilli() {
		t.Fatal("missing initial mismatch")
	}
	one.queueMu.Lock()
	one.detections.clock = nil
	one.queueMu.Unlock()
	one.wakeScheduler()
	for time.Now().Before(deadline.Add(time.Second)) {
		if v := fpOverview(t, one); v.Targets[0].Avoiding {
			if time.Now().Before(deadline) || v.Targets[0].AffectingRunID == view.LastRunID {
				t.Fatal("premature or replayed review")
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("local scheduler did not run the scheduled review without new traffic")
}
