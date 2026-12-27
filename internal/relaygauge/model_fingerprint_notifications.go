package relaygauge

import (
	"context"
	"database/sql"
)

// Freeze the target at notification time. Fingerprint run IDs and pelican work
// IDs are independent, and a daily budget notice has no individual work.
const fingerprintNotificationSchema = `CREATE TABLE IF NOT EXISTS model_fingerprint_notifications (
	notification_id BIGINT NOT NULL PRIMARY KEY,
	station_id BIGINT NOT NULL,
	station_name TEXT NOT NULL,
	group_id BIGINT NOT NULL,
	group_name TEXT NOT NULL,
	model TEXT NOT NULL
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

var fingerprintNotificationTitles = map[string]string{
	"fingerprint_avoided":       "模型指纹 · 已触发避让",
	"fingerprint_recovered":     "模型指纹 · 自动恢复成功",
	"fingerprint_exhausted":     "模型指纹 · 恢复计划额度耗尽",
	"fingerprint_budget":        "模型指纹 · 每日自动检测额度不足",
	"fingerprint_unsupported":   "模型指纹 · 特征库不再收录该模型，恢复已暂停",
	"fingerprint_released":      "模型指纹 · 已人工解除避让",
	"fingerprint_paused":        "模型指纹 · 严格模式已暂停转发",
	"fingerprint_fallback":      "模型指纹 · 优先模式使用异常渠道兜底",
	"fingerprint_grant_expired": "模型指纹 · 渠道临时放行已到期",
}

// The workspace's unique (kind, source_id) serializes publishers across nodes.
// For unsupported/released the source is the original avoidance run.
func fingerprintNotificationKey(kind string, runID, nowMS int64) (string, int64, error) {
	event := "fingerprint_" + kind
	if kind == "budget" {
		return event, fingerprintDay(nowMS), nil
	}
	// A fallback keyed by an uncovered manual failure uses the negated
	// work ID, never the fingerprint evidence of an unrelated candidate.
	if kind == "fallback" && runID < 0 {
		return event, runID, nil
	}
	if fingerprintNotificationTitles[event] == "" || runID <= 0 {
		return "", 0, validationError("指纹通知事件或检测编号无效。")
	}
	return event, runID, nil
}

func notifyFingerprint(ctx context.Context, tx *sql.Tx, target detectionTarget, kind string, runID int64) error {
	var nowMS int64
	if kind == "budget" {
		if err := tx.QueryRowContext(ctx, `SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)`).Scan(&nowMS); err != nil {
			return err
		}
	}
	var notices fingerprintNotices
	return notices.publish(ctx, tx, target, kind, runID, nowMS)
}

// A scheduler pass can encounter many blocked combinations. Only wake the
// subscriber after a committed insert, never on repeated deduplication hits.
type fingerprintNotices struct{ created bool }

func (n *fingerprintNotices) publish(ctx context.Context, tx *sql.Tx, target detectionTarget, kind string, runID, nowMS int64) error {
	event, source, err := fingerprintNotificationKey(kind, runID, nowMS)
	if err != nil {
		return err
	}
	// 'success' is reserved for pelican works awaiting review.
	outcome := "alert"
	if kind == "recovered" || kind == "released" {
		outcome = "resolved"
	}
	// Keep the budget timestamp and its day key on the same side of midnight.
	result, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome,created_at)
		VALUES (?,?,?,COALESCE(FROM_UNIXTIME(NULLIF(?,0)/1000),CURRENT_TIMESTAMP(3)))
		ON DUPLICATE KEY UPDATE source_id=source_id`, event, source, outcome, nowMS)
	if err != nil {
		return err
	}
	if created, err := result.RowsAffected(); err != nil || created == 0 {
		return err
	}
	n.created = true
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	if kind == "budget" {
		_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_notifications
			(notification_id,station_id,station_name,group_id,group_name,model) VALUES (?,0,'',0,'','')`, id)
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_notifications
		(notification_id,station_id,station_name,group_id,group_name,model)
		VALUES (?,?,COALESCE((SELECT name FROM stations WHERE id=?),CONCAT('站点 #',?)),
		?,COALESCE((SELECT name FROM station_groups WHERE station_id=? AND id=?),CONCAT('分组 #',?)),?)`,
		id, target.StationID, target.StationID, target.StationID,
		target.GroupID, target.StationID, target.GroupID, target.GroupID, target.Model)
	return err
}
