package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"
)

func readFingerprintPolicy(ctx context.Context, tx *sql.Tx) (fingerprintPolicy, int64, int64, error) {
	p := defaultFingerprintPolicy()
	var cycle, now int64
	var data []byte
	var enabled bool
	err := tx.QueryRowContext(ctx, `SELECT enabled,cycle,settings,CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED) FROM model_fingerprint_policy WHERE id=1 FOR SHARE`).Scan(&enabled, &cycle, &data, &now)
	if err == nil && len(data) > 0 {
		err = json.Unmarshal(data, &p)
	}
	p.Enabled = enabled
	if err == nil {
		err = p.validate()
	}
	return p, cycle, now, err
}
func (pkg fingerprintPackage) supports(model string) bool {
	return pkg.Calibrated && slices.Contains(pkg.Candidates, model) && isGPTModel(model)
}

// The immutable release binds algorithm, sampling parameters and calibration.
// Fingerprint ciphertext rather than persisting any derivative of plaintext credentials.
// Ordinary endpoints share the station identity across nodes. Migration alone
// can mark the old generation address as legacy; keep its original bytes only
// while detectionEndpoint still uses it (see keepsLegacyDetection).
const fingerprintTargetBytesSQL = `CHAR(0),CASE
 WHEN gs.base_url IS NULL THEN s.base_url
 WHEN NOT EXISTS (SELECT 1 FROM endpoint_migration WHERE id=1 AND phase IN ('active','frozen')) THEN gs.base_url
 WHEN EXISTS (SELECT 1 FROM station_endpoints ep WHERE ep.station_id=s.id AND ep.legacy_generation
  AND (ep.status='pending' OR LEFT(ep.status,7)='failed_')) THEN gs.base_url
 ELSE s.base_url END,CHAR(0),k.ciphertext`

func fingerprintIdentity(ctx context.Context, tx *sql.Tx, t detectionTarget, version string) (string, error) {
	var hash string
	err := tx.QueryRowContext(ctx, `SELECT SHA2(CONCAT(?,`+fingerprintTargetBytesSQL+`),256)
 FROM stations s JOIN station_groups g ON g.station_id=s.id JOIN station_group_secrets k ON k.group_id=g.id
 LEFT JOIN station_generation_settings gs ON gs.station_id=s.id WHERE s.id=? AND g.id=?`, version, t.StationID, t.GroupID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return hash, err
}

const fpTargetSQL = `station_id=? AND group_id=? AND model_key=UNHEX(SHA2(?,256))`

func lockFingerprintProgress(ctx context.Context, tx *sql.Tx, t detectionTarget) (fingerprintProgress, error) {
	var s fingerprintProgress
	_, err := tx.ExecContext(ctx, `INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms) VALUES (?,?,?,JSON_OBJECT(),0,0,0) ON DUPLICATE KEY UPDATE group_id=group_id`, t.StationID, t.GroupID, t.Model)
	if err != nil {
		return s, err
	}
	var data []byte
	if err := tx.QueryRowContext(ctx, `SELECT state_json FROM model_fingerprint_progress WHERE `+fpTargetSQL+` FOR UPDATE`, t.StationID, t.GroupID, t.Model).Scan(&data); err != nil {
		return s, err
	}
	err = json.Unmarshal(data, &s)
	return s, err
}
func saveFingerprintProgress(ctx context.Context, tx *sql.Tx, t detectionTarget, s fingerprintProgress) error {
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_progress SET state_json=?,avoiding=?,affecting_run_id=?,due_ms=? WHERE `+fpTargetSQL, string(data), s.Avoiding, s.AffectingRunID, s.due(), t.StationID, t.GroupID, t.Model)
	return err
}

type fpState struct {
	detectionTarget
	fingerprintProgress
}

func fingerprintStates(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]fpState, error) {
	rows, err := tx.QueryContext(ctx, `SELECT station_id,group_id,model,state_json FROM model_fingerprint_progress `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var states []fpState
	for rows.Next() {
		var row fpState
		var data []byte
		if err := rows.Scan(&row.StationID, &row.GroupID, &row.Model, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &row.fingerprintProgress); err != nil {
			return nil, err
		}
		states = append(states, row)
	}
	return states, rows.Err()
}

// After the business snapshot commits, persist the selection cycle and
// update each success marker atomically with its fingerprint progress.
func (s *store) observeFingerprintRequest(ctx context.Context, tx *sql.Tx, t detectionTarget, id string, now int64, cli, selected, success bool) (bool, error) {
	if t.StationID <= 0 || t.GroupID <= 0 || !isGPTModel(t.Model) || !selected && !success {
		return false, nil
	}
	p, cycle, _, err := readFingerprintPolicy(ctx, tx)
	if err != nil || !p.Enabled || !cli && !p.AllClients {
		return false, err
	}
	pkg := s.fingerprintCatalog()
	active, err := s.fingerprintCatalogActive(pkg)
	if err != nil || !active {
		return false, err
	}
	if !pkg.supports(t.Model) {
		return false, nil
	}
	if success && !selected {
		result, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_requests SET counted=1 WHERE request_id=? AND cycle=? AND NOT counted`, id, cycle)
		if err != nil {
			return false, err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			return false, err
		}
	}
	hash, err := fingerprintIdentity(ctx, tx, t, pkg.Version)
	if err != nil || hash == "" {
		return false, err
	}
	state, err := lockFingerprintProgress(ctx, tx, t)
	if err != nil {
		return false, err
	}
	state.reconcileVersion(hash)
	state.expire(p, now)
	previous := state.WaitingMS
	if selected {
		state.observe(p, now, false)
	}
	if success {
		state.observe(p, now, true)
	}
	if err := saveFingerprintProgress(ctx, tx, t, state); err != nil {
		return false, err
	}
	if selected {
		// The FK takes a shared lock on the business snapshot. Acquire it last:
		// MySQL can still be waiting for progress after client cancellation.
		_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_requests(request_id,cycle,counted) VALUES (?,?,?)`, id, cycle, success)
	}
	return previous == 0 && state.WaitingMS != 0, err
}
func (s *store) fingerprintCatalog() fingerprintPackage {
	s.fingerprintCatalogMu.RLock()
	defer s.fingerprintCatalogMu.RUnlock()
	return s.fingerprintPackage
}

func (task fingerprintTask) target() detectionTarget {
	return detectionTarget{task.StationID, task.GroupID, task.Model}
}
func registerFingerprintEvidence(ctx context.Context, tx *sql.Tx, task fingerprintTask) error {
	data, err := json.Marshal(fingerprintDecision{Triggers: task.triggers, ConfidencePercent: task.confidence})
	if err != nil {
		return err
	}
	auto := len(task.triggers) > 0
	_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_evidence(run_id,cycle,identity_hash,automatic,ordinary,decision) VALUES (?,?,?,?,?,?)`, task.ID, task.cycle, task.evidenceIdentity, auto, auto && task.triggers[0] != fpRecovery && task.triggers[0] != fpReview, string(data))
	return err
}

