package relaygauge

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"maps"
	"strconv"
)

// Evidence is append-only. Replacement and explicit restoration are distinct
// terminal states, never inferred from a later pass, a policy or a deadline.
const qualityClosureSchema = `CREATE TABLE IF NOT EXISTS quality_closures (
 revision BIGINT AUTO_INCREMENT PRIMARY KEY,
 station_id BIGINT NOT NULL, group_id BIGINT NOT NULL, group_key BINARY(32) NOT NULL,
 model TEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
 model_key BINARY(32) GENERATED ALWAYS AS (UNHEX(SHA2(model,256))) STORED,
 reason ENUM('manual','fingerprint') NOT NULL, run_id BIGINT NOT NULL,
 closed_at TIMESTAMP(6) NOT NULL DEFAULT CURRENT_TIMESTAMP(6),
 superseded BOOLEAN NOT NULL DEFAULT 0, restored_at TIMESTAMP(6) NULL, restore_stamp BINARY(16) NULL,
 active TINYINT GENERATED ALWAYS AS (IF(restored_at IS NULL AND NOT superseded,1,NULL)) STORED,
 UNIQUE KEY one_active (station_id,group_key,model_key,reason,active),
 KEY active_reason (active,reason)
) ENGINE=InnoDB`

type qualityKey struct {
	station       int64
	group         [32]byte
	model, reason string
}
type qualityClosure struct {
	Reason   string `json:"reason"`
	Revision int64  `json:"revision"`
	RunID    int64  `json:"run_id"`
}

func (g nodeGroup) qualityKey(t detectionTarget, reason string) qualityKey {
	if g.qualityAlias != nil {
		return qualityKey{t.StationID, [32]byte(g.qualityAlias), t.Model, reason}
	}
	id := "local:" + strconv.FormatInt(t.GroupID, 10)
	if g.stableID && g.remoteID != "" {
		id = "remote:" + g.remoteID
	}
	return qualityKey{t.StationID, sha256.Sum256([]byte(id)), t.Model, reason}
}

// If a later config write replaced the commit witness, reconcile only the
// exact revision this process attempted. Never refresh peer fingerprint state.
type qualityWrite struct {
	key          qualityKey
	value        qualityClosure
	target       detectionTarget
	restoreStamp []byte
}

