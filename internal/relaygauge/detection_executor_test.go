package relaygauge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDetectionNodeQueueMySQL(t *testing.T) {
	t.Setenv("RELAYGAUGE_PELICAN_CONCURRENCY", "1")
	a, b, db := testNodePair(t)
	received := make(chan struct{}, 6)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		received <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-time.After(8 * time.Second):
		}
	}))
	t.Cleanup(upstream.Close)
	t.Cleanup(a.close)
	t.Cleanup(b.close)
	saved, err := a.saveStation(StationInput{Name: "local", BaseURL: upstream.URL, Groups: []GroupInput{
		{Name: "one", Model: "gpt-5", APIKey: "fixture", Multiplier: 1},
		{Name: "two", Model: "gpt-5", APIKey: "fixture", Multiplier: 1},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = b.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	start := func(node *store, group int) int64 {
		t.Helper()
		ids, err := node.startGroupRuns([]RunTarget{{StationID: station.ID, GroupID: station.Groups[group].ID}})
		if err != nil || len(ids) != 1 {
			t.Fatalf("start: %v", err)
		}
		return ids[0]
	}
	wait := func() {
		t.Helper()
		select {
		case <-received:
		case <-time.After(3 * time.Second):
			t.Fatal("no upstream request")
		}
	}
	one := start(a, 0)
	wait()
	if start(a, 0) != one {
		t.Fatal("local duplicate")
	}
	other := start(b, 0)
	if other == one {
		t.Fatal("peer reused local group slot")
	}
	wait()
	queued := start(a, 1)
	if start(a, 1) != queued {
		t.Fatal("local queued resubmission duplicated a task")
	}
	if runs := b.localDetections()["runs"].([]runView); len(runs) != 1 || runs[0].ID != other {
		t.Fatal("foreign queue visible on peer")
	}
	handler := newHandler(a, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	live := func() []runView {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/workbench/detections", nil), cookie)
		var out struct{ Runs []runView }
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &out) != nil {
			t.Fatal(response.Code)
		}
		return out.Runs
	}
	if runs := live(); len(runs) != 2 || runs[0].ID != one || runs[0].Status != "running" || runs[1].ID != queued || runs[1].Status != "queued" {
		t.Fatal("unexpected local queue")
	}
	for _, id := range []int64{other, queued, one} {
		response := callWeb(handler, newWebJSON(fmt.Sprintf("/api/runs/%d/cancel", id), "{}"), cookie)
		if (id == other) != (response.Code == 404) || id != other && response.Code != 202 {
			t.Fatalf("cancel: %d", response.Code)
		}
	}
	for deadline := time.Now().Add(3 * time.Second); len(live()) != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("slots not released")
		}
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM runs WHERE id IN (?,?) AND status='error' AND error LIKE '%取消%'", one, queued).Scan(&count); err != nil || count != 2 || len(received) != 0 {
		t.Fatalf("cancelled=%d extra sends=%d err=%v", count, len(received), err)
	}
	start(a, 1)
	wait()
}

func TestDetectionCreationRollbackMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "rollback", BaseURL: "https://work.example.test", Groups: []GroupInput{{Name: "group", Model: "gpt-5-mini", APIKey: "fixture", Multiplier: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
	owner.fingerprintPackage = testFingerprintPackage()
	var attempts atomic.Int32
	owner.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		attempts.Add(1)
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM model_fingerprint_runs WHERE id=? AND accepted_instance=? AND status='queued'", task.ID, owner.instanceID).Scan(&count); err != nil || count != 1 {
			t.Error("started before admission commit")
		}
		return testFingerprintResult(), nil
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.ExecContext(t.Context(), `CREATE TRIGGER reject_admission BEFORE INSERT ON model_fingerprint_evidence FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'`); err != nil {
		t.Fatal(err)
	}
	const submission = "fe5a5aa6-9047-4b22-9c30-c340d5710264"
	if _, err := owner.startFingerprintRun(work, submission); err == nil {
		t.Fatal("accepted failed creation")
	}
	if _, err := admin.ExecContext(t.Context(), "DROP TRIGGER reject_admission"); err != nil {
		t.Fatal(err)
	}
	if runs, err := peer.fingerprintRunsForWork(work); err != nil || len(runs) != 0 || attempts.Load() != 0 {
		t.Fatal("failed creation leaked a run")
	}
	id, err := owner.startFingerprintRun(work, submission)
	if err != nil {
		t.Fatal(err)
	}
	row, _ := fingerprintHistoryAt(t, peer, work, "success")
	if id != row.ID || attempts.Load() != 1 {
		t.Fatal("expected exactly one committed run")
	}
}

