package relaygauge

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// An automatic review or recovery can be due without a single local queue
// entry. Probe the indexed deadlines before taking the global scheduler lock.
// A blocked overdue target must not hide the next future deadline or spin.
func (s *store) fingerprintTick() (time.Time, error) {
	var due bool
	var now int64
	var delay sql.NullInt64
	start := time.Now()
	err := s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		return c.QueryRowContext(ctx, `SELECT IF(enabled,EXISTS(SELECT 1 FROM model_fingerprint_progress WHERE due_ms>0 AND due_ms<=now_ms),0),
            IF(enabled,(SELECT MIN(due_ms) FROM model_fingerprint_progress WHERE due_ms>now_ms)-now_ms,NULL),now_ms
            FROM model_fingerprint_policy CROSS JOIN (SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED) AS now_ms) clock WHERE id=1`).Scan(&due, &delay, &now)
	})
	var next time.Time
	if delay.Valid {
		next = start.Add(time.Duration(delay.Int64) * time.Millisecond)
	}
	// A due task may be blocked by either daily limit. The database clock,
	// not this node's local calendar, determines the shared reset deadline.
	if due {
		next = earlier(next, start.Add(time.Duration(nextFingerprintDay(now)-now)*time.Millisecond))
	}
	err = errors.Join(err, s.dispatchFingerprints(due))
	return next, err
}

func nextFingerprintDay(now int64) int64 {
	return (fingerprintDay(now)+1)*(24*time.Hour).Milliseconds() - (8 * time.Hour).Milliseconds()
}

// The scheduler row serializes selection, eligibility, charging and start. No
// slot, budget or plan attempt is reserved merely for being in the due index.
type fingerprintChoice struct {
	id       int64
	owner    string
	priority int
	since    int64
	fpState
	reasons []string
}

func (c fingerprintChoice) tier(now int64) int {
	return max(0, c.priority-int((now-c.since)/fpMinute/2))
}

func fingerprintUsage(ctx context.Context, tx *sql.Tx, now int64) (fingerprintQuota, map[detectionTarget]int, error) {
	var q fingerprintQuota
	counts := map[detectionTarget]int{}
	rows, err := tx.QueryContext(ctx, `SELECT r.station_id,r.group_id,r.model,COUNT(*),SUM(e.ordinary) FROM model_fingerprint_evidence e JOIN model_fingerprint_runs r ON r.id=e.run_id WHERE e.started_day=? AND e.automatic GROUP BY r.station_id,r.group_id,r.model`, fingerprintDay(now))
	if err != nil {
		return q, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var t detectionTarget
		var n, o int
		if err := rows.Scan(&t.StationID, &t.GroupID, &t.Model, &n, &o); err != nil {
			return q, nil, err
		}
		counts[t] = n
		q.Used += n
		q.Ordinary += o
	}
	return q, counts, rows.Err()
}

func fingerprintRoutes(ctx context.Context, tx *sql.Tx) (map[string][]int64, error) {
	data, err := lockCodexModelRoutes(ctx, tx)
	if err != nil {
		return nil, err
	}
	return loadCodexRouteChannels(ctx, tx, data)
}
func (s *store) fingerprintRoutable(ctx context.Context, tx *sql.Tx, t detectionTarget, channels map[string][]int64) (bool, error) {
	if !slices.Contains(channels[t.Model], t.GroupID) {
		return false, nil
	}
	candidates, err := s.routeCandidates(ctx, tx, t.Model, []int64{t.GroupID}, nil)
	return len(candidates) == 1 && candidates[0].StationID == t.StationID && candidates[0].Status == "available", err
}
func (s *store) authorizeAutomaticFingerprint(ctx context.Context, tx *sql.Tx, task fingerprintTask) error {
	p, cycle, _, err := readFingerprintPolicy(ctx, tx)
	if err != nil {
		return err
	}
	if !p.Enabled || cycle != task.cycle {
		return context.Canceled
	}
	routes, err := fingerprintRoutes(ctx, tx)
	if err != nil {
		return err
	}
	ok, err := s.fingerprintRoutable(ctx, tx, task.target(), routes)
	if err != nil {
		return err
	}
	if !ok {
		return context.Canceled
	}
	allowed, err := frozenFingerprintAllowed(ctx, tx, task)
	if err != nil {
		return err
	}
	if !allowed {
		return context.Canceled
	}
	return nil
}

