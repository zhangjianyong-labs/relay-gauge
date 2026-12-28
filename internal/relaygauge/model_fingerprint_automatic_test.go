package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

// Queue timeout / ordered replay fixtures deliberately exercise a single slot.
func singleFingerprintSlot(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), `UPDATE model_fingerprint_policy SET settings=JSON_OBJECT('concurrency',1) WHERE id=1`); err != nil {
		t.Fatal(err)
	}
}
func syntheticFingerprint(match bool) fingerprintResult {
	r := testFingerprintResult()
	first, second := 0.95, 0.05
	r.Ranking[0].ID, r.Ranking[1].ID = "gpt-5.4", "gpt-5"
	if match {
		r.Ranking[0].ID, r.Ranking[1].ID = r.Ranking[1].ID, r.Ranking[0].ID
	}
	r.Ranking[0].Probability, r.Ranking[1].Probability = &first, &second
	return r
}
func fingerprintAutoFixture(t *testing.T, runner fingerprintRunner) (*store, *store, *sql.DB, detectionTarget) {
	t.Helper()
	one, two, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, one, "automatic-fixture", "gpt-5", "gpt-5.4")
	target := detectionTarget{GroupID: group, Model: "gpt-5"}
	if err := db.QueryRowContext(t.Context(), `SELECT station_id FROM station_groups WHERE id=?`, group).Scan(&target.StationID); err != nil {
		t.Fatal(err)
	}
	for _, node := range []*store{one, two} {
		node.queueMu.Lock()
		node.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{"gpt-5", "gpt-5.4"}, Calibrated: true}
		node.fingerprintRunner = runner
		node.queueMu.Unlock()
	}
	setPelicanTestRoutes(t, one, target)
	return one, two, db, target
}
func fingerprintBusiness(id int, t detectionTarget, cli bool) responses.RequestRecord {
	return responses.RequestRecord{ID: fmt.Sprintf("fingerprint-fixture-%d", id), StationID: t.StationID, GroupID: t.GroupID, Model: t.Model, Status: "running", StartedAt: time.Now(), CodexCLI: cli}
}
func fpOverview(t *testing.T, node *store) fingerprintManagement {
	t.Helper()
	v, err := node.fingerprintOverview()
	if err != nil {
		t.Fatal(err)
	}
	return v
}
func fpToggle(t *testing.T, node *store, enabled bool) {
	t.Helper()
	view := fpOverview(t, node)
	p := view.Policy
	p.Enabled = enabled
	if err := node.saveFingerprintPolicy(p, true, view.PausedModels); err != nil {
		t.Fatal(err)
	}
}

// Meter only the overview connection, not the fixture's background schedulers.
func meteredFingerprintReader(t *testing.T, owner *store, db *sql.DB) (*store, *dbtraffic.Meter) {
	t.Helper()
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	reader := &store{ctx: owner.ctx, conn: conn, cipher: owner.cipher, nodeID: owner.nodeID, fingerprintPackage: owner.fingerprintCatalog()}
	reader.config.current.Store(owner.config.current.Load())
	return reader, config.meter
}

