package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTestCutover(t *testing.T, dir string, target databaseTarget, node string) {
	t.Helper()
	proof := endpointCutover{DatabaseID: target.DatabaseID, Nodes: []string{node}, OldFenced: true, WritesBlocked: true, Drained: true, Expires: time.Now().Add(10 * time.Minute)}
	writeCutoverFile(t, dir, proof)
}

func writeCutoverFile(t *testing.T, dir string, proof any) {
	t.Helper()
	data, err := json.Marshal(proof)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "endpoint-upgrade.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
}

func startTestUpgrade(t *testing.T, db *sql.DB, target databaseTarget, key []byte) (*store, error) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "access-password"), []byte(t.Name()), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := connectStore(t.Context(), db, key)
	if err != nil {
		t.Fatal(err)
	}
	s.nodeID = "node-a"
	writeTestCutover(t, dir, target, s.nodeID)
	if err := s.verifyDatabase(t.Context(), target); err != nil {
		s.conn.Close()
		t.Fatal(err)
	}
	return s, s.startWithConfig(t.Context(), target.Database, dir)
}

func TestEndpointFreshStartupMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{42}, 32)
	target := enrollTestDatabase(t, db, key)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "access-password"), []byte(t.Name()), 0600); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"active", "frozen"} {
		s, err := connectStore(t.Context(), db, key)
		if err != nil {
			t.Fatal(err)
		}
		s.nodeID = "node-a"
		if err := s.verifyDatabase(t.Context(), target); err != nil {
			t.Fatal(err)
		}
		if err := s.startWithConfig(t.Context(), target.Database, dir); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		var phase string
		if err := db.QueryRow(`SELECT phase FROM endpoint_migration WHERE id=1`).Scan(&phase); err != nil || phase != want {
			t.Fatalf("phase %q, want %q: %v", phase, want, err)
		}
		if phase == "active" {
			if _, err := s.changeEndpointFreeze(t.Context(), true); err != nil {
				t.Fatal(err)
			}
		}
		s.close()
	}
}

