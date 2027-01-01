package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestQualityClosureMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "primary", qualityModel)
	saveCodexRoutePassingWork(t, a, db, group, qualityModel)
	if err := a.saveCodexModelChannels(qualityModel, []int64{group}); err != nil {
		t.Fatal(err)
	}
	key, _, err := a.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	syncNode := func(s *store) {
		t.Helper()
		if err := s.syncConfig(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	syncNode(b)
	available := func(s *store, want bool) {
		t.Helper()
		u, err := s.responsesUpstream(key, "")
		if err != nil || slices.Contains(u.Models, qualityModel) != want {
			t.Fatalf("catalog available=%v: %v", !want, err)
		}
		_, err = s.responsesUpstream(key, qualityModel)
		if want && err != nil || !want && !errors.Is(err, responses.ErrQualityUnavailable) {
			t.Fatalf("selection: %v", err)
		}
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T00:00:00Z")
	judge := func(id int64, value string) {
		t.Helper()
		if err := a.saveDetectionJudgment(id, value); err != nil {
			t.Fatal(err)
		}
	}
	available(a, true)
	queued, err := a.responsesUpstream(key, qualityModel)
	if err != nil {
		t.Fatal(err)
	}
	pending := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-09T00:00:00Z")
	configClient(t, a)(fmt.Sprintf("/api/runs/%d/judgment", work), `{"judgment":"fail"}`, 200)
	available(a, false)
	history := configClient(t, b)(fmt.Sprintf("/api/workbench/history?group_id=%d", group), "", 200)
	if len(history.Runs) < 2 || history.Runs[1].ID != work || history.Runs[1].Judgment == nil || *history.Runs[1].Judgment != "fail" {
		t.Fatal("peer did not see the shared judgment")
	}
	if queued.BeforeSend(t.Context()) == nil {
		t.Fatal("sent after closure")
	}
	available(b, true)
	syncNode(b)
	available(b, false)
	routes, err := a.listResponsesRoutes()
	if err != nil || len(routes[0].Channels[0].Closures) != 1 {
		t.Fatalf("closures: %v", err)
	}
	ch := routes[0].Channels[0]
	target := detectionTarget{ch.StationID, group, qualityModel}
	for _, node := range []*store{a, b} {
		c, err := node.currentConfig()
		if err != nil {
			t.Fatal(err)
		}
		v := c.judgments[c.groups[group].qualityKey(target, "manual")]
		if !v.Pending || v.LatestWorkID != pending || v.JudgedRunID == nil || *v.JudgedRunID != work {
			t.Fatal("latest pending work must coexist with the effective judgment")
		}
	}
	old := ch.Closures[0]
	if err := a.deleteResponsesRoute(qualityModel); err != nil {
		t.Fatal(err)
	}
	syncNode(b)
	requireCodexRoutes(t, b, map[string]int64{})
	if err := a.saveCodexModelRoute(qualityModel, group); err != nil {
		t.Fatal(err)
	}
	available(a, false)
	syncNode(b)
	requireCodexRoutes(t, b, map[string]int64{qualityModel: group})
	available(b, false)
	restoreChannel(t, a, target, old, 200)
	available(a, true)
	available(b, false)
	syncNode(b)
	available(b, true)
	judge(work, "fail")
	earlier := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-07T23:00:00Z")
	judge(earlier, "fail")
	available(a, true)
	judge(work, "pass")
	judge(work, "fail")
	restoreChannel(t, a, target, old, 400)
	available(a, false)
	judge(work, "pass")
	available(a, false)
	// A newer passing work and elapsed time cannot lift the manual closure.
	setPelicanTestClock(t, time.Now().UTC().Add(30*24*time.Hour), a, b)
	judge(pending, "pass")
	available(a, false)
	syncNode(a)
	available(a, false)
	available(b, true)
	b.close()
	b = openQualityNode(t, db, b.nodeID)
	available(b, false)
	restoreManualRoute(t, b, group)
	available(b, true)
	available(a, false)
	syncNode(a)
	available(a, true)
}

func restoreChannel(t *testing.T, s *store, target detectionTarget, v qualityClosure, want int) {
	t.Helper()
	h := newHandler(nil, false)
	h.workspace = s
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	req := newWebJSON("/api/workbench/quality/restore", fmt.Sprintf(`{"station_id":%d,"group_id":%d,"model":%q,"revision":%d,"reason":%q}`, target.StationID, target.GroupID, target.Model, v.Revision, v.Reason))
	if res := callWeb(h, req, cookie); res.Code != want {
		t.Fatalf("restore HTTP %d want %d", res.Code, want)
	}
}

func openQualityNode(t *testing.T, db *sql.DB, id string) *store {
	t.Helper()
	s, err := startTestStoreOnNode(t, db, readTestTarget(t, db), bytes.Repeat([]byte{73}, 32), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s
}

func TestQualityClosureFingerprintMySQL(t *testing.T) {
	var match atomic.Bool
	a, b, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(match.Load()), nil
	})
	syncNode := func(s *store) {
		t.Helper()
		if err := s.syncConfig(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	syncNode(a)
	fpToggle(t, a, true)
	syncNode(b)
	check := func(s *store, n int) []qualityClosure {
		t.Helper()
		routes, err := s.listResponsesRoutes()
		if err != nil || len(routes) != 1 {
			t.Fatalf("route: %v", err)
		}
		ch := routes[0].Channels[0]
		if len(ch.Closures) != n || (routes[0].SelectedGroupID != 0) != (n == 0) {
			t.Fatalf("closures=%v want %d, selected=%d", ch.Closures, n, routes[0].SelectedGroupID)
		}
		return ch.Closures
	}
	sample := fingerprintManualSampler(t, a, a, db, target)
	sample(1, 1)
	fingerprintManualSampler(t, b, b, db, target)(2, 1)
	check(b, 0)
	sample(3, 1)
	old := check(a, 1)[0]
	if fpOverview(t, b).Targets[0].Avoiding {
		t.Fatal("history imported peer closure")
	}
	syncNode(b)
	check(b, 0)
	b.close()
	c := openQualityNode(t, db, "node-b")
	check(c, 1)
	match.Store(true)
	sample(4, 2)
	check(a, 1)
	match.Store(false)
	sample(5, 2)
	restoreChannel(t, c, target, old, 400)
	work := saveCodexRouteTestWork(t, db, target.GroupID, target.Model, "2026-12-09T00:00:00Z")
	if err := a.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	closures := check(a, 2)
	restoreChannel(t, a, target, closures[1], 200)
	check(a, 1)
	syncNode(c)
	if got := check(c, 2); !slices.Contains(got, old) || !slices.Contains(got, closures[0]) {
		t.Fatal("manual closure sync replaced the local fingerprint revision")
	}
	d := openQualityNode(t, db, "node-d")
	check(d, 1)
	restoreChannel(t, a, target, closures[0], 200)
	syncNode(c)
	if check(c, 1)[0] != old {
		t.Fatal("manual restore sync replaced the local fingerprint revision")
	}
	c.close()
	check(openQualityNode(t, db, "node-b"), 0)
	sample(6, 2)
	check(a, 1)
	check(openQualityNode(t, db, "node-f"), 1)
}

func TestQualityClosureSyncDetectionCountsMySQL(t *testing.T) {
	mockRecoveryGeneration(t, func(w http.ResponseWriter, _ *http.Request) {
		writeGenerationStream(w, "<html><svg>fixture</svg></html>")
	})
	var mismatch atomic.Bool
	a, b, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(!mismatch.Load()), nil
	})
	setCountThreshold(t, a, 3)
	fpToggle(t, a, true)
	client := configClient(t, b)
	client(syncURL, "{}", 200)

	// Complete both first-use checks without counting a success.
	start := time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, b)
	reviewBusinessRequest(t, b, target, 400)
	waitDetectionDrain(t, b)
	work := waitPelicanWorks(t, b, 1, "success")
	setPelicanTestClock(t, start.Add(20*time.Minute), b)
	reviewBusinessRequest(t, b, target, 200)

	mismatch.Store(true)
	if !fingerprintManualSampler(t, a, a, db, target)(1, 2).Avoiding {
		t.Fatal("missing peer fingerprint closure")
	}
	if err := a.saveDetectionJudgment(work.ID, "fail"); err != nil {
		t.Fatal(err)
	}

	check := func(judgment string, selected int64) []qualityClosure {
		t.Helper()
		targets := fpOverview(t, b).Targets
		if len(targets) != 1 {
			t.Fatalf("expected one fingerprint target, got %d", len(targets))
		}
		fp := targets[0]
		if fp.Judgment != judgment || fp.Avoiding || fp.Successes != 1 {
			t.Fatalf("judgment=%q want %q, avoiding=%t successes=%d", fp.Judgment, judgment, fp.Avoiding, fp.Successes)
		}
		routes, err := b.listResponsesRoutes()
		if err != nil || len(routes) != 1 || len(routes[0].Channels) != 1 || routes[0].SelectedGroupID != selected {
			t.Fatalf("expected group %d: %v", selected, err)
		}
		return routes[0].Channels[0].Closures
	}
	check("", target.GroupID)
	client(syncURL, "{}", 200)
	closed := check("fail", 0)
	if len(closed) != 1 || closed[0].Reason != "manual" || closed[0].RunID != work.ID {
		t.Fatal("expected only the peer manual closure")
	}
	restoreChannel(t, a, target, closed[0], 200)
	client(syncURL, "{}", 200)
	check("fail", target.GroupID)

	// The next two successes must reach the local pelican threshold exactly.
	reviewBusinessRequest(t, b, target, 200)
	waitDetectionDrain(t, b)
	waitPelicanWorks(t, b, 1, "success")
	reviewBusinessRequest(t, b, target, 200)
	if got := waitPelicanWorks(t, b, 2, "success"); !slices.Equal(got.PelicanReasons, []string{"count"}) {
		t.Fatalf("third success triggered %v instead of count", got.PelicanReasons)
	}
}

func TestQualityClosureUpgradeMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "upgrade", qualityModel)
	saveCodexRoutePassingWork(t, a, db, group, qualityModel)
	if err := a.saveCodexModelChannels(qualityModel, []int64{group}); err != nil {
		t.Fatal(err)
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T00:00:00Z")
	saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-09T00:00:00Z")
	a.close()
	b.close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO run_detection(run_id, judgment) VALUES(?,'fail')", work)
	// Only legacy installations have these tables; neither can exempt a closure.
	exec("CREATE TABLE codex_quality_settings(id TINYINT PRIMARY KEY, policy VARCHAR(16), needs_confirmation BOOLEAN)")
	exec("INSERT INTO codex_quality_settings VALUES(1,'notify_only',1)")
	exec("CREATE TABLE codex_quality_overrides(station_id BIGINT, group_id BIGINT, model VARCHAR(255), expires_at DATETIME(3))")
	exec("INSERT INTO codex_quality_overrides SELECT station_id,id,?,UTC_TIMESTAMP()+INTERVAL 1 DAY FROM station_groups WHERE id=?", qualityModel, group)
	for i, model := range []string{qualityModel, "gpt-5.3", "gpt-5.4"} {
		exec(`INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms)
			SELECT station_id,id,?,JSON_OBJECT(),?,?,0 FROM station_groups WHERE id=?`, model, i != 2, 42+i, group)
	}
	exec("INSERT INTO model_fingerprint_actions(affecting_run_id,last_run_id,action,reason,snapshot) VALUES(43,43,'release','verified',JSON_OBJECT())")
	rows, err := db.Query(qualityClosurePreview)
	if err != nil {
		t.Fatal(err)
	}
	var affected int
	for rows.Next() {
		var station, id, run int64
		var hash, model, reason string
		var paused bool
		if err := rows.Scan(&station, &id, &hash, &model, &reason, &run, &paused); err != nil || !paused || model != qualityModel || id != group {
			t.Fatalf("preview: paused=%v model=%s group=%d err=%v", paused, model, id, err)
		}
		affected++
	}
	if err := rows.Close(); err != nil || rows.Err() != nil || affected != 2 {
		t.Fatalf("preview rows=%d: %v %v", affected, err, rows.Err())
	}
	exec("DELETE FROM quality_closure_upgrade")
	exec("UPDATE relay_group_bindings SET remote_hash=NULL,unavailable=1 WHERE group_id=?", group)
	s := openQualityNode(t, db, "node-b")
	routes, err := s.listResponsesRoutes()
	if err != nil || len(routes) != 1 || len(routes[0].Channels[0].Closures) != 2 || routes[0].SelectedGroupID != 0 {
		t.Fatalf("missing upgrade closures: %v", err)
	}
	ch := routes[0].Channels[0]
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM quality_closures").Scan(&count); err != nil || count != 2 {
		t.Fatalf("unexpected backfill count %d: %v", count, err)
	}
	connections, err := s.listRelayConnections()
	if err != nil {
		t.Fatal(err)
	}
	c := connections[0]
	input := relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: "upgrade", RemoteKeyID: "new-id", Name: "renamed", Model: qualityModel, Models: []string{qualityModel}, APIKey: "fixture-replacement", Multiplier: 1, StableID: true}
	ambiguous := input
	ambiguous.StableID, ambiguous.RemoteID = false, "unknown"
	if _, err := s.saveRelayGroup(t.Context(), ambiguous); err != relayMatchRequired {
		t.Fatalf("expected manual identity confirmation: %v", err)
	}
	g, err := s.saveRelayGroup(t.Context(), input)
	if err != nil || g.ID == group {
		t.Fatalf("reimport: %v", err)
	}
	setPelicanTestRoutes(t, s, detectionTarget{ch.StationID, g.ID, qualityModel})
	if err := s.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	routes, err = s.listResponsesRoutes()
	if err != nil || len(routes[0].Channels[0].Closures) != 2 || routes[0].SelectedGroupID != 0 {
		t.Fatalf("reimport bypass: %v", err)
	}
	for _, v := range ch.Closures {
		restoreChannel(t, s, detectionTarget{ch.StationID, g.ID, qualityModel}, v, 200)
	}
	older := saveCodexRouteTestWork(t, db, g.ID, qualityModel, "2026-12-07T00:00:00Z")
	if err := s.saveDetectionJudgment(older, "fail"); err != nil {
		t.Fatal(err)
	}
	s.close()
	restarted := openQualityNode(t, db, "node-a")
	routes, err = restarted.listResponsesRoutes()
	if err != nil || routes[0].SelectedGroupID != g.ID || routes[0].Channels[0].JudgedRunID != work {
		t.Fatalf("replayed old evidence: %v", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM model_fingerprint_progress").Scan(&count); err != nil || count != 3 {
		t.Fatal("lost legacy data")
	}
}

