package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
)

func isNotificationTrigger(trigger string) bool {
	switch trigger {
	case "first", "expired", "count", "recovery":
		return true
	}
	return false
}

func savePelicanTriggers(ctx context.Context, tx *sql.Tx, runID int64, reasons []string) error {
	if len(reasons) == 0 {
		return nil
	}
	if err := setNotificationTrigger(ctx, tx, runID, reasons[0]); err != nil || len(reasons) == 1 {
		return err
	}
	encoded, err := json.Marshal(reasons)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO notification_trigger_sets(run_id,reasons) VALUES (?,?)`, runID, string(encoded))
	return err
}

func setNotificationTrigger(ctx context.Context, tx *sql.Tx, runID int64, trigger string) error {
	if !isNotificationTrigger(trigger) {
		return validationError("检测触发原因无效。")
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO notification_triggers(run_id,reason) VALUES (?,?)`, runID, trigger)
	return err
}

func recordLocalNotification(ctx context.Context, tx *sql.Tx, id int64) error {
	batch, ok := ctx.Value(notificationBatchKey{}).(*notificationBatch)
	if !ok {
		return nil
	}
	if err := saveNotificationOrigin(ctx, tx, id, batch.nodeID); err != nil {
		return err
	}
	rememberNotificationID(ctx, id)
	return nil
}

// The notification table is shared history and predates stable node identity.
// Keep provenance in a companion table so existing service accounts need only
// CREATE privileges for additive schema, while old events remain unknown.
func saveNotificationOrigin(ctx context.Context, tx *sql.Tx, notificationID int64, nodeID string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO workspace_notification_origins(notification_id,source_node_id)
		VALUES (?,NULLIF(?,''))`, notificationID, nodeID)
	return err
}

// Each outage transaction creates at most one event. Its allocated ID
// identifies the exact insert even when another node reports the same work.
// Do not issue a second insert until a locking read proves rollback.
func (s *store) writeRouteAlert(pending int64, write func(context.Context, *sql.Tx) error) (int64, error) {
	if pending != 0 {
		// A later request can reconcile history, not replay a past delivery.
		if err := s.checkRouteAlert(pending); err != sql.ErrNoRows {
			return pending, err
		}
	}
	var created int64
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := write(ctx, tx); err != nil {
			return err
		}
		if ids := ctx.Value(notificationBatchKey{}).(*notificationBatch).ids; len(ids) == 1 {
			created = ids[0]
		}
		return nil
	})
	if err == nil || created == 0 {
		return 0, err
	}
	switch check := s.checkRouteAlert(created); check {
	case nil:
		s.notificationCommitted(created)
		return 0, nil
	case sql.ErrNoRows:
		return 0, err
	default:
		return created, errors.Join(err, check)
	}
}

func (s *store) checkRouteAlert(id int64) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var found int64
		if err := tx.QueryRowContext(ctx, `SELECT id FROM workspace_notifications WHERE id=? FOR SHARE`, id).Scan(&found); err != nil {
			return err
		}
		// An explicit read may already have counted this notification.
		return refreshBell(ctx, tx, false)
	})
}

// A node-local technical outage has no detection run. Use an independent
// event ID and the existing frozen-target payload, without inventing evidence.
func notifyTechnicalOutage(ctx context.Context, tx *sql.Tx, model string) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome)
		VALUES ('route_unavailable',?,'alert')`, rand.Int64())
	if err != nil {
		return err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	if err := recordLocalNotification(ctx, tx, id); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_notifications
		(notification_id,station_id,station_name,group_id,group_name,model) VALUES (?,0,'',0,'',?)`, id, model)
	return err
}

func notifyManualPause(ctx context.Context, tx *sql.Tx, closure qualityClosure) error {
	// A peer may still reject using a restored revision. Serialize this claim
	// with restoration (closure before pause), never reclaim its old slot.
	claim, err := tx.ExecContext(ctx, `INSERT INTO codex_quality_pauses(model,source_id)
		SELECT model,run_id FROM quality_closures WHERE revision=? AND active=1 FOR SHARE
		ON DUPLICATE KEY UPDATE source_id=source_id`, closure.Revision)
	if err != nil {
		return err
	}
	if created, err := claim.RowsAffected(); err != nil || created == 0 {
		return err
	}
	// The unique key is (kind, source_id). Keep source_id as the work for
	// feed and delivery joins; the same work can close again after a restore.
	kind := "quality_paused:" + strconv.FormatInt(closure.Revision, 10)
	result, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome)
		VALUES (?,?,'fail') ON DUPLICATE KEY UPDATE source_id=source_id`, kind, closure.RunID)
	return recordNotification(ctx, tx, result, err)
}

