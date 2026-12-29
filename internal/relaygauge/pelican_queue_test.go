package relaygauge

import (
	"context"
	"database/sql"
	"testing"
)

func setPelicanTestRoutes(t *testing.T, entry *store, targets ...detectionTarget) {
	t.Helper()
	channels := make(map[string][]int64)
	for _, target := range targets {
		channels[target.Model] = append(channels[target.Model], target.GroupID)
	}
	if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockCodexModelRoutes(ctx, tx); err != nil {
			return err
		}
		return writeCodexRouteChannels(ctx, tx, channels)
	}); err != nil {
		t.Fatal(err)
	}
	if err := entry.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func blockPelicanExit(t *testing.T, database *sql.DB, entry *store, target detectionTarget) func() {
	t.Helper()
	if _, err := database.Exec(`INSERT INTO station_egress_settings
		(node_id,station_id,mode,blocked,config_version,sequence_no,fingerprint,snapshot,due_at)
		VALUES (?,?,'fixed',1,1,0,'','{}',0)`, entry.nodeID, target.StationID); err != nil {
		t.Fatal(err)
	}
	configClient(t, entry)(syncURL, "{}", 200)
	return func() {
		if _, err := database.Exec(`DELETE FROM station_egress_settings WHERE node_id=? AND station_id=?`, entry.nodeID, target.StationID); err != nil {
			t.Fatal(err)
		}
		configClient(t, entry)(syncURL, "{}", 200)
	}
}
