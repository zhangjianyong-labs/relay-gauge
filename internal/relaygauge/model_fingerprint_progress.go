package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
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

func clearRemovedFingerprintDemands(ctx context.Context, tx *sql.Tx, channels map[string][]int64) error {
	previous, err := fingerprintRoutes(ctx, tx)
	if err != nil {
		return err
	}
	states, err := fingerprintStates(ctx, tx, `WHERE due_ms>0 OR avoiding=1 FOR UPDATE`)
	if err != nil {
		return err
	}
	for _, s := range states {
		included := slices.Contains(channels[s.Model], s.GroupID)
		if s.Avoiding && s.PlanEnd == "" && included != slices.Contains(previous[s.Model], s.GroupID) {
			reason := "route_removed"
			if included {
				reason = "route_restored"
			}
			// Membership is external to the plan. Never treat a route change as
			// an administrator pause, or resume a manually paused plan.
			if err := recordFingerprintAction(ctx, tx, s.AffectingRunID, s.LastRunID, "system", reason, nil, &s.fingerprintEvidence); err != nil {
				return err
			}
		}
		if included || s.Avoiding && s.WaitingMS == 0 {
			continue
		}
		s.WaitingMS = 0
		// Removing a route cancels a review, but only suspends recovery.
		if !s.Avoiding {
			s.NextMS = 0
		}
		if err := saveFingerprintProgress(ctx, tx, s.detectionTarget, s.fingerprintProgress); err != nil {
			return err
		}
	}
	return nil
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
	active, err := fingerprintCatalogActive(ctx, tx, pkg)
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
	p, cycle, _, err := readFingerprintPolicy(ctx, tx)
	if err != nil {
		return err
	}
	var hash string
	if !p.Enabled {
		cycle = -1
	} else if task.Package.supports(task.Model) {
		hash, err = fingerprintIdentity(ctx, tx, task.target(), task.Package.Version)
		if err != nil {
			return err
		}
	}
	data, err := json.Marshal(fingerprintDecision{Triggers: task.triggers, ConfidencePercent: p.ConfidencePercent})
	if err != nil {
		return err
	}
	auto := len(task.triggers) > 0
	_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_evidence(run_id,cycle,identity_hash,automatic,ordinary,decision) VALUES (?,?,?,?,?,?)`, task.ID, cycle, hash, auto, auto && task.triggers[0] != fpRecovery && task.triggers[0] != fpReview, string(data))
	return err
}

func finishFingerprintDecision(ctx context.Context, tx *sql.Tx, id int64, r fingerprintResult, failed, cancelled bool) error {
	var t detectionTarget
	var hash, version, source, event string
	var admitted, snapshot int64
	var data []byte
	var current bool
	err := tx.QueryRowContext(ctx, `SELECT r.station_id,r.group_id,r.model,r.package_version,r.initiator,e.cycle,e.identity_hash,e.successes,e.decision,
 (c.enabled AND (JSON_EXTRACT(r.parameters_json,'$.package_digest') IS NULL OR EXISTS(
 SELECT 1 FROM model_fingerprint_releases v WHERE v.activated AND NOT v.revoked
 AND v.version=c.package_version COLLATE ascii_bin AND v.digest=c.package_digest
 AND v.version=r.package_version COLLATE ascii_bin AND v.digest=JSON_UNQUOTE(JSON_EXTRACT(r.parameters_json,'$.package_digest'))))) IS TRUE
 FROM model_fingerprint_evidence e JOIN model_fingerprint_runs r ON r.id=e.run_id JOIN model_fingerprint_control c ON c.id=1 WHERE e.run_id=?`, id).Scan(&t.StationID, &t.GroupID, &t.Model, &version, &source, &admitted, &hash, &snapshot, &data, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var d fingerprintDecision
	if err = json.Unmarshal(data, &d); err != nil {
		return err
	}
	p, cycle, now, err := readFingerprintPolicy(ctx, tx)
	if err != nil {
		return err
	}
	d.Verdict = "ignored"
	switch {
	case admitted < 0:
		d.Reason = "提交时自动检测未开启"
	case !p.Enabled:
		d.Reason = "自动检测已关闭"
	case admitted != cycle:
		d.Reason = "自动检测开启周期已变化"
	case cancelled:
		d.Reason = "已取消"
	case hash == "":
		d.Reason = "未收录或校准不可用"
	case !current:
		d.Reason = "特征库版本已失效"
	default:
		actual, err := fingerprintIdentity(ctx, tx, t, version)
		if err != nil {
			return err
		}
		if actual != hash {
			d.Reason = "目标或凭据已变化"
			break
		}
		state, err := lockFingerprintProgress(ctx, tx, t)
		if err != nil {
			return err
		}
		state.reconcileVersion(hash)
		if failed {
			d.Verdict, d.Reason = "error", "检测失败，未计入连续判定"
		} else {
			d.classify(p, t.Model, r)
			if d.Verdict != "ignored" {
				state.scored(now, snapshot)
			}
		}
		previous := state.AffectingRunID
		event = state.apply(p, now, id, source, d.Verdict)
		d.fingerprintEvidence = state.fingerprintEvidence
		if event == "recovered" {
			if err := clearQualityOverrides(ctx, tx, t, qualityGrant{fingerprint: true}); err != nil {
				return err
			}
			d.AffectingRunID = previous
			d.Matches = p.RecoveryThreshold
		}
		if event == "avoided" {
			d.Mismatches = p.MismatchThreshold
		}
		if err = saveFingerprintProgress(ctx, tx, t, state); err != nil {
			return err
		}
	}
	// A cancelled or otherwise ineligible recovery still spent an attempt at
	// start. Report exhaustion only if the restriction survived this round.
	// An ignored result must not otherwise change the evidence or the plan.
	if source == fpRecovery && d.Verdict == "ignored" && event == "" {
		rows, err := fingerprintStates(ctx, tx, `WHERE `+fpTargetSQL+` AND avoiding=1 FOR UPDATE`, t.StationID, t.GroupID, t.Model)
		if err != nil {
			return err
		}
		if len(rows) == 1 && rows[0].PlanID == d.PlanID && rows[0].PlanLimit > 0 && rows[0].PlanUsed >= rows[0].PlanLimit {
			event = "exhausted"
			rows[0].finishPlan(event, now)
			d.fingerprintEvidence = rows[0].fingerprintEvidence
			if err := saveFingerprintProgress(ctx, tx, t, rows[0].fingerprintProgress); err != nil {
				return err
			}
		}
	}
	if event != "" {
		if err = notifyFingerprint(ctx, tx, t, event, id); err != nil {
			return err
		}
	}
	data, err = json.Marshal(d)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_evidence SET decision=? WHERE run_id=?`, string(data), id)
	return err
}

// Reconcile existing states only, never derive demands from historical runs.
// Membership changes, restarts and upgrades must not renew plan allowances.
func reconcileFingerprintPackage(ctx context.Context, tx *sql.Tx, pkg fingerprintPackage) error {
	states, err := fingerprintStates(ctx, tx, `FOR UPDATE`)
	if err != nil {
		return err
	}
	for _, row := range states {
		identity, err := fingerprintIdentity(ctx, tx, row.detectionTarget, pkg.Version)
		if err != nil {
			return err
		}
		if !pkg.supports(row.Model) && row.Avoiding {
			if err := notifyFingerprint(ctx, tx, row.detectionTarget, "unsupported", row.AffectingRunID); err != nil {
				return err
			}
		}
		if row.Version == identity {
			continue
		}
		row.reconcileVersion(identity)
		if err := saveFingerprintProgress(ctx, tx, row.detectionTarget, row.fingerprintProgress); err != nil {
			return err
		}
	}
	return nil
}