func clearRecoveredPause(ctx context.Context, tx *sql.Tx, target detectionTarget) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM codex_quality_pauses WHERE model=? AND (
		EXISTS(SELECT 1 FROM codex_model_route_channels WHERE model=? AND group_id=?) OR
		EXISTS(SELECT 1 FROM run_groups WHERE run_id=codex_quality_pauses.source_id AND group_id=?))`,
		target.Model, target.Model, target.GroupID, target.GroupID)
	return err
}

func notifyRecoveryExhausted(ctx context.Context, tx *sql.Tx, runID int64) error {
	return notifyReviewException(ctx, tx, "recovery_exhausted", runID)
}

func notifyReviewException(ctx context.Context, tx *sql.Tx, kind string, runID int64) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome)
		SELECT ?,r.id,CASE WHEN d.judgment='fail' THEN 'fail' WHEN d.timed_out THEN 'timeout' ELSE 'error' END
		FROM runs r LEFT JOIN run_detection d ON d.run_id=r.id
		WHERE r.id=? AND (d.judgment='fail' OR r.status='error')
		ON DUPLICATE KEY UPDATE source_id=source_id`, kind, runID)
	return recordNotification(ctx, tx, result, err)
}

func notifyReviewReminder(ctx context.Context, tx *sql.Tx, runID int64) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome)
		SELECT 'review_reminder',r.id,'success' FROM runs r JOIN run_groups g ON g.run_id=r.id
		LEFT JOIN run_detection d ON d.run_id=r.id
		WHERE r.id=? AND `+latestPendingRun+`
		ON DUPLICATE KEY UPDATE source_id=source_id`, runID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	reminderID, err := result.LastInsertId()
	if err != nil {
		return err
	}
	// Do not substitute the reminder writer's node. A missing detection origin
	// is legacy/unknown and remains NULL through the reminder chain.
	if _, err := tx.ExecContext(ctx, `INSERT INTO workspace_notification_origins(notification_id,source_node_id)
		VALUES (?,(SELECT origin.source_node_id FROM workspace_notifications detection
		LEFT JOIN workspace_notification_origins origin ON origin.notification_id=detection.id
		WHERE detection.kind='detection' AND detection.source_id=? LIMIT 1))`, reminderID, runID); err != nil {
		return err
	}
	rememberNotificationID(ctx, reminderID)
	return nil
}

func (item *notification) classify(automatic bool, trigger string) {
	item.Link = "/#notification=" + strconv.FormatInt(item.ID, 10)
	if strings.HasPrefix(item.Kind, "quality_paused:") {
		item.Kind = "quality_paused"
	}
	if item.Kind == "route_unavailable" {
		item.Event = item.Kind
		item.Run.ID = 0
		return
	}
	if fingerprintNotificationTitles[item.Kind] != "" {
		item.Event = item.Kind
		if item.Kind == "fingerprint_fallback" && item.Run.ID < 0 {
			item.JudgedRunID = -item.Run.ID
			item.Run.ID = 0
		}
		if item.Kind == "fingerprint_grant_expired" {
			item.Run.ID = 0
		}
		if item.Kind == "fingerprint_budget" {
			item.Run = runView{} // The Shanghai day key is not a run ID.
		}
		return
	}
	item.Run.Status = item.Result
	if item.Result == "fail" {
		item.Run.Status = "success"
	}
	item.Round = 1
	if item.Kind == "review_reminder" {
		item.Round = 2
	}
	switch {
	case item.Kind == "quality_paused" || item.Kind == "recovery_exhausted" || item.Kind == "inherited_review":
		item.Event = item.Kind
	case item.Result != "success":
		item.Event = "manual_failed"
		if automatic || trigger != "" {
			item.Event = "auto_failed"
		}
	case trigger != "":
		item.Event = trigger
	case automatic:
		item.Event = "automatic"
	default:
		item.Event = "manual"
	}
}
