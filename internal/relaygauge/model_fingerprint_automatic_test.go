package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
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
	owner, db := openRelayTestStore(t)
	group := saveCodexFixtureGroup(t, owner, "overview", "gpt-5")
	target := detectionTarget{GroupID: group, Model: "gpt-5"}
	if err := db.QueryRow(`SELECT station_id FROM station_groups WHERE id=?`, group).Scan(&target.StationID); err != nil {
		t.Fatal(err)
	}
	setPelicanTestRoutes(t, owner, target)
	reader, meter := meteredFingerprintReader(t, owner, db)
	reader.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{target.Model}, Calibrated: true}
	var identity string
	if err := owner.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		identity, err = fingerprintIdentity(ctx, tx, target, reader.fingerprintPackage.Version)
		return err
	}); err != nil || identity == "" {
		t.Fatal("missing fixture identity")
	}
	add := func(station int64, model, version string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms)
			VALUES (?,?,?,JSON_OBJECT('version',?,'last_valid_ms',42,'avoiding',true,'affecting_run_id',7),1,7,0)`, station, group, model, version); err != nil {
			t.Fatal(err)
		}
	}
	add(target.StationID, target.Model, identity)
	meter.Drain()
	fpOverview(t, reader)
	one := meter.Drain().Total.SQL
	add(target.StationID, "gpt-5.4", "stale")
	add(target.StationID+1, target.Model, identity) // group does not belong to this station
	v := fpOverview(t, reader)
	many := meter.Drain().Total.SQL
	if len(v.Targets) != 3 || !v.Targets[0].Available || v.Targets[0].LastValidMS != 42 || v.Targets[1].LastValidMS != 0 || v.Targets[2].LastValidMS != 0 {
		t.Fatal("overview did not reconcile current, stale and missing identities separately")
	}
	for _, row := range v.Targets {
		if row.Version != "" || !row.Avoiding {
			t.Fatal("identity disclosed or avoidance lost")
		}
	}
	if one == 0 || many != one {
		t.Fatalf("overview SQL grew with progress: one=%d three=%d", one, many)
	}
	reader.fingerprintPackage = fingerprintPackage{}
	if inactive := fpOverview(t, reader); inactive.Targets[1].LastValidMS != 42 || inactive.Targets[2].LastValidMS != 42 {
		t.Fatal("inactive catalog reconciled shared evidence")
	}
}

func TestFingerprintOverviewRouteImpactMySQL(t *testing.T) {
	owner, db := openRelayTestStore(t)
	group := saveCodexFixtureGroup(t, owner, "impact", qualityModel)
	saveCodexRoutePassingWork(t, owner, db, group, qualityModel)
	if err := owner.saveCodexModelRoute(qualityModel, group); err != nil {
		t.Fatal(err)
	}
	seedRouteAvoidance(t, db, group, 42)
	reader, meter := meteredFingerprintReader(t, owner, db)
	meter.Drain()
	if v := fpOverview(t, reader); !v.Policy.Enabled || len(v.PausedModels) != 0 {
		t.Fatal("turning off cannot introduce a pause")
	}
	disable := meter.Drain().Total.SQL
	fpToggle(t, owner, false)
	v := fpOverview(t, reader)
	enable := meter.Drain().Total.SQL
	if len(v.PausedModels) != 1 || v.PausedModels[0] != qualityModel || len(v.Targets) != 1 || !v.Targets[0].Available || v.Targets[0].Judgment != "pass" {
		t.Fatal("expected a newly paused model and its technically available, passing channel")
	}
	if disable == 0 || enable != disable {
		t.Fatalf("preview issued additional SQL: disable=%d enable=%d", disable, enable)
	}
	w := httptest.NewRecorder()
	(&benchmarkHandler{store: reader, workspace: reader}).getAuthenticated(w, httptest.NewRequest("GET", "/api/model-fingerprint/policy?view=settings", nil))
	var settings fingerprintManagement
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &settings) != nil || settings.Policy != v.Policy || settings.QualityPolicy != v.QualityPolicy ||
		len(settings.PausedModels) != 1 || settings.PausedModels[0] != qualityModel || len(settings.Targets) != 1 {
		t.Fatal("settings must include the policy, quality policy and pause preview")
	}
	if target := settings.Targets[0]; !target.Available || !target.Avoiding || target.detectionTarget != v.Targets[0].detectionTarget || target.AffectingRunID != 42 {
		t.Fatal("settings lost affected channel identity")
	}
	if reads := meter.Drain().Total.SQL; reads <= 0 || reads >= enable || settings.EstimateUSD != "" {
		t.Fatalf("settings read full overview: SQL %d vs %d", reads, enable)
	}
}

func TestFingerprintSwitchConfirmationMySQL(t *testing.T) {
	owner, db := openRelayTestStore(t)
	group := saveCodexFixtureGroup(t, owner, "switch", qualityModel)
	saveCodexRoutePassingWork(t, owner, db, group, qualityModel)
	if err := owner.saveCodexModelRoute(qualityModel, group); err != nil {
		t.Fatal(err)
	}
	seedRouteAvoidance(t, db, group, 42)
	view := fpOverview(t, owner)
	policy := view.Policy
	policy.Enabled = false
	h := newHandler(owner, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	post := func(quality string, evidence int64, want int) {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"policy": policy, "confirmed": true, "paused_models": view.PausedModels, "quality_policy": quality,
			"affected_targets": []any{map[string]any{"station_id": view.Targets[0].StationID, "group_id": group, "model": qualityModel, "affecting_run_id": evidence}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if got := callWeb(h, newWebJSON("/api/model-fingerprint/policy", string(body)), cookie).Code; got != want {
			t.Fatalf("switch status = %d, want %d", got, want)
		}
	}
	// A disable never adds pauses, even if quality or avoidance evidence changed.
	post(qualityNotify, 42, 400)
	post(qualityStrict, 41, 400)
	if after := fpOverview(t, owner); after.Policy != view.Policy {
		t.Fatal("stale preview changed fingerprint policy")
	}
	post(qualityStrict, 42, 200)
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

func TestFingerprintManualPlanActionsMySQL(t *testing.T) {
	var matching atomic.Bool
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(matching.Load()), nil
	})
	fpToggle(t, one, true)
	batch := func(seq int) {
		t.Helper()
		accepted, err := one.startFingerprintBatch(fingerprintBatchInput{SubmissionID: fmt.Sprintf("ad00ff18-ec46-49ee-b9e2-5b6cbbe0%04d", seq), Rounds: 2, Confirmed: true, Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}}})
		if err != nil {
			t.Fatal(err)
		}
		waitFingerprintStatus(t, db, accepted.RunIDs[1], "success")
	}
	batch(1)
	v := fpOverview(t, two)
	row := v.Targets[0]
	if v.Used != 0 || !row.Avoiding || row.PlanLimit != 4 || v.Requests != 6 {
		t.Fatal("manual round counted as automatic or no avoidance")
	}
	in := fingerprintAction{detectionTarget: target, Confirmed: true, LastRunID: row.LastRunID, AffectingRunID: row.AffectingRunID, Action: "pause"}
	if err := two.manageFingerprint(in); err != nil {
		t.Fatal(err)
	}
	if !fpOverview(t, one).Targets[0].Paused {
		t.Fatal("pause lost")
	}
	in.Action = "resume"
	if err := one.manageFingerprint(in); err != nil {
		t.Fatal(err)
	}
	if fpOverview(t, two).Targets[0].Paused {
		t.Fatal("resume lost")
	}
	in.Action = "release"
	if err := one.manageFingerprint(in); err == nil {
		t.Fatal("release without reason")
	}
	in.Reason = "false_positive"
	if err := one.manageFingerprint(in); err != nil {
		t.Fatal(err)
	}
	if err := two.manageFingerprint(in); err == nil {
		t.Fatal("stale action accepted")
	}
	history, err := two.fingerprintHistory(fingerprintHistoryQuery{GroupID: target.GroupID})
	if err != nil || len(history.Runs) != 2 || len(history.Runs[0].Actions) != 3 || history.Runs[0].Actions[2].Reason != in.Reason {
		t.Fatalf("missing actions: %v", err)
	}
	batch(2)
	v = fpOverview(t, two)
	if !v.Targets[0].Avoiding || v.Targets[0].AffectingRunID == in.AffectingRunID {
		t.Fatal("manual release permanently exempted target")
	}
	matching.Store(true)
	batch(3)
	v = fpOverview(t, one)
	if v.Used != 0 || v.Requests != 18 || v.Targets[0].Avoiding {
		t.Fatal("manual restoration affected quota or failed")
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

func TestFingerprintRestartMySQL(t *testing.T) {
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	start := time.Date(2026, 1, 2, 1, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, one, two)
	fpToggle(t, one, true)
	accepted, err := one.startFingerprintBatch(fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe00029", Rounds: 2, Confirmed: true, Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}}})
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, accepted.RunIDs[1], "success")
	var row fingerprintManagementTarget
	for i := 1; i <= 4; i++ {
		at := start.Add(time.Duration(i) * 2 * time.Hour)
		setPelicanTestClock(t, at, one, two)
		one.wakeScheduler()
		two.wakeScheduler()
		deadline := time.Now().Add(8 * time.Second)
		for {
			row = fpOverview(t, one).Targets[0]
			if row.PlanUsed == i && row.LastRunID > accepted.RunIDs[1]+int64(i)-1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("recovery %d not finished", i)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if !row.Avoiding || row.NextMS != 0 {
		t.Fatal("last mismatch must stop plan, not release restriction")
	}
	in := fingerprintAction{detectionTarget: target, Confirmed: true, LastRunID: row.LastRunID, AffectingRunID: row.AffectingRunID, Action: "restart"}
	policy := fpOverview(t, one).Policy
	in.PolicyRevision, in.PlanLimit = policy.Revision, 4
	policy.RecoveryThreshold = 5
	if err := two.saveFingerprintPolicy(policy, true, nil); err != nil {
		t.Fatal(err)
	}
	if err := one.manageFingerprint(in); err == nil {
		t.Fatal("old confirmation of 4 rounds authorized 7 rounds")
	}
	in.PlanLimit = 7
	if err := one.manageFingerprint(in); err == nil {
		t.Fatal("old policy revision accepted")
	}
	in.PolicyRevision, in.PlanLimit = fpOverview(t, one).Policy.Revision, 4
	if err := one.manageFingerprint(in); err == nil {
		t.Fatal("wrong allowance accepted")
	}
	in.PlanLimit = 7
	if err := two.manageFingerprint(in); err != nil {
		t.Fatal(err)
	}
	if err := one.manageFingerprint(in); err == nil {
		t.Fatal("duplicate plan restart")
	}
	v := fpOverview(t, one)
	row = v.Targets[0]
	if !row.Avoiding || row.PlanUsed != 0 || row.PlanLimit != 7 || row.NextMS != start.Add(510*time.Minute).UnixMilli() || v.Used != 4 {
		t.Fatal("restart changed daily use, restriction or initial delay")
	}
	page, err := one.fingerprintHistory(fingerprintHistoryQuery{GroupID: target.GroupID})
	if err != nil || len(page.Runs) != 6 || len(page.Runs[0].Actions) != 1 {
		t.Fatalf("missing restart history: %v", err)
	}
	audit := page.Runs[0].Actions[0]
	if audit.Before == nil || audit.After == nil || audit.Before.PlanID == "" || audit.Before.PlanEnd != "exhausted" || audit.Before.PlanUsed != 4 {
		t.Fatal("missing exhausted plan before restart")
	}
	if audit.Before.PlanStartedMS != start.Add(2*time.Hour).UnixMilli() || audit.Before.PlanEndedMS != start.Add(8*time.Hour).UnixMilli() {
		t.Fatal("restart history lost start or end time")
	}
	if audit.After.PlanID == "" || audit.After.PlanID == audit.Before.PlanID || audit.After.PlanLimit != 7 || audit.After.PlanCreatedMS != audit.Before.PlanEndedMS {
		t.Fatal("missing new allowance or plan boundary")
	}
	for i, run := range page.Runs[:5] {
		var d fingerprintDecision
		if json.Unmarshal(run.Decision, &d) != nil || d.PlanID != audit.Before.PlanID || d.PlanUsed != 4-i {
			t.Fatalf("lost plan on round %d", i)
		}
	}
}

func TestFingerprintCancelledLastRecoveryMySQL(t *testing.T) {
	started := make(chan int64, 1)
	one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- task.ID
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	})
	fpToggle(t, one, true)
	if err := one.transaction(func(ctx context.Context, tx *sql.Tx) error {
		p, _, now, err := readFingerprintPolicy(ctx, tx)
		if err != nil {
			return err
		}
		state, err := lockFingerprintProgress(ctx, tx, target)
		if err != nil {
			return err
		}
		state.startPlan(p, now-30*fpMinute)
		state.LastRunID, state.AffectingRunID = 42, 42
		state.PlanUsed = state.PlanLimit - 1
		return saveFingerprintProgress(ctx, tx, target, state)
	}); err != nil {
		t.Fatal(err)
	}
	one.wakeScheduler()
	var id int64
	select {
	case id = <-started:
	case <-time.After(8 * time.Second):
		t.Fatal("last recovery never started")
	}
	if row := fpOverview(t, two).Targets[0]; row.RunningRecoveryID != id || row.LastRunID != 42 {
		t.Fatal("last running recovery unavailable for pause")
	}
	if err := two.manageFingerprint(fingerprintAction{detectionTarget: target, LastRunID: 42, AffectingRunID: 42, Action: "pause", Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, id, "error")
	v := fpOverview(t, two)
	row := v.Targets[0]
	if v.Used != 1 || !row.Avoiding || !row.Paused || row.PlanUsed != row.PlanLimit || row.LastRunID != id || row.AffectingRunID != 42 || row.LastStatus != "cancelled" || row.LastVerdict != "ignored" || row.LastSource != fpRecovery || row.LastFinishedAt == nil || row.RunningRecoveryID != 0 {
		t.Fatal("cancellation refunded the attempt or changed evidence")
	}
	page, err := one.fingerprintHistory(fingerprintHistoryQuery{GroupID: target.GroupID})
	var d fingerprintDecision
	if err != nil || len(page.Runs) != 1 || json.Unmarshal(page.Runs[0].Decision, &d) != nil || d.PlanUsed != 4 || d.PlanLimit != 4 || d.AffectingRunID != 42 || d.Verdict != "ignored" {
		t.Fatal("cancelled last attempt lost frozen plan")
	}
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM workspace_notifications WHERE kind='fingerprint_exhausted' AND source_id=?`, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("expected one exhaustion notification, got %d: %v", n, err)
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