func TestEndpointUpgradeStartupMySQL(t *testing.T) {
	s, peer, db := testNodePair(t)
	saveCodexFixtureGroup(t, s, "primary", "gpt-5.5")
	s.endpointCheck = func(context.Context, string) error { return nil }
	dir := t.TempDir()
	path := filepath.Join(dir, "endpoint-upgrade.json")
	proof := endpointCutover{DatabaseID: s.target.DatabaseID, Nodes: []string{peer.nodeID, s.nodeID}, OldFenced: true, WritesBlocked: true, Drained: true, Expires: time.Now().Add(10 * time.Minute)}
	write := func(c endpointCutover) {
		writeCutoverFile(t, dir, c)
	}
	check := func(want error, phase string) {
		t.Helper()
		if err := s.upgradeEndpoints(t.Context(), dir); !errors.Is(err, want) {
			t.Fatalf("upgrade: %v, want %v", err, want)
		}
		var got string
		if err := db.QueryRow(`SELECT phase FROM endpoint_migration WHERE id=1`).Scan(&got); err != nil || got != phase {
			t.Fatalf("phase %q, want %q: %v", got, phase, err)
		}
	}
	check(endpointNeedsReview, "prepared")
	var before, after int64
	if err := db.QueryRow(`SELECT id FROM station_endpoints WHERE is_default`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*endpointCutover){
		func(c *endpointCutover) { c.OldFenced = false }, func(c *endpointCutover) { c.DatabaseID = "wrong" }, func(c *endpointCutover) { c.Expires = time.Now().Add(-time.Minute) }, func(c *endpointCutover) { c.Nodes = []string{s.nodeID, s.nodeID} },
	} {
		c := proof
		change(&c)
		write(c)
		check(endpointNeedsReview, "prepared")
	}
	s.serviceNodes = []serviceNode{{ID: s.nodeID}, {ID: peer.nodeID}}
	incomplete := proof
	incomplete.Nodes = []string{s.nodeID}
	write(incomplete)
	check(endpointNeedsReview, "prepared")
	write(proof)
	if _, err := db.Exec(`UPDATE relay_sync_batch SET state='invalid' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	check(migrationBusy, "prepared")
	if _, err := db.Exec(`UPDATE relay_sync_batch SET state='' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	s.endpointCheck = func(context.Context, string) error { return errRelayAddress }
	check(endpointNeedsReview, "prepared")
	s.endpointCheck = func(context.Context, string) error {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return nil
	}
	check(endpointNeedsReview, "prepared")
	write(proof)
	s.endpointCheck = func(context.Context, string) error { return nil }
	peer.close()

	check(nil, "active")
	check(nil, "active")
	if err := db.QueryRow(`SELECT id FROM station_endpoints WHERE is_default AND authorized AND enabled AND verified`).Scan(&after); err != nil || before != after {
		t.Fatalf("default not retained: %v", err)
	}
}

// Only the database identity may exist without triggering the upgrade gate.
func TestIndependentStartupPartialRestoreMySQL(t *testing.T) {
	for _, tc := range []struct{ table, columns, values string }{
		{"relay_sync_batch", "id TINYINT PRIMARY KEY,state LONGBLOB NOT NULL", "1,'{}'"},
		{"relay_node_sync_batch", "node_id VARBINARY(128) PRIMARY KEY,state LONGBLOB NOT NULL", "'b','{}'"},
		{"relay_node_sync_progress", "node_id VARBINARY(128),connection_id BIGINT,expires_ms BIGINT,pending BOOLEAN,state LONGBLOB,PRIMARY KEY(node_id,connection_id)", "'b',1,0,1,'{}'"},
		{"relay_key_operations", "operation_id VARBINARY(128) PRIMARY KEY,connection_id BIGINT,active_group_hash BINARY(32),status ENUM('unknown','completed','cleared'),remote_key_id TEXT,key_ciphertext MEDIUMBLOB", "'operation',1,NULL,'unknown','',NULL"},
	} {
		t.Run(tc.table, func(t *testing.T) {
			db := newTestDatabase(t)
			key := bytes.Repeat([]byte{42}, 32)
			target := enrollTestDatabase(t, db, key)
			exec := historyListWriter(t, db)
			exec("CREATE TABLE " + tc.table + " (" + tc.columns + ")")
			exec("INSERT INTO " + tc.table + " VALUES (" + tc.values + ")")
			s, err := startTestStoreOnNode(t, db, target, key, "a")
			if err == nil {
				s.close()
			}
			if !errors.Is(err, endpointNeedsReview) {
				t.Errorf("partial restore without proof: %v", err)
			}
			if len(preflightTestRows(t, db, "SHOW TABLES")) != 2 || len(preflightTestRows(t, db, "SELECT 1 FROM "+tc.table)) != 1 {
				t.Fatal("startup modified partial restore")
			}
		})
	}
}

// An empty station table is still an upgrade. No other node has to start
// before the designated migrator; rollback invalidates the recorded cutover.
func TestIndependentStartupCutoverMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{42}, 32)
	target := enrollTestDatabase(t, db, key)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "access-password"), []byte(t.Name()), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE stations(id BIGINT PRIMARY KEY AUTO_INCREMENT,name TEXT NOT NULL,base_url TEXT NOT NULL,model TEXT NOT NULL,api_key TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	start := func(node string, want error) {
		t.Helper()
		s, err := connectStore(t.Context(), db, key)
		if err != nil {
			t.Fatal(err)
		}
		defer s.conn.Close()
		s.nodeID = node
		s.serviceNodes = []serviceNode{{ID: "a"}, {ID: "b"}}
		if err := s.verifyDatabase(t.Context(), target); err != nil {
			t.Fatal(err)
		}
		err = s.startWithConfig(t.Context(), target.Database, dir)
		if err == nil {
			s.close()
		}
		if !errors.Is(err, want) {
			t.Fatalf("startup: %v, want %v", err, want)
		}
	}
	start("a", endpointNeedsReview)
	path := filepath.Join(dir, "endpoint-upgrade.json")
	proof := map[string]any{"database_id": target.DatabaseID, "nodes": []string{"a", "b"}, "old_fenced": true, "writes_blocked": true, "drained": true, "expires": time.Now().Add(5 * time.Minute)}
	write := func() { writeCutoverFile(t, dir, proof) }
	for _, k := range []string{"old_fenced", "writes_blocked", "drained"} {
		proof[k] = false
		write()
		start("a", endpointNeedsReview)
		proof[k] = true
	}
	if tables := preflightTestRows(t, db, "SHOW TABLES"); len(tables) != 2 {
		t.Fatal("migration wrote before cutover confirmation")
	}
	write()
	start("a", nil)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	start("b", nil)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status) VALUES('old','m','g',NOW(),'running')`); err != nil {
		t.Fatal(err)
	}
	if err := applyRequestRollback(t, db); err == nil {
		t.Fatal("rollback accepted an unchecked activity")
	}
	start("b", nil)
	if _, err := db.Exec("UPDATE codex_relay_requests SET status='success',finished_at=NOW() WHERE id='old'"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second"} {
		rollbackRequestSnapshots(t, db)
		start("a", endpointNeedsReview)
		write() // Restore the previous file, including the still-valid expiry.
		start("a", endpointNeedsReview)
		var epoch string
		if err := db.QueryRow("SELECT epoch FROM independent_cutover_epoch WHERE id=1").Scan(&epoch); err != nil || len(epoch) != 32 {
			t.Fatal("missing rollback epoch", err)
		}
		proof["rollback_epoch"] = epoch
		write()
		exec := historyListWriter(t, db)
		exec("INSERT INTO codex_relay_requests(id,model,group_name,started_at,status,node_id) VALUES(?,'m','g',NOW(),'active','b')", id)
		start("a", migrationBusy)
		exec("UPDATE codex_relay_requests SET status='error',finished_at=NOW(),protocol='responses',node='b' WHERE status='active'")
		start("a", nil)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		start("b", nil)
	}
}

func TestIndependentRollbackDailyMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	target := a.target
	now := time.Now().UTC()
	day := beijingDay(now).AddDate(0, 0, -2)
	exec := historyListWriter(t, db)
	exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,finished_at,status) VALUES('price','m','g',?,?,'success')`, day, day.Add(time.Second))
	exec("INSERT INTO codex_relay_request_nodes VALUES('price','node-b')")
	exec("INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens) VALUES('price','responses','b',1000,100)")
	exec("INSERT INTO codex_relay_request_costs(request_id,currency,group_multiplier) VALUES('price','USD',1)")
	for _, s := range []*store{a, b} {
		if err := s.rebuildDay(t.Context(), day, true); err != nil {
			t.Fatal(err)
		}
		s.close()
	}
	if len(preflightTestRows(t, db, "SELECT node_id FROM codex_daily_state WHERE complete AND revision=published_revision")) != 2 {
		t.Fatal("missing published days")
	}
	rollbackRequestSnapshots(t, db)
	// Simulate a legacy price fill which does not know about daily revisions.
	exec("UPDATE codex_relay_request_costs SET estimate_amount='1.25',estimate_recorded=1 WHERE request_id='price'")
	var epoch string
	if err := db.QueryRow("SELECT epoch FROM independent_cutover_epoch WHERE id=1").Scan(&epoch); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	proof := endpointCutover{DatabaseID: target.DatabaseID, RollbackEpoch: epoch, Nodes: []string{a.nodeID, b.nodeID}, OldFenced: true, WritesBlocked: true, Drained: true, Expires: now.Add(5 * time.Minute)}
	writeCutoverFile(t, dir, proof)
	if err := os.WriteFile(filepath.Join(dir, "access-password"), []byte(t.Name()), 0600); err != nil {
		t.Fatal(err)
	}
	reader, err := connectStore(t.Context(), db, bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	reader.nodeID = a.nodeID
	if err = reader.verifyDatabase(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	if err = reader.startWithConfig(t.Context(), target.Database, dir); err != nil {
		t.Fatal(err)
	}
	defer reader.close()
	// B stays offline. Its old published day must not hide the changed detail.
	stats, err := reader.codexPeriod(t.Context(), "", "7d", "1d", "", "", now)
	if err != nil || stats.Estimated != 1 || len(stats.Estimates) != 1 || stats.Estimates[0].Amount != "1.25" || len(stats.Trend) != 7 {
		t.Fatal("legacy price fill hidden after re-upgrade", err)
	}
	bucket := stats.Trend[4]
	page, err := reader.codexPeriodRequestsPage(t.Context(), "", "bucket", bucket.From.Format(time.RFC3339Nano), bucket.To.Format(time.RFC3339Nano), "", bucket.Snapshot, 1, 10, 0, now)
	if err != nil || page.Total != 1 || len(page.Requests) != 1 || page.Requests[0].Estimate == nil || page.Requests[0].Estimate.Amount == nil || *page.Requests[0].Estimate.Amount != "1.25" {
		t.Fatal("daily price differs from drill-down", err)
	}
	if len(preflightTestRows(t, db, "SELECT node_id FROM codex_daily_state WHERE NOT complete AND revision=published_revision+1")) != 2 {
		t.Fatal("rollback retained published day revisions")
	}
}
