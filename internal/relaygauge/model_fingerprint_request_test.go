package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestFingerprintRequestIsolationMySQL(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		phase := "fingerprint_channel_selected"
		constraint := `CHECK (cycle < 0)`
		if terminal {
			phase = "fingerprint_request_succeeded"
			constraint = `CHECK (counted = 0)`
		}
		t.Run(phase, func(t *testing.T) {
			db := newTestDatabase(t)
			enrollTestDatabase(t, db, bytes.Repeat([]byte{73}, 32))
			if _, err := db.ExecContext(t.Context(), `CREATE TABLE model_fingerprint_requests (request_id VARCHAR(80) PRIMARY KEY, cycle BIGINT NOT NULL, counted BOOLEAN NOT NULL DEFAULT 0, CONSTRAINT fixture_reject_observation `+constraint+`)`); err != nil {
				t.Fatal(err)
			}
			one, two := secondRelayTestStore(t, db), secondRelayTestStore(t, db)
			target := recoveryRelay(t, one, "https://isolation.fixture.example", "isolation", "gpt-5")
			one.queueMu.Lock()
			one.fingerprintCatalogMu.Lock()
			one.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{"gpt-5"}, Calibrated: true}
			one.fingerprintCatalogMu.Unlock()
			one.queueMu.Unlock()
			fpToggle(t, one, true)
			r := fingerprintBusiness(1, target, true)
			r.HTTPRequestID = "fixture-http"
			if terminal {
				if err := one.recordCodexRequest(r); err != nil {
					t.Fatal(err)
				}
				r.Status, r.FinishedAt = "success", time.Now()
			} else {
				accepted := r
				accepted.StationID, accepted.GroupID = 0, 0
				if err := one.recordCodexRequest(accepted); err != nil {
					t.Fatal(err)
				}
			}
			var buf bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
			err := one.recordCodexRequest(r)
			slog.SetDefault(previous)
			if err != nil {
				t.Error("fingerprint failure escaped business request storage")
			}
			items, err := two.listCodexRequests()
			if err != nil {
				t.Fatal(err)
			}
			if len(items) != 1 || items[0].ID != r.ID || terminal && (items[0].StationID == nil || *items[0].StationID != target.StationID) || !terminal && items[0].StationID != nil || items[0].Status != r.Status || (items[0].FinishedAt != nil) != terminal {
				t.Error("fingerprint failure rolled back business snapshot")
			}
			warnings := 0
			for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte{'\n'}) {
				if len(line) == 0 {
					continue
				}
				var fields map[string]any
				if err := json.Unmarshal(line, &fields); err != nil {
					t.Fatal(err)
				}
				if fields["event"] != "codex.fingerprint_submit_failed" {
					continue
				}
				warnings++
				if fields["request_id"] != r.ID || fields["http_request_id"] != r.HTTPRequestID || fields["storage_phase"] != phase || fields["mysql_code"] != float64(3819) || fields["sqlstate"] == nil || fields["error_type"] == nil || fields["error"] != nil || bytes.Contains(line, []byte("fixture_reject_observation")) {
					t.Error("fingerprint warning missing safe diagnostics or exposing raw error")
				}
			}
			if warnings != 1 {
				t.Errorf("fingerprint warnings = %d, want 1", warnings)
			}
		})
	}
}

func TestFingerprintRequestUnactivatedCatalogMySQL(t *testing.T) {
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	fpToggle(t, one, true)
	batch, err := one.startFingerprintBatch(fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe01234", Rounds: 1, Confirmed: true, Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}}})
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[0], "success")
	before := fpOverview(t, one).Targets[0]
	if before.Mismatches != 1 || before.LastValidMS == 0 {
		t.Fatal("missing valid first mismatch")
	}
	// The peer has verified a different local release but the cluster has not activated it.
	two.queueMu.Lock()
	two.fingerprintCatalogMu.Lock()
	two.fingerprintPackage.Version = "next"
	two.fingerprintPackage.Digest = strings.Repeat("a", 64)
	two.fingerprintCatalogMu.Unlock()
	two.queueMu.Unlock()
	if err := two.recordCodexRequest(countBusinessRecord("unactivated", target)); err != nil {
		t.Fatal(err)
	}
	after := fpOverview(t, one).Targets[0]
	if after.Mismatches != 1 || after.LastValidMS != before.LastValidMS || after.Successes != 0 || after.LastUseMS != before.LastUseMS {
		t.Fatal("unactivated peer modified shared evidence or counters")
	}
}

