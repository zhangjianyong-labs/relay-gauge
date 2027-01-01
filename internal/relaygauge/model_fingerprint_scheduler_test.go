package relaygauge

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

func testFingerprintPackage() fingerprintPackage {
	return fingerprintPackage{Version: "fixture-v1", Candidates: []string{"one", "two"}}
}

func testFingerprintResult() fingerprintResult {
	input, output, cached := int64(100), int64(30), int64(0)
	return fingerprintResult{
		Questions: []fingerprintQuestion{
			{Sent: true, Completed: true, Parsed: 296, ReturnedModel: "gpt-5-mini", InputTokens: &input, OutputTokens: &output, CachedTokens: &cached},
			{Sent: true, Completed: true, Parsed: 310, InputTokens: &input, OutputTokens: &output, CachedTokens: &cached},
			{Sent: true, Completed: true, Parsed: 327, InputTokens: &input, OutputTokens: &output, CachedTokens: &cached},
		},
		Ranking: []fingerprintCandidate{{ID: "two", Score: 4}, {ID: "one", Score: 2}},
	}
}

func TestGenerationFingerprintBatchAdmissionMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	models := []string{"gpt-5", "openai/GPT-5-mini"}
	input := StationInput{Name: "batch", BaseURL: "https://batch.example.test"}
	for i := range 50 {
		input.Groups = append(input.Groups, GroupInput{Name: fmt.Sprintf("group-%d", i), Model: models[0], Models: models, APIKey: "fixture"})
	}
	saved, err := owner.saveStation(input)
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	in := fingerprintBatchInput{SubmissionID: "fe5a5aa6-9047-4b22-9c30-c340d5710020", Rounds: 3, Confirmed: true}
	for _, group := range station.Groups {
		for _, model := range models {
			in.Targets = append(in.Targets, fingerprintSelection{StationID: station.ID, GroupID: group.ID, Model: model})
		}
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE model_fingerprint_policy SET enabled=1,cycle=7 WHERE id=1`); err != nil {
		t.Fatal(err)
	}

	if _, err := db.ExecContext(t.Context(), `REPLACE INTO official_model_prices(model,data)
		VALUES ('gpt-5-mini','{"model":"gpt-5-mini","version":"fixture-price","active":{"input":"3"}}')`); err != nil {
		t.Fatal(err)
	}
	const generationURL = "https://generation.example.test"
	if _, err := db.ExecContext(t.Context(), `INSERT INTO station_generation_settings(station_id,base_url) VALUES (?,?)`, station.ID, generationURL); err != nil {
		t.Fatal(err)
	}
	proxyID := strings.Repeat("a", 64)
	if _, err := db.ExecContext(t.Context(), `INSERT INTO proxy_nodes(id,node_id,source_type,name,type,server,port,proxy_url)
		VALUES (?,?,'external','fixture-route','http-external','127.0.0.1',8080,'http://127.0.0.1:8080')`, proxyID, owner.nodeID); err != nil {
		t.Fatal(err)
	}
	if err := owner.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := owner.configureEgress(egressInput{StationID: station.ID, Mode: "fixed", ProxyID: proxyID}); err != nil {
		t.Fatal(err)
	}

	// Hold dispatch on the real owner and meter only admission, not workers or fixture writes.
	owner.queueMu.Lock()
	defer owner.queueMu.Unlock()
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	work, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer work.Close()
	guardCtx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	guard := &databaseGuard{ctx: guardCtx, stop: stop, ordinary: make(chan struct{}, 1)}
	var ordinary, business int
	guard.waitObserver = func(kind string, _ time.Duration) {
		if kind == "main" && len(guard.ordinary) == 1 {
			ordinary++
		}
		if kind == "work" {
			business++
		}
	}
	s := &store{ctx: owner.ctx, target: owner.target, db: pool, conn: work, guard: guard, cipher: owner.cipher,
		nodeID: owner.nodeID, instanceID: owner.instanceID,
		fingerprintPending: make(map[int64]fingerprintTask), schedulerWake: make(chan struct{}, 1),
		fingerprintPackage: fingerprintPackage{Version: "fixture", Candidates: models[:1], Calibrated: true},
		fingerprintRunner:  func(context.Context, fingerprintTask) (fingerprintResult, error) { return testFingerprintResult(), nil }}
	if err := s.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	// A peer change is not part of the accepting node's published policy yet.
	if _, err := db.ExecContext(t.Context(), `UPDATE model_fingerprint_policy SET enabled=0,cycle=8 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	// Reject a changed database identity before publishing the batch.
	original := s.target.DatabaseID
	s.target.DatabaseID = "wrong"
	if failed, err := s.startFingerprintBatch(in); err == nil || len(failed.RunIDs) != 0 || len(s.fingerprintPending) != 0 || len(s.schedulerWake) != 0 {
		t.Fatal("wrong database identity published a batch")
	}
	var residual int
	if err := db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM model_fingerprint_runs) +
		(SELECT COUNT(*) FROM model_fingerprint_evidence) + (SELECT COUNT(*) FROM model_fingerprint_batch_runs)`).Scan(&residual); err != nil || residual != 0 {
		t.Fatal("identity rejection must roll back every round, evidence and batch row")
	}
	if guard.ctx.Err() == nil {
		t.Fatal("identity rejection did not stop the guard")
	}
	guard.ctx, guard.stop = context.WithCancelCause(t.Context())
	defer guard.stop(nil)
	s.target.DatabaseID = original
	ordinary, business = 0, 0
	config.meter.Drain()
	batch, err := s.startFingerprintBatch(in)
	cost := config.meter.Drain().Total
	if err != nil || len(batch.RunIDs) != 300 || len(s.fingerprintPending) != 300 || len(s.schedulerWake) != 1 {
		t.Fatalf("batch admission: runs=%d pending=%d error=%T", len(batch.RunIDs), len(s.fingerprintPending), err)
	}
	t.Logf("100 targets x 3 rounds: SQL=%d turns=%d", cost.SQL, cost.Turns)
	if cost.SQL == 0 || cost.SQL > 20 || ordinary != 1 || business != 0 || len(guard.ordinary) != 0 {
		t.Errorf("SQL=%d ordinary=%d business=%d, want bounded SQL on one ordinary connection", cost.SQL, ordinary, business)
	}
	for i, id := range batch.RunIDs {
		task := s.fingerprintPending[id]
		want := in.Targets[i/3]
		if task.ID != id || task.GroupID != want.GroupID || task.Model != want.Model || task.APIKey != "fixture" || task.Total != fingerprintTotalTimeout {
			t.Fatalf("wrong pending snapshot at index %d", i)
		}
		if task.BaseURL != generationURL || !task.Relay || task.Route.id != proxyID || task.Route.node == nil || task.Route.name != "fixture-route" {
			t.Fatalf("wrong generation or egress snapshot at index %d", i)
		}
		if want.Model == models[1] && (task.Price.Version != "fixture-price" || task.Price.Rate == nil || task.Price.Rate.Input != "3") {
			t.Fatalf("lost normalized price at index %d", i)
		}
	}
	// Dispatch, authorization and live status must not borrow a connection.
	task := s.fingerprintPending[batch.RunIDs[0]]
	task.ctx = t.Context()
	now := time.Now()
	task.live.StartedAt = &now
	task.live.Status = "running"
	s.fingerprintPending[task.ID] = task
	if err := s.authorizeFingerprintSend(t.Context(), task, 1); err != nil {
		t.Fatal(err)
	}
	if err := s.authorizeFingerprintSend(t.Context(), task, 2); err == nil {
		t.Fatal("accepted the next question before the previous one completed")
	}
	s.localDetections()
	if during := config.meter.Drain().Total; during.SQL != 0 || during.Turns != 0 {
		t.Fatalf("authorization and progress used SQL=%d turns=%d", during.SQL, during.Turns)
	}
	var evidence int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM model_fingerprint_runs r
		JOIN model_fingerprint_evidence e ON e.run_id=r.id JOIN station_group_secrets k ON k.group_id=r.group_id
		WHERE e.cycle=7 AND NOT e.automatic AND NOT e.ordinary AND e.identity_hash=
		IF(r.model='gpt-5',SHA2(CONCAT('fixture',CHAR(0),r.base_url,CHAR(0),k.ciphertext),256),'')`).Scan(&evidence); err != nil || evidence != 300 {
		t.Fatalf("matching evidence=%d, error=%T", evidence, err)
	}
	replay, err := peer.startFingerprintBatch(in)
	if err != nil || !slices.Equal(batch.RunIDs, replay.RunIDs) {
		t.Fatal("cross-node replay lost target or round order")
	}
}

