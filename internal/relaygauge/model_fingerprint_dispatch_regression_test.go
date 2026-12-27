package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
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

func TestFingerprintUnreadyRecoveryMySQL(t *testing.T) {
	one, two, _, now := startFingerprintMismatchFixture(t, 2)
	if !fpOverview(t, two).Targets[0].Avoiding {
		t.Fatal("expected an active recovery plan")
	}
	// Only the restarting node reaches the deadline while its package is loading.
	two.queueMu.Lock()
	two.fingerprintCatalogMu.Lock()
	two.fingerprintPackage, two.fingerprintRunner = fingerprintPackage{}, nil
	two.fingerprintCatalogMu.Unlock()
	two.queueMu.Unlock()
	setPelicanTestClock(t, now.Add(30*time.Minute), two)
	two.fingerprintTick()
	feed, err := two.notificationFeed(0, 0, "all")
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range feed.Items {
		if item.Event == "fingerprint_unsupported" {
			t.Fatal("unready node reported a removed model")
		}
	}
	if v := fpOverview(t, one); v.Used != 0 || v.Targets[0].PlanUsed != 0 || !v.Targets[0].Avoiding {
		t.Fatal("unready node consumed or released the recovery plan")
	}
}

func TestFingerprintAutomaticPeerRestartMySQL(t *testing.T) {
	pkg := builtinFingerprintFixture(t)
	started, proceed := make(chan struct{}), make(chan struct{})
	var sent atomic.Int32
	mockRecoveryGeneration(t, func(w http.ResponseWriter, req *http.Request) {
		n := int(sent.Add(1))
		if n == 1 {
			close(started)
			select {
			case <-proceed:
			case <-req.Context().Done():
				return
			}
		}
		if n > 3 {
			t.Error("replayed question")
			w.WriteHeader(400)
			return
		}
		reply := fingerprintReply{question: n, count: []int{296, 311, 327}[n-1]}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, `data: {"type":"response.output_text.delta","delta":%q}`+"\n\n", reply.text())
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","model":"gpt-5.5","usage":{"input_tokens":100,"output_tokens":50,"total_tokens":150}}}`+"\n\n")
	})
	one, two, _ := testNodePair(t)
	registerFingerprintNodes(t, one, two)
	verifyBuiltinFixture(t, one, pkg)
	verifyBuiltinFixture(t, two, pkg)
	target := recoveryRelay(t, one, "https://restart.fixture.example", "restart", "gpt-5.5")
	setPelicanTestRoutes(t, one, target)
	fpToggle(t, one, true)
	if err := one.recordCodexRequest(fingerprintBusiness(1, target, true)); err != nil {
		t.Fatal(err)
	}
	waitFingerprintRequest(t, started)
	history := func() fingerprintRunView {
		t.Helper()
		page, err := one.fingerprintHistory(fingerprintHistoryQuery{})
		if err != nil || len(page.Runs) != 1 {
			t.Fatal("expected exactly one run")
		}
		return page.Runs[0]
	}
	var route fingerprintRouteSnapshot
	if err := json.Unmarshal(history().SamplingRoute, &route); err != nil {
		t.Fatal(err)
	}
	owner, peer := one, two
	if route.NodeName == two.nodeID {
		owner, peer = two, one
	}
	registerFingerprintNodes(t, peer)
	if owner.fingerprintAvailable() {
		t.Fatal("admitted new work during peer restart")
	}
	close(proceed)
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		run := history()
		if run.Status == "running" && time.Now().Before(deadline) {
			continue
		}
		if run.Status != "success" || sent.Load() != 3 {
			t.Fatalf("peer restart interrupted frozen run: status=%s sent=%d", run.Status, sent.Load())
		}
		var decision fingerprintDecision
		if json.Unmarshal(run.Decision, &decision) != nil || decision.Verdict == "ignored" || decision.LastRunID != run.ID {
			t.Fatal("peer restart invalidated active-version evidence")
		}
		break
	}
	verifyBuiltinFixture(t, peer, pkg)
	if v := fpOverview(t, one); !owner.fingerprintAvailable() || v.Used != 1 || v.Requests != 3 {
		t.Fatal("readiness or usage not restored after verification")
	}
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
	registerFingerprintNodes(t, owner, peer)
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
	// Do not poll the owner: its package status check would withdraw the vote itself.
	if _, err := peer.startFingerprintRun(work, "384a5ca3-a9cb-48a0-a552-8820b85b14c5"); !errors.Is(err, errFingerprintDisabled) {
		t.Fatalf("peer admission after runner detected damage: got %v, want disabled", err)
	}
	if status := peer.fingerprintPackageStatus(); status.Enabled || status.Ready != 1 || status.Required != 2 {
		t.Fatal("expected only the healthy peer to remain ready")
	}
}