func TestFingerprintRelayResyncMySQL(t *testing.T) {
	started, release := make(chan int64, 1), make(chan struct{})
	one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- task.ID
		select {
		case <-release:
			return syntheticFingerprint(false), nil
		case <-ctx.Done():
			return fingerprintResult{}, ctx.Err()
		}
	})
	connections, err := two.listRelayConnections()
	if err != nil || len(connections) != 1 {
		t.Fatal("missing relay fixture")
	}
	c := connections[0]
	original, err := two.lookupGroupKey(target.StationID, target.GroupID, c.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	syncGroup := func(key string) {
		t.Helper()
		group, err := two.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: c.Name, RemoteKeyID: c.Name + "-id", Name: c.Name, Model: target.Model, Models: []string{target.Model, "gpt-5.4"}, APIKey: key, Multiplier: 1, StableID: true})
		if err != nil || group.ID != target.GroupID {
			t.Fatal("resync failed or replaced group")
		}
	}
	fpToggle(t, one, true)
	if err := one.recordCodexRequest(fingerprintBusiness(1, target, true)); err != nil {
		t.Fatal(err)
	}
	var run int64
	select {
	case run = <-started:
	case <-time.After(6 * time.Second):
		t.Fatal("first selection did not start a check")
	}
	syncGroup(original)
	close(release)
	waitFingerprintStatus(t, db, run, "success")
	page, err := one.fingerprintHistory(fingerprintHistoryQuery{})
	var d fingerprintDecision
	if err != nil || len(page.Runs) != 1 || json.Unmarshal(page.Runs[0].Decision, &d) != nil || d.Verdict != "mismatch" {
		t.Fatal("same credential prevented adoption of in-flight evidence")
	}
	first := fpOverview(t, one).Targets[0]
	if first.Mismatches != 1 || first.LastValidMS == 0 {
		t.Fatal("missing first mismatch")
	}
	syncGroup(original)
	same := fpOverview(t, one).Targets[0]
	if same.Mismatches != 1 || same.LastValidMS != first.LastValidMS || same.NextMS != first.NextMS {
		t.Fatal("same credential cleared evidence or validity")
	}
	syncGroup("fixture-replacement")
	changed := fpOverview(t, one).Targets[0]
	if changed.Mismatches != 0 || changed.LastValidMS != 0 || changed.NextMS != 0 {
		t.Fatal("actual credential change kept old evidence")
	}
	if key, err := one.lookupGroupKey(target.StationID, target.GroupID, c.BaseURL); err != nil || key != "fixture-replacement" {
		t.Fatal("replacement credential not saved")
	}
}