// The queued -> terminal CAS and the evidence and closure writes share one
// transaction. A replay that lost the CAS never advances a streak or revision.
func (c *nodeConfig) finishFingerprintDecision(ctx context.Context, tx *sql.Tx, task fingerprintTask, r fingerprintResult, failure string, out *fingerprintDecision) error {
	t, p := task.target(), c.fingerprint
	d := fingerprintDecision{Verdict: "ignored", Triggers: task.triggers, ConfidencePercent: task.confidence}
	switch {
	case task.cycle < 0:
		d.Reason = "提交时自动检测未开启"
	case !p.Enabled:
		d.Reason = "自动检测已关闭"
	case task.cycle != c.fingerprintCycle:
		d.Reason = "自动检测开启周期已变化"
	case failure == fingerprintCancelledReason:
		d.Reason = "已取消"
	case task.evidenceIdentity == "":
		d.Reason = "未收录或校准不可用"
	case c.groups[t.GroupID].stationID != t.StationID || task.evidenceIdentity != c.fingerprintIdentity(t, task.Package.Version):
		d.Reason = "目标或凭据已变化"
	default:
		state := c.fpProgress[t]
		state.reconcileVersion(task.evidenceIdentity)
		if failure != "" {
			d.Verdict, d.Reason = "error", "检测失败，未计入连续判定"
		} else {
			d.classify(p, t.Model, r)
		}
		now := time.Now().UnixMilli()
		if state.apply(p, now, task.ID, task.live.Source, d.Verdict) == "avoided" {
			if err := c.closeQuality(ctx, tx, c.groups[t.GroupID].qualityKey(t, "fingerprint"), t.GroupID, task.ID); err != nil {
				return err
			}
			if err := notifyFingerprint(ctx, tx, t, "avoided", task.ID); err != nil {
				return err
			}
		}
		v, closed := c.closures[c.groups[t.GroupID].qualityKey(t, "fingerprint")]
		state.Avoiding, state.AffectingRunID = closed, v.RunID
		d.fingerprintEvidence = state.fingerprintEvidence
		if v.RunID == task.ID {
			d.Mismatches = p.MismatchThreshold
		}
		c.fpProgress = maps.Clone(c.fpProgress)
		if c.fpProgress == nil {
			c.fpProgress = make(map[detectionTarget]fingerprintProgress)
		}
		c.fpProgress[t] = state
	}
	data, err := json.Marshal(d)
	if err != nil {
		return err
	}
	*out = d
	_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_evidence SET decision=? WHERE run_id=?`, string(data), task.ID)
	return err
}
