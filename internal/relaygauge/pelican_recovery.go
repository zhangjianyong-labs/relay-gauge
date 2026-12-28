package relaygauge

import (
	"context"
	"database/sql"
)

const pelicanRecoverySchema = `CREATE TABLE IF NOT EXISTS pelican_recovery_plans (
	station_id BIGINT NOT NULL,
	group_id BIGINT NOT NULL,
	model TEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
	model_key BINARY(32) GENERATED ALWAYS AS (UNHEX(SHA2(model,256))) STORED,
	phase VARCHAR(16) NOT NULL,
	remaining TINYINT UNSIGNED NOT NULL DEFAULT 3,
	step_minutes SMALLINT NOT NULL DEFAULT 30,
	due_at DATETIME(3),
	active_task BIGINT,
	UNIQUE KEY recovery_target (station_id,group_id,model_key),
	KEY recovery_due (due_at)
) ENGINE=InnoDB`

type recoveryView struct {
	State     string `json:"state"`
	Remaining int    `json:"remaining"`
	DueMS     int64  `json:"due_ms,omitempty"`
}

func recoveryOverview(ctx context.Context, tx *sql.Tx) (map[detectionTarget]*recoveryView, error) {
	rows, err := tx.QueryContext(ctx, `SELECT station_id,group_id,model,phase,remaining,
		COALESCE(TIMESTAMPDIFF(MICROSECOND,'1970-01-01',due_at) DIV 1000,0) FROM pelican_recovery_plans`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	plans := make(map[detectionTarget]*recoveryView)
	for rows.Next() {
		var target detectionTarget
		var plan recoveryView
		if err := rows.Scan(&target.StationID, &target.GroupID, &target.Model, &plan.State, &plan.Remaining, &plan.DueMS); err != nil {
			return nil, err
		}
		plans[target] = &plan
	}
	return plans, rows.Err()
}

const recoveryTargetSQL = `station_id=? AND group_id=? AND model_key=UNHEX(SHA2(?,256))`

func (s *store) restartPelicanRecovery(target detectionTarget) error {
	if err := validateGPTModel(target.Model); err != nil {
		return err
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE pelican_recovery_plans SET phase='waiting',remaining=3,
			step_minutes=30,due_at=UTC_TIMESTAMP(3)+INTERVAL 30 MINUTE,active_task=NULL
			WHERE `+recoveryTargetSQL+` AND phase='exhausted' AND remaining=0`, target.StationID, target.GroupID, target.Model)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err == nil && changed == 0 {
			return validationError("只能重启额度已耗尽且无待评审作品的恢复计划。")
		}
		return err
	})
	if err == nil {
		signalBackground(s.autoWake)
	}
	return err
}

func reviewPelicanRecovery(ctx context.Context, tx *sql.Tx, target detectionTarget, runID int64, judgment string) error {
	conclusions, err := loadDetectionConclusions(ctx, tx, target, true)
	if err != nil || len(conclusions) != 1 || conclusions[0].JudgedRunID == nil || *conclusions[0].JudgedRunID != runID {
		return err
	}
	if judgment == "pass" {
		if err := clearRecoveredPause(ctx, tx, target); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM pelican_recovery_plans WHERE `+recoveryTargetSQL,
			target.StationID, target.GroupID, target.Model)
		return err
	}
	var exhausted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pelican_recovery_plans WHERE `+recoveryTargetSQL+`
		AND remaining=0 AND phase='review' AND active_task IS NOT NULL)`, target.StationID, target.GroupID, target.Model).Scan(&exhausted); err != nil {
		return err
	}
	pending := conclusions[0].Pending
	_, err = tx.ExecContext(ctx, `INSERT INTO pelican_recovery_plans(station_id,group_id,model,phase,due_at)
		VALUES(?,?,?,IF(?,'review','waiting'),IF(?,NULL,UTC_TIMESTAMP(3)+INTERVAL 30 MINUTE))
		ON DUPLICATE KEY UPDATE step_minutes=LEAST(step_minutes*2,120),
		phase=IF(?,'review',IF(remaining=0,'exhausted','waiting')),
		active_task=IF(phase='review',active_task,NULL),
		due_at=IF(? OR remaining=0,NULL,TIMESTAMPADD(MINUTE,step_minutes,UTC_TIMESTAMP(3)))`,
		target.StationID, target.GroupID, target.Model, pending, pending, pending, pending)
	if err != nil || pending || !exhausted {
		return err
	}
	return notifyRecoveryExhausted(ctx, tx, runID)
}

func cancelQueuedRecoveries(ctx context.Context, tx *sql.Tx) error {
	const queued = `auto_pelican_targets a JOIN pelican_demand_details d ON d.target_id=a.id`
	if _, err := tx.ExecContext(ctx, `DELETE a,d FROM `+queued+` WHERE a.run_id IS NULL AND d.reasons=JSON_ARRAY('recovery')`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE `+queued+` SET d.reasons=JSON_REMOVE(d.reasons,JSON_UNQUOTE(JSON_SEARCH(d.reasons,'one','recovery')))
		WHERE a.run_id IS NULL AND JSON_CONTAINS(d.reasons,'"recovery"')`)
	return err
}
