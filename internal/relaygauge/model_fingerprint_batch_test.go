package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

func TestGenerationFingerprintManualBatchHTTPMySQL(t *testing.T) {
	db := newTestDatabase(t)
	upstream := &fingerprintUpstream{steps: make(chan fingerprintReply, 18)}
	server := httptest.NewServer(upstream.serve(t))
	t.Cleanup(server.Close)
	key := bytes.Repeat([]byte{72}, 32)
	setup, err := startTestStore(t, db, enrollTestDatabase(t, db, key), key)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := setup.saveStation(StationInput{Name: "synthetic", BaseURL: server.URL, Groups: []GroupInput{
		{Name: "first", Model: "gpt-5-mini", Models: []string{"gpt-5-mini"}, APIKey: "fixture-key"},
		{Name: "second", Model: "gpt-5-mini", APIKey: "fixture-key"},
		{Name: "inactive", Model: "gpt-5-mini", APIKey: "fixture-key"},
	}})
	setup.close()
	singleFingerprintSlot(t, db)
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	if _, err := db.ExecContext(t.Context(), `UPDATE station_groups SET active=0 WHERE id=?`, station.Groups[2].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE official_price_sync_runs SET next_at=UTC_TIMESTAMP(6)+INTERVAL 1 DAY WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	entry := startFingerprintEntry(t, writePreflightTestConfig(t, preflightTestTarget(t, db), hex.EncodeToString(key)), server.URL)
	var groups []fingerprintGroup
	entry.api(t, "/api/model-fingerprint/targets", nil, 200, &groups)
	if len(groups) != 2 || len(groups[0].Models) != 1 || len(groups[1].Models) != 0 {
		t.Fatal("unexpected independent targets")
	}
	const path = "/api/model-fingerprint/batches"
	target := func(i int) fingerprintSelection {
		return fingerprintSelection{StationID: station.ID, GroupID: station.Groups[i].ID, Model: "gpt-5-mini"}
	}
	in := fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe00001", Rounds: 1, Targets: []fingerprintSelection{target(2)}}
	entry.api(t, path, in, 400, nil)
	in.Targets = []fingerprintSelection{target(0), target(1), target(0)}
	in.Rounds = 3
	in.Confirmed = true
	entry.api(t, path, in, 400, nil) // Outside the catalogue requires an explicit choice.
	in.Targets[1].OutsideCatalog = true
	in.Confirmed = false
	entry.api(t, path, in, 400, nil)
	var page fingerprintHistoryPage
	entry.api(t, "/api/model-fingerprint/history", nil, 200, &page)
	if len(page.Runs) != 0 || upstream.calls.Load() != 0 {
		t.Fatal("rejected submission partially enqueued or sampled")
	}
	for range 6 {
		for i, count := range []int{296, 311, 327} {
			upstream.steps <- fingerprintReply{question: i + 1, count: count, model: "gpt-5-mini"}
		}
	}
	in.Confirmed = true
	var accepted, retry fingerprintBatch
	entry.api(t, path, in, 202, &accepted)
	entry.api(t, path, in, 202, &retry)
	if len(accepted.RunIDs) != 6 || !reflect.DeepEqual(accepted, retry) {
		t.Fatal("expected six independent rounds with idempotent replay")
	}
	in.Rounds = 2
	entry.api(t, path, in, 400, nil)
	until := time.Now().Add(75 * time.Second)
	for {
		entry.api(t, "/api/model-fingerprint/history?batch_id="+accepted.BatchID, nil, 200, &page)
		if len(page.Runs) != 6 {
			t.Fatal("refresh lost batch progress")
		}
		if page.Runs[0].Status == "success" || page.Runs[0].Status == "error" {
			break
		}
		if time.Now().After(until) {
			t.Fatal("manual batch did not finish")
		}
		time.Sleep(150 * time.Millisecond)
	}
	for i, run := range page.Runs {
		var result fingerprintResult
		if run.Status != "success" || run.WorkID != 0 || run.Source != "batch" || run.Round != 3-i%3 || run.BatchID != accepted.BatchID || json.Unmarshal(run.Result, &result) != nil || len(result.Ranking) != 89 || len(result.Questions) != 3 {
			t.Fatalf("wrong standalone result %d: %s", i, run.Status)
		}
	}
	var works int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM runs`).Scan(&works); err != nil || works != 0 || upstream.calls.Load() != 18 {
		t.Fatal("independent detection created works or used wrong request count")
	}
}

func TestGenerationFingerprintBatchCancelAndHistoryMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "synthetic", BaseURL: "https://example.test", Groups: []GroupInput{{Name: "first", Model: "gpt-5-mini", Models: []string{"gpt-5-mini", "gpt-5"}, APIKey: "fixture-key"}}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	group := station.Groups[0].ID
	const mini = "gpt-5-mini"
	owner.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{mini, "gpt-6"}}
	var calls atomic.Int32
	started := make(chan struct{})
	owner.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		switch calls.Add(1) {
		case 1:
			close(started)
			<-ctx.Done()
			return fingerprintResult{}, ctx.Err()
		case 2:
			return fingerprintResult{}, errors.New("synthetic failure")
		}
		result := testFingerprintResult()
		result.Questions[0].CachedTokens = nil // Missing usage must not be priced as zero.
		result.Ranking[0].ID = mini
		result.Ranking[1].ID = "gpt-6"
		return result, nil
	}
	makeTarget := func(model string, outside bool) fingerprintSelection {
		return fingerprintSelection{StationID: station.ID, GroupID: group, Model: model, OutsideCatalog: outside}
	}
	in := fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe00002", Rounds: 2, Confirmed: true, Targets: []fingerprintSelection{makeTarget(mini, false), makeTarget("gpt-5", false)}}
	batch, err := owner.startFingerprintBatch(in)
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintRequest(t, started)
	if b, err := peer.startFingerprintBatch(in); err != nil || !reflect.DeepEqual(b, batch) {
		t.Fatal("cross-node replay")
	}
	if _, err := owner.startFingerprintRun(1, batch.BatchID); err == nil {
		t.Fatal("batch ID reused as work ID")
	}
	in.SubmissionID = "ad00ff18-ec46-49ee-b9e2-5b6cbbe00003"
	if _, err := owner.startFingerprintBatch(in); !errors.Is(err, errGroupRunActive) {
		t.Fatal("busy combination must not be resubmitted")
	}
	if err := peer.cancelFingerprintBatch(fingerprintCancelBatch{BatchID: batch.BatchID}); err != sql.ErrNoRows {
		t.Fatal("remote cancellation accepted")
	}
	if err := owner.cancelFingerprintBatch(fingerprintCancelBatch{BatchID: batch.BatchID, GroupID: group, Model: mini}); err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[3], "success")
	page, err := peer.fingerprintHistory(fingerprintHistoryQuery{BatchID: batch.BatchID})
	if err != nil || len(page.Runs) != 4 {
		t.Fatal("batch history lost")
	}
	for index, status := range []string{"success", "error", "cancelled", "cancelled"} {
		if page.Runs[index].Status != status {
			t.Fatalf("run %d: expected %s", index, status)
		}
	}
	var queued fingerprintDecision
	if page.Runs[2].StartedAt != nil || json.Unmarshal(page.Runs[2].Decision, &queued) != nil || queued.Verdict != "ignored" || queued.Reason == "" || queued.ConfidencePercent == 0 {
		t.Fatal("unstarted cancelled round lost rejection reason or registered threshold")
	}
	view := fpOverview(t, peer)
	if len(view.Targets) != 2 || view.Policy.Enabled || view.Used != 0 {
		t.Fatal("manual history not visible on switch-off without routes")
	}
	for _, row := range view.Targets {
		if row.LastRunID <= 0 || row.LastVerdict != "ignored" || row.LastStatus == "" || row.EffectiveVerdict != "" {
			t.Fatal("switch-off projection changed evidence or omitted last round")
		}
	}
	if calls.Load() != 3 {
		t.Fatal("cancellation did not stop remaining rounds")
	}
	in.Rounds = 1
	in.Targets = []fingerprintSelection{makeTarget(mini, false), makeTarget("gpt-5", false), makeTarget("gpt-6", true), makeTarget("gpt-7", true)}
	batch, err = owner.startFingerprintBatch(in)
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[3], "success")
	page, err = owner.fingerprintHistory(fingerprintHistoryQuery{BatchID: batch.BatchID})
	if err != nil || len(page.Runs) != 4 {
		t.Fatal("missing four catalogue/library combinations")
	}
	for i, run := range page.Runs {
		var result fingerprintResult
		if json.Unmarshal(run.Result, &result) != nil || result.EstimateUSD != nil || (result.RequestedMatch == "exact") != (i%2 == 1) {
			t.Fatalf("wrong membership or unknown cost for %s", run.Model)
		}
	}
	work := insertReviewableWork(t, db, station.ID, group, "direct")
	id, err := owner.startFingerprintRun(work, "ad00ff18-ec46-49ee-b9e2-5b6cbbe00004")
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, id, "success")
	if runs, err := peer.fingerprintRunsForWork(work); err != nil || len(runs) != 1 || runs[0].Source != "work" || !runs[0].WorkAvailable {
		t.Fatal("work includes unrelated history")
	}
	if _, err := db.ExecContext(t.Context(), `DELETE FROM runs WHERE id=?`, work); err != nil {
		t.Fatal(err)
	}
	q := fingerprintHistoryQuery{GroupID: group, Model: mini}
	page, err = peer.fingerprintHistory(q)
	if err != nil || len(page.Runs) != 4 || page.Runs[0].ID != id || page.Runs[0].WorkAvailable {
		t.Fatal("deleting a work changed combination history")
	}
	q.BeforeID = id
	if page, err = peer.fingerprintHistory(q); err != nil || len(page.Runs) != 3 {
		t.Fatal("wrong history cursor")
	}
}

func TestFingerprintBatchValidation(t *testing.T) {
	for _, rounds := range []int{0, 2, 3, 4} {
		in := fingerprintBatchInput{SubmissionID: fmt.Sprintf("ad00ff18-ec46-49ee-b9e2-%012d", rounds), Targets: []fingerprintSelection{{StationID: 1, GroupID: 1, Model: "gpt-5"}}, Rounds: rounds}
		if in.normalize() == nil {
			t.Fatal("invalid round count or no confirmation")
		}
	}
}

func TestGenerationFingerprintWholeBatchCancelAndRotatedKeyMySQL(t *testing.T) {
	owner, peer, db := testNodePair(t)
	saved, err := owner.saveStation(StationInput{Name: "synthetic", BaseURL: "https://example.test", Groups: []GroupInput{{Name: "first", Model: "gpt-5-mini", Models: []string{"gpt-5-mini", "gpt-5"}, APIKey: "fixture-key"}}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	group := station.Groups[0].ID
	owner.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{"gpt-5-mini", "gpt-5"}}
	started := make(chan struct{})
	var attempts, authorized atomic.Int32
	owner.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		attempts.Add(1)
		if err := task.authorize(ctx, 1); err != nil {
			return fingerprintResult{}, err
		}
		authorized.Add(1)
		if task.Model == "gpt-5-mini" && authorized.Load() == 1 {
			close(started)
			<-ctx.Done()
			return fingerprintResult{}, ctx.Err()
		}
		return fingerprintResult{}, errors.New("unexpected authorization")
	}
	in := fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe00005", Rounds: 3, Confirmed: true, Targets: []fingerprintSelection{{StationID: station.ID, GroupID: group, Model: "gpt-5-mini"}}}
	first, err := owner.startFingerprintBatch(in)
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintRequest(t, started)
	in.SubmissionID = "ad00ff18-ec46-49ee-b9e2-5b6cbbe00006"
	in.Targets[0].Model = "gpt-5"
	in.Rounds = 1
	other, err := owner.startFingerprintBatch(in)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := owner.encryptGroupKey(group, "rotated-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(t.Context(), `UPDATE station_group_secrets SET ciphertext=? WHERE group_id=?`, sealed, group); err != nil {
		t.Fatal(err)
	}
	if err := owner.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := owner.cancelFingerprintBatch(fingerprintCancelBatch{BatchID: first.BatchID}); err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, other.RunIDs[0], "error")
	page, err := peer.fingerprintHistory(fingerprintHistoryQuery{GroupID: group})
	if err != nil || len(page.Runs) != 4 || attempts.Load() != 1 || authorized.Load() != 1 {
		t.Fatal("wrong number of attempted or authorized rounds")
	}
	for i, status := range []string{"error", "cancelled", "cancelled", "cancelled"} {
		if page.Runs[i].Status != status {
			t.Fatalf("round %d: want %s, got %s", i, status, page.Runs[i].Status)
		}
	}
}

func TestFingerprintHistoryTimeZoneMySQL(t *testing.T) {
	for _, zone := range []string{"+00:00", "+08:00"} {
		t.Run(zone, func(t *testing.T) {
			db := newTestDatabaseInZone(t, zone)
			key := bytes.Repeat([]byte{72}, 32)
			s, err := startTestStore(t, db, enrollTestDatabase(t, db, key), key)
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			created := time.Date(2026, 1, 1, 15, 59, 59, 123000000, time.UTC)
			if _, err := db.Exec(`INSERT INTO model_fingerprint_runs
				(submission_id,station_id,group_id,model,initiator,accepted_instance,base_url,source_egress_json,sampling_egress_json,
				parameters_json,price_json,question_set_sha256,package_version,queue_timeout_ms,total_timeout_ms,idle_timeout_ms,
				status,created_at,started_at,finished_at)
				VALUES (UUID(),1,2,'gpt-5-mini','manual','fixture','','{}','{}','{}','{}','','fixture',1,1,1,
				'error',FROM_UNIXTIME(?/1000),created_at + INTERVAL 1 SECOND,created_at + INTERVAL 2 SECOND)`, created.UnixMilli()); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT INTO model_fingerprint_actions(affecting_run_id,last_run_id,action,reason,snapshot,created_at)
				SELECT id,id,'pause','',JSON_OBJECT(),finished_at + INTERVAL 1 SECOND FROM model_fingerprint_runs`); err != nil {
				t.Fatal(err)
			}
			for _, summary := range []bool{true, false} {
				page, err := s.fingerprintHistory(fingerprintHistoryQuery{Summary: summary})
				if err != nil || len(page.Runs) != 1 || len(page.Runs[0].Actions) != 1 {
					t.Fatalf("missing history or action: %v", err)
				}
				run := page.Runs[0]
				for i, got := range []*time.Time{&run.CreatedAt, run.StartedAt, run.FinishedAt, &run.Actions[0].CreatedAt} {
					want := created.Add(time.Duration(i) * time.Second)
					if got == nil || !got.Equal(want) {
						t.Errorf("summary=%v timestamp %d = %v, want %v", summary, i, got, want)
					}
				}
			}
			view, err := s.fingerprintOverview()
			if err != nil || len(view.Targets) != 1 {
				t.Fatalf("missing overview: %v", err)
			}
			if got := view.Targets[0].LastFinishedAt; got == nil || !got.Equal(created.Add(2*time.Second)) {
				t.Errorf("wrong last finish time: %v", got)
			}
		})
	}
}