func TestFingerprintEvidenceWindowMySQL(t *testing.T) {
	var matching atomic.Bool
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(matching.Load()), nil
	})
	start := time.Date(2026, 1, 2, 1, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, one, two)
	p := fpOverview(t, one).Policy
	p.Enabled, p.WindowHours, p.ReviewMinutes = true, 1, 120
	if err := one.saveFingerprintPolicy(p, true, nil); err != nil {
		t.Fatal(err)
	}
	sample := fingerprintManualSampler(t, one, two, db, target)
	if sample(1, 1).Mismatches != 1 {
		t.Fatal("missing first mismatch")
	}
	setPelicanTestClock(t, start.Add(time.Hour), one, two)
	p = fpOverview(t, two).Policy
	p.WindowHours = 24
	if err := two.saveFingerprintPolicy(p, true, nil); err != nil {
		t.Fatal(err)
	}
	if row := sample(2, 1); row.Avoiding || row.Mismatches != 1 {
		t.Fatal("longer window revived expired mismatch")
	}
	row := sample(3, 1)
	if !row.Avoiding {
		t.Fatal("missing restriction")
	}
	if err := one.transaction(func(ctx context.Context, tx *sql.Tx) error {
		state, err := lockFingerprintProgress(ctx, tx, target)
		if err != nil {
			return err
		}
		state.PlanUsed = state.PlanLimit
		return saveFingerprintProgress(ctx, tx, target, state)
	}); err != nil {
		t.Fatal(err)
	}
	matching.Store(true)
	row = sample(4, 1)
	if row.Matches != 1 || row.NextMS != 0 {
		t.Fatal("manual match after exhaustion")
	}
	in := fingerprintAction{detectionTarget: target, Confirmed: true, Action: "restart", PolicyRevision: fpOverview(t, two).Policy.Revision, PlanLimit: 4, AffectingRunID: row.AffectingRunID, LastRunID: row.LastRunID}
	if err := one.manageFingerprint(in); err != nil {
		t.Fatal(err)
	}
	after := fpOverview(t, two).Targets[0]
	if after.Matches != 1 || after.SinceMS != row.SinceMS || after.NextMS != start.Add(90*time.Minute).UnixMilli() {
		t.Fatal("restart lost unexpired manual evidence or initial delay")
	}
	if sample(5, 1).Avoiding {
		t.Fatal("second manual match failed to recover")
	}
}