func TestFingerprintRouteRemovalMySQL(t *testing.T) {
	for _, rounds := range []int{1, 2} {
		t.Run([]string{"review", "recovery"}[rounds-1], func(t *testing.T) {
			one, two, target, now := startFingerprintMismatchFixture(t, rounds)
			before := fpOverview(t, one).Targets[0]
			if before.NextMS <= now.UnixMilli() || before.Avoiding != (rounds == 2) {
				t.Fatal("missing scheduled demand")
			}
			setPelicanTestRoutes(t, one)
			setPelicanTestRoutes(t, two, target)
			row := fpOverview(t, one).Targets[0]
			if rounds == 2 {
				if !row.Avoiding || row.NextMS != before.NextMS || row.PlanLimit != before.PlanLimit {
					t.Fatal("route removal discarded the recovery plan")
				}
				return
			}
			setPelicanTestClock(t, now.Add(5*time.Minute), one, two)
			one.fingerprintTick()
			if row.NextMS != 0 || fpOverview(t, two).Used != 0 {
				t.Fatal("re-adding the route revived a cancelled review")
			}
			if row.Mismatches != 1 || row.LastRunID != before.LastRunID {
				t.Fatal("route removal erased existing evidence")
			}
		})
	}
}

func TestFingerprintReviewBeforeQueuedBatchMySQL(t *testing.T) {
	started := make(chan string, 5)
	proceed := make(chan struct{})
	one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- task.Model
		if task.Model == "gpt-5-mini" {
			select {
			case <-proceed:
			case <-ctx.Done():
				return fingerprintResult{}, ctx.Err()
			}
		}
		return syntheticFingerprint(false), nil
	})
	expectStart := func(model string) {
		t.Helper()
		select {
		case got := <-started:
			if got != model {
				t.Fatalf("next sampling model = %s, want %s", got, model)
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("missing start for %s", model)
		}
	}
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, now, one, two)
	fpToggle(t, one, true)
	selection := func(model string) fingerprintSelection {
		return fingerprintSelection{StationID: target.StationID, GroupID: target.GroupID, Model: model, OutsideCatalog: model == "gpt-5-mini"}
	}
	initial, err := one.startFingerprintBatch(fingerprintBatchInput{
		SubmissionID: "54a48a71-f1d1-43b6-b332-03db3fba9ecd", Rounds: 1, Confirmed: true,
		Targets: []fingerprintSelection{selection(target.Model)},
	})
	if err != nil {
		t.Fatal(err)
	}
	expectStart(target.Model)
	waitFingerprintStatus(t, db, initial.RunIDs[0], "success")
	// Start a batch one second before the review is due: its second target
	// is queued, not aged into the review's priority tier.
	setPelicanTestClock(t, now.Add(5*time.Minute-time.Second), one, two)
	batch, err := two.startFingerprintBatch(fingerprintBatchInput{
		SubmissionID: "99932f4c-364a-49b8-902d-d8eec46d5cfe", Rounds: 1, Confirmed: true,
		Targets: []fingerprintSelection{selection("gpt-5-mini"), selection("gpt-5.4")},
	})
	if err != nil {
		t.Fatal(err)
	}
	expectStart("gpt-5-mini")
	setPelicanTestClock(t, now.Add(5*time.Minute), one, two)
	one.fingerprintTick()
	if fpOverview(t, two).Used != 0 {
		t.Fatal("review overlapped a running model in the same group")
	}
	close(proceed)
	expectStart(target.Model)
	expectStart("gpt-5.4")
	waitFingerprintStatus(t, db, batch.RunIDs[1], "success")
	if v := fpOverview(t, two); v.Used != 1 || v.Ordinary != 0 {
		t.Fatal("expected one automatic review")
	}
}

