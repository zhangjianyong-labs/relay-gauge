package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// Run under the database initialization lock, before creating stations. An
// existing installation with zero stations is still an upgrade, not a new DB.
func (s *store) initializeEndpointMode(ctx context.Context) error {
	if _, err := s.conn.ExecContext(ctx, endpointMigrationDDL); err != nil {
		return err
	}
	_, err := s.conn.ExecContext(ctx, `INSERT IGNORE INTO endpoint_migration(id,phase)
 SELECT 1, IF(EXISTS(SELECT 1 FROM information_schema.tables WHERE table_schema=DATABASE() AND table_name='stations'),'legacy','active')`)
	return err
}

// Only the deployment controller knows that old binaries cannot reconnect.
// Scope its short-lived assertion to this DB and the complete set of nodes.
// Never infer exclusivity from an empty node selector or a quiet queue.
type endpointCutover struct {
	dir           string
	DatabaseID    string    `json:"database_id"`
	Nodes         []string  `json:"nodes"`
	OldFenced     bool      `json:"old_fenced"`
	WritesBlocked bool      `json:"writes_blocked"`
	Drained       bool      `json:"drained"`
	Expires       time.Time `json:"expires"`
}

const endpointNeedsReview = validationError("请核对 endpoint-upgrade.json、旧版隔离、停写、在途排空和预期节点。")

func (s *store) readEndpointCutover(dir string) (*endpointCutover, error) {
	path := filepath.Join(dir, "endpoint-upgrade.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, endpointNeedsReview
	}
	data, err := os.ReadFile(path)
	var c endpointCutover
	if err != nil || json.Unmarshal(data, &c) != nil || !c.OldFenced || !c.WritesBlocked || !c.Drained || c.DatabaseID == "" || c.DatabaseID != s.target.DatabaseID || !slices.Contains(c.Nodes, s.nodeID) || !time.Now().Before(c.Expires) || time.Until(c.Expires) > time.Hour {
		return nil, endpointNeedsReview
	}
	slices.Sort(c.Nodes)
	if c.Nodes[0] == "" || len(slices.Compact(slices.Clone(c.Nodes))) != len(c.Nodes) {
		return nil, endpointNeedsReview
	}
	for _, n := range s.serviceNodes {
		if !slices.Contains(c.Nodes, n.ID) {
			return nil, endpointNeedsReview
		}
	}
	c.dir = dir
	return &c, nil
}

func (s *store) confirmCutover(c *endpointCutover) error {
	current, err := s.readEndpointCutover(c.dir)
	if err != nil || current == nil || !current.Expires.Equal(c.Expires) || !slices.Equal(current.Nodes, c.Nodes) {
		return endpointNeedsReview
	}
	return nil
}

// Run under the initialization lock before any schema or recovery writes.
// Only an empty install may start without proof or a completed cutover.
func (s *store) startupCutover(ctx context.Context, dir string) (bool, *endpointCutover, error) {
	var id string
	err := s.conn.QueryRowContext(ctx, "SELECT database_id FROM independent_node_cutover WHERE id=1").Scan(&id)
	if err == nil {
		if id != s.target.DatabaseID {
			return false, nil, endpointNeedsReview
		}
		return false, nil, nil
	}
	if missingTable(err) {
		var existing bool
		if err := s.conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM information_schema.tables
		 WHERE table_schema=DATABASE() AND table_name IN ('stations','runs','codex_relay_requests','model_fingerprint_runs',
		 'endpoint_migration','relay_sync_batch','relay_browser_progress','independent_legacy_activity'))`).Scan(&existing); err != nil {
			return false, nil, err
		}
		if !existing {
			return true, nil, nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, nil, err
	}
	if dir == "" {
		return false, nil, endpointNeedsReview
	}
	c, err := s.readEndpointCutover(dir)
	if err != nil || c == nil {
		return false, nil, endpointNeedsReview
	}
	return true, c, nil
}

func (s *store) completeCutover(ctx context.Context, c *endpointCutover) error {
	return inTransaction(ctx, s.conn, func(ctx context.Context, tx *sql.Tx) error {
		if c != nil {
			if err := s.checkCutover(ctx, tx, c, true); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO independent_node_cutover(id,database_id) VALUES(1,?)", s.target.DatabaseID)
		return err
	})
}

func (s *store) checkCutover(ctx context.Context, tx *sql.Tx, c *endpointCutover, mark bool) error {
	if err := endpointJobsDrained(ctx, tx, mark); err != nil {
		return err
	}
	// The scan may take long enough for the confirmation to expire. A
	// revoked assertion rolls back the entire transaction, including marks.
	return s.confirmCutover(c)
}

func (s *store) upgradeEndpoints(ctx context.Context, dir string) error {
	var phase string
	if err := s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT phase FROM endpoint_migration WHERE id=1`).Scan(&phase)
	}); err != nil {
		return err
	}
	if phase == "active" || phase == "frozen" {
		return nil
	}
	c, err := s.readEndpointCutover(dir)
	if err != nil {
		return err
	}
	if c != nil {
		// Refuse before resolution and shadow writes if the evidence changed.
		if err := s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			return s.checkCutover(ctx, tx, c, false)
		}); err != nil {
			return err
		}
	}
	if phase == "legacy" || c != nil {
		if _, err := s.endpointMigration(ctx, endpointMigrationInput{Action: "prepare"}); err != nil {
			return err
		}
	}
	if c == nil {
		return endpointNeedsReview
	}
	_, err = s.endpointMigration(ctx, endpointMigrationInput{Action: "activate", cutover: c})
	return err
}

func (s *store) startEndpointUpgrade(dir string) {
	ctx, cancel := context.WithTimeout(s.ctx, storeTimeout)
	defer cancel()
	err := s.upgradeEndpoints(ctx, dir)
	if err == nil {
		return
	}
	slog.Warn("endpoint.upgrade_pending", "event", "endpoint.upgrade_pending")
}