func TestFingerprintEffectiveVerdictMySQL(t *testing.T) {
	var calls atomic.Int32
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		n := calls.Add(1)
		result := syntheticFingerprint(n != 3 && n != 4)
		if n == 2 {
			a, b := .6, .4
			result.Ranking[0].Probability, result.Ranking[1].Probability = &a, &b
		}
		return result, nil
	})
	fpToggle(t, one, true)
	sample := fingerprintManualSampler(t, one, two, db, target)
	check := func(want string, evidenceID int64) {
		t.Helper()
		if err := one.transaction(func(ctx context.Context, tx *sql.Tx) error {
			channels, err := one.routeCandidates(ctx, tx, target.Model, []int64{target.GroupID}, nil)
			if err == nil && (len(channels) != 1 || channels[0].FingerprintStatus != want || channels[0].FingerprintLastRunID != evidenceID) {
				t.Errorf("expected effective status %s", want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	row := sample(1, 2)
	if row.LastVerdict != "uncertain" {
		t.Fatal("last result was rewritten")
	}
	check("匹配", row.LastRunID-1)
	row = sample(2, 3)
	if !row.Avoiding || row.Matches != 1 {
		t.Fatal("missing partial recovery")
	}
	if err := two.manageFingerprint(fingerprintAction{detectionTarget: target, Confirmed: true, Action: "release", Reason: "verified", LastRunID: row.LastRunID, AffectingRunID: row.AffectingRunID}); err != nil {
		t.Fatal(err)
	}
	check("已人工解除", row.LastRunID)
}

func TestFingerprintSystemPauseHistoryMySQL(t *testing.T) {
	one, two, target, _ := startFingerprintMismatchFixture(t, 2)
	row := fpOverview(t, one).Targets[0]
	setPelicanTestRoutes(t, one)
	setPelicanTestRoutes(t, two)
	setPelicanTestRoutes(t, two, target)
	fpToggle(t, two, false)
	fpToggle(t, one, true)
	history, err := two.fingerprintHistory(fingerprintHistoryQuery{GroupID: target.GroupID})
	if err != nil || len(history.Runs) != 2 || len(history.Runs[0].Actions) != 4 {
		t.Fatalf("missing system holds: %v", err)
	}
	for i, reason := range []string{"route_removed", "route_restored", "disabled", "enabled"} {
		a := history.Runs[0].Actions[i]
		if a.Action != "system" || a.Reason != reason || a.CreatedAt.IsZero() || a.After == nil || a.After.PlanID != row.PlanID || a.After.PlanUsed != row.PlanUsed || a.After.NextMS != row.NextMS || a.After.Paused {
			t.Fatalf("wrong system transition: %s", reason)
		}
	}
}
