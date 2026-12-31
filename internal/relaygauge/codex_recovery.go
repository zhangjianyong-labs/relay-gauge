package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"

	"relaygauge/internal/logging"
)

const recoveryBatchSize = 500
const localRunning = "r.status IN ('active','running') AND r.finished_at IS NULL AND " + codexNodeScopeSQL

// Only during startup, on the verified initialization session. No request
// can be admitted under this identity until recovery commits.
func (s *store) recoverCodexRequests(ctx context.Context) error {
	// A restarted clock can fall back into an already published day.
	var closed sql.NullTime
	if err := s.conn.QueryRowContext(ctx, "SELECT MAX(start_day) FROM codex_daily_state WHERE node_id=? AND complete FOR SHARE", s.nodeID).Scan(&closed); err != nil {
		return err
	}
	if closed.Valid {
		s.daily.closedThrough = closed.Time.UTC().Add(-beijingOffset)
	}
	for {
		count, err := s.recoverCodexBatch(ctx, s.conn)
		if err != nil {
			slog.Error("codex.request_recovery_failed", append([]any{"event", "codex.request_recovery_failed"}, logging.ErrorMetadata(err)...)...)
			return errors.New("启动时未能收尾本节点中转请求，请检查数据库后重新启动。")
		}
		if count > 0 {
			slog.Info("codex.requests_recovered", "event", "codex.requests_recovered", "count", count)
		}
		if count < recoveryBatchSize {
			return nil
		}
	}
}

func (s *store) recoverCodexBatch(ctx context.Context, conn *sql.Conn) (int64, error) {
	rows, err := conn.QueryContext(ctx, `SELECT r.id,r.node_id IS NULL,DATE_FORMAT(r.started_at+INTERVAL 8 HOUR,'%Y-%m-%d') FROM codex_relay_requests r WHERE `+localRunning+`
 ORDER BY r.id LIMIT ?`, s.nodeID, recoveryBatchSize)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var ids, legacy []any
	var days []priceDay
	for rows.Next() {
		var id string
		var old bool
		var day string
		if err := rows.Scan(&id, &old, &day); err != nil {
			return 0, err
		}
		ids = append(ids, id)
		days = append(days, priceDay{s.nodeID, day})
		if old {
			legacy = append(legacy, id)
		}
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return 0, err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	// Lock the batch in primary key order, then mark interruptions and
	// invalidate rankings in the same transaction. Never invent a finish time.
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
	result, err := tx.ExecContext(ctx, `UPDATE codex_relay_requests r FORCE INDEX (PRIMARY)
 SET status='disconnected', interrupted=(node_id IS NOT NULL), error=COALESCE(NULLIF(error,''),'服务重启时未能确认请求的最终状态，实际结束时间未知。')
 WHERE `+localRunning+" AND r.id IN "+in+" ORDER BY r.id", append([]any{s.nodeID}, ids...)...)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n != int64(len(ids)) {
		return 0, errors.New("恢复期间请求归属或状态已变化")
	}
	if len(legacy) > 0 {
		if _, err = tx.ExecContext(ctx, "INSERT INTO codex_relay_interruptions(request_id) VALUES "+
			strings.TrimSuffix(strings.Repeat("(?),", len(legacy)), ","), legacy...); err != nil {
			return 0, err
		}
	}
	if err = s.invalidatePriceDays(ctx, tx, days); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	signalBackground(s.rankingWake)

	return n, nil
}