func TestFingerprintHistoryReadsMySQL(t *testing.T) {
	owner, db := openRelayTestStore(t)
	// Only meter reads on dedicated test sessions, not background schedulers.
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	reader := &store{ctx: owner.ctx, db: pool, target: owner.target, cipher: owner.cipher,
		instanceID: owner.instanceID, leaseConnectionID: owner.leaseConnectionID}
	h := benchmarkHandler{store: reader, workspace: reader}
	read := func(query string, status int, out any, wantSQL int64) {
		t.Helper()
		w := httptest.NewRecorder()
		config.meter.Drain()
		h.getFingerprintWorkspace(w, httptest.NewRequest("GET", "/api/model-fingerprint/history?"+query, nil))
		var reads int64
		for _, row := range config.meter.Drain().Rows {
			if row.Business == "fingerprint" && row.Kind == "read" {
				reads += row.SQL
			}
		}
		if reads != wantSQL {
			t.Fatalf("fingerprint SQL reads = %d, want %d", reads, wantSQL)
		}
		if w.Code != status || out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil {
			t.Fatalf("fingerprint history: HTTP %d, want %d and valid JSON", w.Code, status)
		}
	}
	_, err = db.ExecContext(t.Context(), `INSERT INTO model_fingerprint_runs
	(submission_id,station_id,group_id,model,initiator,accepted_instance,base_url,source_egress_json,sampling_egress_json,parameters_json,price_json,question_set_sha256,package_version,queue_timeout_ms,total_timeout_ms,idle_timeout_ms,status,error,finished_at)
	WITH RECURSIVE seq AS (SELECT 1 n UNION ALL SELECT n+1 FROM seq WHERE n<300)
	SELECT UUID(),1,IF(n=1,1,2),IF(n=300,'gpt-5-MINI','gpt-5-mini'),'batch','fixture','','{}','{}','{}','{}','','fixture',1,1,1,
	CASE n WHEN 299 THEN 'success' WHEN 298 THEN 'queued' ELSE 'error' END,IF(n=1,'模型指纹运行已取消。',NULL),IF(n=298,NULL,CURRENT_TIMESTAMP(3)) FROM seq ORDER BY n`)
	if err != nil {
		t.Fatal(err)
	}
	var latest struct {
		Latest []struct {
			GroupID int64  `json:"group_id"`
			Status  string `json:"status"`
		} `json:"latest"`
	}
	read("view=latest&model=gpt-5-mini", 200, &latest, 1)
	if len(latest.Latest) != 2 || latest.Latest[0].GroupID != 1 || latest.Latest[0].Status != "cancelled" || latest.Latest[1].Status != "success" {
		t.Fatal("latest must include older groups, match exact model spelling and distinguish cancellation")
	}
	read("view=latest", 400, nil, 0)
	read("view=latest&model=gpt-5-mini&before_id=1", 400, nil, 0)
	const batch = "ad00ff18-ec46-49ee-b9e2-5b6cbbe00007"
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO model_fingerprint_batch_runs SELECT id,?,1 FROM model_fingerprint_runs`, batch)
	exec(`UPDATE model_fingerprint_runs SET result_json='{"questions":[{"completed":true}],"estimate_usd":"0.007","candidate_count":4,"calibration":"calibrated","requested_match":"exact","requested_rank":4,
	"ranking":[{"id":"first","rank":1,"probability":0.6},{"id":"other","rank":2,"probability":0.2},{"id":"third","rank":3,"probability":0.116},{"id":"gpt-5-mini","rank":4,"probability":0.084}]}' WHERE status='success'`)
	type summary struct {
		Unchanged bool                 `json:"unchanged"`
		Version   string               `json:"version"`
		IDs       []int64              `json:"ids"`
		Runs      []fingerprintRunView `json:"runs"`
		HasMore   bool                 `json:"has_more"`
	}
	const query = "view=summary&batch_id=" + batch
	var all, unchanged, changed, ordinary summary
	read(query, 200, &all, 3)
	if len(all.IDs) != 300 || len(all.Runs) != 300 || all.HasMore || all.Version == "" {
		t.Fatal("incomplete batch summary")
	}
	run := all.Runs[1]
	var result struct {
		Completed            int
		First                string
		Probability          float64
		Estimate             string   `json:"estimate_usd"`
		RequestedMatch       string   `json:"requested_match"`
		RequestedRank        int      `json:"requested_rank"`
		RequestedProbability *float64 `json:"requested_probability"`
	}
	if json.Unmarshal(run.Result, &result) != nil || result.Completed != 1 || result.First != "first" || result.Probability != 0.6 || result.Estimate != "0.007" || bytes.Contains(run.Result, []byte("other")) || string(run.Parameters) != "null" {
		t.Fatal("summary lost cost or calibrated leader, or included detail")
	}
	if result.RequestedMatch != "exact" || result.RequestedRank != 4 || result.RequestedProbability == nil || *result.RequestedProbability != 0.084 || bytes.Contains(run.Result, []byte("questions")) {
		t.Fatal("summary should distinguish the fourth-ranked requested model from the leader without including questions")
	}
	// The overview must project the same finished summaries, even with a
	// queued run and a newer failure for a differently cased model ID.
	w := httptest.NewRecorder()
	(&benchmarkHandler{store: owner, workspace: owner}).getAuthenticated(w, httptest.NewRequest("GET", "/api/model-fingerprint/policy", nil))
	var overview struct {
		Targets []struct {
			ID     int64           `json:"last_run_id"`
			Result json.RawMessage `json:"last_result"`
		} `json:"targets"`
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &overview) != nil || len(overview.Targets) != 3 {
		t.Fatalf("unexpected fingerprint overview: HTTP %d, %d targets", w.Code, len(overview.Targets))
	}
	// Isolate the projection from BEGIN/COMMIT and the overview's unrelated reads.
	conn, err := pool.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	projected := make(map[detectionTarget]fingerprintManagementTarget)
	err = inTransaction(t.Context(), conn, func(ctx context.Context, tx *sql.Tx) error {
		config.meter.Drain()
		if err := addFingerprintLatest(ctx, tx, projected); err != nil {
			return err
		}
		if got := config.meter.Drain().Total.SQL; got != 1 {
			t.Errorf("latest projection issued %d statements, want one for all targets", got)
		}
		return nil
	})
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []fingerprintRunView{all.Runs[299], all.Runs[0], run} {
		row := projected[detectionTarget{want.StationID, want.GroupID, want.Model}]
		if row.LastRunID != want.ID || !bytes.Equal(row.LastResult, want.Result) {
			t.Errorf("latest projection disagrees with history for %s run #%d", want.Status, want.ID)
		}
		if got := overview.Targets[i]; got.ID != want.ID || !bytes.Equal(got.Result, want.Result) {
			t.Errorf("overview disagrees with history for %s run #%d", want.Status, want.ID)
		}
	}
	read(query+"&known="+all.Version, 200, &unchanged, 1)
	if len(unchanged.Runs) != 0 || !unchanged.Unchanged || unchanged.Version != "" || len(unchanged.IDs) != 0 {
		t.Fatal("unchanged batch returned runs")
	}
	exec(`UPDATE model_fingerprint_runs SET started_at=created_at,result_json='{"estimate_usd":"0.01"}' WHERE id=?`, all.IDs[0])
	read(query+"&known="+all.Version, 200, &changed, 3)
	if len(changed.Runs) != 1 || changed.Runs[0].ID != all.IDs[0] || !bytes.Contains(changed.Runs[0].Result, []byte("0.01")) {
		t.Fatal("late usage must refresh only the affected run")
	}
	exec(`UPDATE model_fingerprint_runs SET result_json='{"estimate_usd":"0.02"}' WHERE id=?`, all.IDs[0])
	var late summary
	read(query+"&known="+changed.Version, 200, &late, 3)
	if len(late.Runs) != 1 || !bytes.Contains(late.Runs[0].Result, []byte("0.02")) {
		t.Fatal("same-length late usage missed")
	}
	exec(`INSERT INTO model_fingerprint_actions(affecting_run_id,last_run_id,action,reason,snapshot) VALUES (?,?,'pause','',JSON_OBJECT())`, run.ID, run.ID)
	var action summary
	read(query+"&known="+late.Version, 200, &action, 3)
	if len(action.Runs) != 1 || action.Runs[0].ID != run.ID || len(action.Runs[0].Actions) != 1 {
		t.Fatal("late action lost on completed run")
	}
	read("view=summary", 200, &ordinary, 3)
	if !ordinary.HasMore || len(ordinary.Runs) != 100 {
		t.Fatal("ordinary summary lost cursor")
	}
	if !bytes.Equal(ordinary.Runs[1].Result, run.Result) {
		t.Fatal("ordinary history and batch summaries disagree")
	}
	var detail fingerprintHistoryPage
	read(fmt.Sprintf("run_id=%d", run.ID), 200, &detail, 2)
	if len(detail.Runs) != 1 || detail.Runs[0].ID != run.ID || !bytes.Contains(detail.Runs[0].Result, []byte("other")) || string(detail.Runs[0].Parameters) != "{}" {
		t.Fatal("exact detail incomplete")
	}

	// A finished round replaces only its queued snapshot, including an actual zero.
	exec(`UPDATE model_fingerprint_runs SET status='success',finished_at=CURRENT_TIMESTAMP(3),result_json='{"candidate_count":2,"calibration":"calibrated","ranking":[{"id":"other","probability":1},{"id":"gpt-5-mini","probability":0}]}' WHERE id=?`, all.IDs[2])
	var finished summary
	read(query+"&known="+action.Version, 200, &finished, 3)
	var zero fingerprintResultSummary
	if len(finished.Runs) != 1 || finished.Runs[0].ID != all.IDs[2] || json.Unmarshal(finished.Runs[0].Result, &zero) != nil || zero.RequestedMatch != "exact" || zero.RequestedRank != 2 || zero.RequestedProbability == nil || *zero.RequestedProbability != 0 {
		t.Fatal("legacy exact ID with zero probability lost in incremental response")
	}

	const ranked = `"candidate_count":2,"calibration":"calibrated","ranking":[{"id":"first","probability":0.916},{"id":"gpt-5-mini","probability":0.084}]`
	const other = `"candidate_count":1,"calibration":"calibrated","ranking":[{"id":"gpt-5-MINI","display_name":"gpt-5-mini","probability":1}]`
	cases := []struct {
		name, fields, match         string
		rank                        int
		probability, leader, reason string
	}{
		{"leader", `"requested_match":"exact","requested_rank":1,"candidate_count":1,"calibration":"calibrated","ranking":[{"id":"gpt-5-mini","probability":1}]`, "exact", 1, "1", "1", ""},
		{"legacy exact", ranked, "exact", 2, "0.084", "0.916", ""},
		{"legacy alias", other, "", 0, "", "1", "insufficient_history"},
		{"outside", other + `,"requested_match":"not_in_reference","requested_rank":-1`, "not_in_reference", -1, "", "1", "not_in_reference"},
		{"wrong rank", ranked + `,"requested_match":"exact","requested_rank":1`, "", 0, "", "0.916", "insufficient_history"},
		{"contradictory", ranked + `,"requested_match":"not_in_reference","requested_rank":-1`, "", 0, "", "0.916", "insufficient_history"},
		{"no calibration", `"candidate_count":1,"calibration":"unavailable","ranking":[{"id":"gpt-5-mini"}]`, "exact", 1, "", "", "uncalibrated"},
		{"partial", `"candidate_count":2,"calibration":"calibrated","ranking":[{"id":"first","probability":1},{"id":"gpt-5-mini"}]`, "exact", 2, "", "", "invalid_distribution"},
		{"bad total", `"candidate_count":2,"calibration":"calibrated","ranking":[{"id":"first","probability":1},{"id":"gpt-5-mini","probability":0.1}]`, "exact", 2, "", "", "invalid_distribution"},
		{"duplicate", `"candidate_count":2,"calibration":"calibrated","ranking":[{"id":"gpt-5-mini","probability":1},{"id":"gpt-5-mini","probability":0}]`, "", 0, "", "", "insufficient_history"},
		{"wrong position", `"candidate_count":1,"calibration":"calibrated","ranking":[{"id":"gpt-5-mini","rank":2,"probability":1}]`, "", 0, "", "", "insufficient_history"},
	}
	for i, c := range cases {
		exec(`UPDATE model_fingerprint_runs SET status='success', result_json=? WHERE id=?`, "{"+c.fields+"}", all.IDs[i+3])
	}
	var results summary
	read(query+"&known="+finished.Version, 200, &results, 3)
	if len(results.Runs) != len(cases) {
		t.Fatal("unexpected number of changed summaries")
	}
	for i, c := range cases {
		var got struct {
			Match       string          `json:"requested_match"`
			Rank        int             `json:"requested_rank"`
			Probability json.RawMessage `json:"requested_probability"`
			Leader      json.RawMessage `json:"probability"`
			Reason      string          `json:"requested_reason"`
		}
		if json.Unmarshal(results.Runs[i].Result, &got) != nil || got.Match != c.match || got.Rank != c.rank || string(got.Probability) != c.probability || string(got.Leader) != c.leader || got.Reason != c.reason {
			t.Errorf("%s: incorrect requested or leader summary", c.name)
		}
	}
	for _, item := range []fingerprintRunView{all.Runs[0], all.Runs[299]} {
		var got struct {
			Reason string `json:"requested_reason"`
		}
		if json.Unmarshal(item.Result, &got) != nil || got.Reason != item.Status {
			t.Errorf("expected %s reason for unscored round", item.Status)
		}
	}

	// A linked work takes precedence over its initiator, even if the work is gone.
	exec(`UPDATE model_fingerprint_runs SET initiator='manual' WHERE id IN (?,?)`, all.IDs[0], all.IDs[1])
	exec(`UPDATE model_fingerprint_runs SET source_work_id=42 WHERE id=?`, all.IDs[0])
	var work, manual, firstPage, nextPage, same summary
	read("source=work", 200, &work, 2)
	read(query+"&source=manual", 200, &manual, 3)
	if len(work.Runs) != 1 || work.Runs[0].Source != "work" || len(manual.Runs) != 1 || manual.Runs[0].ID != run.ID {
		t.Fatal("history must filter by displayed source")
	}
	read("view=summary&source=batch", 200, &firstPage, 3)
	if len(firstPage.IDs) != 100 || firstPage.IDs[0] != all.IDs[2] || !firstPage.HasMore {
		t.Fatal("unexpected first page for batch source")
	}
	pageQuery := fmt.Sprintf("view=summary&source=batch&before_id=%d", firstPage.IDs[99])
	read(pageQuery, 200, &nextPage, 3)
	read(pageQuery+"&known="+nextPage.Version, 200, &same, 1)
	if len(nextPage.IDs) != 100 || nextPage.IDs[0] != all.IDs[102] || !same.Unchanged {
		t.Fatal("source filter lost on next page or incremental read")
	}
}