func TestFingerprintGroupResaveMySQL(t *testing.T) {
	one, db := openRelayTestStore(t)
	in := StationInput{Name: "local", BaseURL: "https://local.fixture.example", Groups: []GroupInput{{Name: "manual", Model: "gpt-5", Models: []string{"gpt-5"}, Multiplier: 1, APIKey: "fixture-original"}}}
	result, err := one.saveStation(in)
	if err != nil {
		t.Fatal(err)
	}
	station := result.(stationView)
	in.ID = &station.ID
	in.Groups[0].ID = station.Groups[0].ID
	one.queueMu.Lock()
	one.fingerprintCatalogMu.Lock()
	one.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{"gpt-5", "gpt-5.4"}, Calibrated: true}
	one.fingerprintCatalogMu.Unlock()
	one.fingerprintRunner = func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	}
	one.queueMu.Unlock()
	fpToggle(t, one, true)
	batch, err := one.startFingerprintBatch(fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe01234", Rounds: 1, Confirmed: true, Targets: []fingerprintSelection{{StationID: station.ID, GroupID: station.Groups[0].ID, Model: "gpt-5"}}})
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[0], "success")
	before := fpOverview(t, one).Targets[0]
	if before.Mismatches != 1 || before.LastValidMS == 0 {
		t.Fatal("missing first mismatch")
	}
	if _, err := one.saveStation(in); err != nil {
		t.Fatal(err)
	}
	if after := fpOverview(t, one).Targets[0]; after.Mismatches != 1 || after.LastValidMS != before.LastValidMS {
		t.Fatal("resaving same key cleared local evidence")
	}
	in.Groups[0].APIKey = "fixture-replacement"
	if _, err := one.saveStation(in); err != nil {
		t.Fatal(err)
	}
	if after := fpOverview(t, one).Targets[0]; after.Mismatches != 0 || after.LastValidMS != 0 {
		t.Fatal("changed key retained local evidence")
	}
	// Replacing an unreadable credential must not require recovering it first.
	if _, err := db.ExecContext(t.Context(), `UPDATE station_group_secrets SET ciphertext='broken' WHERE group_id=?`, in.Groups[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := one.saveStation(in); err != nil {
		t.Fatal("explicit replacement could not repair an unreadable credential")
	}
	if key, err := one.lookupGroupKey(station.ID, in.Groups[0].ID, in.BaseURL); err != nil || key != in.Groups[0].APIKey {
		t.Fatal("replacement credential missing")
	}

}

func TestFingerprintRequestReplayMySQL(t *testing.T) {
	// With no runner, the trigger stays pending and cannot consume the counter.
	one, two, _, target := fingerprintAutoFixture(t, nil)
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, now, one, two)
	p := defaultFingerprintPolicy()
	p.Enabled, p.AllClients = true, true
	if err := one.saveFingerprintPolicy(p, true, nil); err != nil {
		t.Fatal(err)
	}
	write := func(node *store, r responses.RequestRecord) {
		t.Helper()
		if err := node.recordCodexRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	selected := fingerprintBusiness(1, target, true)
	accepted := selected
	accepted.StationID, accepted.GroupID = 0, 0
	write(one, accepted)
	if fpOverview(t, two).Targets[0].LastUseMS != 0 {
		t.Fatal("route-free acceptance counted as selection")
	}
	write(one, selected)
	first := fpOverview(t, two).Targets[0]
	if first.WaitingMS == 0 || first.LastUseMS == 0 || first.Successes != 0 {
		t.Fatal("selection must arm a check before success")
	}
	setPelicanTestClock(t, now.Add(time.Minute), one, two)
	write(two, selected)
	selected.Status, selected.FinishedAt = "success", time.Now()
	write(one, selected)
	write(two, selected)
	if got := fpOverview(t, two).Targets[0]; got.LastUseMS != first.LastUseMS || got.Successes != 1 {
		t.Fatal("replay changed selection time or counted success twice")
	}
	other := countBusinessRecord("other-client", target)
	other.CodexCLI = false
	write(one, other)
	write(two, other)
	if got := fpOverview(t, one).Targets[0]; got.Successes != 2 || got.LastUseMS == first.LastUseMS {
		t.Fatal("terminal-only selection or non-CLI deduplication failed")
	}
	stale := fingerprintBusiness(3, target, true)
	write(one, stale)
	fpToggle(t, one, false)
	configClient(t, two)(syncURL, "{}", 200)
	fpToggle(t, two, true)
	write(two, stale)
	stale.Status, stale.FinishedAt = "success", time.Now()
	write(one, stale)
	if got := fpOverview(t, two).Targets[0]; got.Successes != 2 || got.WaitingMS != 0 {
		t.Fatal("previous-cycle request created demand or counted after re-enable")
	}
}

func TestFingerprintRequestProgressContentionMySQL(t *testing.T) {
	for _, lock := range []string{"progress", "first_insert", "policy"} {
		t.Run(lock, func(t *testing.T) { checkFingerprintContention(t, lock) })
	}
}

const insertIdleFingerprintProgress = `INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms) VALUES (?,?,?,JSON_OBJECT(),0,0,0)`

func checkFingerprintContention(t *testing.T, lock string) {
	one, two, db, target := fingerprintAutoFixture(t, nil)
	saveCodexRoutePassingWork(t, one, db, target.GroupID, target.Model)
	key, _, err := one.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	// Seed the enabled policy without waking the scheduler: a scheduler
	// waiting for the same policy would independently hold the work session.
	if _, err := db.ExecContext(t.Context(), `UPDATE model_fingerprint_policy SET enabled=1,cycle=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	h := newHandler(one, false)
	reached := make(chan struct{})
	h.responses.SetTransportOverride(relayTestTransport(func(req *http.Request) (*http.Response, error) {
		close(reached)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`)), Request: req}, nil
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Originator", "codex_exec")
	req.Header.Set("User-Agent", "codex_exec/fixture")
	req.Header.Set("Content-Type", "application/json")
	blocker, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	var locked int
	switch lock {
	case "policy":
		err = blocker.QueryRowContext(t.Context(), `SELECT id FROM model_fingerprint_policy WHERE id=1 FOR UPDATE`).Scan(&locked)
	case "first_insert":
		_, err = blocker.ExecContext(t.Context(), insertIdleFingerprintProgress, target.StationID, target.GroupID, target.Model)
	case "progress":
		if _, err := db.ExecContext(t.Context(), insertIdleFingerprintProgress, target.StationID, target.GroupID, target.Model); err != nil {
			t.Fatal(err)
		}
		err = blocker.QueryRowContext(t.Context(), `SELECT 1 FROM model_fingerprint_progress WHERE `+fpTargetSQL+` FOR UPDATE`, target.StationID, target.GroupID, target.Model).Scan(&locked)
	}
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	finished := make(chan int, 1)
	go func() {
		response := httptest.NewRecorder()
		h.ServeHTTP(response, req)
		finished <- response.Code
	}()
	select {
	case code := <-finished:
		slog.SetDefault(previous)
		if code != 200 {
			t.Fatalf("business status = %d", code)
		}
	case <-time.After(time.Second):
		select {
		case <-reached:
			t.Error("business completion blocked by fingerprint observation")
		default:
			t.Error("upstream blocked by fingerprint observation")
		}
		blocker.Rollback()
		<-finished
		slog.SetDefault(previous)
		return
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	items, err := two.listCodexRequests()
	if err != nil || len(items) != 1 || items[0].Status != "success" || items[0].FinishedAt == nil {
		t.Fatal("missing terminal business snapshot")
	}
	var phases []string
	for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte{'\n'}) {
		if !bytes.Contains(line, []byte("codex.fingerprint_submit_failed")) {
			continue
		}
		var fields map[string]any
		if json.Unmarshal(line, &fields) != nil || fields["request_id"] != items[0].ID || fields["error_type"] == nil || fields["error"] != nil || bytes.Contains(line, []byte("model_fingerprint_")) {
			t.Fatal("missing or unsafe fingerprint lock diagnostics")
		}
		phase, _ := fields["storage_phase"].(string)
		phases = append(phases, phase)
	}
	if len(phases) == 0 || phases[0] != "fingerprint_channel_selected" || len(phases) > 2 || len(phases) == 2 && phases[1] != "fingerprint_request_succeeded" {
		t.Error("missing or out-of-order fingerprint timeout warnings")
	}
	if got := fpOverview(t, two).Targets[0]; got.LastUseMS != 0 || got.Successes != 0 {
		t.Error("failed selection left partial progress or counted a success")
	}
	if code := pelicanBusinessRequest(one, target, true, func() int { return 200 }); code != 200 {
		t.Fatalf("business status after release = %d", code)
	}
	if got := fpOverview(t, two).Targets[0]; got.LastUseMS == 0 || got.WaitingMS == 0 || got.Successes != 1 {
		t.Error("next request did not arm a check and count exactly one success")
	}
}

