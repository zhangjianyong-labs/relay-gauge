package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Use the real post-rollback proof. A missing or stale proof must not be the
// reason that an unsafe quality history is rejected.
func reupgradeQualityNode(t *testing.T, db *sql.DB) (*store, error) {
	t.Helper()
	target := readTestTarget(t, db)
	proof := endpointCutover{DatabaseID: target.DatabaseID, Nodes: []string{"node-a", "node-b"}, OldFenced: true, WritesBlocked: true, Drained: true, Expires: time.Now().Add(5 * time.Minute)}
	if err := db.QueryRow("SELECT epoch FROM independent_cutover_epoch WHERE id=1").Scan(&proof.RollbackEpoch); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeCutoverFile(t, dir, proof)
	if err := os.WriteFile(filepath.Join(dir, "access-password"), []byte(t.Name()), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := connectStore(t.Context(), db, bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	s.nodeID = "node-a"
	if err := s.verifyDatabase(t.Context(), target); err != nil {
		s.conn.Close()
		t.Fatal(err)
	}
	if err := s.startWithConfig(t.Context(), target.Database, dir); err != nil {
		s.conn.Close()
		return nil, err
	}
	t.Cleanup(s.close)
	return s, nil
}

func qualityRollbackFixture(t *testing.T) (*store, *sql.DB, int64) {
	t.Helper()
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "rollback", qualityModel)
	if err := a.saveCodexModelChannels(qualityModel, []int64{group}); err != nil {
		t.Fatal(err)
	}
	b.close()
	return a, db, group
}

func TestQualityRollbackJudgmentMySQL(t *testing.T) {
	a, db, group := qualityRollbackFixture(t)
	a.close()
	rollbackRequestSnapshots(t, db)
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-10T00:00:00Z")
	exec := historyListWriter(t, db)
	exec("INSERT INTO run_detection(run_id,judgment) VALUES(?,'fail')", work)
	exec("UPDATE workbench_versions SET reviews=reviews+1 WHERE id=1")
	requireQualityRollbackBlocked(t, db, 1)
}

func TestQualityRollbackMarkerMySQL(t *testing.T) {
	a, db, _ := qualityRollbackFixture(t)
	a.close()
	rollbackRequestSnapshots(t, db)
	historyListWriter(t, db)("DELETE FROM quality_closure_upgrade")
	if len(rollbackManifest(t, db)) != 0 {
		t.Fatal("missing quality marker accepted")
	}
	requireQualityRollbackBlocked(t, db, 0)
}

func requireQualityRollbackBlocked(t *testing.T, db *sql.DB, marker int) {
	t.Helper()
	s, err := reupgradeQualityNode(t, db)
	if err == nil {
		routes, err := s.listResponsesRoutes()
		if err != nil || len(routes) != 1 {
			t.Fatalf("unexpected routes: %v", err)
		}
		t.Fatalf("legacy quality change accepted, selected=%d", routes[0].SelectedGroupID)
	}
	if !strings.Contains(err.Error(), "质量") {
		t.Fatal(err)
	}
	requireUpgradeCount(t, db, 0, "SELECT COUNT(*) FROM independent_node_cutover")
	requireUpgradeCount(t, db, marker, "SELECT COUNT(*) FROM quality_closure_upgrade WHERE id=1")
	requireUpgradeCount(t, db, 0, "SELECT COUNT(*) FROM quality_closures")
}

func TestQualityRollbackFingerprintMySQL(t *testing.T) {
	a, db, group := qualityRollbackFixture(t)
	a.close()
	rollbackRequestSnapshots(t, db)
	before := rollbackManifest(t, db)
	historyListWriter(t, db)(`INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms)
		SELECT station_id,id,?,JSON_OBJECT(),1,42,0 FROM station_groups WHERE id=?`, qualityModel, group)
	if len(before) == 0 || slices.Equal(before, rollbackManifest(t, db)) {
		t.Fatal("missed legacy fingerprint evidence")
	}
	requireQualityRollbackBlocked(t, db, 1)
}

func TestQualityRollbackManifestMySQL(t *testing.T) {
	a, db, group := qualityRollbackFixture(t)
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-10T00:00:00Z")
	if err := a.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	routes, err := a.listResponsesRoutes()
	if err != nil || len(routes) != 1 || len(routes[0].Channels) != 1 || len(routes[0].Channels[0].Closures) != 1 {
		t.Fatalf("missing closure: %v", err)
	}
	ch := routes[0].Channels[0]
	restoreChannel(t, a, detectionTarget{ch.StationID, group, qualityModel}, ch.Closures[0], 200)
	a.close()
	rollbackRequestSnapshots(t, db)
	before := rollbackManifest(t, db)
	if len(before) == 0 || !slices.Equal(before, rollbackManifest(t, db)) {
		t.Fatal("empty or unstable rollback baseline")
	}
	// Legacy writes do not advance run_judgment_revisions. Even the same
	// final verdict may now be a new failure rather than the restored one.
	exec := historyListWriter(t, db)
	for _, verdict := range []string{"pass", "fail"} {
		exec("UPDATE run_detection SET judgment=? WHERE run_id=?", verdict, work)
		exec("UPDATE workbench_versions SET reviews=reviews+1 WHERE id=1")
	}
	if slices.Equal(before, rollbackManifest(t, db)) {
		t.Fatal("missed legacy pass then fail on restored work")
	}
}

func rollbackManifest(t *testing.T, db *sql.DB) []string {
	t.Helper()
	script, err := os.ReadFile("../../deploy/quality-rollback-check.sql")
	if err != nil {
		t.Fatal(err)
	}
	return preflightTestRows(t, db, string(script))
}

func TestQualityRollbackRestoredMySQL(t *testing.T) {
	a, b, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	fpToggle(t, a, true)
	fp := fingerprintManualSampler(t, a, a, db, target)(1, 2)
	work := saveCodexRouteTestWork(t, db, target.GroupID, target.Model, "2026-12-10T00:00:00Z")
	for _, verdict := range []string{"pass", "fail"} {
		if err := a.saveDetectionJudgment(work, verdict); err != nil {
			t.Fatal(err)
		}
	}
	check := func(node *store, n int) []qualityClosure {
		t.Helper()
		routes, err := node.listResponsesRoutes()
		if err != nil || len(routes) != 1 || len(routes[0].Channels) != 1 {
			t.Fatalf("missing route: %v", err)
		}
		ch := routes[0].Channels[0]
		if ch.JudgedRunID != work || len(ch.Closures) != n || (routes[0].SelectedGroupID == target.GroupID) != (n == 0) {
			t.Fatal("wrong judgment, closure or selection after rollback")
		}
		return ch.Closures
	}
	old := check(a, 2)
	a.close()
	b.close()
	// Persist an upgraded remote binding and the old progress row. Neither
	// should cause a fresh closure under the new remote ID.
	exec := historyListWriter(t, db)
	exec(`INSERT INTO quality_group_aliases(station_id,remote_key,group_key)
 SELECT station_id,UNHEX(SHA2('remote:official',256)),group_key FROM quality_closures WHERE reason='manual'`)
	hash := relayIdentity("official")
	exec("UPDATE relay_group_bindings SET remote_id='official',remote_hash=? WHERE group_id=?", hash[:], target.GroupID)
	exec(`INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms)
 VALUES(?,?,?,JSON_OBJECT(),1,?,0)`, target.StationID, target.GroupID, target.Model, fp.AffectingRunID)
	rollbackRequestSnapshots(t, db)
	if len(rollbackManifest(t, db)) != 0 {
		t.Fatal("legacy access permitted with active closures")
	}
	// Abort rollback without starting an old process. Only the new version
	// can enforce both revisions and explicitly restore them.
	s, err := reupgradeQualityNode(t, db)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(check(s, 2), old) {
		t.Fatal("rollback replaced evidence")
	}
	for _, v := range old {
		restoreChannel(t, s, target, v, 200)
	}
	s.close()
	rollbackRequestSnapshots(t, db)
	if len(rollbackManifest(t, db)) == 0 {
		t.Fatal("missing restored baseline")
	}
	s, err = reupgradeQualityNode(t, db)
	if err != nil {
		t.Fatal(err)
	}
	check(s, 0)
	check(openQualityNode(t, db, "node-b"), 0)
	requireUpgradeCount(t, db, 2, "SELECT revision FROM run_judgment_revisions WHERE run_id=?", work)
	requireUpgradeCount(t, db, 2, "SELECT COUNT(*) FROM quality_closures WHERE restored_at IS NOT NULL AND restore_stamp IS NOT NULL")
	requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM model_fingerprint_actions WHERE affecting_run_id=? AND action='release'", fp.AffectingRunID)
}
