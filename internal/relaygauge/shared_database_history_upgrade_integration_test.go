package relaygauge

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"testing"
)

type upgradeQualityHistory struct {
	station, group, work, pending int64
	legacyCursor, cursor          int64
}

type upgradeClosureState int

const (
	bothClosed upgradeClosureState = iota
	fingerprintClosed
	allRestored
)

func (h upgradeQualityHistory) validateRoutes(routes []responsesRoute, state upgradeClosureState) error {
	want := map[string]int64{}
	if state != allRestored {
		want["fingerprint"] = 101
	}
	if state == bothClosed {
		want["manual"] = h.work
	}
	seen := map[string]bool{}
	for _, route := range routes {
		if seen[route.Model] || route.GroupID != h.group || len(route.Channels) != 1 {
			return fmt.Errorf("duplicate model or changed primary")
		}
		seen[route.Model] = true
		ch := route.Channels[0]
		if ch.StationID != h.station || ch.GroupID != h.group {
			return fmt.Errorf("reassigned channel")
		}
		// A preview forecasts configured channels, not technical reachability.
		if ch.Status == "available" {
			if route.Model == "gpt-5" && state != allRestored {
				if route.QualityStatus != "paused" {
					return fmt.Errorf("all configured channels closed without a pause")
				}
			} else if route.SelectedGroupID != h.group {
				return fmt.Errorf("available channel still paused after restoration")
			}
		}
		switch route.Model {
		case "gpt-5":
			got := map[string]int64{}
			for _, v := range ch.Closures {
				if v.Revision <= 0 || got[v.Reason] != 0 {
					return fmt.Errorf("invalid closure revision or duplicate reason")
				}
				got[v.Reason] = v.RunID
			}
			if !maps.Equal(got, want) || (state != allRestored && route.SelectedGroupID != 0) ||
				ch.JudgedRunID != h.work || ch.Judgment != "fail" ||
				ch.FingerprintAvoiding != (state != allRestored) || ch.FingerprintRunID != want["fingerprint"] {
				return fmt.Errorf("lost gpt-5 closure, judgment or pause")
			}
		case "gpt-5.4":
			if len(ch.Closures) != 0 || ch.FingerprintAvoiding {
				return fmt.Errorf("released legacy evidence closed again")
			}
		default:
			return fmt.Errorf("unexpected configured model")
		}
	}
	if len(seen) != 2 {
		return fmt.Errorf("missing configured model")
	}
	return nil
}

type upgradeImpact struct {
	model, reason string
	run           int64
	paused        bool
}

func (h upgradeQualityHistory) validatePreview(got []upgradeImpact) error {
	want := []upgradeImpact{
		{"gpt-5", "manual", h.work, true},
		{"gpt-5", "fingerprint", 101, true},
		{"gpt-5-mini", "fingerprint", 103, false}, // no configured route
	}
	if len(got) != len(want) {
		return fmt.Errorf("preview returned %d reasons, want %d", len(got), len(want))
	}
	for _, item := range want {
		if !slices.Contains(got, item) {
			return fmt.Errorf("missing preview evidence: %+v", item)
		}
	}
	return nil
}

