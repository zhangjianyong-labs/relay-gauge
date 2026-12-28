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
		t.Helper()
		data, err := json.Marshal(c)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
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

// A partially restored database with only a sync checkpoint is not empty.
func TestIndependentStartupPartialRestoreMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{42}, 32)
	target := enrollTestDatabase(t, db, key)
	if _, err := db.Exec("CREATE TABLE relay_sync_batch (id TINYINT PRIMARY KEY,state LONGBLOB NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	s, err := connectStore(t.Context(), db, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.conn.Close()
	if err = s.verifyDatabase(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.startupCutover(t.Context(), t.TempDir()); !errors.Is(err, endpointNeedsReview) {
		t.Fatalf("partial restore without proof: %v", err)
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
	write := func() {
		data, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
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
	rollbackRequestSnapshots(t, db)
	start("a", endpointNeedsReview)
	write()
	start("a", nil)
}