func TestFingerprintHistoryViewValidation(t *testing.T) {
	s := &store{}
	h := benchmarkHandler{store: s, workspace: s}
	for _, query := range []string{"view=latest", "view=latest&model=gpt-5&before_id=2", "view=unknown", "run_id=0", "run_id=1&view=summary", "known=x", "view=summary&known=x",
		"source=unknown", "view=summary&source=WORK", "run_id=1&source=manual", "view=latest&model=gpt-5&source=batch"} {
		w := httptest.NewRecorder()
		h.getFingerprintWorkspace(w, httptest.NewRequest("GET", "/api/model-fingerprint/history?"+query, nil))
		if w.Code != 400 {
			t.Errorf("invalid %s unexpectedly reached the store", query)
		}
	}
}

func TestFingerprintBatchEndpointSwitchMySQL(t *testing.T) {
	testFingerprintEndpointChange(t, "switch")
}

func TestFingerprintBatchEndpointRevokeMySQL(t *testing.T) {
	t.Run("local", func(t *testing.T) { testFingerprintEndpointChange(t, "local") })
	t.Run("peer", func(t *testing.T) { testFingerprintEndpointChange(t, "peer") })
}

func testFingerprintEndpointChange(t *testing.T, change string) {
	const primary = "https://primary.fixture.example/v1"
	const selected = "https://selected.fixture.example/v1"
	owner, peer, db := testNodePair(t)
	target := recoveryRelay(t, owner, primary, "sample", "gpt-5-mini")
	activateTestEndpoints(t, owner)
	if err := selectUsageEndpoint(owner, target.StationID, selected); err != nil {
		t.Fatal(err)
	}
	configClient(t, peer)(syncURL, "{}", 200)
	configClient(t, owner)(syncURL, "{}", 200)
	var attempts atomic.Int32
	owner.queueMu.Lock()
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		var result fingerprintResult
		if attempts.Add(1) != 1 {
			return result, errors.New("unexpected additional round")
		}
		if task.BaseURL != selected || task.endpoint.EndpointID == 0 || !task.Relay {
			t.Error("batch did not freeze the authorized endpoint")
		}
		if err := task.authorize(ctx, 1); err != nil {
			t.Error("first question should use the selected endpoint")
			return result, err
		}
		result.Questions = testFingerprintResult().Questions[:1]
		task.progress(result)
		if change == "switch" {
			for _, base := range []string{primary, selected} {
				if err := selectUsageEndpoint(owner, target.StationID, base); err != nil {
					t.Error(err)
					return result, err
				}
			}
		} else {
			writer := owner
			if change == "peer" {
				writer = peer
				if err := checkFingerprintRouteLocks(t, owner, db, task); err != nil {
					t.Error(err)
					return result, err
				}
			}
			view, err := writer.endpointSettings(ctx, task.StationID)
			if err != nil || len(view.Endpoints) != 2 || view.Endpoints[1].ID != task.endpoint.EndpointID {
				t.Error("selected endpoint not in management view")
				return result, endpointChanged
			}
			if err := writer.modifyEndpoint(ctx, endpointAction{StationID: task.StationID, ID: task.endpoint.EndpointID, Version: view.Endpoints[1].Version, Action: "revoke"}); err != nil {
				t.Error(err)
				return result, err
			}
			if change == "peer" {
				if err := owner.syncConfig(ctx); err != nil {
					t.Error(err)
					return result, err
				}
			}
			if change == "local" {
				if ctx.Err() == nil {
					t.Error("local revoke did not cancel the current question")
				}
				return result, ctx.Err()
			}
		}
		err := task.authorize(ctx, 2)
		if err == nil {
			t.Error("route change or revocation must stop further questions")
		}
		return result, err
	}
	owner.queueMu.Unlock()
	in := fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe00017", Rounds: 2, Confirmed: true,
		Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model, OutsideCatalog: true}}}
	batch, err := owner.startFingerprintBatch(in)
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[1], "error")
	page, err := peer.fingerprintHistory(fingerprintHistoryQuery{BatchID: batch.BatchID})
	if err != nil || len(page.Runs) != 2 || attempts.Load() != 1 || page.Runs[0].StartedAt != nil {
		t.Fatal("must stop queued rounds for the invalidated target")
	}
	for _, run := range page.Runs {
		var snap endpointHistory
		if bytes.Contains(run.Result, []byte("in_flight")) {
			t.Error("blocked question recorded in flight")
		}
		if json.Unmarshal(run.SamplingRoute, &snap) != nil || snap.EndpointURL != selected || snap.InstanceID != owner.nodeID || snap.SelectionVersion != 1 {
			t.Error("lost original sampling snapshot")
		}
	}
}

func checkFingerprintRouteLocks(t *testing.T, owner *store, db *sql.DB, task fingerprintTask) error {
	t.Helper()
	return owner.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := owner.recheckFingerprintTarget(ctx, tx, task); err != nil {
			return err
		}
		// Per-question authorization must not lock any shared route row.
		other, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer other.Rollback()
		for query, args := range map[string][]any{
			`SELECT id FROM station_endpoints WHERE id=? FOR UPDATE NOWAIT`:                                     {task.endpoint.EndpointID},
			`SELECT station_id FROM station_egress_settings WHERE node_id=? AND station_id=? FOR UPDATE NOWAIT`: {owner.nodeID, task.StationID},
		} {
			var id int64

			err := other.QueryRowContext(ctx, query, args...).Scan(&id)
			if err != nil {
				t.Errorf("send check locked %s: %v", query, err)
			}
		}
		return nil
	})
}