func TestFingerprintOverviewCostsMySQL(t *testing.T) {
	owner, db := openRelayTestStore(t)
	reader, meter := meteredFingerprintReader(t, owner, db)
	now := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, now, reader)
	day := fingerprintDay(now.UnixMilli())
	meter.Drain()
	if v := fpOverview(t, reader); v.EstimateUSD != "0.00000000" || v.Requests != 0 || v.UnknownCosts != 0 {
		t.Fatal("nonempty daily costs without runs")
	}
	empty := meter.Drain().Total
	// Twice the exceptional fraction is just below the final rounding boundary.
	const large = `{"sent":true,"estimate_usd":"123456789012345678901234567890123456.0000000024999999999999999999999999"}`
	// Distinct ordinary prices must not produce a row each. The series
	// 0.00000001 through 0.00000128 adds exactly 0.00008256.
	prices := make([]string, 128)
	for i := range prices {
		prices[i] = fmt.Sprintf(`{"sent":true,"estimate_usd":"0.%08d"}`, i+1)
	}
	questions := []string{
		`[{"sent":true,"estimate_usd":"99"}]`, // yesterday
		`[` + large + `,` + large + `,{"sent":true,"estimate_usd":"1/2"}]`,
		`[{"sent":true},{"sent":true,"estimate_usd":"bad"},{"sent":true,"estimate_usd":"bad"}]`,
		`[{"status":"send_unknown","estimate_usd":"90"},{"status":"in_flight"},{"status":"IN_FLIGHT"}]`,
		`[{"sent":true,"status":"in_flight","estimate_usd":"0.25"},{"sent":true,"estimate_usd":"0.75"},{"sent":false}]`,
		`[` + strings.Join(prices, ",") + `]`,
	}
	if err := owner.transaction(func(ctx context.Context, tx *sql.Tx) error {
		for i, data := range questions {
			task := fingerprintTask{StationID: 1, GroupID: 1, Model: "gpt-5"}
			started := day
			if i == 0 {
				started--
			}
			if i == 1 {
				task.triggers = []string{fpFirst}
			}
			if err := owner.insertFingerprintRun(ctx, tx, &task, fingerprintRouteSnapshot{}, fmt.Sprintf("cost-%d", i), "manual"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs r JOIN model_fingerprint_evidence e ON e.run_id=r.id
				SET r.status='error',r.finished_at=NOW(),r.result_json=?,e.started_day=? WHERE r.id=?`, `{"questions":`+data+`}`, started, task.ID); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	v := fpOverview(t, reader)
	cost := meter.Drain().Total
	if v.Requests != 136 || v.UnknownCosts != 5 || v.EstimateUSD != "246913578024691357802469135780246913.50008256" || v.Used != 1 || v.Ordinary != 1 {
		t.Fatalf("requests=%d unknown=%d amount=%s used=%d ordinary=%d", v.Requests, v.UnknownCosts, v.EstimateUSD, v.Used, v.Ordinary)
	}
	if cost.SQL == 0 || cost.SQL != empty.SQL || cost.Received > empty.Received+2048 {
		t.Fatalf("overview SQL=%d (empty %d), additional bytes=%d", cost.SQL, empty.SQL, cost.Received-empty.Received)
	}
}

func TestFingerprintOverviewProgressMySQL(t *testing.T) {
	owner, _, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	if err := owner.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms)
 VALUES (?,?,?,JSON_OBJECT('last_valid_ms',42),1,7,0)`, target.StationID, target.GroupID, target.Model); err != nil {
		t.Fatal(err)
	}
	reader, meter := meteredFingerprintReader(t, owner, db)
	v := fpOverview(t, owner)
	if len(v.Targets) != 1 || !v.Targets[0].Available || v.Targets[0].LastValidMS != 0 || v.Targets[0].Avoiding || v.Targets[0].Version != "" {
		t.Fatal("imported legacy progress or exposed private identity")
	}
	meter.Drain()
	w := httptest.NewRecorder()
	(&benchmarkHandler{store: reader, workspace: reader}).getAuthenticated(w, httptest.NewRequest("GET", "/api/model-fingerprint/policy?view=settings", nil))
	var settings fingerprintManagement
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &settings) != nil || settings.Policy != v.Policy || meter.Drain().Total.SQL != 0 {
		t.Fatal("settings must read local policy only")
	}
	fpToggle(t, owner, true)
	row := fingerprintManualSampler(t, owner, owner, db, target)(1, 2)
	prior := fpOverview(t, owner).Policy
	fpToggle(t, owner, false)
	if err := owner.saveFingerprintPolicy(prior, true, nil); err == nil {
		t.Fatal("accepted stale policy")
	}
	if after := fpOverview(t, owner).Targets[0]; !after.Avoiding || after.AffectingRunID != row.AffectingRunID {
		t.Fatal("policy change reopened channel")
	}
}

func TestFingerprintAutomaticSharedMySQL(t *testing.T) {
	var calls atomic.Int32
	started := make(chan int64, 8)
	one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		n := calls.Add(1)
		started <- task.ID
		return syntheticFingerprint(n > 2), nil
	})
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	clock := func(at time.Time) { setPelicanTestClock(t, at, one, two); one.wakeScheduler(); two.wakeScheduler() }
	clock(now)
	selected := func(id int, cli bool) {
		t.Helper()
		if err := one.recordCodexRequest(fingerprintBusiness(id, target, cli)); err != nil {
			t.Fatal(err)
		}
	}
	selected(1, true)
	if fpOverview(t, two).Policy.Enabled {
		t.Fatal("enabled by default")
	}
	fpToggle(t, two, true)
	selected(2, false)
	if v := fpOverview(t, two); v.Used != 0 || len(v.Targets) != 1 || v.Targets[0].WaitingMS != 0 {
		t.Fatal("history scan or other client created a demand")
	}
	selected(3, true)
	wait := func(source string) {
		t.Helper()
		select {
		case id := <-started:
			waitFingerprintStatus(t, db, id, "success")
			var got string
			if err := db.QueryRowContext(t.Context(), `SELECT initiator FROM model_fingerprint_runs WHERE id=?`, id).Scan(&got); err != nil || got != source {
				t.Fatalf("source=%s want %s, %v", got, source, err)
			}
		case <-time.After(6 * time.Second):
			t.Fatalf("missing %s", source)
		}
	}
	wait(fpFirst)
	record := fingerprintBusiness(3, target, true)
	record.FinishedAt = time.Now()
	record.Status = "success"
	for _, node := range []*store{one, two} {
		if err := node.recordCodexRequest(record); err != nil {
			t.Fatal(err)
		}
	}
	v := fpOverview(t, two)
	if v.Targets[0].Successes != 1 || v.Targets[0].Mismatches != 1 || v.Used != 1 || v.Ordinary != 1 || v.Requests != 3 {
		t.Fatal("deduplication, usage or first mismatch")
	}
	clock(now.Add(5 * time.Minute))
	wait(fpReview)
	v = fpOverview(t, one)
	row := v.Targets[0]
	if !row.Avoiding || row.PlanLimit != 4 || v.Used != 2 || v.Ordinary != 1 {
		t.Fatal("review did not activate avoidance")
	}
	previous := row.AffectingRunID
	fpToggle(t, two, false)
	if !fpOverview(t, one).Targets[0].Avoiding {
		t.Fatal("turning off forgot restriction")
	}
	fpToggle(t, one, true)
	clock(now.Add(35 * time.Minute))
	wait(fpRecovery)
	v = fpOverview(t, two)
	if row := v.Targets[0]; !row.Avoiding || row.Matches != 1 || row.PlanUsed != 1 || row.AffectingRunID != previous {
		t.Fatal("first match removed avoidance")
	}
	clock(now.Add(40 * time.Minute))
	wait(fpRecovery)
	v = fpOverview(t, two)
	if v.Targets[0].Avoiding || v.Used != 4 || v.Ordinary != 1 || calls.Load() != 4 {
		t.Fatal("wrong recovery or duplicate execution")
	}
	clock(now.Add(5 * time.Hour))
	if v := fpOverview(t, one); v.Used != 0 || v.Targets[0].PlanUsed != 2 {
		t.Fatal("day reset lost plan or budget")
	}
}

