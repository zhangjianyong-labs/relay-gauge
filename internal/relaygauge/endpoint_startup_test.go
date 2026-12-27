package relaygauge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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
	proof := endpointCutover{DatabaseID: s.target.DatabaseID, Nodes: []string{peer.nodeID, s.nodeID}, OldFenced: true, Expires: time.Now().Add(10 * time.Minute)}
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
	incomplete := proof
	incomplete.Nodes = []string{s.nodeID}
	write(incomplete)
	check(endpointWaiting, "prepared")
	write(proof)
	if _, err := db.Exec(`UPDATE relay_sync_batch SET state='{"Status":"running"}' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	check(endpointWaiting, "prepared")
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
	check(endpointWaiting, "prepared")
	write(incomplete)
	check(nil, "active")
	check(nil, "active")
	if err := db.QueryRow(`SELECT id FROM station_endpoints WHERE is_default AND authorized AND enabled AND verified`).Scan(&after); err != nil || before != after {
		t.Fatalf("default not retained: %v", err)
	}
}