func TestDetectionPendingConfigMySQL(t *testing.T) {
	start, proceed := make(chan struct{}), make(chan struct{})
	owner, peer, work, _ := startFingerprintFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		if err := task.authorize(ctx, 1); err != nil {
			return fingerprintResult{}, err
		}
		result := testFingerprintResult()
		result.Questions = result.Questions[:1]
		task.progress(result)
		close(start)
		select {
		case <-proceed:
		case <-ctx.Done():
			return result, ctx.Err()
		}
		err := task.authorize(ctx, 2)
		if !errors.Is(err, errConfigPending) {
			t.Error("sensitive send did not reject uncertain configuration")
		}
		return result, err
	})
	waitFingerprintRequest(t, start)
	for node, want := range map[*store]int{owner: 1, peer: 0} {
		handler := newHandler(node, false)
		cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/workbench/detections", nil), cookie)
		var live struct{ Fingerprints []fingerprintRunView }
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &live) != nil || len(live.Fingerprints) != want {
			t.Fatal("progress must be visible only on the accepting node")
		}
		if want != 0 {
			var report fingerprintResult
			run := live.Fingerprints[0]
			if run.Status != "running" || json.Unmarshal(run.Result, &report) != nil || len(report.Questions) != 1 || !report.Questions[0].Completed {
				t.Fatal("missing first question progress")
			}
		}
	}
	pending := *owner.config.current.Load()
	pending.status.Pending = true
	owner.config.current.Store(&pending)
	close(proceed)
	run, result := fingerprintHistoryAt(t, peer, work, "error")
	if len(result.Questions) != 1 || result.EstimateUSD == nil || *result.EstimateUSD != "0.0005" {
		t.Fatal("expected only the incurred cost of the first question")
	}
	var decision fingerprintDecision
	if json.Unmarshal(run.Decision, &decision) != nil || decision.Verdict != "ignored" || len(result.Ranking) != 0 {
		t.Fatal("an interrupted sample must not affect quality")
	}
	if !configClient(t, owner)(configURL, "", 200).Status.Pending {
		t.Fatal("archiving a failed sample must not clear pending configuration")
	}
}

func TestDetectionPendingConfigBackoffMySQL(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	owner, _, target, fault := reviewFaultFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		if err := task.authorize(ctx, 1); err != nil {
			return fingerprintResult{}, err
		}
		close(started)
		select {
		case <-release:
			return fingerprintResult{}, context.DeadlineExceeded
		case <-ctx.Done():
			return fingerprintResult{}, ctx.Err()
		}
	})
	now := time.Now()
	setPelicanTestClock(t, now, owner)
	fault.loseTerminal.Store(true)
	fault.afterTerminal = func() {}
	if err := owner.recordCodexRequest(countBusinessRecord("pending-timeout", target)); err != nil {
		t.Fatal(err)
	}
	waitFingerprintRequest(t, started)
	pending := *owner.config.current.Load()
	pending.status.Pending = true
	owner.config.current.Store(&pending)
	close(release)
	waitReviewIdle(t, owner)
	if fault.loseTerminal.Load() || !configClient(t, owner)(configURL, "", 200).Status.Pending {
		t.Fatal("lost archive receipt must not settle the pending configuration")
	}
	configClient(t, owner)(syncURL, "{}", 200)
	view := fpOverview(t, owner)
	if len(view.Targets) != 1 || view.Targets[0].Failures != 1 || view.Targets[0].BackoffMS != now.Add(5*time.Minute).UnixMilli() || view.Targets[0].Successes != 1 {
		t.Fatal("timeout during a pending config write must retain usage and apply technical backoff")
	}
}

func TestDetectionCancellationOrder(t *testing.T) {
	for _, expired := range []bool{true, false} {
		lifetime := time.Hour
		if expired {
			lifetime = -time.Second
		}
		ctx, cancel := context.WithTimeout(t.Context(), lifetime)
		task := fingerprintTask{ID: 1, WorkID: 1, ctx: ctx, cancel: cancel}
		s := &store{ctx: t.Context(), fingerprintPending: map[int64]fingerprintTask{1: task}, schedulerWake: make(chan struct{}, 1)}
		if err := s.cancelFingerprintRun(1, 1); err != nil {
			t.Fatal(err)
		}
		cancel()
		if got := s.fingerprintPending[1].stopReason == fingerprintCancelledReason; got == expired {
			t.Fatal("a late cancellation must not override a timeout")
		}
	}
}

func TestDetectionUnresolvedSend(t *testing.T) {
	report := testFingerprintResult()
	cost := "1.2"
	report.Questions[0].EstimateUSD = &cost
	report.Questions[1] = fingerprintQuestion{Number: 2, Status: "in_flight"}
	report.Questions = report.Questions[:2]
	report.finalize(fingerprintTask{}, context.Canceled)
	if !report.SendUnknown || report.EstimateUSD != nil || report.Questions[1].Status != "send_unknown" || report.Questions[0].EstimateUSD == nil {
		t.Fatal("terminal result must preserve known charges without inventing the total")
	}
}
