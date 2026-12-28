package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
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
	now := time.Now()
	d := fingerprintDecision{Verdict: "ignored", Triggers: task.triggers, ConfidencePercent: task.confidence}
	switch {
	case task.cycle < 0:
		d.Reason = "提交时自动检测未开启"
	case !p.Enabled:
		d.Reason = "自动检测已关闭"
	case task.cycle != c.fingerprintCycle:
		d.Reason = "自动检测开启周期已变化"
	case failure == fingerprintReviewExpired || !task.review.current(c, t, now):
		d.Reason = fingerprintReviewExpired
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
		if state.apply(p, now.UnixMilli(), task.ID, d.Verdict) == "avoided" {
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