func TestQualityClosureBackupMySQL(t *testing.T) {
	a, _, db := testNodePair(t)
	first := saveCodexFixtureGroup(t, a, "first", qualityModel)
	second := saveCodexFixtureGroup(t, a, "second", qualityModel)
	for _, id := range []int64{first, second} {
		saveCodexRoutePassingWork(t, a, db, id, qualityModel)
	}
	if err := a.saveCodexModelChannels(qualityModel, []int64{first, second}); err != nil {
		t.Fatal(err)
	}
	key, _, err := a.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	req, err := a.responsesUpstream(key, qualityModel)
	if err != nil || req.GroupID != first || req.Backup == nil {
		t.Fatal("missing primary")
	}
	backup, err := req.Backup()
	if err != nil || backup.GroupID != second {
		t.Fatal("missing backup")
	}
	if err := a.saveDetectionJudgment(saveCodexRouteTestWork(t, db, second, qualityModel, "2026-12-09T00:00:00Z"), "fail"); err != nil {
		t.Fatal(err)
	}
	if _, err := req.Backup(); err == nil || backup.BeforeSend(t.Context()) == nil {
		t.Fatal("closed backup selectable")
	}
	routes, err := a.listResponsesRoutes()
	if err != nil {
		t.Fatal(err)
	}
	ch := routes[0].Channels[1]
	freezeCodexRouteForTest(t, a, qualityModel, second)
	restoreChannel(t, a, detectionTarget{ch.StationID, second, qualityModel}, ch.Closures[0], 200)
	if _, err := req.Backup(); err == nil {
		t.Fatal("restore bypassed technical freeze")
	}
}

