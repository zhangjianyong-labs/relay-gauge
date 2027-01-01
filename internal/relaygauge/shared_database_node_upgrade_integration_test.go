package relaygauge

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func rehearseNodeUpgrade(t *testing.T, f *sharedGenerationFixture, admin *sql.DB, legacy sharedWorkbench, dir, old string, binaries [2]string, backups string) {
	node, err := readNodeID(filepath.Join(dir, nodeIDFileName))
	if err != nil {
		t.Fatal(err)
	}
	var conn relayConnection
	var st stationView
	func() {
		s, err := connectStore(t.Context(), f.db, f.key)
		if err != nil {
			t.Fatal(err)
		}
		defer s.conn.Close()
		conn, st = upgradeSeedBrowser(t, s, relayConnection{
			Provider: browserSub2APIProvider, PanelURL: "https://one.example.com", BaseURL: "https://one.example.com/v1",
			AccountID: browserAccountID("sub2api", "51"), Session: []byte("{}"),
		})
	}()
	var key struct {
		Value string `json:"client_key"`
	}
	if err := json.Unmarshal(legacy.call(t, http.MethodPost, "/api/codex/key/issue", struct{}{}, http.StatusOK), &key); err != nil || key.Value == "" {
		t.Fatal("issue legacy client key", err)
	}

	legacy.stop()
	legacy.waitForExit(t)
	seedUpgradeHistory(t, f.db, st, node, key.Value)
	quality := seedUpgradeQuality(t, f.db, st)
	requireUpgradeIsolation(t, f.db)
	startOld := func(path string) sharedWorkbench {
		upgradeRunCommand(t, old, path, "-check-db", "")
		return f.startWithConfig(t, old, path, "A")
	}
	before := upgradeTestWriteGate(t, startOld(dir))
	quality.legacyActions(t, before.bench)
	history := upgradeHistory{
		"owned":   {owner: "A", model: "gpt-upgrade-fixture", attempt: 1},
		"unknown": {model: "gpt-upgrade-fixture"},
	}
	keys := upgradeKeyState(t, f.db)
	history.write(t, before.bench, f.db, key.Value, "gpt-before")
	history.check(t, before.bench, false)
	sync := upgradeClaimBrowserSync(t, before.bench, conn.ID)
	before.pause(t)
	upgradeFinishBrowserSync(t, before.bench, sync)
	before.bench.stop()
	before.bench.waitForExit(t)
	backup := func(name, restoreNode string) (*sql.DB, string) {
		t.Helper()
		upgradeRequireNoPending(t, f.db)
		requireUpgradeCount(t, f.db, 0, "SELECT COUNT(*) FROM codex_relay_requests WHERE status IN ('running','active') OR finished_at IS NULL")
		requireUpgradeCount(t, f.db, 0, "SELECT COUNT(*) FROM model_fingerprint_runs WHERE status IN ('queued','running')")
		upgradeRequireNoSessions(t, f, admin)
		digest := upgradeSchemaFingerprint(t, f.config.Database, admin)
		dump := filepath.Join(backups, name+".sql")
		upgradeDump(t, f.config, dump)
		db := newTestDatabase(t)
		target := preflightTestTarget(t, db)
		upgradeRestore(t, target, dump)
		if upgradeSchemaFingerprint(t, target.Database, admin) != digest {
			t.Fatalf("%s schema changed after restore", name)
		}
		t.Logf("%s restored schema sha256=%s", name, digest)
		return db, upgradeRestoreDir(t, target, f.key, restoreNode)
	}
	quality.checkPreview(t, f.db)
	original, restoreDir := backup("before-upgrade", node)
	quality.checkPreview(t, original)
	requireUpgradeIsolation(t, original)
	requireUpgradeKeys(t, original, keys, "21")
	recovered := startOld(restoreDir)
	quality.checkHistory(t, recovered, 0, false)
	if page := upgradeDesktop(t, recovered, "?after=0"); page.Cursor != quality.legacyCursor || len(page.Items) != 0 {
		t.Fatal("legacy desktop claim lost on restore")
	}
	t.Log("quality preview: 3 reasons; only gpt-5 has all configured channels closed; released and unjudged evidence excluded")
	history.check(t, recovered, false)
	restored := maps.Clone(history)
	restored.write(t, recovered, original, key.Value, "gpt-restored")
	restored.check(t, recovered, false)
	recovered.stop()
	recovered.waitForExit(t)
	t.Log("pre-upgrade restore: legacy reads only original history and can append")
	upgradeExpandRequests(t, f.db)
	price, err := json.Marshal(map[string]any{"active": priceRate{Input: "8", Cached: "3", Output: "40"}, "version": "upgrade-test", "kind": "confirmed", "observed_at": "2026-12-17T12:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	historyListWriter(t, f.db)("INSERT INTO official_model_prices(model,data) VALUES('gpt-upgrade-fixture',?)", price)
	dirB := writePreflightTestConfig(t, f.config, hex.EncodeToString(f.key))
	a := upgradeFirstNode(t, f, binaries[0], dir, "A", dirB)
	requireUpgradeKeys(t, f.db, keys, "21")
	initial := quality.firstUpgrade(t, f.db, a)
	for until := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var count int
		if err := f.db.QueryRow("SELECT COUNT(*) FROM official_price_backfills").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 2 {
			break
		}
		if time.Now().After(until) {
			t.Fatalf("backfilled %d requests", count)
		}
	}
	history.check(t, a, true)
	requireUpgradeCount(t, f.db, 0, "SELECT COUNT(*) FROM codex_relay_requests WHERE node_id IS NOT NULL")
	nodeB, err := readNodeID(filepath.Join(dirB, nodeIDFileName))
	if err != nil || nodeB == node {
		t.Fatal("missing distinct B identity", err)
	}
	// Use the candidate recorder with an in-memory upstream before launching
	// the B binary. Never run two processes with the same node identity.
	added := upgradeRelay(t, f, nodeB, key.Value, conn, st)
	gateA := upgradeTestWriteGate(t, a)
	gateB := upgradeTestWriteGate(t, f.startWithConfig(t, binaries[1], dirB, "B"))
	quality.candidateActions(t, gateB.bench, f.db, initial)
	history[added] = upgradeRequest{owner: "B", model: "gpt-upgrade-fixture", attempt: 2}
	history.write(t, gateA.bench, f.db, key.Value, "gpt-node-a")
	history.write(t, gateB.bench, f.db, key.Value, "gpt-node-b")
	gateA.bench.call(t, http.MethodPost, "/api/official-prices/schedule", priceSchedule{Time: "04:20"}, http.StatusOK)
	gateB.bench.call(t, http.MethodPost, "/api/official-prices/schedule", priceSchedule{Time: "05:30"}, http.StatusOK)
	job := upgradeClaimBrowserSync(t, gateB.bench, conn.ID)
	gateB.pause(t)
	gateB.bench.stop()
	gateB.bench.waitForExit(t)
	b := f.startWithConfig(t, binaries[1], dirB, "B")
	quality.checkRestored(t, b)
	checkUpgradePause(t, b, job.JobID, st.ID)
	checkUpgradePause(t, a, "", 0)
	history.check(t, a, true)
	history.check(t, b, true)
	gateA.pause(t)
	upgradeTestWriteGate(t, b).pause(t)
	b.stop()
	b.waitForExit(t)
	a.stop()
	a.waitForExit(t)
	requireUpgradeKeys(t, f.db, keys, "sub2api:21")
	checkFacts := upgradeNodeFacts(t, f.db, node, nodeB)
	checkQuality := quality.snapshot(t, f.db)
	requireUpgradeCount(t, f.db, 3, "SELECT COUNT(*) FROM codex_relay_requests WHERE node_id IS NOT NULL AND finish_id IS NOT NULL")
	preserved, preservedDir := backup("after-upgrade", nodeB)
	checkFacts(preserved, false)
	checkQuality(preserved)
	requireUpgradeKeys(t, preserved, keys, "sub2api:21")
	copyB := f.startWithConfig(t, binaries[1], preservedDir, "B")
	checkUpgradePause(t, copyB, job.JobID, st.ID)
	history.check(t, copyB, true)
	quality.checkRestored(t, copyB)
	// Negative branch: only the isolated copy receives a new judgment.
	copyB.call(t, http.MethodPost, fmt.Sprintf("/api/runs/%d/judgment", quality.pending), map[string]any{"judgment": "fail", "judgment_revision": 0}, 200)
	copyB.stop()
	copyB.waitForExit(t)
	requireUpgradeCount(t, preserved, 1, "SELECT COUNT(*) FROM quality_closures WHERE active=1 AND reason='manual' AND run_id=?", quality.pending)
	rollbackRequestSnapshots(t, preserved)
	requireUpgradeCount(t, preserved, 0, "SELECT COUNT(*) FROM independent_node_cutover")
	requireUpgradeCount(t, preserved, 1, "SELECT COUNT(*) FROM quality_closures WHERE active=1 AND reason='manual' AND run_id=?", quality.pending)
	if rows := rollbackManifest(t, preserved); len(rows) != 0 || validateUpgradeAudit(rows, nil) == nil {
		t.Fatal("active closure did not block legacy access")
	}
	t.Log("quality rollback blocked: active closure survived request reversal; empty manifest, no legacy process on this copy")

	requireUpgradeCount(t, f.db, 0, "SELECT COUNT(*) FROM quality_closures WHERE active=1")
	expectedDays := preflightTestRows(t, f.db, "SELECT JSON_ARRAY(node_id,start_day,revision+1) FROM codex_daily_state ORDER BY node_id,start_day")
	rollbackRequestSnapshots(t, f.db)
	requireUpgradeCount(t, f.db, 0, "SELECT COUNT(*) FROM independent_node_cutover")
	requireUpgradeCount(t, f.db, 0, "SELECT COUNT(*) FROM codex_daily_state WHERE complete")
	if !reflect.DeepEqual(expectedDays, preflightTestRows(t, f.db, "SELECT JSON_ARRAY(node_id,start_day,revision) FROM codex_daily_state ORDER BY node_id,start_day")) {
		t.Fatal("reverse conversion must invalidate every day before legacy writes")
	}
	checkFacts(f.db, true)
	requireUpgradeCount(t, f.db, 0, "SELECT COUNT(*) FROM codex_relay_requests WHERE node_id IS NOT NULL")
	requireUpgradeCount(t, f.db, 1, "SELECT COUNT(*) FROM codex_relay_request_nodes WHERE request_id=? AND node_id=?", added, nodeB)
	checkQuality(f.db)
	requireUpgradeIsolation(t, f.db)
	baseline := upgradeAudit(t, f.db, nil)
	back := upgradeTestGate(t, startOld(dir), true)
	back.bench.call(t, http.MethodPost, fmt.Sprintf("/api/runs/%d/judgment", quality.work), map[string]string{"judgment": "pass"}, http.StatusServiceUnavailable)
	back.bench.call(t, http.MethodGet, "/api/notifications/browser?after=0", nil, http.StatusServiceUnavailable)
	quality.checkHistory(t, back.bench, 0, true)
	upgradeRequireSyncStatus(t, back.bench, sync.JobID, "completed")
	history.check(t, back.bench, true)
	history.write(t, back.bench, f.db, key.Value, "gpt-rollback")
	history.check(t, back.bench, true)
	back.pause(t)
	back.bench.stop()
	back.bench.waitForExit(t)
	upgradeRequireNoSessions(t, f, admin)
	upgradeAudit(t, f.db, baseline)
	checkQuality(f.db)
	checkFacts(f.db, true)
	requireUpgradeKeys(t, f.db, keys, "sub2api:21")
	t.Log("reverse conversion: legacy reads both generations and appends without consuming B's checkpoint")
	replay, replayDir := backup("before-reupgrade", node)
	checkFacts(replay, true)
	checkQuality(replay)
	upgradeAudit(t, replay, baseline)
	t.Logf("quality rollback allowed: no active closures, isolated legacy writes, %d matching facts including epoch before and after restore", len(baseline))
	requireUpgradeCount(t, replay, 7, "SELECT COUNT(*) FROM codex_relay_requests WHERE finished_at IS NOT NULL")
	// Re-upgrade the restored rollback database using the original node IDs.
	f.config = preflightTestTarget(t, replay)
	replayB := upgradeRestoreDir(t, f.config, f.key, nodeB)
	var epoch string
	if err := replay.QueryRow("SELECT epoch FROM independent_cutover_epoch WHERE id=1").Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	if raw, err := hex.DecodeString(epoch); err != nil || len(raw) != 16 || epoch != strings.ToLower(epoch) {
		t.Fatal("invalid rollback epoch")
	}
	a = upgradeNodeWithProof(t, f, binaries[0], replayDir, "A", epoch, replayB)
	requireUpgradeCount(t, replay, 1, "SELECT COUNT(*) FROM independent_node_cutover WHERE id=1")
	checkPendingUpgradeKey(t, replay, f.key, nodeB, conn)
	b = f.startWithConfig(t, binaries[1], replayB, "B")
	history.check(t, a, true)
	history.check(t, b, true)
	a.call(t, http.MethodPost, fmt.Sprintf("/api/runs/%d/judgment", quality.work), map[string]any{"judgment": "pass", "judgment_revision": 1}, http.StatusConflict)
	// Compare restored data before A scans B's newer events and advances
	// its own cursor. Both nodes must still return no desktop releases.
	checkQuality(replay)
	quality.checkRestored(t, a)
	quality.checkRestored(t, b)
	requireUpgradeCount(t, replay, 2, "SELECT COUNT(*) FROM desktop_notification_node_cursors WHERE subscriber=? AND through_id=?", upgradeSubscriber, quality.cursor)
	t.Log("quality re-upgrade: A/B retain alias, four closure records, revision 3, fingerprint history and cursor without redelivery")
	checkUpgradePause(t, a, "", 0)
	checkUpgradePause(t, b, job.JobID, st.ID)
	checkFacts(replay, true)
	for _, pair := range []struct {
		bench sharedWorkbench
		clock string
	}{{a, "04:20"}, {b, "05:30"}} {
		var page pricePage
		if err := json.Unmarshal(pair.bench.call(t, http.MethodGet, "/api/official-prices", nil, http.StatusOK), &page); err != nil || page.Schedule.Enabled || page.Schedule.Time != pair.clock {
			t.Fatalf("%s lost local price schedule: %v", pair.bench.source, err)
		}
	}
	resumed := upgradeClaimBrowserSync(t, b, conn.ID)
	if resumed.JobID != job.JobID {
		t.Fatal("resume replaced the paused job")
	}
	upgradeFinishBrowserSync(t, b, resumed)
	requireUpgradeKeys(t, replay, keys, "sub2api:21")
	b.stop()
	b.waitForExit(t)
	a.stop()
	a.waitForExit(t)
}

func upgradeRestoreDir(t *testing.T, target mysqlSettings, key []byte, node string) string {
	t.Helper()
	path := writePreflightTestConfig(t, target, hex.EncodeToString(key))
	if err := os.WriteFile(filepath.Join(path, nodeIDFileName), []byte(node+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func checkPendingUpgradeKey(t *testing.T, db *sql.DB, key []byte, node string, conn relayConnection) {
	t.Helper()
	s, err := startTestStoreOnNode(t, db, readTestTarget(t, db), key, node)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	op, err := s.loadRelayKeyOperation(conn.ID, "22")
	if err != nil || op.ID != upgradePendingOperation || op.Status != "unknown" {
		t.Fatal("missing pending operation", err)
	}
	group := browserRelayGroup{ID: "22", OfficialID: "22"}
	_, _, plan, err := newRelayService(s).shuaiBrowserRelayKey(t.Context(), conn, relayBinding{}, group, nil, op, nil, true, true)
	if err != nil || plan == nil || !plan.RecoveryOnly {
		t.Fatal("missing dedicated key must be recovered without creating another", err)
	}
}

func requireUpgradeCount(t *testing.T, db *sql.DB, want int, query string, args ...any) {
	t.Helper()
	var got int
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d, want %d: %v", query, got, want, err)
	}
}

const upgradePendingOperation = relayNamedOperationPrefix + "abcdef0123456789abcdef01"

func seedUpgradeHistory(t *testing.T, db *sql.DB, st stationView, node, key string) {
	write := historyListWriter(t, db)
	write("INSERT INTO relay_group_quotes(group_id,multiplier) VALUES(?,0.5)", st.Groups[0].ID)
	for _, id := range []string{"owned", "unknown"} {
		write(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status)
			VALUES(?,'gpt-upgrade-fixture',?,?,'2026-12-10 17:00:00','2026-12-10 17:00:01','success')`, id, st.Groups[0].ID, st.Groups[0].Name)
		write(`INSERT INTO codex_relay_request_details(request_id,protocol,node,station_id,station_name,input_tokens,output_tokens,total_tokens,cached_tokens)
			VALUES(?,'responses','fixture',?,?,100000,10000,110000,0)`, id, st.ID, st.Name)
		write("INSERT INTO codex_relay_request_costs(request_id,group_multiplier,estimate_recorded) VALUES(?,0.5,1)", id)
	}
	write("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES('owned',?)", node)
	retry := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(key+"\x00idempotency\x00upgrade")))
	write(`INSERT INTO codex_relay_request_attempts(request_id,retry_group,retry_attempt,continuity_status)
		VALUES('owned',?,1,'complete')`, retry)
	write("INSERT INTO codex_relay_request_attempt_groups(retry_group,attempt_count,updated_at) VALUES(?,1,UTC_TIMESTAMP(6))", retry)
	hash := relayIdentity("22")
	write("INSERT INTO relay_key_operations(operation_id,connection_id,active_group_hash,status,remote_key_id) SELECT ?,id,?,'unknown','' FROM relay_connections", upgradePendingOperation, hash[:])
}

func upgradeRelay(t *testing.T, f *sharedGenerationFixture, node, key string, conn relayConnection, st stationView) string {
	t.Helper()
	s, err := startTestStoreOnNode(t, f.db, f.config.Target, f.key, node)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	upgradeBrowserAlias(t, s, conn, st)
	p := browserProgress{Plan: []string{"21", "22"}, Run: "interrupted", Done: map[string]browserCheckpoint{"21": {Checked: 1}}}
	if err := s.saveBrowserProgress(t.Context(), conn.ID, p, 0); err != nil {
		t.Fatal(err)
	}
	multiplier := "0.5"
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, model string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: st.BaseURL, Models: []string{model}, StationID: st.ID, StationName: st.Name,
			GroupID: st.Groups[0].ID, GroupName: st.Groups[0].Name, RoutePosition: 1, EgressMode: "direct",
			CostSnapshot: responses.CostSnapshot{StationID: st.ID, Currency: "USD", CachedPrice: "3", GroupMultiplier: &multiplier, InputPricePerMillion: "8", OutputPricePerMillion: "40"}}, nil
	}, relayTestTransport(func(r *http.Request) (*http.Response, error) {
		const reply = `{"status":"completed","output":[],"usage":{"input_tokens":100000,"output_tokens":10000,"total_tokens":110000,"input_tokens_details":{"cached_tokens":0}}}`
		return &http.Response{StatusCode: http.StatusOK, Request: r, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	}))
	proxy.SetRecorder(s.recordCodexRequest)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-upgrade-fixture","stream":false}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Idempotency-Key", "upgrade")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)
	var id string
	if err := f.db.QueryRow("SELECT id FROM codex_relay_requests WHERE node_id=? AND status='success'", node).Scan(&id); err != nil || w.Code != http.StatusOK {
		t.Fatalf("candidate relay HTTP %d: %v", w.Code, err)
	}
	return id
}

type upgradeRequest struct {
	owner, model string
	attempt      int
}

type upgradeHistory map[string]upgradeRequest

// An unconfigured model exercises the real binary's admission and terminal
// writes without contacting an upstream. A distinct model identifies each POST.
func (h upgradeHistory) write(t *testing.T, b sharedWorkbench, db *sql.DB, key, model string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, b.baseURL+"/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":false}`, model)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var result struct{ Error struct{ Code string } }
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || resp.StatusCode != http.StatusServiceUnavailable || result.Error.Code != "model_not_configured" {
		t.Fatalf("expected local unconfigured model failure, got HTTP %d code %q: %v", resp.StatusCode, result.Error.Code, err)
	}

	var id string
	if err := db.QueryRowContext(t.Context(), "SELECT id FROM codex_relay_requests WHERE model=?", model).Scan(&id); err != nil || id == "" {
		t.Fatal("missing relay write", err)
	}
	if _, ok := h[id]; ok {
		t.Fatal("relay write replaced a previous request")
	}
	h[id] = upgradeRequest{owner: b.source, model: model}
}

func (h upgradeHistory) check(t *testing.T, b sharedWorkbench, priced bool) {
	t.Helper()
	var local, success int
	for _, expected := range h {
		if expected.owner == b.source {
			local++
		}
		if expected.model == "gpt-upgrade-fixture" {
			success++
		}
	}
	for scope, want := range map[string]int{"all": len(h), "current": local} {
		var page codexRequestListResult
		data := b.call(t, http.MethodGet, fmt.Sprintf("/api/codex/requests?scope=%s&page_size=%d", scope, len(h)), nil, http.StatusOK)
		if err := json.Unmarshal(data, &page); err != nil || int(page.Total) != want || len(page.Requests) != want {
			t.Fatalf("%s %s request count %d/%d, want %d: %v", b.source, scope, page.Total, len(page.Requests), want, err)
		}
		seen := map[string]bool{}
		var retry string
		for _, r := range page.Requests {
			expect, ok := h[r.ID]
			if !ok || seen[r.ID] || scope == "current" && expect.owner != b.source {
				t.Fatalf("%s %s unexpected, duplicate or reassigned request", b.source, scope)
			}
			seen[r.ID] = true
			if r.FinishedAt == nil || r.Model != expect.model || r.RetryAttempt != expect.attempt {
				t.Fatalf("%s %s terminal or retry mismatch for %s", b.source, scope, expect.model)
			}
			if expect.model != "gpt-upgrade-fixture" {
				if r.Status != "error" {
					t.Fatal("lost local failure")
				}
				continue
			}
			if r.Status != "success" || r.TotalTokens == nil || *r.TotalTokens != 110000 {
				t.Fatal("lost successful request usage")
			}
			if expect.attempt != 0 {
				if r.RetryGroup == nil || *r.RetryGroup == "" || retry != "" && *r.RetryGroup != retry {
					t.Fatal("retry group changed")
				}
				retry = *r.RetryGroup
			}
			if priced && (r.Estimate == nil || r.Estimate.Amount == nil || *r.Estimate.Amount != "0.6" || r.StandardCost == nil || r.StandardCost.Amount == nil || *r.StandardCost.Amount != "1.2") {
				t.Fatal("lost historical or inline estimate")
			}
			if priced && expect.attempt != 2 && (r.PriceBackfill == nil || r.PriceBackfill.Version != "upgrade-test") {
				t.Fatal("lost price backfill provenance")
			}
		}
	}
	var ranks groupRankings
	data := b.call(t, http.MethodGet, "/api/group-rankings?period=all", nil, http.StatusOK)
	if err := json.Unmarshal(data, &ranks); err != nil || len(ranks.Groups) != 1 || ranks.Groups[0].Total != int64(success) {
		t.Fatalf("ranking lost requests, want %d: %v", success, err)
	}
	// 0% cache costs 1.20, the 80% baseline costs 0.80. At a quoted
	// multiplier of 0.5 the effective ranking multiplier is 0.60 / 0.80.
	g := ranks.Groups[0]
	if priced && (g.Source != "estimated" || g.EstimatedCount != int64(success) || g.Multiplier == nil || *g.Multiplier != 0.75) {
		t.Fatalf("ranking source %q estimated %d, want %d at 0.75", g.Source, g.EstimatedCount, success)
	}
}

func checkUpgradePause(t *testing.T, b sharedWorkbench, job string, station int64) {
	t.Helper()
	var state struct {
		Status  string
		ID      string             `json:"job_id"`
		Paused  []int64            `json:"paused_stations"`
		Active  []relaySyncStation `json:"active_stations"`
		Pending bool               `json:"browser_pending"`
		Browser map[int64]struct {
			Done    int `json:"processed_groups"`
			Total   int `json:"total_groups"`
			Running bool
		} `json:"browser_stations"`
	}
	if err := json.Unmarshal(b.call(t, http.MethodGet, "/api/relay/sync/status", nil, http.StatusOK), &state); err != nil {
		t.Fatal(err)
	}
	if state.ID != job || len(state.Active) != 0 || state.Pending {
		t.Fatalf("%s unexpected sync job or active station", b.source)
	}
	progress := state.Browser[station]
	if job == "" && state.Status != "idle" || job != "" && (state.Status != "paused" || len(state.Paused) != 1 || state.Paused[0] != station || progress.Done != 1 || progress.Total != 2 || progress.Running) {
		t.Fatalf("%s sync status %q progress %d/%d", b.source, state.Status, progress.Done, progress.Total)
	}
}

func upgradeKeyState(t *testing.T, db *sql.DB) [][]string {
	return [][]string{
		preflightTestRows(t, db, `SELECT JSON_ARRAY(b.group_id,b.connection_id,b.remote_key_id,SHA2(s.ciphertext,256)) FROM relay_group_bindings b JOIN station_group_secrets s ON s.group_id=b.group_id`),
		preflightTestRows(t, db, `SELECT JSON_ARRAY(HEX(operation_id),connection_id,HEX(active_group_hash),status,remote_key_id) FROM relay_key_operations`),
	}
}

func requireUpgradeKeys(t *testing.T, db *sql.DB, keys [][]string, remote string) {
	t.Helper()
	hash := relayIdentity(remote)
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM relay_group_bindings WHERE stable_id=1 AND remote_id=? AND remote_hash=?", remote, hash[:])
	if len(keys[0]) != 1 || len(keys[1]) != 1 || !reflect.DeepEqual(keys, upgradeKeyState(t, db)) {
		t.Fatal("dedicated key binding or pending operation changed")
	}
}

func upgradeNodeFacts(t *testing.T, db *sql.DB, a, b string) func(*sql.DB, bool) {
	t.Helper()
	requireUpgradeCount(t, db, 2, "SELECT COUNT(*) FROM official_price_schedules WHERE NOT enabled AND ((node_id=? AND check_time='04:20') OR (node_id=? AND check_time='05:30'))", a, b)
	requireUpgradeCount(t, db, 2, "SELECT COUNT(*) FROM codex_daily_state WHERE start_day='2026-12-11' AND node_id IN (?, '') AND revision>0", a)
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM config_commit WHERE id=1")
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM relay_node_sync_progress WHERE node_id=? AND pending", b)
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM relay_node_sync_batch WHERE node_id=?", b)
	snapshot := func(db *sql.DB, afterRollback bool) [][]string {
		revision := "revision"
		if afterRollback {
			revision = "revision-1"
		}
		return [][]string{
			preflightTestRows(t, db, "SELECT HEX(stamp) FROM config_commit"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(node_id,enabled,check_time) FROM official_price_schedules ORDER BY node_id"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(node_id,start_day,"+revision+") FROM codex_daily_state WHERE start_day='2026-12-11' ORDER BY node_id"),
			preflightTestRows(t, db, "SELECT SHA2(state,256) FROM relay_node_sync_progress ORDER BY node_id,connection_id"),
			preflightTestRows(t, db, "SELECT SHA2(state,256) FROM relay_node_sync_batch ORDER BY node_id"),
		}
	}
	want := snapshot(db, false)
	return func(db *sql.DB, afterRollback bool) {
		t.Helper()
		if !reflect.DeepEqual(snapshot(db, afterRollback), want) {
			t.Fatal("node schedules, config, day revisions or sync checkpoints changed")
		}
	}
}
