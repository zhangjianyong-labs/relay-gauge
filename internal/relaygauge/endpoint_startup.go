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
	dir        string
	DatabaseID string    `json:"database_id"`
	Nodes      []string  `json:"nodes"`
	OldFenced  bool      `json:"old_fenced"`
	Expires    time.Time `json:"expires"`
}

const endpointNeedsReview = validationError("请核对旧版隔离、预期节点和端点迁移异常。")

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
	if err != nil || json.Unmarshal(data, &c) != nil || !c.OldFenced || c.DatabaseID == "" || c.DatabaseID != s.target.DatabaseID || !slices.Contains(c.Nodes, s.nodeID) || !time.Now().Before(c.Expires) || time.Until(c.Expires) > time.Hour {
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

func (s *store) checkCutover(ctx context.Context, tx *sql.Tx, c *endpointCutover) error {
	rows, err := tx.QueryContext(ctx, `SELECT node_id,instance_id FROM endpoint_workers
 WHERE IS_USED_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii),instance_id)) IS NOT NULL ORDER BY node_id FOR UPDATE`, instanceLockPrefix)
	if err != nil {
		return err
	}
	defer rows.Close()
	var nodes []string
	for rows.Next() {
		var node, instance string
		if err := rows.Scan(&node, &instance); err != nil {
			return err
		}
		if node == s.nodeID && instance != s.instanceID {
			return endpointNeedsReview
		}
		nodes = append(nodes, node)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	slices.Sort(nodes)
	if !slices.Equal(nodes, c.Nodes) {
		return endpointWaiting
	}
	current, err := s.readEndpointCutover(c.dir)
	if err != nil || current == nil || !current.Expires.Equal(c.Expires) || !slices.Equal(current.Nodes, c.Nodes) {
		return endpointNeedsReview
	}
	if err := s.endpointJobsDrained(ctx, tx); err != nil {
		return endpointWaiting
	}
	return nil
}

const endpointWaiting = validationError("等待预期节点及任务排空。")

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
		// Avoid repeating resolution and shadow writes while waiting for peers.
		if err := s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			return s.checkCutover(ctx, tx, c)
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
	// Give an isolated rollout a chance to commit before schedulers and
	// request traffic start. Never hold up serving for a missing peer.
	attempt := func(ctx context.Context) bool {
		err := s.upgradeEndpoints(ctx, dir)
		if err == nil {
			return true
		}
		if errors.Is(err, endpointNeedsReview) {
			slog.Warn("endpoint.upgrade_pending", "event", "endpoint.upgrade_pending")
			return true
		}
		return false
	}
	ctx, cancel := context.WithTimeout(s.ctx, 8*time.Second)
	defer cancel()
	if attempt(ctx) {
		return
	}
	s.group.Go(func() {
		ctx, cancel := context.WithTimeout(s.ctx, 5*time.Minute)
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				if s.ctx.Err() == nil {
					slog.Warn("endpoint.upgrade_pending", "event", "endpoint.upgrade_pending")
				}
				return
			case <-time.After(15 * time.Second):
				if attempt(ctx) {
					return
				}
			}
		}
	})
}
