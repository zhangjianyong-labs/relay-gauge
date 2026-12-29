package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Admission and station completion are the only changes to batch membership.
// The durable set is unordered: it grants no lease, slot or permission to run.
type relayBatchCheckpoint struct {
	Stamp            string `json:",omitempty"`
	ID               string
	Total, Processed int
	RetryStationID   int64
	UpdatedAt        time.Time
	Results          []relaySyncResult
	Remaining        []int64
}

const errBatchUnverified = validationError("本节点同步断点待核实，请重启本节点后查看恢复结果。")

func (s *relayService) syncStateError() error {
	if s.batchUnverified.Load() {
		return errBatchUnverified
	}
	return s.syncInitErr
}

// The job lock (or service lock for admission) serializes checkpoint writes.
// Even resetting a queued station can leave the batch ID and members unchanged.
// Only a lost COMMIT acknowledgement warrants a current read of this write.
func (s *relayService) batchTransaction(parent context.Context, job *relaySyncJob, change func(context.Context, *sql.Tx) error) error {
	stamp := rand.Text()
	ready := false
	err := s.db.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		if change != nil {
			if err := change(ctx, tx); err != nil {
				return err
			}
		}
		if err := s.saveBatch(ctx, tx, job, stamp); err != nil {
			return err
		}
		ready = job.ID != "" && s.db.nodeID != ""
		return nil
	})
	if err == nil || !ready {
		return err
	}
	saved, check := s.readBatchStamp()
	if check != nil {
		// Without a reliable read, no later station or admission may overwrite
		// the evidence. Startup restores both the batch and its history.
		s.batchUnverified.Store(true)
		return errBatchUnverified
	}
	if saved == stamp {
		return nil
	}
	return err
}

// Read on a separate, verified session: the writer must never confirm its
// own uncommitted row. FOR SHARE waits for the original transaction to end.
func (s *relayService) readBatchStamp() (string, error) {
	ctx, cancel := context.WithTimeout(s.db.ctx, storeTimeout)
	defer cancel()
	conn, err := s.db.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if err := s.db.checkWorkbenchSession(ctx, conn, nil); err != nil {
		return "", err
	}
	var data []byte
	err = conn.QueryRowContext(ctx, "SELECT state FROM relay_node_sync_batch WHERE node_id=? FOR SHARE", s.db.nodeID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var saved struct{ Stamp string }
	if err := json.Unmarshal(data, &saved); err != nil {
		return "", err
	}
	return saved.Stamp, nil
}

func (s *relayService) saveBatch(ctx context.Context, tx *sql.Tx, j *relaySyncJob, stamp string) error {
	if j.ID == "" || s.db.nodeID == "" {
		return nil
	}
	b := relayBatchCheckpoint{Stamp: stamp, ID: j.ID, Total: j.Total, Processed: j.Processed, RetryStationID: j.RetryStationID, UpdatedAt: j.UpdatedAt, Results: j.Results}
	for _, a := range j.active {
		b.Remaining = append(b.Remaining, a.ConnectionID)
	}
	for _, c := range j.pending {
		b.Remaining = append(b.Remaining, c.ID)
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO relay_node_sync_batch(node_id,state) VALUES (?,?) AS v ON DUPLICATE KEY UPDATE state=v.state`, s.db.nodeID, data)
	return err
}

// Called once at service startup, never from a progress poll. Only the original
// stable node can see its checkpoint; dispatch requires an explicit start.
func (s *relayService) restoreSync(ctx context.Context, tx *sql.Tx) error {
	var data []byte
	if err := tx.QueryRowContext(ctx, "SELECT state FROM relay_sync_batch WHERE id=1").Scan(&data); err != nil {
		return err
	}
	if len(data) > 0 {
		var old struct {
			StationResultsSaved bool
			UpdatedAt           time.Time
			Results             []relaySyncResult
		}
		if err := json.Unmarshal(data, &old); err != nil {
			return err
		}
		if !old.StationResultsSaved {
			if err := seedLegacyStationResults(ctx, tx, &relaySyncJob{Results: old.Results, UpdatedAt: old.UpdatedAt}); err != nil {
				return err
			}
		}
	}
	if err := s.history.read(ctx, tx); err != nil {
		return err
	}
	if s.db.nodeID == "" {
		return nil
	}
	rows, err := tx.QueryContext(ctx, "SELECT connection_id,state FROM relay_node_sync_progress WHERE node_id=? AND pending", s.db.nodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var p browserProgress
		if err := rows.Scan(&id, &data); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &p); err != nil {
			return err
		}
		s.db.showProgress(id, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	err = tx.QueryRowContext(ctx, "SELECT state FROM relay_node_sync_batch WHERE node_id=?", s.db.nodeID).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var b relayBatchCheckpoint
	if err = json.Unmarshal(data, &b); err != nil {
		return err
	}
	j := &relaySyncJob{ID: b.ID, Total: b.Total, Processed: b.Processed, RetryStationID: b.RetryStationID, UpdatedAt: b.UpdatedAt, Results: b.Results, Status: "completed"}
	for _, id := range b.Remaining {
		// Also covers a personal import interrupted before the first group
		// established a station. Never restore a session, page owner or approval.
		var linked bool
		c, err := scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`, CASE WHEN provider=? THEN EXISTS(SELECT 1 FROM relay_newapi_access WHERE connection_id=?)
 WHEN provider=? THEN EXISTS(SELECT 1 FROM relay_nexotoken_access WHERE connection_id=?) ELSE session_ciphertext IS NOT NULL END FROM relay_connections WHERE id=?`, browserNewAPIProvider, id, nexoTokenBrowserSite.provider, id, id), &linked)
		if errors.Is(err, sql.ErrNoRows) {
			j.Processed++
			j.Results = append(j.Results, relaySyncResult{ConnectionID: id, Kind: "station", Status: "skipped", Message: "连接已移除。"})
			continue
		}
		if err != nil {
			return err
		}
		c.Connected = linked
		c.Personal = linked && supportsAccess(c.Provider)
		j.pending = append(j.pending, c)
		j.Status = "paused"
	}
	s.syncJob = j
	return nil
}