func restoreManualRoute(t *testing.T, s *store, id int64) {
	t.Helper()
	routes, err := s.listResponsesRoutes()
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range routes {
		for _, ch := range route.Channels {
			if ch.GroupID == id && len(ch.Closures) == 1 && ch.Closures[0].Reason == "manual" {
				restoreChannel(t, s, detectionTarget{ch.StationID, id, route.Model}, ch.Closures[0], 200)
				return
			}
		}
	}
	t.Fatal("missing manual closure")
}

func TestQualityClosureUncertainCommitMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "pending", qualityModel)
	saveCodexRoutePassingWork(t, a, db, group, qualityModel)
	if err := a.saveCodexModelChannels(qualityModel, []int64{group}); err != nil {
		t.Fatal(err)
	}
	if err := b.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Lose the commit acknowledgement and let another write replace the witness.
	err := a.commitConfig(t.Context(), func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		g := next.groups[group]
		k := g.qualityKey(detectionTarget{g.stationID, group, qualityModel}, "fingerprint")
		if err := next.closeQuality(ctx, tx, k, group, 13); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE config_commit SET stamp=RANDOM_BYTES(16) WHERE id=1"); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != errConfigPending {
		t.Fatalf("wanted pending commit: %v", err)
	}
	for _, s := range []*store{a, b} {
		if err := s.syncConfig(t.Context()); err != nil {
			t.Fatal(err)
		}
		view, err := s.listResponsesRoutes()
		if err != nil || len(view) != 1 || (view[0].SelectedGroupID == 0) != (s == a) {
			t.Fatalf("reconciliation lost local closure or imported peer: %v", err)
		}
	}
}