func TestFingerprintRequestShortContentionMySQL(t *testing.T) {
	one, two, db, target := fingerprintAutoFixture(t, nil)
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, now, one, two)
	fpToggle(t, one, true)
	r := countBusinessRecord("short-contention", target)
	if _, err := db.ExecContext(t.Context(), insertIdleFingerprintProgress, target.StationID, target.GroupID, target.Model); err != nil {
		t.Fatal(err)
	}
	blocker, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	var locked int
	if err := blocker.QueryRowContext(t.Context(), `SELECT 1 FROM model_fingerprint_progress WHERE `+fpTargetSQL+` FOR UPDATE`, target.StationID, target.GroupID, target.Model).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- one.recordCodexRequest(r) }()
	select {
	case <-finished:
		t.Fatal("discarded success instead of waiting briefly for progress")
	case <-time.After(25 * time.Millisecond):
	}
	if err := blocker.Rollback(); err != nil {
		t.Error(err)
	}
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	if got := fpOverview(t, two).Targets[0]; got.Successes != 1 || got.LastUseMS != now.UnixMilli() {
		t.Fatal("short contention lost the original success or its snapshot time")
	}
	if err := two.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}
	if got := fpOverview(t, one).Targets[0]; got.Successes != 1 {
		t.Fatal("replay double-counted success after short contention")
	}
}

