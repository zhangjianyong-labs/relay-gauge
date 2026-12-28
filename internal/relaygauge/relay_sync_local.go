package relaygauge

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"sync"
	"time"
)

func (job *relaySyncJob) now() time.Time {
	if !job.clock.IsZero() {
		return job.clock
	}
	return time.Now()
}

func (s *relayService) relaySyncBusy(id int64) bool {
	s.mu.Lock()
	job := s.syncJob
	s.mu.Unlock()
	if job == nil {
		return false
	}
	job.mu.RLock()
	defer job.mu.RUnlock()
	return job.Status == "running" && (slices.ContainsFunc(job.active, func(a relaySyncStation) bool { return a.ConnectionID == id }) || slices.ContainsFunc(job.pending, func(c relayConnection) bool { return c.ID == id }))
}

func (s *relayService) resetProgress(id int64) error {
	lock, err := s.lockRelayStation(s.db.ctx, id, false)
	if err != nil {
		return err
	}
	if lock == nil {
		return validationError("站点正在同步，请稍后再试。")
	}
	defer lock.release()
	err = s.db.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM relay_node_sync_progress WHERE node_id=? AND connection_id=?", s.db.nodeID, id)
		return err
	})
	if err == nil {
		s.db.syncProgress.Delete(id)
	}
	return err
}

// Never mutate a live queue before the corresponding credential write commits.
// Lock order is service -> job -> configuration writer -> connection.
func (s *relayService) changeAccessSync(parent context.Context, action string, resetID int64, change func(context.Context, *sql.Tx, *relaySyncJob) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	job := s.syncJob
	next := &relaySyncJob{}
	if job != nil {
		job.mu.Lock()
		defer job.mu.Unlock()
		next.ID, next.Status, next.Total, next.Processed, next.RetryStationID, next.UpdatedAt = job.ID, job.Status, job.Total, job.Processed, job.RetryStationID, job.UpdatedAt
		next.Results, next.active, next.pending = job.Results, job.active, slices.Clone(job.pending)
	}
	if err := s.syncStateError(); err != nil {
		return err
	}
	if job != nil && job.Status == "error" && len(job.active) > 0 {
		return validationError("请等待本节点仍在执行的站点结束。")
	}
	s.history.mu.Lock()
	defer s.history.mu.Unlock()
	var updated relaySyncHistory
	apply := func(ctx context.Context, tx *sql.Tx) error {
		if err := change(ctx, tx, next); err != nil {
			return err
		}
		if resetID != 0 {
			if _, err := tx.ExecContext(ctx, "DELETE FROM relay_node_sync_progress WHERE node_id=? AND connection_id=?", s.db.nodeID, resetID); err != nil {
				return err
			}
		}
		if action == "save" || action == "remove" {
			if err := s.saveBatch(ctx, tx, next, ""); err != nil {
				return err
			}
		}
		return updated.readAccess(ctx, tx)
	}
	var err error
	if action == "sync" {
		err = s.batchTransaction(parent, next, apply)
	} else {
		err = s.db.configTransaction(parent, configStations, apply)
	}
	if err != nil {
		return err
	}
	if resetID != 0 {
		s.db.syncProgress.Delete(resetID)
	}
	s.history.newapi, s.history.nexo = updated.newapi, updated.nexo
	if next.ID == "" {
		return nil
	}
	if job == nil || job.ID != next.ID {
		job = next
		job.mu.Lock()
		defer job.mu.Unlock()
		s.syncJob = job
	} else {
		job.Total, job.pending = next.Total, next.pending
	}
	s.startQueuedRelaySync(job)
	return nil
}

func (s *relayService) persistStationFinish(job *relaySyncJob, connectionID int64, clearManaged bool) error {
	h := &s.history
	h.mu.Lock()
	defer h.mu.Unlock()
	finished := job.finishedStations
	var updated relaySyncHistory
	err := s.batchTransaction(s.db.ctx, job, func(ctx context.Context, tx *sql.Tx) error {
		if clearManaged {
			if _, err := tx.ExecContext(ctx, "DELETE FROM relay_node_sync_progress WHERE node_id=? AND connection_id=?", s.db.nodeID, connectionID); err != nil {
				return err
			}
		}
		if err := job.flushStationResults(ctx, tx); err != nil {
			return err
		}
		if job.accessChanged {
			return updated.readAccess(ctx, tx)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if clearManaged {
		s.db.syncProgress.Delete(connectionID)
	}
	if job.accessChanged {
		h.newapi, h.nexo = updated.newapi, updated.nexo
		job.accessChanged = false
	}
	h.stations = maps.Clone(h.stations)
	if h.stations == nil {
		h.stations = make(map[int64]relayStationSyncStatus)
	}
	for id, status := range finished {
		previous := h.stations[id]
		if previous.UpdatedAt.After(status.UpdatedAt) {
			continue
		}
		status.LastSuccessAt = previous.LastSuccessAt
		if stationSyncSucceeded(status.Results) {
			status.LastSuccessAt = &status.UpdatedAt
		}
		h.stations[id] = status
	}
	return nil
}

type relaySyncHistory struct {
	mu           sync.Mutex
	stations     map[int64]relayStationSyncStatus
	nexo, newapi []accessView
}

func (h *relaySyncHistory) read(ctx context.Context, tx *sql.Tx) error {
	if err := h.readAccess(ctx, tx); err != nil {
		return err
	}
	stations, err := readStationSyncStatuses(ctx, tx)
	if err == nil {
		h.stations = stations
	}
	return err
}

func (h *relaySyncHistory) readAccess(ctx context.Context, tx *sql.Tx) error {
	nexo, err := accessViews(ctx, tx, nexoTokenBrowserSite.provider)
	if err != nil {
		return err
	}
	newapi, err := accessViews(ctx, tx, browserNewAPIProvider)
	if err != nil {
		return err
	}
	h.newapi, h.nexo = newapi, nexo
	return nil
}

func (s *relayService) refreshHistory() error {
	s.history.mu.Lock()
	defer s.history.mu.Unlock()
	return s.db.transaction(s.history.read)
}

func (s *relayService) syncHistoryView(result map[string]any) error {
	h := &s.history
	h.mu.Lock()
	defer h.mu.Unlock()
	flags, err := s.browserStationFlags()
	if err != nil {
		return err
	}
	result["newapi_access"], result["nexotoken_access"], result["station_statuses"], result["browser_stations"] = h.newapi, h.nexo, h.stations, flags
	return nil
}

func (s *relayService) changeBrowserSyncJob(id, owner string, change func(*relaySyncJob) error) error {
	job, err := s.browserSyncJob(id, owner)
	if err != nil {
		return err
	}
	job.mu.Lock()
	defer job.mu.Unlock()
	if err := s.syncStateError(); err != nil {
		return err
	}
	return change(job)
}