func TestQualityClosureUnstableBindingMySQL(t *testing.T) {
	s, _, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, s, "unconfirmed", qualityModel)
	if _, err := db.Exec("UPDATE relay_group_bindings SET stable_id=0,remote_hash=NULL,unavailable=1 WHERE group_id=?", group); err != nil {
		t.Fatal(err)
	}
	if err := s.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T00:00:00Z")
	if err := s.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	list, err := s.listRelayConnections()
	if err != nil {
		t.Fatal(err)
	}
	input := relayGroupInput{ConnectionID: list[0].ID, Revision: list[0].Revision, LocalGroupID: group,
		RemoteID: "stable", RemoteKeyID: "new", StableID: true, ConfirmMatch: true, Name: "renamed",
		Model: qualityModel, ExpectedModel: qualityModel, Models: []string{qualityModel}, APIKey: "fixture-replacement", Multiplier: 1}
	if _, err := s.saveRelayGroup(t.Context(), input); err == nil {
		t.Fatal("changing an unresolved identity bypassed an active closure")
	}
}

func TestQualityClosureOfficialIDMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	c, err := a.saveRelayConnection(relayConnection{Name: "browser", Provider: browserRelayProvider, PanelURL: browserRelayOrigin, BaseURL: browserRelayGateway, AccountID: browserAccountID("aff", "42"), Session: []byte("{}")})
	if err != nil {
		t.Fatal(err)
	}
	input := relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, Browser: true, StableID: true, Name: "legacy", RemoteID: "legacy", RemoteKeyID: "101", Model: "gpt-5", Models: []string{"gpt-5"}, APIKey: "fixture-browser", Multiplier: 1}
	g, err := a.saveRelayGroup(t.Context(), input)
	if err != nil {
		t.Fatal(err)
	}
	c, err = a.loadRelayConnection(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	target := detectionTarget{c.StationID, g.ID, input.Model}
	setPelicanTestRoutes(t, a, target)
	a.queueMu.Lock()
	a.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{"gpt-5", "gpt-5.4"}, Calibrated: true}
	a.fingerprintRunner = func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	}
	a.queueMu.Unlock()
	fpToggle(t, a, true)
	fingerprintManualSampler(t, a, a, db, target)(1, 2)
	work := saveCodexRouteTestWork(t, db, g.ID, target.Model, "2026-12-08T00:00:00Z")
	if err := a.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	check := func(node *store, n int) []qualityClosure {
		t.Helper()
		routes, err := node.listResponsesRoutes()
		if err != nil || len(routes) != 1 || len(routes[0].Channels) != 1 {
			t.Fatalf("missing route: %v", err)
		}
		ch := routes[0].Channels[0]
		if len(ch.Closures) != n || ch.JudgedRunID != work || routes[0].SelectedGroupID != 0 {
			t.Fatalf("lost closure or judgment after binding change: %v, judgment %d", ch.Closures, ch.JudgedRunID)
		}
		return ch.Closures
	}
	old := check(a, 2)
	input.LocalGroupID, input.RemoteID, input.BrowserSnapshotKeys = g.ID, "sub2api:81", []string{"101"}
	if updated, err := a.saveRelayGroup(t.Context(), input); err != nil || updated.ID != g.ID {
		t.Fatalf("upgrade: %v", err)
	}
	check(a, 2)
	if err := b.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(b, 1)
	b.close()
	restarted := openQualityNode(t, db, "node-b")
	if !slices.Equal(check(restarted, 2), old) {
		t.Fatal("upgrade replaced the original evidence")
	}
	if _, err := db.Exec("UPDATE relay_group_bindings SET remote_hash=NULL,unavailable=1 WHERE group_id=?", g.ID); err != nil {
		t.Fatal(err)
	}
	input.LocalGroupID, input.Name, input.RemoteKeyID = 0, "renamed", "201"
	fresh, err := restarted.saveRelayGroup(t.Context(), input)
	if err != nil || fresh.ID == g.ID {
		t.Fatalf("reimport: %v", err)
	}
	target.GroupID = fresh.ID
	setPelicanTestRoutes(t, restarted, target)
	if !slices.Equal(check(restarted, 2), old) {
		t.Fatal("reimport changed evidence")
	}
	for _, v := range old {
		restoreChannel(t, restarted, target, v, 200)
	}
}