func TestFingerprintRequestPoolReserveMySQL(t *testing.T) {
	peer, _, db, target := fingerprintAutoFixture(t, nil)
	fpToggle(t, peer, true)
	// One ordinary slot besides the work session, recovery and owner probe.
	config := preflightTestTarget(t, db)
	config.Target = readTestTarget(t, db)
	var borrows atomic.Int32
	config.waitObserver = func(kind string, _ time.Duration) {
		if kind == "main" {
			borrows.Add(1)
		}
	}
	key := bytes.Repeat([]byte{73}, 32)
	pool, err := config.openRuntimePool(connectionPolicy{MainOpen: 4, MainIdle: 2}, key)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	node, err := startTestStoreOnNode(t, pool, config.Target, key, "limited-node")
	if err != nil {
		t.Fatal(err)
	}
	defer node.close()
	node.queueMu.Lock()
	node.fingerprintCatalogMu.Lock()
	node.fingerprintPackage = peer.fingerprintCatalog()
	node.fingerprintCatalogMu.Unlock()
	node.queueMu.Unlock()

	r := fingerprintBusiness(1, target, true)
	if err := node.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}
	if got := fpOverview(t, peer).Targets[0]; got.LastUseMS == 0 || got.Successes != 0 {
		t.Fatal("missing initial selection")
	}
	lock, err := node.namedLock(t.Context(), "fixture", "hold-ordinary-slot", true)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.release()
	r.Status, r.FinishedAt = "success", time.Now()
	start := time.Now()
	if err := node.recordCodexRequest(r); err != nil || time.Since(start) > time.Second {
		t.Fatal("pool contention blocked business completion")
	}
	lock.release()
	items, err := peer.listCodexRequests()
	if err != nil || len(items) != 1 || items[0].Status != "success" || items[0].FinishedAt == nil {
		t.Fatal("business completion missing before replay")
	}
	if got := fpOverview(t, peer).Targets[0]; got.Successes != 0 {
		t.Fatal("observation borrowed a connection reserved for recovery or ownership probes")
	}
	// A duplicate terminal callback, even on the original node, cannot
	// resubmit an observation after the unique completion.
	for _, s := range []*store{peer, node} {
		if err := s.recordCodexRequest(r); err != nil {
			t.Fatal(err)
		}
		if got := fpOverview(t, peer).Targets[0]; got.Successes != 0 {
			t.Fatal("terminal replay resubmitted success")
		}
	}
	page, err := node.listCodexRequestsPage(t.Context(), 1, 10, 0, "", true)
	if err != nil || len(page.Requests) != 1 || page.Requests[0].Status != "success" {
		t.Fatal("replay lost the original node's terminal request")
	}
	// An unsupported model must not wait for an observation slot on either
	// side of forwarding, even when the policy is enabled.
	target.Model = "gpt-5.1"
	before := borrows.Load()
	if code := pelicanBusinessRequest(node, target, true, func() int { return 200 }); code != 200 || borrows.Load() != before+2 {
		t.Fatal("unsupported model used the observation pool")
	}
}

func TestFingerprintRequestReplacedLeaseMySQL(t *testing.T) {
	node, peer, db, target := fingerprintAutoFixture(t, nil)
	fpToggle(t, node, true)
	r := fingerprintBusiness(1, target, true)
	if err := node.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}
	// Keep the independent dispatcher's lease probe out of this handoff.
	node.queueMu.Lock()
	defer node.queueMu.Unlock()
	// A different session can own the same lock name before the next probe.
	name := instanceLockPrefix + node.instanceID
	other, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer discardConnection(other)
	if err := node.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		return releaseLock(ctx, conn, name)
	}); err != nil {
		t.Fatal(err)
	}
	var held int
	if err := other.QueryRowContext(t.Context(), "SELECT GET_LOCK(?,0)", name).Scan(&held); err != nil || held != 1 {
		t.Fatal("replacement session could not acquire the lease")
	}
	r.Status, r.FinishedAt = "success", time.Now()
	if err := node.recordCodexRequest(r); err != nil {
		t.Fatal("failed observation escaped the business transaction")
	}
	if got := fpOverview(t, peer).Targets[0]; got.Successes != 0 {
		t.Fatal("stale owner committed fingerprint progress")
	}
	select {
	case <-node.lost():
	case <-time.After(time.Second):
		t.Fatal("lease replacement did not trigger an ownership check")
	}
	if err := peer.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}
	if got := fpOverview(t, peer).Targets[0]; got.Successes != 0 {
		t.Fatal("peer replayed an observation for another node")
	}
}