func (h upgradeQualityHistory) checkPreview(t *testing.T, db *sql.DB) {
	t.Helper()
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM codex_quality_settings WHERE id=1 AND policy='notify_only' AND NOT needs_confirmation")
	requireUpgradeCount(t, db, 1, `SELECT COUNT(*) FROM desktop_notification_claims c JOIN workspace_notifications n ON n.id=c.notification_id
 WHERE n.id=? AND n.kind='fingerprint_released' AND n.source_id=102`, h.legacyCursor)
	rows, err := db.QueryContext(t.Context(), qualityClosurePreview)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []upgradeImpact
	for rows.Next() {
		var station, group int64
		var hash string
		var row upgradeImpact
		if err := rows.Scan(&station, &group, &hash, &row.model, &row.reason, &row.run, &row.paused); err != nil {
			t.Fatal(err)
		}
		if station != h.station || group != h.group || hash != fmt.Sprintf("%X", sha256.Sum256([]byte("remote:21"))) {
			t.Fatal("preview changed legacy remote identity")
		}
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := h.validatePreview(got); err != nil {
		t.Fatal(err)
	}
}

func validateUpgradeAudit(rows, baseline []string) error {
	if !slices.ContainsFunc(rows, regexp.MustCompile("^epoch:[0-9a-f]{64}$").MatchString) {
		return fmt.Errorf("rollback blocked: missing quality manifest or epoch")
	}
	if baseline != nil && !slices.Equal(rows, baseline) {
		return fmt.Errorf("rollback blocked: quality manifest changed")
	}
	return nil
}

func upgradeAudit(t *testing.T, db *sql.DB, baseline []string) []string {
	t.Helper()
	requireUpgradeCount(t, db, 0, "SELECT COUNT(*) FROM quality_closures WHERE active=1")
	rows := rollbackManifest(t, db)
	if err := validateUpgradeAudit(rows, baseline); err != nil {
		t.Fatal(err)
	}
	return rows
}

const upgradeSubscriber = "00000000-0000-4000-8000-000000000001"
const upgradeDesktopQuery = "?after=0&subscriber=" + upgradeSubscriber

// Seed only legacy tables. The old process itself judges the work, releases
// one fingerprint and claims the desktop event. No sampler or upstream runs.
func seedUpgradeQuality(t *testing.T, db *sql.DB, st stationView) upgradeQualityHistory {
	t.Helper()
	h := upgradeQualityHistory{station: st.ID, group: st.Groups[0].ID}
	write := historyListWriter(t, db)
	write("UPDATE station_groups SET name='21' WHERE id=?", h.group)
	write(`INSERT INTO station_group_models(group_id,base_url,models_json) VALUES(?,?,JSON_ARRAY('gpt-5','gpt-5.4','gpt-5-mini'))
 ON DUPLICATE KEY UPDATE base_url=VALUES(base_url),models_json=VALUES(models_json)`, h.group, st.BaseURL)
	write(`INSERT INTO codex_model_routes(id,routes_json) VALUES(1,?)
 ON DUPLICATE KEY UPDATE routes_json=VALUES(routes_json)`, mustJSON(t, map[string]int64{"gpt-5": h.group, "gpt-5.4": h.group}))
	write("INSERT INTO codex_model_route_channels(model,position,group_id) VALUES('gpt-5',0,?),('gpt-5.4',0,?)", h.group, h.group)
	write("UPDATE codex_quality_settings SET policy='notify_only',needs_confirmation=0 WHERE id=1")
	write("UPDATE pelican_recovery_settings SET enabled=0 WHERE id=1")
	h.work = saveCodexRouteTestWork(t, db, h.group, "gpt-5", "2026-12-08T00:00:00Z")
	h.pending = saveCodexRouteTestWork(t, db, h.group, "gpt-5", "2026-12-09T00:00:00Z")
	for i, model := range []string{"gpt-5", "gpt-5.4", "gpt-5-mini"} {
		id := int64(101 + i)
		result := syntheticFingerprint(false)
		result.Ranking[0].ID, result.Ranking[1].ID = "gpt-5.1", model
		result.RequestedMatch, result.RequestedRank, result.CandidateCount = "exact", 2, 2
		result.PackageVersion, result.Calibration = "synthetic-legacy", "calibrated"
		write(`INSERT INTO model_fingerprint_runs(id,submission_id,station_id,group_id,model,initiator,accepted_instance,base_url,
 source_egress_json,sampling_egress_json,parameters_json,question_set_sha256,package_version,price_json,result_json,
 queue_timeout_ms,total_timeout_ms,idle_timeout_ms,status,started_at,finished_at)
 VALUES(?,UUID(),?,?,?,'manual',REPEAT('a',32),?,'{}','{}','{}',?,?,'{}',?,60000,60000,30000,'success',CURRENT_TIMESTAMP(3),CURRENT_TIMESTAMP(3))`,
			id, h.station, h.group, model, st.BaseURL, fingerprintQuestionSetSHA256, result.PackageVersion, mustJSON(t, result))
		evidence := fingerprintEvidence{
			Avoiding: true, AffectingRunID: id, LastRunID: id, EffectiveRunID: id,
			EffectiveVerdict: "mismatch", LastVerdict: "mismatch", Paused: true,
		}
		decision := fingerprintDecision{fingerprintEvidence: evidence, Verdict: "mismatch", ConfidencePercent: 90}
		write(`INSERT INTO model_fingerprint_evidence(run_id,cycle,identity_hash,automatic,ordinary,decision) VALUES(?,1,REPEAT('a',64),0,0,?)`, id, mustJSON(t, decision))
		write(`INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms) VALUES(?,?,?,?,1,?,0)`, h.station, h.group, model, mustJSON(t, evidence), id)
	}
	return h
}

func upgradeRead(t *testing.T, b sharedWorkbench, path string, out any) {
	t.Helper()
	if err := json.Unmarshal(b.call(t, http.MethodGet, path, nil, http.StatusOK), out); err != nil {
		t.Fatal(err)
	}
}

func upgradeDesktop(t *testing.T, b sharedWorkbench, query string) desktopPage {
	t.Helper()
	var page desktopPage
	upgradeRead(t, b, "/api/notifications/browser"+query, &page)
	if page.More {
		t.Fatal("unexpected desktop pagination")
	}
	return page
}

func (h *upgradeQualityHistory) legacyActions(t *testing.T, b sharedWorkbench) {
	t.Helper()
	b.call(t, http.MethodPost, fmt.Sprintf("/api/runs/%d/judgment", h.work), map[string]string{"judgment": "fail"}, 200)
	b.call(t, http.MethodPost, "/api/notifications/subscriptions", map[string]any{"channel": "browser", "enabled": true, "events": []string{"fingerprint_released"}}, 200)
	b.call(t, http.MethodPost, "/api/model-fingerprint/action", map[string]any{
		"station_id": h.station, "group_id": h.group, "model": "gpt-5.4", "action": "release",
		"confirmed": true, "reason": "verified", "last_run_id": 102, "affecting_run_id": 102,
	}, 200)
	page := upgradeDesktop(t, b, "?after=0")
	if len(page.Items) != 1 || page.Items[0].Event != "fingerprint_released" || page.Items[0].Result != "resolved" || page.Cursor != page.Items[0].ID || page.Cursor <= 0 {
		t.Fatal("missing legacy desktop delivery")
	}
	h.legacyCursor = page.Cursor
	h.checkHistory(t, b, 0, false)
}

func (h upgradeQualityHistory) checkHistory(t *testing.T, b sharedWorkbench, revision int64, released bool) {
	t.Helper()
	var review struct{ Current, Previous runView }
	upgradeRead(t, b, fmt.Sprintf("/api/workbench/review?id=%d", h.work), &review)
	w := review.Current
	if w.ID != h.work || w.GroupID == nil || *w.GroupID != h.group || w.StationID != h.station || w.Model != "gpt-5" ||
		w.Judgment == nil || *w.Judgment != "fail" || w.JudgmentRevision != revision ||
		review.Previous.ID != h.pending || review.Previous.Judgment != nil {
		t.Fatalf("%s lost judged work, revision %d or newer pending work", b.source, revision)
	}
	var page fingerprintHistoryPage
	upgradeRead(t, b, "/api/model-fingerprint/history", &page)
	if len(page.Runs) != 3 || page.HasMore {
		t.Fatal("expected three fingerprint runs")
	}
	for i, model := range []string{"gpt-5-mini", "gpt-5.4", "gpt-5"} {
		run := page.Runs[i]
		var d fingerprintDecision
		var result fingerprintResult
		if run.ID != int64(103-i) || run.StationID != h.station || run.GroupID != h.group || run.Model != model || run.Status != "success" || run.PackageVersion != "synthetic-legacy" ||
			json.Unmarshal(run.Decision, &d) != nil || d.Verdict != "mismatch" || d.AffectingRunID != run.ID || !d.Avoiding ||
			json.Unmarshal(run.Result, &result) != nil || result.RequestedRank != 2 || len(result.Ranking) != 2 || result.Ranking[1].ID != model {
			t.Fatalf("%s lost fingerprint history for %s", b.source, model)
		}
		if !released && run.ID != 102 {
			if len(run.Actions) != 0 {
				t.Fatal("unexpected fingerprint action")
			}
			continue
		}
		if len(run.Actions) != 1 {
			t.Fatal("missing or duplicated release")
		}
		a := run.Actions[0]
		if a.LastRunID != run.ID || a.Action != "release" || a.Reason != "verified" ||
			a.Before == nil || !a.Before.Avoiding || a.Before.AffectingRunID != run.ID ||
			a.After == nil || a.After.Avoiding || a.After.EffectiveVerdict != "released" {
			t.Fatalf("lost release snapshot for fingerprint %d", run.ID)
		}
	}
}

func (h upgradeQualityHistory) checkRoutes(t *testing.T, b sharedWorkbench, state upgradeClosureState) []qualityClosure {
	t.Helper()
	var data struct{ Routes []responsesRoute }
	upgradeRead(t, b, "/api/codex/routes", &data)
	if err := h.validateRoutes(data.Routes, state); err != nil {
		t.Fatalf("%s: %v", b.source, err)
	}
	for _, route := range data.Routes {
		if route.Model == "gpt-5" {
			return route.Channels[0].Closures
		}
	}
	return nil
}

func (h upgradeQualityHistory) firstUpgrade(t *testing.T, db *sql.DB, b sharedWorkbench) []qualityClosure {
	t.Helper()
	h.checkHistory(t, b, 1, false)
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM quality_closure_upgrade WHERE id=1")
	requireUpgradeCount(t, db, 3, "SELECT COUNT(*) FROM quality_closures")
	requireUpgradeCount(t, db, 3, `SELECT COUNT(*) FROM quality_closures WHERE station_id=? AND group_id=? AND group_key=UNHEX(SHA2('remote:21',256))
 AND active=1 AND ((model='gpt-5' AND reason='manual' AND run_id=?) OR (model='gpt-5' AND reason='fingerprint' AND run_id=101)
 OR (model='gpt-5-mini' AND reason='fingerprint' AND run_id=103))`, h.station, h.group, h.work)
	if page := upgradeDesktop(t, b, ""); !page.Independent || page.Cursor != h.legacyCursor {
		t.Fatal("lost legacy notification watermark")
	}
	if page := upgradeDesktop(t, b, fmt.Sprintf("%s&legacy_through=%d", upgradeDesktopQuery, h.legacyCursor)); len(page.Items) != 0 || page.Cursor != h.legacyCursor {
		t.Fatal("legacy desktop claim replayed")
	}
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM desktop_notification_node_cursors WHERE subscriber=? AND through_id=?", upgradeSubscriber, h.legacyCursor)
	return h.checkRoutes(t, b, bothClosed)
}

func upgradeBrowserAlias(t *testing.T, s *store, conn relayConnection, st stationView) {
	t.Helper()
	current, err := s.loadRelayConnection(conn.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Keep the same account, group and dedicated key when the synthetic
	// browser snapshot replaces the historical name with an official ID.
	saved, err := s.saveRelayGroup(t.Context(), relayGroupInput{
		ConnectionID: conn.ID, Revision: current.Revision, Browser: true, BrowserStationID: st.ID,
		StableID: true, LocalGroupID: st.Groups[0].ID, Name: "21", RemoteID: "sub2api:21", RemoteKeyID: "314",
		BrowserSnapshotKeys: []string{"314"}, Model: "gpt-5", APIKey: "browser-fixture-key", Multiplier: 1.25, BrowserMultiplierMissing: true,
	})
	if err != nil || saved.ID != st.Groups[0].ID {
		t.Fatal("legacy browser binding did not upgrade in place", err)
	}
}

func (h upgradeQualityHistory) restore(t *testing.T, b sharedWorkbench, db *sql.DB, model, reason string, run int64) {
	t.Helper()
	var revision int64
	if err := db.QueryRowContext(t.Context(), `SELECT revision FROM quality_closures WHERE station_id=? AND group_id=? AND group_key=UNHEX(SHA2('remote:21',256))
 AND model=? AND reason=? AND run_id=? AND active=1`, h.station, h.group, model, reason, run).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	b.call(t, http.MethodPost, "/api/workbench/quality/restore", map[string]any{
		"station_id": h.station, "group_id": h.group, "model": model, "reason": reason, "revision": revision,
	}, 200)
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM quality_closures WHERE revision=? AND restored_at IS NOT NULL AND restore_stamp IS NOT NULL AND NOT superseded", revision)
}

func (h *upgradeQualityHistory) candidateActions(t *testing.T, b sharedWorkbench, db *sql.DB, initial []qualityClosure) {
	t.Helper()
	if !slices.Equal(initial, h.checkRoutes(t, b, bothClosed)) {
		t.Fatal("remote alias replaced initial closure revisions")
	}
	path := fmt.Sprintf("/api/runs/%d/judgment", h.work)
	b.call(t, http.MethodPost, path, map[string]any{"judgment": "pass", "judgment_revision": 1}, 200)
	b.call(t, http.MethodPost, path, map[string]any{"judgment": "fail", "judgment_revision": 2}, 200)
	h.checkHistory(t, b, 3, false)
	for _, c := range initial {
		if c.Reason == "manual" {
			requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM quality_closures WHERE revision=? AND superseded AND restored_at IS NULL", c.Revision)
		}
	}
	h.restore(t, b, db, "gpt-5", "manual", h.work)
	h.checkRoutes(t, b, fingerprintClosed)
	h.restore(t, b, db, "gpt-5-mini", "fingerprint", 103)
	h.restore(t, b, db, "gpt-5", "fingerprint", 101)
	h.checkRoutes(t, b, allRestored)
	page := upgradeDesktop(t, b, upgradeDesktopQuery)
	if len(page.Items) != 2 {
		t.Fatalf("got %d desktop releases, want two", len(page.Items))
	}
	h.cursor = h.legacyCursor
	sources := [...]int64{103, 101}
	for i, event := range page.Items {
		if event.ID <= h.cursor || event.Event != "fingerprint_released" || event.Result != "resolved" {
			t.Fatal("desktop release missing, repeated or out of order")
		}
		requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM workspace_notifications WHERE id=? AND kind='fingerprint_released' AND source_id=?", event.ID, sources[i])
		h.cursor = event.ID
	}
	if page.Cursor != h.cursor {
		t.Fatal("desktop cursor did not reach last release")
	}
	t.Log("quality: same remote identity, judgment 1 -> 3, manual and fingerprint restored separately; legacy claim skipped and two new releases delivered")
}

func (h upgradeQualityHistory) checkRestored(t *testing.T, b sharedWorkbench) {
	t.Helper()
	h.checkHistory(t, b, 3, true)
	h.checkRoutes(t, b, allRestored)
	if page := upgradeDesktop(t, b, upgradeDesktopQuery); page.Cursor != h.cursor || len(page.Items) != 0 {
		t.Fatal("desktop replay after restart or restore")
	}
}

func (h upgradeQualityHistory) snapshot(t *testing.T, db *sql.DB) func(*sql.DB) {
	t.Helper()
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM quality_closure_upgrade WHERE id=1")
	requireUpgradeCount(t, db, 4, "SELECT COUNT(*) FROM quality_closures")
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM desktop_notification_claims WHERE notification_id=?", h.legacyCursor)
	requireUpgradeCount(t, db, 3, "SELECT COUNT(*) FROM quality_closures WHERE restored_at IS NOT NULL AND restore_stamp IS NOT NULL")
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM run_judgment_revisions WHERE run_id=? AND revision=3", h.work)
	requireUpgradeCount(t, db, 1, `SELECT COUNT(*) FROM quality_group_aliases WHERE station_id=? AND remote_key=UNHEX(SHA2('remote:sub2api:21',256)) AND group_key=UNHEX(SHA2('remote:21',256))`, h.station)
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM desktop_notification_node_cursors WHERE subscriber=? AND through_id=?", upgradeSubscriber, h.cursor)
	read := func(db *sql.DB) [][]string {
		return [][]string{
			preflightTestRows(t, db, "SELECT id FROM quality_closure_upgrade ORDER BY id"),
			preflightTestRows(t, db, `SELECT JSON_ARRAY(revision,station_id,group_id,HEX(group_key),model,reason,run_id,superseded,closed_at,restored_at,HEX(restore_stamp)) FROM quality_closures ORDER BY revision`),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(station_id,HEX(remote_key),HEX(group_key)) FROM quality_group_aliases ORDER BY station_id,remote_key"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(run_id,revision) FROM run_judgment_revisions ORDER BY run_id"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(id,affecting_run_id,last_run_id,action,reason,snapshot) FROM model_fingerprint_actions ORDER BY id"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(run_id,identity_hash,cycle,decision) FROM model_fingerprint_evidence ORDER BY run_id"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(id,model,package_version,SHA2(result_json,256)) FROM model_fingerprint_runs ORDER BY id"),
			preflightTestRows(t, db, "SELECT notification_id FROM desktop_notification_claims ORDER BY notification_id"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(source_node_id,subscriber,through_id) FROM desktop_notification_node_cursors ORDER BY source_node_id,subscriber"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(notification_id,source_node_id) FROM workspace_notification_origins ORDER BY notification_id"),
			preflightTestRows(t, db, "SELECT JSON_ARRAY(subscriber,through_id) FROM desktop_notification_cursors ORDER BY subscriber"),
		}
	}
	want := read(db)
	return func(db *sql.DB) {
		t.Helper()
		if !reflect.DeepEqual(want, read(db)) {
			t.Fatal("quality closure, alias, judgment revision, fingerprint action or desktop state changed")
		}
	}
}

// The isolated legacy client has no extension or UI. Only the unconfigured
// relay request may write. Desktop GETs also write claims and must not pass.
func allowRollbackRequest(method, path string) bool {
	if method == http.MethodPost {
		return path == "/v1/responses"
	}
	return method == http.MethodGet && slices.Contains([]string{
		"/api/relay/sync/status", "/api/codex/requests", "/api/group-rankings",
		"/api/workbench/review", "/api/model-fingerprint/history",
	}, path)
}

func requireUpgradeIsolation(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, table := range []string{"auto_pelican_settings", "pelican_recovery_settings", "model_fingerprint_policy"} {
		requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM "+table+" WHERE id=1 AND NOT enabled")
	}
	requireUpgradeCount(t, db, 0, "SELECT COUNT(*) FROM auto_pelican_targets")
	requireUpgradeCount(t, db, 0, "SELECT COUNT(*) FROM model_fingerprint_runs WHERE status IN ('queued','running')")
	upgradeRequireNoPending(t, db)
}