func TestFingerprintOffStopsNextQuestionMySQL(t *testing.T) {
	started, release := make(chan int64, 1), make(chan struct{})
	var sent atomic.Int32
	one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		if err := task.authorize(ctx, 1); err != nil {
			return fingerprintResult{}, err
		}
		sent.Add(1)
		started <- task.ID
		select {
		case <-release:
		case <-ctx.Done():
			return fingerprintResult{}, ctx.Err()
		}
		r := syntheticFingerprint(false)
		r.Questions = r.Questions[:1]
		task.progress(r)
		err := task.authorize(ctx, 2)
		if err == nil {
			sent.Add(1)
		}
		return r, err
	})
	fpToggle(t, one, true)
	if err := one.recordCodexRequest(fingerprintBusiness(1, target, true)); err != nil {
		t.Fatal(err)
	}
	var id int64
	select {
	case id = <-started:
	case <-time.After(6 * time.Second):
		t.Fatal("first question missing")
	}
	fpToggle(t, two, false)
	fpToggle(t, two, true)
	close(release)
	waitFingerprintStatus(t, db, id, "error")
	v := fpOverview(t, two)
	if sent.Load() != 1 || v.Used != 1 || v.Requests != 1 || v.Targets[0].Mismatches != 0 || v.Targets[0].Failures != 0 {
		t.Fatal("late result affected new cycle or sent again")
	}
	page, err := one.fingerprintHistory(fingerprintHistoryQuery{})
	var d fingerprintDecision
	if err != nil || len(page.Runs) != 1 || json.Unmarshal(page.Runs[0].Decision, &d) != nil || d.Verdict != "ignored" || d.Reason != "自动检测开启周期已变化" {
		t.Fatal("cycle not recorded")
	}
}