func TestGenerationModelFingerprintSchedulingSharedMySQL(t *testing.T) {
	t.Setenv("RELAYGAUGE_FINGERPRINT_CONCURRENCY", "1")
	first, second, db := testNodePair(t)
	saved, err := first.saveStation(StationInput{Name: "指纹测试站", BaseURL: "https://fingerprint.workbench.test", Groups: []GroupInput{
		{Name: "第一组", Model: "gpt-5-mini", APIKey: "fixture-key"},
		{Name: "第二组", Model: "gpt-5-mini", APIKey: "fixture-key"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	workID := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "generated-route")
	otherWorkID := insertReviewableWork(t, db, station.ID, station.Groups[1].ID, "generated-route")
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	first.fingerprintPackage = testFingerprintPackage()
	second.fingerprintPackage = testFingerprintPackage()

	started := make(chan int64, 2)
	release := make(chan struct{})
	var active, peak int
	var activeMu sync.Mutex
	runner := func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		activeMu.Lock()
		active++
		peak = max(peak, active)
		activeMu.Unlock()
		started <- task.ID
		select {
		case <-release:
		case <-ctx.Done():
		}
		activeMu.Lock()
		active--
		activeMu.Unlock()
		return testFingerprintResult(), nil
	}
	first.fingerprintRunner = runner
	second.fingerprintRunner = runner

	const submissionID = "fe5a5aa6-9047-4b22-9c30-c340d5710001"
	type result struct {
		id  int64
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	var submitters sync.WaitGroup
	for _, owner := range []*store{first, second} {
		submitters.Go(func() {
			<-start
			id, err := owner.startFingerprintRun(workID, submissionID)
			results <- result{id: id, err: err}
		})
	}
	close(start)
	submitters.Wait()
	close(results)
	var runID int64
	for submitted := range results {
		if submitted.err != nil {
			t.Fatal(submitted.err)
		}
		if runID == 0 {
			runID = submitted.id
		} else if submitted.id != runID {
			t.Fatalf("duplicate submission created runs %d and %d", runID, submitted.id)
		}
	}
	if runID <= 0 {
		t.Fatalf("run ID = %d", runID)
	}
	select {
	case got := <-started:
		if got != runID {
			t.Fatalf("started run %d, want %d", got, runID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fingerprint run did not start on its accepting instance")
	}

	owner := first
	if len(first.localDetections()["fingerprints"].([]fingerprintRunView)) == 0 {
		owner = second
	}
	if _, err := owner.startFingerprintRun(workID, "fe5a5aa6-9047-4b22-9c30-c340d5710002"); err != errGroupRunActive {
		t.Fatalf("same-group resubmission error = %v, want %v", err, errGroupRunActive)
	}
	if _, err := owner.startGroupRuns([]RunTarget{{StationID: station.ID, GroupID: station.Groups[0].ID}}); err != errGroupRunActive {
		t.Fatalf("manual generation conflict = %v, want %v", err, errGroupRunActive)
	}

	expiring, err := owner.startFingerprintRun(otherWorkID, "fe5a5aa6-9047-4b22-9c30-c340d5710005")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := owner.startGroupRuns([]RunTarget{{StationID: station.ID, GroupID: station.Groups[1].ID}}); err != errGroupRunActive {
		t.Fatalf("queued fingerprint did not block manual submission: %v", err)
	}
	owner.queueMu.Lock()
	queued := owner.fingerprintPending[expiring]
	queued.live.CreatedAt = time.Now().Add(-6 * time.Minute)
	owner.fingerprintPending[expiring] = queued
	owner.queueMu.Unlock()
	owner.wakeScheduler()
	waitFingerprintStatus(t, db, expiring, "error")
	secondID, err := owner.startFingerprintRun(otherWorkID, "fe5a5aa6-9047-4b22-9c30-c340d5710003")
	if err != nil {
		t.Fatal(err)
	}
	// Force a scheduling pass while the first runner is blocked.
	owner.fingerprintTick()
	live := owner.localDetections()["fingerprints"].([]fingerprintRunView)
	if len(live) != 2 || live[0].ID != runID || live[0].Status != "running" ||
		live[1].ID != secondID || live[1].Status != "queued" {
		t.Fatal("local fingerprint limit failed to hold the second run in queue")
	}

	release <- struct{}{}
	select {
	case got := <-started:
		if got != secondID {
			t.Fatalf("started queued run %d, want %d", got, secondID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second fingerprint run did not start after the first finished")
	}
	release <- struct{}{}
	waitFingerprintStatus(t, db, runID, "success")
	waitFingerprintStatus(t, db, secondID, "success")
	activeMu.Lock()
	gotPeak := peak
	activeMu.Unlock()
	if gotPeak != 1 {
		t.Fatalf("peak fingerprint executions = %d, want 1", gotPeak)
	}

	newRunID, err := owner.startFingerprintRun(workID, "fe5a5aa6-9047-4b22-9c30-c340d5710004")
	if err != nil {
		t.Fatal(err)
	}
	if newRunID <= secondID {
		t.Fatalf("explicit retry reused history: got run %d after %d", newRunID, secondID)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("explicit retry did not start")
	}
	release <- struct{}{}
	waitFingerprintStatus(t, db, newRunID, "success")
}

func TestGenerationModelFingerprintCancellationSharedMySQL(t *testing.T) {
	t.Setenv("RELAYGAUGE_FINGERPRINT_CONCURRENCY", "1")
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "指纹取消测试站", BaseURL: "https://fingerprint-cancel.workbench.test", Groups: []GroupInput{
		{Name: "运行组", Model: "gpt-5-mini", APIKey: "fixture-key"},
		{Name: "排队组", Model: "gpt-5-mini", APIKey: "fixture-key"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	runningWork := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "generated-route")
	queuedWork := insertReviewableWork(t, db, station.ID, station.Groups[1].ID, "generated-route")
	owner.fingerprintPackage = testFingerprintPackage()
	peer.fingerprintPackage = testFingerprintPackage()
	started := make(chan int64, 1)
	runner := func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- task.ID
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	}
	owner.fingerprintRunner = runner
	peer.fingerprintRunner = runner

	runningID, err := owner.startFingerprintRun(runningWork, "fe5a5aa6-9047-4b22-9c30-c340d5710010")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-started:
		if got != runningID {
			t.Fatalf("started run %d, want %d", got, runningID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("fingerprint run did not start")
	}
	queuedID, err := owner.startFingerprintRun(queuedWork, "fe5a5aa6-9047-4b22-9c30-c340d5710011")
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.cancelFingerprintRun(queuedWork, queuedID); err != sql.ErrNoRows {
		t.Fatal("peer could cancel an unstarted run")
	}
	if err := owner.cancelFingerprintRun(queuedWork, queuedID); err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, queuedID, "error")
	if err := peer.cancelFingerprintRun(runningWork, runningID); err != sql.ErrNoRows {
		t.Fatal("peer cancellation accepted")
	}
	if err := owner.cancelFingerprintRun(runningWork, runningID); err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, runningID, "error")
	for _, workID := range []int64{runningWork, queuedWork} {
		runs, err := peer.fingerprintRunsForWork(workID)
		if err != nil || len(runs) != 1 || runs[0].Status != "cancelled" {
			t.Fatalf("fingerprint cancellation view for work %d = %+v, %v", workID, runs, err)
		}
	}
}

func TestGenerationModelFingerprintStoppedInstanceIsNotReplayedMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "指纹中断测试站", BaseURL: "https://fingerprint-stop.workbench.test", Groups: []GroupInput{
		{Name: "中断组", Model: "gpt-5-mini", APIKey: "fixture-key"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	workID := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "generated-route")
	owner.fingerprintPackage = testFingerprintPackage()
	peer.fingerprintPackage = testFingerprintPackage()
	started := make(chan int64, 1)
	var calls atomic.Int64
	runner := func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		calls.Add(1)
		started <- task.ID
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	}
	owner.fingerprintRunner = runner
	peer.fingerprintRunner = runner
	runID, err := owner.startFingerprintRun(workID, "fe5a5aa6-9047-4b22-9c30-c340d5710012")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fingerprint run did not start")
	}
	if err := peer.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	peerWork := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "generated-route")
	peerRelease := make(chan struct{})
	peer.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- task.ID
		select {
		case <-peerRelease:
			return testFingerprintResult(), nil
		case <-ctx.Done():
			return fingerprintResult{}, ctx.Err()
		}
	}
	other, err := peer.startFingerprintRun(peerWork, "fe5a5aa6-9047-4b22-9c30-c340d5710013")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case id := <-started:
		if id != other {
			t.Fatal("wrong peer run")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("peer run did not start independently")
	}
	owner.close()
	waitFingerprintStatus(t, db, runID, "error")
	var message string
	if err := db.QueryRowContext(t.Context(), `SELECT error FROM model_fingerprint_runs WHERE id=? AND finished_at IS NOT NULL`, runID).Scan(&message); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message, "是否已发出未知") || !strings.Contains(message, "不会重放") {
		t.Fatalf("interrupted run reason = %q", message)
	}
	close(peerRelease)
	waitFingerprintStatus(t, db, other, "success")
	_, result := fingerprintHistoryAt(t, peer, workID, "error")
	if !result.SendUnknown || result.EstimateUSD != nil {
		t.Fatal("shutdown reported a known total for an unresolved sample")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("run was replayed after accepting instance stopped: %d executions", got)
	}
}

func TestGenerationFingerprintIndependentSlotsMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		started <- struct{}{}
		select {
		case <-release:
		case <-request.Context().Done():
		}
		writer.WriteHeader(http.StatusBadRequest)
	}))
	defer upstream.Close()
	defer close(release)
	var targets []RunTarget
	var works []int64
	for index := range workerCount + 2 {
		saved, err := owner.saveStation(StationInput{Name: fmt.Sprintf("slots-%d", index), BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
		if err != nil {
			t.Fatal(err)
		}
		station := saved.(stationView)
		targets = append(targets, RunTarget{StationID: station.ID, GroupID: station.Groups[0].ID})
		works = append(works, insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct"))
	}
	peer.fingerprintPackage = testFingerprintPackage()
	peer.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		return testFingerprintResult(), nil
	}
	if _, err := owner.startGroupRuns(targets[:workerCount]); err != nil {
		t.Fatal(err)
	}
	for range workerCount {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("manual slots did not fill")
		}
	}
	const submission = "fe5a5aa6-9047-4b22-9c30-c340d5710006"
	owner.fingerprintPackage, owner.fingerprintRunner = peer.fingerprintPackage, peer.fingerprintRunner
	if _, err := owner.startFingerprintRun(works[0], submission); err != errGroupRunActive {
		t.Fatalf("same group occupied: %v", err)
	}
	if _, err := owner.startGroupRuns(targets[workerCount : workerCount+1]); err != nil {
		t.Fatal(err)
	}
	if _, err := owner.startFingerprintRun(works[workerCount], submission); err != errGroupRunActive {
		t.Fatalf("queued group occupied: %v", err)
	}
	id, err := owner.startFingerprintRun(works[workerCount+1], submission)
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, id, "success")
	if len(started) != 0 {
		t.Fatal("extra pelican started")
	}
}

