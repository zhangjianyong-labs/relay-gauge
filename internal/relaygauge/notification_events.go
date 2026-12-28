package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/rand/v2"
	"strconv"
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
	rememberNotificationID(ctx, id)
	_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_notifications
		(notification_id,station_id,station_name,group_id,group_name,model) VALUES (?,0,'',0,'',?)`, id, model)
	return err
}

func notifyQualityPaused(ctx context.Context, tx *sql.Tx, runID int64) error {
	claim, err := tx.ExecContext(ctx, `INSERT INTO codex_quality_pauses(model,source_id)
		SELECT model,id FROM runs WHERE id=? ON DUPLICATE KEY UPDATE source_id=source_id`, runID)
	if err != nil {
		return err
	}
	if created, err := claim.RowsAffected(); err != nil || created == 0 {
		return err
	}
	// The caller supplies the blocking revision's work. Its current judgment
	// may have changed since it closed this channel.
	result, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome)
		VALUES ('quality_paused',?,'fail') ON DUPLICATE KEY UPDATE source_id=source_id`, runID)
	return recordNotification(ctx, result, err)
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
	return recordNotification(ctx, result, err)
}

func notifyReviewReminder(ctx context.Context, tx *sql.Tx, runID int64) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome)
		SELECT 'review_reminder',r.id,'success' FROM runs r JOIN run_groups g ON g.run_id=r.id
		LEFT JOIN run_detection d ON d.run_id=r.id
		WHERE r.id=? AND `+latestPendingRun+`
		ON DUPLICATE KEY UPDATE source_id=source_id`, runID)
	return recordNotification(ctx, result, err)
}

func (item *notification) classify(automatic bool, trigger string) {
	item.Link = "/#notification=" + strconv.FormatInt(item.ID, 10)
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