func TestQualityClosurePreviewRoutesMySQL(t *testing.T) {
	s, _, db := testNodePair(t)
	closed := saveCodexFixtureGroup(t, s, "closed", qualityModel)
	backup := saveCodexFixtureGroup(t, s, "backup", qualityModel)
	work := saveCodexRouteTestWork(t, db, closed, qualityModel, "2026-12-08T00:00:00Z")
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool) {
		t.Helper()
		var station, group, id int64
		var hash, model, reason string
		var paused bool
		if err := db.QueryRow(qualityClosurePreview).Scan(&station, &group, &hash, &model, &reason, &id, &paused); err != nil || paused != want || id != work {
			t.Fatalf("preview paused=%v, want %v: %v", paused, want, err)
		}
	}
	exec("INSERT INTO run_detection(run_id,judgment) VALUES(?,'fail')", work)
	exec("REPLACE INTO codex_model_routes(id,routes_json) VALUES(1,JSON_OBJECT(?,?))", qualityModel, closed)
	exec("INSERT INTO codex_model_route_channels(model,position,group_id) VALUES(?,4,?)", qualityModel, backup)
	check(true) // Legacy writer changed the primary.
	exec("INSERT INTO codex_model_route_channels(model,position,group_id) VALUES(?,2,?)", qualityModel, closed)
	check(false) // Compatible: include the backup.
	exec("INSERT INTO codex_model_route_channels(model,position,group_id) VALUES('gpt-5-mini',1,?)", backup)
	check(true) // A different model disappeared: discard the whole channel map.
}

func TestQualityClosureLateReviewMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "late", qualityModel)
	saveCodexRoutePassingWork(t, a, db, group, qualityModel)
	if err := a.saveCodexModelChannels(qualityModel, []int64{group}); err != nil {
		t.Fatal(err)
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T00:00:00Z")
	h := newHandler(a, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	post := func(body string, status int) {
		t.Helper()
		res := callWeb(h, newWebJSON(fmt.Sprintf("/api/runs/%d/judgment", work), body), cookie)
		if res.Code != status {
			t.Fatalf("judgment HTTP %d want %d", res.Code, status)
		}
	}
	const original = `{"judgment":"fail"}`
	post(original, 200)
	restoreManualRoute(t, a, group)
	post(original, 200)
	if err := b.saveDetectionJudgment(work, "pass"); err != nil {
		t.Fatal(err)
	}
	post(original, 409)
	post(`{"judgment":"fail","judgment_revision":1}`, 409)
	post(`{"judgment":"fail","judgment_revision":null}`, 400)
	res := callWeb(h, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/workbench/review?id=%d", work), nil), cookie)
	var data struct {
		Current struct {
			Judgment string `json:"judgment"`
			Revision int64  `json:"judgment_revision"`
		} `json:"current"`
	}
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &data) != nil || data.Current.Judgment != "pass" || data.Current.Revision != 2 {
		t.Fatalf("unexpected review: HTTP %d, %+v", res.Code, data.Current)
	}
	if routes, err := a.listResponsesRoutes(); err != nil || len(routes[0].Channels[0].Closures) != 0 {
		t.Fatalf("stale retry closed restored channel: %v", err)
	}
	post(`{"judgment":"fail","judgment_revision":2}`, 200)
	restoreManualRoute(t, a, group)
	post(`{"judgment":"pass","judgment_revision":1}`, 409)
}

func TestQualityClosureRestartRouteOrderMySQL(t *testing.T) {
	a, b, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	if err := a.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	fpToggle(t, a, true)
	backup := saveCodexFixtureGroup(t, a, "unreviewed", target.Model)
	// Use the same synthetic legacy model as the fingerprint sampler.
	setPelicanTestRoutes(t, a, target, detectionTarget{Model: target.Model, GroupID: backup})
	key, _, err := a.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	check := func(node *store, want int64) {
		t.Helper()
		up, err := node.responsesUpstream(key, target.Model)
		if err != nil || up.GroupID != want || up.BeforeSend(t.Context()) != nil || up.Backup == nil {
			t.Fatalf("selected %d, want %d: %v", up.GroupID, want, err)
		}
		if want == backup {
			if _, err := up.Backup(); err == nil {
				t.Fatal("closed or frozen primary reused as backup")
			}
		}
	}
	sample := fingerprintManualSampler(t, a, a, db, target)
	sample(1, 1)
	sample(2, 1)
	check(a, backup)
	check(b, target.GroupID)
	if err := b.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(b, target.GroupID)
	b.close()
	restarted := openQualityNode(t, db, "node-b")
	check(restarted, backup)
	routes, err := restarted.listResponsesRoutes()
	if err != nil || len(routes) != 1 || len(routes[0].Channels[0].Closures) != 1 {
		t.Fatal("missing inherited closure")
	}
	freezeCodexRouteForTest(t, restarted, target.Model, target.GroupID)
	restoreChannel(t, restarted, target, routes[0].Channels[0].Closures[0], 200)
	check(restarted, backup)
	resetCodexRouteHealth(t, restarted, target.Model, target.GroupID)
	check(restarted, target.GroupID)
	check(a, backup)
	a.close()
	check(openQualityNode(t, db, "node-a"), target.GroupID)
}