func insertReviewableWork(t *testing.T, db *sql.DB, stationID, groupID int64, egress string) int64 {
	t.Helper()
	result, err := db.ExecContext(t.Context(), `INSERT INTO runs (station_id,station_name,base_url,model,created_at,status,html)
		VALUES (?, '指纹测试站', 'https://fingerprint.workbench.test', 'gpt-5-mini', ?, 'success', '<html><svg></svg></html>')`,
		stationID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
	workID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO run_groups(run_id,group_id,group_name,multiplier) VALUES (?,?,?,1)`,
		workID, groupID, fmt.Sprintf("group-%d", groupID)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO run_request_details(run_id,node_name,egress_mode,proxy_name) VALUES (?,'source-node',?, '')`,
		workID, egress); err != nil {
		t.Fatal(err)
	}
	return workID
}

func waitFingerprintStatus(t *testing.T, db *sql.DB, runID int64, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := db.QueryRowContext(t.Context(), "SELECT status FROM model_fingerprint_runs WHERE id=?", runID).Scan(&status); err == nil && status == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	var status string
	err := db.QueryRowContext(t.Context(), "SELECT status FROM model_fingerprint_runs WHERE id=?", runID).Scan(&status)
	t.Fatalf("model fingerprint run %d status = %q, %v; want %q", runID, status, err, want)
}