func (w *qualityWrite) reconcile(ctx context.Context, tx *sql.Tx, c *nodeConfig) error {
	var committed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM quality_closures
 WHERE revision=? AND (? IS NULL OR restore_stamp=?))`, w.value.Revision, w.restoreStamp, w.restoreStamp).Scan(&committed); err != nil || !committed {
		return err
	}
	c.fpProgress = maps.Clone(c.fpProgress)
	delete(c.fpProgress, w.target)
	if w.restoreStamp != nil {
		delete(c.closures, w.key)
	} else {
		c.closures[w.key] = w.value
	}
	return nil
}

func (c *nodeConfig) loadClosures(ctx context.Context, tx *sql.Tx, previous *nodeConfig) error {
	c.closures = make(map[qualityKey]qualityClosure)
	query := "SELECT station_id,group_key,model,reason,revision,run_id FROM quality_closures WHERE active=1"
	if previous != nil {
		query += " AND reason='manual'"
		for k, v := range previous.closures {
			if k.reason == "fingerprint" {
				c.closures[k] = v
			}
		}
		if previous.qualityWrite != nil {
			if err := previous.qualityWrite.reconcile(ctx, tx, c); err != nil {
				return err
			}
		}
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k qualityKey
		var v qualityClosure
		var group []byte
		if err := rows.Scan(&k.station, &group, &k.model, &v.Reason, &v.Revision, &v.RunID); err != nil {
			return err
		}
		k.group = [32]byte(group)
		k.reason = v.Reason
		c.closures[k] = v
	}
	return rows.Err()
}

// Keep the original key immutable when an extension upgrades a proven
// binding. A peer still using the old ID can write the same evidence key.
const qualityAliasJoin = `LEFT JOIN quality_group_aliases qa ON qa.station_id=g.station_id
 AND b.stable_id AND qa.remote_key=UNHEX(SHA2(CONCAT('remote:',b.remote_id),256))`

const qualityGroups = `(SELECT g.station_id,g.id,COALESCE(qa.group_key,
 UNHEX(SHA2(IF(b.stable_id AND b.remote_id<>'',CONCAT('remote:',b.remote_id),CONCAT('local:',g.id)),256))) AS group_key
 FROM station_groups g LEFT JOIN relay_group_bindings b ON b.group_id=g.id ` + qualityAliasJoin + `)`

func aliasQualityGroup(ctx context.Context, tx *sql.Tx, station, group int64, remote string) error {
	// Do not merge two independent histories, including retired bindings.
	result, err := tx.ExecContext(ctx, `INSERT INTO quality_group_aliases(station_id,remote_key,group_key)
 SELECT g.station_id,UNHEX(SHA2(CONCAT('remote:',?),256)),g.group_key FROM `+qualityGroups+` g
 WHERE g.station_id=? AND g.id=? AND NOT EXISTS (
 SELECT 1 FROM relay_group_bindings b JOIN station_groups s ON s.id=b.group_id
 WHERE s.station_id=g.station_id AND b.stable_id AND BINARY b.remote_id=?)`, remote, station, group, remote)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return browserRelayGroupConflict
	}
	return nil
}

// Use the persisted binding even when the work was created on a node whose
// group has not yet been loaded here. History pages still group by local ID.
func routeJudgments(ctx context.Context, tx *sql.Tx, scope detectionTarget) (map[qualityKey]detectionConclusion, error) {
	const partition = `PARTITION BY r.station_id,g.group_key,BINARY r.model ORDER BY `
	const newest = workTimeSQL + ` DESC,r.id DESC`
	query := `SELECT id,station_id,group_id,model,judgment,group_key,latest FROM (
 SELECT r.id,r.station_id,g.id group_id,r.model,d.judgment,g.group_key,
 ROW_NUMBER() OVER (` + partition + newest + `) AS latest,
 ROW_NUMBER() OVER (` + partition + `d.judgment IS NULL,` + newest + `) AS judged
 FROM runs r JOIN run_groups rg ON rg.run_id=r.id
 JOIN ` + qualityGroups + ` g ON g.id=rg.group_id AND g.station_id=r.station_id
 LEFT JOIN run_detection d ON d.run_id=r.id
 WHERE r.status='success'`
	var args []any
	if scope.StationID != 0 {
		query += " AND r.station_id=? AND BINARY r.model=?"
		args = append(args, scope.StationID, scope.Model)
	}
	rows, err := tx.QueryContext(ctx, query+") ranked WHERE latest=1 OR (judged=1 AND judgment IS NOT NULL)", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[qualityKey]detectionConclusion)
	for rows.Next() {
		var v detectionConclusion
		var hash []byte
		var id, rank int64
		if err := rows.Scan(&id, &v.StationID, &v.GroupID, &v.Model, &v.Judgment, &hash, &rank); err != nil {
			return nil, err
		}
		k := qualityKey{v.StationID, [32]byte(hash), v.Model, "manual"}
		current := out[k]
		if rank == 1 {
			current.detectionTarget = v.detectionTarget
			current.LatestWorkID = id
			current.Pending = v.Judgment == nil
		}
		if v.Judgment != nil {
			current.JudgedRunID, current.Judgment = &id, v.Judgment
		}
		out[k] = current
	}
	return out, rows.Err()
}

// Called under the config writer lock, in the verdict transaction.
func (c *nodeConfig) closeQuality(ctx context.Context, tx *sql.Tx, k qualityKey, groupID, run int64) error {
	reason := k.reason
	if _, err := tx.ExecContext(ctx, `UPDATE quality_closures SET superseded=1 WHERE station_id=? AND group_key=? AND model_key=UNHEX(SHA2(?,256)) AND reason=? AND active=1`, k.station, k.group[:], k.model, reason); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO quality_closures(station_id,group_id,group_key,model,reason,run_id) VALUES(?,?,?,?,?,?)`, k.station, groupID, k.group[:], k.model, reason, run)
	if err != nil {
		return err
	}
	rev, err := result.LastInsertId()
	if err != nil {
		return err
	}
	c.closures = maps.Clone(c.closures)
	c.closures[k] = qualityClosure{reason, rev, run}
	if reason == "fingerprint" {
		c.qualityWrite = &qualityWrite{key: k, value: c.closures[k], target: detectionTarget{k.station, groupID, k.model}}
	}
	return nil
}

func (s *store) restoreQuality(t detectionTarget, reason string, revision int64) error {
	if err := validateGPTModel(t.Model); err != nil {
		return err
	}
	return s.commitConfig(context.Background(), func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		const stale = validationError("关闭记录已变化，请重新核对原因和修订。人工结论请先同步，其他节点的指纹处置重启后加载。")
		g := next.groups[t.GroupID]
		k := g.qualityKey(t, reason)
		v := next.closures[k]
		if g.stationID != t.StationID || v.Revision != revision {
			return stale
		}
		stamp := make([]byte, 16)
		rand.Read(stamp)
		result, err := tx.ExecContext(ctx, `UPDATE quality_closures SET restored_at=CURRENT_TIMESTAMP(6), restore_stamp=?
 WHERE revision=? AND station_id=? AND group_key=? AND BINARY model=? AND reason=? AND active=1`, stamp, revision, k.station, k.group[:], k.model, k.reason)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return stale
		}
		next.closures = maps.Clone(next.closures)
		delete(next.closures, k)
		if reason == "fingerprint" {
			next.qualityWrite = &qualityWrite{key: k, value: v, target: t, restoreStamp: stamp}
			next.fpProgress = maps.Clone(next.fpProgress)
			delete(next.fpProgress, t)
			before := fingerprintEvidence{Avoiding: true, AffectingRunID: v.RunID}
			after := fingerprintEvidence{EffectiveVerdict: "released"}
			if err := recordFingerprintAction(ctx, tx, v.RunID, v.RunID, "release", "verified", &before, &after); err != nil {
				return err
			}
			return notifyFingerprint(ctx, tx, t, "released", v.RunID)
		}
		return clearRecoveredPause(ctx, tx, t)
	})
}