// After a clock change, a single wake must arrange the next deadline. No
// manual queue, business request or further wake can rescue a missing timer.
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
	setPelicanTestClock(t, time.Unix(0, 0), two)
	two.wakeScheduler()
	for time.Now().Before(deadline.Add(time.Second)) {
		if v := fpOverview(t, one); v.Targets[0].Avoiding {
			if time.Now().Before(deadline) || v.Targets[0].AffectingRunID == view.LastRunID {
				t.Fatal("premature or replayed review")
			}
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("peer did not run the scheduled review without new traffic")
}

func TestFingerprintPeerCancelsAllSlotsMySQL(t *testing.T) {
	started, cancelled := make(chan struct{}, 2), make(chan struct{}, 2)
	finish := make(chan struct{})
	defer close(finish)
	owner, peer, db, first := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- struct{}{}
		<-ctx.Done()
		cancelled <- struct{}{}
		// Neither slot can signal a completion to rescue the other.
		<-finish
		return fingerprintResult{}, ctx.Err()
	})
	second := fingerprintSelection{GroupID: saveCodexFixtureGroup(t, owner, "second-slot", first.Model), Model: first.Model}
	if err := db.QueryRowContext(t.Context(), `SELECT station_id FROM station_groups WHERE id=?`, second.GroupID).Scan(&second.StationID); err != nil {
		t.Fatal(err)
	}
	batch, err := owner.startFingerprintBatch(fingerprintBatchInput{SubmissionID: "72d94f3e-58c5-4762-afce-6b68fc243af4", Rounds: 1, Confirmed: true, Targets: []fingerprintSelection{{StationID: first.StationID, GroupID: first.GroupID, Model: first.Model}, second}})
	if err != nil {
		t.Fatal(err)
	}
	wait := func(events chan struct{}, phase string) {
		t.Helper()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for i := range 2 {
			select {
			case <-events:
			case <-timer.C:
				t.Fatalf("%s reached only %d slots", phase, i)
			}
		}
	}
	wait(started, "start")
	if err := peer.cancelFingerprintBatch(fingerprintCancelBatch{BatchID: batch.BatchID}); err != nil {
		t.Fatal(err)
	}
	wait(cancelled, "cancel")
}

func TestFingerprintMidnightDeadlineMySQL(t *testing.T) {
	one, two, _, now := startFingerprintMismatchFixture(t, 2)
	// At one second before Shanghai midnight the package is unavailable. There
	// must still be a timer, and the blocked plan is recorded only once.
	setPelicanTestClock(t, now.Add(4*time.Hour-time.Second), two)
	if err := two.disableFingerprintPackage(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		start := time.Now()
		next, err := two.fingerprintTick()
		if err != nil || next.Before(start.Add(time.Second)) || next.After(time.Now().Add(time.Second)) {
			t.Error("missing Shanghai midnight timer", err)
		}
	}
	check := func(reason string) {
		var n int
		if err := one.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM model_fingerprint_actions WHERE action='system' AND reason=?`, reason).Scan(&n); err != nil || n != 1 {
			t.Errorf("%s: got %d transitions, want 1: %v", reason, n, err)
		}
	}
	check("package_unavailable")
	if err := two.resumeFingerprintPackage(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if fpOverview(t, two).Used == 1 {
			check("conditions_restored")
			return
		}
	}
	t.Fatal("resume did not wake automatic recovery")
}

func TestFingerprintAdmissionDayMySQL(t *testing.T) {
	one, _, _, now := startFingerprintMismatchFixture(t, 1)
	midnight := now.Add(4 * time.Hour)
	setPelicanTestClock(t, midnight, one)
	undo := errors.New("rollback synthetic queue")
	err := one.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var id int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM model_fingerprint_runs WHERE accepted_instance=? LIMIT 1 FOR UPDATE`, one.instanceID).Scan(&id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='queued',created_at=CURRENT_TIMESTAMP(3),started_at=NULL WHERE id=?`, id); err != nil {
			return err
		}
		if err := one.startFingerprintOnDay(ctx, tx, id, midnight.UnixMilli()-1); !errors.Is(err, errFingerprintDayChanged) {
			return errors.New("stale admission started against yesterday's quota")
		}
		if err := one.startFingerprintOnDay(ctx, tx, id, midnight.UnixMilli()); err != nil {
			return err
		}
		return undo
	})
	if !errors.Is(err, undo) {
		t.Fatal(err)
	}
}