func TestFingerprintDailyReserveAndLimitMySQL(t *testing.T) {
	starts := make(chan int64, 32)
	one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		starts <- task.ID
		return syntheticFingerprint(true), nil
	})
	start := time.Date(2026, 1, 2, 13, 0, 0, 0, time.UTC)
	clock := func(at time.Time) { setPelicanTestClock(t, at, one, two); one.wakeScheduler(); two.wakeScheduler() }
	clock(start)
	p := defaultFingerprintPolicy()
	p.ValidityMinutes = 5
	p.CooldownMinutes = 1
	p.Enabled = true
	p.TargetLimit = 25
	p.AllClients = true
	if err := one.saveFingerprintPolicy(p, true, nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 24; i++ {
		clock(start.Add(time.Duration(i) * 5 * time.Minute))
		if err := two.recordCodexRequest(fingerprintBusiness(i, target, false)); err != nil {
			t.Fatal(err)
		}
		select {
		case id := <-starts:
			waitFingerprintStatus(t, db, id, "success")
		case <-time.After(5 * time.Second):
			t.Fatalf("did not start round %d", i+1)
		}
	}
	clock(start.Add(120 * time.Minute))
	if err := two.recordCodexRequest(fingerprintBusiness(25, target, false)); err != nil {
		t.Fatal(err)
	}
	one.fingerprintTick()
	two.fingerprintTick()
	v := fpOverview(t, one)
	if v.Used != 24 || v.Ordinary != 24 || v.Targets[0].WaitingMS == 0 || v.Requests != 72 {
		t.Fatal("ordinary starts exceeded reserve or lost demand")
	}
	// A review is independent of traffic and may consume the reserved capacity.
	arm := func() {
		t.Helper()
		err := one.transaction(func(ctx context.Context, tx *sql.Tx) error {
			if err := lockGenerationScheduler(ctx, tx); err != nil {
				return err
			}
			state, err := lockFingerprintProgress(ctx, tx, target)
			if err != nil {
				return err
			}
			state.Mismatches = 1
			state.SinceMS = start.UnixMilli()
			state.NextMS = start.Add(120 * time.Minute).UnixMilli()
			state.WaitingMS = 0
			return saveFingerprintProgress(ctx, tx, target, state)
		})
		if err != nil {
			t.Fatal(err)
		}
		one.fingerprintTick()
	}
	arm()
	select {
	case id := <-starts:
		waitFingerprintStatus(t, db, id, "success")
	case <-time.After(5 * time.Second):
		t.Fatal("reservation unavailable")
	}
	arm()
	if v = fpOverview(t, two); v.Used != 25 || v.Ordinary != 24 || v.Targets[0].TargetUsed != 25 {
		t.Fatal("per-target quota ignored")
	}
	clock(start.Add(3 * time.Hour))
	select {
	case id := <-starts:
		waitFingerprintStatus(t, db, id, "success")
	case <-time.After(5 * time.Second):
		t.Fatal("new day failed to resume review")
	}
	if v = fpOverview(t, one); v.Used != 1 || v.Ordinary != 0 || v.Targets[0].TargetUsed != 1 {
		t.Fatal("wrong natural day usage")
	}
}

func TestFingerprintSharedSlotsMySQL(t *testing.T) {
	started := make(chan int64, 4)
	release := make(chan struct{})
	one, two, db, first := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- task.ID
		select {
		case <-release:
			return syntheticFingerprint(true), nil
		case <-ctx.Done():
			return fingerprintResult{}, ctx.Err()
		}
	})
	defer close(release)
	targets := []detectionTarget{first}
	for _, name := range []string{"secondary", "tertiary"} {
		target := detectionTarget{GroupID: saveCodexFixtureGroup(t, one, name, first.Model), Model: first.Model}
		if err := db.QueryRowContext(t.Context(), `SELECT station_id FROM station_groups WHERE id=?`, target.GroupID).Scan(&target.StationID); err != nil {
			t.Fatal(err)
		}
		targets = append(targets, target)
	}
	setPelicanTestRoutes(t, one, targets...)
	fpToggle(t, two, true)
	for i, target := range targets {
		if err := one.recordCodexRequest(fingerprintBusiness(i, target, true)); err != nil {
			t.Fatal(err)
		}
	}
	wait := func() int64 {
		t.Helper()
		select {
		case id := <-started:
			return id
		case <-time.After(8 * time.Second):
			t.Fatal("missing concurrent start")
			return 0
		}
	}
	a, b := wait(), wait()
	one.fingerprintTick()
	two.fingerprintTick()
	if a == b || fpOverview(t, two).Used != 2 {
		t.Fatal("global slots or budget not shared")
	}
	release <- struct{}{}
	c := wait()
	if c == a || c == b || fpOverview(t, one).Used != 3 {
		t.Fatal("third job did not use released slot")
	}
	release <- struct{}{}
	release <- struct{}{}
	for _, id := range []int64{a, b, c} {
		waitFingerprintStatus(t, db, id, "success")
	}
}

func fingerprintManualSampler(t *testing.T, one, two *store, db *sql.DB, target detectionTarget) func(int, int) fingerprintManagementTarget {
	return func(seq, rounds int) fingerprintManagementTarget {
		t.Helper()
		accepted, err := one.startFingerprintBatch(fingerprintBatchInput{
			SubmissionID: fmt.Sprintf("ad00ff18-ec46-49ee-b9e2-5b6cbbe0%04d", seq),
			Rounds:       rounds, Confirmed: true,
			Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}},
		})
		if err != nil {
			t.Fatal(err)
		}
		waitFingerprintStatus(t, db, accepted.RunIDs[rounds-1], "success")
		return fpOverview(t, two).Targets[0]
	}
}