//go:embed quality_closure_preview.sql
var qualityClosurePreview string

// The marker and all backfilled revisions commit together. Never replay legacy
// evidence after an explicit restoration, even when another node boots first.
func migrateQualityClosures(ctx context.Context, tx *sql.Tx) error {
	var migrated, reupgrade bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM quality_closure_upgrade WHERE id=1),
 EXISTS(SELECT 1 FROM independent_cutover_epoch WHERE id=1)
 AND NOT EXISTS(SELECT 1 FROM independent_node_cutover WHERE id=1)`).Scan(&migrated, &reupgrade); err != nil {
		return err
	}
	if reupgrade {
		if !migrated {
			return validationError("回退后缺少质量回填标记，请保持停写并核对备份。")
		}
		return checkRollbackQuality(ctx, tx)
	}
	if migrated {
		return nil
	}
	result, err := tx.ExecContext(ctx, "INSERT IGNORE INTO quality_closure_upgrade VALUES(1)")
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	rows, err := tx.QueryContext(ctx, qualityClosurePreview)
	if err != nil {
		return err
	}
	defer rows.Close()
	type item struct {
		detectionTarget
		hash, reason string
		run          int64
	}
	var items []item
	for rows.Next() {
		var v item
		var paused bool
		if err := rows.Scan(&v.StationID, &v.GroupID, &v.hash, &v.Model, &v.reason, &v.run, &paused); err != nil {
			return err
		}
		items = append(items, v)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, v := range items {
		if _, err := tx.ExecContext(ctx, `INSERT INTO quality_closures(station_id,group_id,group_key,model,reason,run_id) VALUES(?,?,UNHEX(?),?,?,?)`, v.StationID, v.GroupID, v.hash, v.Model, v.reason, v.run); err != nil {
			return err
		}
	}
	return nil
}

// A rollback leaves the one-time backfill intact. Do not replay it: an old
// verdict may already have been explicitly restored. Reject unaccounted
// evidence before cutover; the offline comparison also checks rejudgments
// that leave the same final verdict and cannot be inferred from this DB.
func checkRollbackQuality(ctx context.Context, tx *sql.Tx) error {
	const query = `WITH reviewed AS (
 SELECT g.station_id,g.group_key,r.model,r.id AS run_id,d.judgment,
 ROW_NUMBER() OVER (PARTITION BY g.station_id,g.group_key,BINARY r.model ORDER BY ` + workTimeSQL + ` DESC,r.id DESC) AS pos
 FROM runs r JOIN run_groups rg ON rg.run_id=r.id
 JOIN ` + qualityGroups + ` g ON g.id=rg.group_id AND g.station_id=r.station_id
 JOIN run_detection d ON d.run_id=r.id
 WHERE r.status='success' AND d.judgment IS NOT NULL
)
SELECT EXISTS(SELECT 1 FROM reviewed e WHERE e.pos=1 AND e.judgment='fail'
 AND NOT EXISTS(SELECT 1 FROM quality_closures q
 WHERE q.station_id=e.station_id AND q.group_key=e.group_key AND q.model_key=UNHEX(SHA2(e.model,256))
 AND q.reason='manual' AND q.run_id=e.run_id))
 OR EXISTS(SELECT 1 FROM model_fingerprint_progress p
 LEFT JOIN ` + qualityGroups + ` g ON g.station_id=p.station_id AND g.id=p.group_id
 WHERE p.avoiding=1 AND NOT EXISTS(SELECT 1 FROM model_fingerprint_actions a
 WHERE a.affecting_run_id=p.affecting_run_id AND a.action='release')
 AND NOT EXISTS(SELECT 1 FROM quality_closures q
 WHERE q.station_id=p.station_id AND q.group_key=g.group_key AND q.model_key=p.model_key
 AND q.reason='fingerprint' AND q.run_id=p.affecting_run_id))`
	var unsafe bool
	if err := tx.QueryRowContext(ctx, query).Scan(&unsafe); err != nil {
		return err
	}
	if unsafe {
		return validationError("回退后质量记录不完整，请保持停写，核对质量增量及恢复修订。")
	}
	return nil
}