// A transient condition is not an administrator pause. Record only state
// transitions observed at due checks; peer scans must not duplicate them.
func (row *fpState) recoveryCondition(ctx context.Context, tx *sql.Tx, reason string) error {
	if !row.Avoiding || row.PlanEnd != "" || row.BlockedBy == reason {
		return nil
	}
	before := row.fingerprintEvidence
	row.BlockedBy = reason
	if reason == "" {
		reason = "conditions_restored"
	}
	if err := recordFingerprintAction(ctx, tx, row.AffectingRunID, row.LastRunID, "system", reason, &before, &row.fingerprintEvidence); err != nil {
		return err
	}
	return saveFingerprintProgress(ctx, tx, row.detectionTarget, row.fingerprintProgress)
}

func (s *store) automaticFingerprintChoices(ctx context.Context, tx *sql.Tx, p fingerprintPolicy, now int64, notices *fingerprintNotices) ([]fingerprintChoice, error) {
	var due bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_progress WHERE due_ms>0 AND due_ms<=?)`, now).Scan(&due); err != nil || !due {
		return nil, err
	}
	routes, err := fingerprintRoutes(ctx, tx)
	if err != nil {
		return nil, err
	}
	active, err := s.readFingerprintRelease(ctx, tx)
	if err != nil {
		return nil, err
	}
	// A running round owns the whole group. Queued work only reserves its
	// own model; other models in the group still compete by tier and age.
	states, err := fingerprintStates(ctx, tx, `WHERE due_ms>0 AND due_ms<=?
 AND NOT EXISTS(SELECT 1 FROM model_fingerprint_runs busy
 WHERE busy.group_id=model_fingerprint_progress.group_id AND busy.status='running')
 ORDER BY due_ms,group_id,model FOR UPDATE`, now)
	if err != nil {
		return nil, err
	}
	if !active.Enabled {
		for _, row := range states {
			if err := row.recoveryCondition(ctx, tx, "package_unavailable"); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	q, counts, err := fingerprintUsage(ctx, tx, now)
	if err != nil {
		return nil, err
	}
	var choices []fingerprintChoice
	var budgetNotified bool
	for _, row := range states {
		t := row.detectionTarget
		before := row.fingerprintProgress
		if !s.fingerprintPackage.supports(t.Model) {
			if row.Avoiding && row.BlockedBy != "model_unsupported" {
				if err := row.recoveryCondition(ctx, tx, "model_unsupported"); err != nil {
					return nil, err
				}
				if err := notices.publish(ctx, tx, t, "unsupported", row.AffectingRunID, 0); err != nil {
					return nil, err
				}
			}
			continue
		}
		hash, err := fingerprintIdentity(ctx, tx, t, s.fingerprintPackage.Version)
		if err != nil {
			return nil, err
		}
		row.reconcileVersion(hash)
		if !slices.Contains(routes[t.Model], t.GroupID) {
			row.WaitingMS = 0
		}
		reasons := row.reasons(p, now)
		if before != row.fingerprintProgress {
			if err := saveFingerprintProgress(ctx, tx, t, row.fingerprintProgress); err != nil {
				return nil, err
			}
		}
		if len(reasons) == 0 {
			continue
		}
		q.Target = counts[t]
		if p.allowance(q, reasons[0]) != "" {
			if err := row.recoveryCondition(ctx, tx, "budget_unavailable"); err != nil {
				return nil, err
			}
			if !budgetNotified {
				if err := notices.publish(ctx, tx, t, "budget", 0, now); err != nil {
					return nil, err
				}
				budgetNotified = true
			}
			continue
		}
		if err := checkFingerprintOccupancy(ctx, tx, t.GroupID, t.Model); errors.Is(err, errGroupRunActive) {
			continue
		} else if err != nil {
			return nil, err
		}
		ok, err := s.fingerprintRoutable(ctx, tx, t, routes)
		if err != nil {
			return nil, err
		}
		if !ok {
			if slices.Contains(routes[t.Model], t.GroupID) {
				if err := row.recoveryCondition(ctx, tx, "target_unavailable"); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := row.recoveryCondition(ctx, tx, ""); err != nil {
			return nil, err
		}
		priority := 3
		switch reasons[0] {
		case fpRecovery, fpReview:
			priority = 1
		case fpCount:
			priority = 4
		}
		choices = append(choices, fingerprintChoice{fpState: row, reasons: reasons, priority: priority, since: row.due()})
	}
	return choices, nil
}

var errFingerprintDayChanged = errors.New("fingerprint quota day changed before start")
var errVerifyFingerprintCopy = errors.New("verify local fingerprint copy before automatic admission")

func (s *store) pickFingerprint(ctx context.Context, tx *sql.Tx, verified bool, notices *fingerprintNotices) (fingerprintTask, error) {
	var empty fingerprintTask
	p, cycle, now, err := readFingerprintPolicy(ctx, tx)
	if err != nil {
		return empty, err
	}
	var running int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_fingerprint_runs WHERE status='running'`).Scan(&running); err != nil || running >= p.Concurrency {
		return empty, err
	}
	var choices []fingerprintChoice
	var manual fingerprintChoice
	err = tx.QueryRowContext(ctx, `SELECT r.id,r.accepted_instance,IF(r.initiator='batch',2,0),CAST(UNIX_TIMESTAMP(r.created_at)*1000 AS SIGNED)
 FROM model_fingerprint_runs r WHERE r.status='queued' AND NOT EXISTS(SELECT 1 FROM model_fingerprint_runs busy WHERE busy.group_id=r.group_id AND busy.status='running')
 ORDER BY GREATEST(0,IF(r.initiator='batch',2,0)-(TIMESTAMPDIFF(MINUTE,r.created_at,CURRENT_TIMESTAMP(3)) DIV 2)),r.id LIMIT 1`).Scan(&manual.id, &manual.owner, &manual.priority, &manual.since)
	if err == nil {
		choices = append(choices, manual)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return empty, err
	}
	if p.Enabled {
		automatic, err := s.automaticFingerprintChoices(ctx, tx, p, now, notices)
		if err != nil {
			return empty, err
		}
		choices = append(choices, automatic...)
	}
	if len(choices) == 0 {
		return empty, nil
	}
	choice := slices.MinFunc(choices, func(a, b fingerprintChoice) int {
		if order := cmp.Compare(a.tier(now), b.tier(now)); order != 0 {
			return order
		}
		return cmp.Compare(a.since, b.since)
	})
	var task fingerprintTask
	var state fingerprintProgress
	if choice.id > 0 {
		pending, mine := s.fingerprintPending[choice.id]
		if !mine || choice.owner != s.instanceID {
			return empty, nil
		}
		task = pending
		if p.Enabled && task.Package.supports(task.Model) {
			state, err = lockFingerprintProgress(ctx, tx, task.target())
			if err != nil {
				return empty, err
			}
		}
	} else {
		if !verified {
			return empty, errVerifyFingerprintCopy
		}
		active, err := s.readFingerprintRelease(ctx, tx)
		if err != nil {
			return empty, err
		}
		task.Package, task.runner = s.localFingerprintRelease(active)
		if task.runner == nil {
			return empty, nil
		}
		task.StationID, task.GroupID, task.Model = choice.StationID, choice.GroupID, choice.Model
		task.cycle, task.triggers = cycle, choice.reasons
		if err := s.loadFingerprintTarget(ctx, tx, 0, &task, nil, nil); err != nil {
			return empty, err
		}
		if err := s.insertFingerprintRun(ctx, tx, &task, fingerprintRouteSnapshot{}, rand.Text(), choice.reasons[0]); err != nil {
			return empty, err
		}
		state = choice.fingerprintProgress
		state.WaitingMS = 0
		switch choice.reasons[0] {
		case fpReview:
			state.NextMS = 0
		case fpRecovery:
			if state.PlanUsed == 0 {
				state.PlanStartedMS = now
			}
			state.PlanUsed++
			state.scheduleRegular(now)
		}
		if err := saveFingerprintProgress(ctx, tx, task.target(), state); err != nil {
			return empty, err
		}
	}
	if err := s.startFingerprintOnDay(ctx, tx, task.ID, now); err != nil {
		return empty, err
	}
	// Freeze the charged plan even if a pause, upgrade or cancellation later
	// makes the result ineligible for a live decision.
	d := fingerprintDecision{Triggers: task.triggers, ConfidencePercent: p.ConfidencePercent}
	if state.Avoiding {
		d.fingerprintEvidence = state.fingerprintEvidence
	}
	data, err := json.Marshal(d)
	if err != nil {
		return empty, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_evidence SET started_day=?,successes=?,decision=? WHERE run_id=?`, fingerprintDay(now), state.Successes, string(data), task.ID)
	return task, err
}

// The day predicate and started_at must use the same MySQL statement clock.
func (s *store) startFingerprintOnDay(ctx context.Context, tx *sql.Tx, id, now int64) error {
	end := nextFingerprintDay(now)
	update, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='running',started_at=CURRENT_TIMESTAMP(3)
 WHERE id=? AND status='queued' AND accepted_instance=? AND TIMESTAMPDIFF(MICROSECOND,created_at,CURRENT_TIMESTAMP(3))<queue_timeout_ms*1000
 AND CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED) BETWEEN ? AND ?`, id, s.instanceID, end-(24*time.Hour).Milliseconds(), end-1)
	if err != nil {
		return err
	}
	if count, err := update.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		// The clock crossed the quota boundary or a queued round expired.
		// Roll back the tentative plan charge and reselect under the new clock.
		return errFingerprintDayChanged
	}
	return nil
}
