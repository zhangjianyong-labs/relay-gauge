package relaygauge

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"slices"
	"time"
)

type fingerprintManagementTarget struct {
	fpState
	LastResult        json.RawMessage `json:"last_result,omitempty"`
	LastStatus        string          `json:"last_status,omitempty"`
	LastSource        string          `json:"last_source,omitempty"`
	LastFinishedAt    *time.Time      `json:"last_finished_at,omitempty"`
	RunningRecoveryID int64           `json:"running_recovery_id,omitempty"`
	Available         bool            `json:"available"`
	Supported         bool            `json:"supported"`
	TargetUsed        int             `json:"target_used"`
	Reason            string          `json:"reason"`
	OverrideUntil     string          `json:"override_until,omitempty"`
	Judgment          string          `json:"judgment,omitempty"`
}
type fingerprintManagement struct {
	Policy        fingerprintPolicy             `json:"policy"`
	Used          int                           `json:"used"`
	Ordinary      int                           `json:"ordinary"`
	Requests      int                           `json:"requests"`
	EstimateUSD   string                        `json:"estimate_usd"`
	UnknownCosts  int                           `json:"unknown_costs"`
	PausedModels  []string                      `json:"paused_models"`
	QualityPolicy string                        `json:"quality_policy"`
	Targets       []fingerprintManagementTarget `json:"targets"`
}

func (view *fingerprintManagement) costs(ctx context.Context, tx *sql.Tx, now int64) error {
	// Only sent questions can carry an estimate. An uncertain send counts as
	// unknown, not as a request. As in aggregateCodexPeriod, leave 20 integer
	// digits for SUM growth and group exceptional amounts by their exact bytes.
	rows, err := tx.QueryContext(ctx, `WITH questions AS (
 SELECT q.sent,IF(q.sent,q.estimate,NULL) AS amount
 FROM model_fingerprint_evidence e JOIN model_fingerprint_runs r ON r.id=e.run_id
 JOIN JSON_TABLE(r.result_json,'$.questions[*]' COLUMNS (
   sent BOOLEAN PATH '$.sent', status LONGTEXT PATH '$.status', estimate LONGTEXT PATH '$.estimate_usd'
 )) q
 WHERE e.started_day=? AND r.result_json IS NOT NULL AND (q.sent OR BINARY q.status IN ('send_unknown','in_flight'))
 ), priced AS (
 SELECT sent,amount,IF(BINARY REGEXP_SUBSTR(amount,'^[0-9]{1,15}([.][0-9]{1,30})?')=BINARY amount,NULL,BINARY amount) AS exceptional
 FROM questions
 ) SELECT COUNT(IF(sent,1,NULL)),COUNT(*)-COUNT(amount),exceptional,
 SUM(IF(exceptional IS NULL AND amount IS NOT NULL,CAST(amount AS DECIMAL(65,30)),0))
 FROM priced GROUP BY exceptional`, fingerprintDay(now))
	if err != nil {
		return err
	}
	defer rows.Close()
	total := new(big.Rat)
	for rows.Next() {
		var requests, unknown int
		var exceptional *string
		var subtotal string
		if err := rows.Scan(&requests, &unknown, &exceptional, &subtotal); err != nil {
			return err
		}
		view.Requests += requests
		view.UnknownCosts += unknown
		if exceptional != nil {
			amount, ok := new(big.Rat).SetString(*exceptional)
			if !ok {
				view.UnknownCosts += requests
				continue
			}
			total.Add(total, amount.Mul(amount, big.NewRat(int64(requests), 1)))
			continue
		}
		amount, ok := new(big.Rat).SetString(subtotal)
		if !ok {
			return errors.New("指纹费用汇总无效。")
		}
		total.Add(total, amount)
	}
	view.EstimateUSD = total.FloatString(8)
	return rows.Err()
}

// Keep progress for removed groups. Like fingerprintIdentity, a missing
// station/group binding or secret yields an empty identity, not a missing row.
func addFingerprintProgress(ctx context.Context, tx *sql.Tx, targets map[detectionTarget]fingerprintManagementTarget, pkg fingerprintPackage, p fingerprintPolicy, now int64) error {
	active, err := fingerprintCatalogActive(ctx, tx, pkg)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT fp.station_id,fp.group_id,fp.model,fp.state_json,
 COALESCE(SHA2(CONCAT(?,`+fingerprintTargetBytesSQL+`),256),'')
 FROM model_fingerprint_progress fp
 LEFT JOIN station_groups g ON ? AND g.id=fp.group_id AND g.station_id=fp.station_id
 LEFT JOIN stations s ON s.id=g.station_id
 LEFT JOIN station_group_secrets k ON k.group_id=g.id
 LEFT JOIN station_generation_settings gs ON gs.station_id=s.id`, pkg.Version, active)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row fingerprintManagementTarget
		var data []byte
		var identity string
		if err := rows.Scan(&row.StationID, &row.GroupID, &row.Model, &data, &identity); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &row.fingerprintProgress); err != nil {
			return err
		}
		row.expire(p, now)
		row.pending(p, now)
		if active {
			row.reconcileVersion(identity)
		}
		targets[row.detectionTarget] = row
	}
	return rows.Err()
}

// A cancelled, ineligible or switch-off round belongs to history, not to the
// scheduling state. Only project it onto the read model, never back into state.
func addFingerprintLatest(ctx context.Context, tx *sql.Tx, targets map[detectionTarget]fingerprintManagementTarget) error {
	rows, err := tx.QueryContext(ctx, `WITH latest AS (
 SELECT id, ROW_NUMBER() OVER(PARTITION BY station_id,group_id,BINARY model ORDER BY finished_at DESC,id DESC) AS pos
 FROM model_fingerprint_runs WHERE finished_at IS NOT NULL
 UNION ALL SELECT id,1 FROM model_fingerprint_runs WHERE status='running' AND initiator='recovery'
 ) SELECT r.station_id,r.group_id,r.model,r.id,r.status,IF(r.source_work_id IS NULL,r.initiator,'work'),
 CAST(UNIX_TIMESTAMP(r.finished_at)*1000 AS SIGNED),
 COALESCE(st.reason,r.error,''),COALESCE(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(e.decision,'$.verdict')),''),'ignored'),
 `+fingerprintResultSummarySQL+`
 FROM latest l JOIN model_fingerprint_runs r ON r.id=l.id
 LEFT JOIN model_fingerprint_evidence e ON e.run_id=r.id
 LEFT JOIN model_fingerprint_stops st ON st.run_id=r.id WHERE l.pos=1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var t detectionTarget
		var id int64
		var status, source, reason, verdict string
		var result json.RawMessage
		var finishedMS *int64
		if err := rows.Scan(&t.StationID, &t.GroupID, &t.Model, &id, &status, &source, &finishedMS, &reason, &verdict, &result); err != nil {
			return err
		}
		row := targets[t]
		row.detectionTarget = t
		if status == "running" {
			row.RunningRecoveryID = id
		} else {
			row.LastRunID, row.LastVerdict = id, verdict
			row.LastStatus, row.LastSource, row.LastFinishedAt = fingerprintHistoryStatus(status, reason), source, fingerprintTime(finishedMS)
			row.LastResult, err = summarizeFingerprintResult(result, t.Model, row.LastStatus)
			if err != nil {
				return err
			}
		}
		targets[t] = row
	}
	return rows.Err()
}

func (s *store) fingerprintOverview() (fingerprintManagement, error) {
	view := fingerprintManagement{Targets: []fingerprintManagementTarget{}}
	pkg := s.fingerprintCatalog()
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		p, _, now, err := readFingerprintPolicy(ctx, tx)
		if err != nil {
			return err
		}
		view.Policy = p
		quality, err := readCodexQuality(ctx, tx)
		if err != nil {
			return err
		}
		view.QualityPolicy = quality.Policy
		q, counts, err := fingerprintUsage(ctx, tx, now)
		if err != nil {
			return err
		}
		view.Used, view.Ordinary = q.Used, q.Ordinary
		if err := view.costs(ctx, tx, now); err != nil {
			return err
		}
		targets := map[detectionTarget]fingerprintManagementTarget{}
		if err := addFingerprintProgress(ctx, tx, targets, pkg, p, now); err != nil {
			return err
		}
		routes, err := s.savedQualityRoutes(ctx, tx)
		if err != nil {
			return err
		}
		view.PausedModels = fingerprintPausedModels(routes, quality)
		for _, route := range routes {
			for _, c := range route.Channels {
				if c.StationID == 0 {
					continue
				}
				t := detectionTarget{c.StationID, c.GroupID, route.Model}
				row := targets[t]
				row.detectionTarget = t
				row.Available = c.Status == "available"
				row.OverrideUntil = c.FingerprintOverrideUntil
				row.Judgment = c.Judgment
				targets[t] = row
			}
		}
		if err := addFingerprintLatest(ctx, tx, targets); err != nil {
			return err
		}
		for t, row := range targets {
			row.TargetUsed = counts[t]
			row.Version = "" // The internal configuration identity must not leave the store.
			row.Supported = pkg.supports(t.Model)
			if row.WaitingMS > 0 && q.Ordinary >= p.ordinaryLimit() {
				row.Reason = "普通额度已用完，剩余额度预留给复核和恢复"
			}
			view.Targets = append(view.Targets, row)
		}
		slices.SortFunc(view.Targets, func(a, b fingerprintManagementTarget) int {
			return cmp.Or(cmp.Compare(a.StationID, b.StationID), cmp.Compare(a.GroupID, b.GroupID), cmp.Compare(a.Model, b.Model))
		})
		return nil
	})
	return view, err
}

type fingerprintAffectedTarget struct {
	detectionTarget
	AffectingRunID int64 `json:"affecting_run_id"`
}

type fingerprintSettingsTarget struct {
	fingerprintAffectedTarget
	Available bool `json:"available"`
	Avoiding  bool `json:"avoiding"`
}

type fingerprintSettingsView struct {
	Policy        fingerprintPolicy           `json:"policy"`
	QualityPolicy string                      `json:"quality_policy"`
	PausedModels  []string                    `json:"paused_models"`
	Targets       []fingerprintSettingsTarget `json:"targets"`
}

func fingerprintPausedModels(routes []responsesRoute, current codexQualitySettings) []string {
	if current.FingerprintEnabled || current.Policy != qualityStrict {
		return []string{}
	}
	next := current
	next.FingerprintEnabled = true
	return newlyPausedModels(routes, current, next)
}

// The editor and the locked confirmation must use the same route snapshot rules.
// Neither needs history, quota usage or per-question costs.
func (s *store) fingerprintSwitchPreview(ctx context.Context, tx *sql.Tx, p fingerprintPolicy) (fingerprintSettingsView, error) {
	view := fingerprintSettingsView{Policy: p, Targets: []fingerprintSettingsTarget{}}
	quality, err := readCodexQuality(ctx, tx)
	if err != nil {
		return view, err
	}
	routes, err := s.savedQualityRoutes(ctx, tx)
	if err != nil {
		return view, err
	}
	view.QualityPolicy = quality.Policy
	view.PausedModels = fingerprintPausedModels(routes, quality)
	for _, route := range routes {
		for _, c := range route.Channels {
			if c.Status == "available" && c.FingerprintAvoiding {
				id := detectionTarget{c.StationID, c.GroupID, route.Model}
				view.Targets = append(view.Targets, fingerprintSettingsTarget{
					fingerprintAffectedTarget: fingerprintAffectedTarget{id, c.FingerprintRunID}, Available: true, Avoiding: true,
				})
			}
		}
	}
	return view, nil
}

type fingerprintPolicyChange struct {
	Policy        fingerprintPolicy           `json:"policy"`
	Confirmed     bool                        `json:"confirmed"`
	Paused        []string                    `json:"paused_models"`
	QualityPolicy string                      `json:"quality_policy"`
	Affected      []fingerprintAffectedTarget `json:"affected_targets"`
}

func (s *store) checkFingerprintSwitch(ctx context.Context, tx *sql.Tx, current fingerprintPolicy, change fingerprintPolicyChange) error {
	var paused []string
	if change.Affected == nil { // Legacy confirmations only included the pause list.
		var err error
		paused, err = s.fingerprintRouteImpact(ctx, tx, change.Policy.Enabled)
		if err != nil {
			return err
		}
	} else {
		view, err := s.fingerprintSwitchPreview(ctx, tx, current)
		if err != nil {
			return err
		}
		if view.QualityPolicy != change.QualityPolicy {
			return validationError("全局质量策略已变化，请刷新后重新确认。")
		}
		paused = view.PausedModels
		affected := make(map[fingerprintAffectedTarget]bool, len(view.Targets))
		for _, target := range view.Targets {
			affected[target.fingerprintAffectedTarget] = true
		}
		for _, target := range change.Affected {
			if !affected[target] {
				return validationError("避让组合已变化，请刷新后重新确认。")
			}
			delete(affected, target)
		}
		if len(affected) != 0 {
			return validationError("避让组合已变化，请刷新后重新确认。")
		}
	}
	if !slices.Equal(paused, change.Paused) {
		return validationError("可能停转的模型已变化，请刷新后重新确认。")
	}
	return nil
}

func (s *store) saveFingerprintPolicy(next fingerprintPolicy, confirmed bool, paused []string) error {
	return s.applyFingerprintPolicy(fingerprintPolicyChange{Policy: next, Confirmed: confirmed, Paused: paused})
}

func (s *store) applyFingerprintPolicy(change fingerprintPolicyChange) error {
	next := change.Policy
	if !change.Confirmed {
		return validationError("请确认自动检测费用及选路影响。")
	}
	if err := next.validate(); err != nil {
		return err
	}
	err := s.configTransaction(context.Background(), configSettings, func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT id FROM model_fingerprint_policy WHERE id=1 FOR UPDATE`); err != nil {
			return err
		}
		p, cycle, now, err := readFingerprintPolicy(ctx, tx)
		if err != nil {
			return err
		}
		if p.Revision != next.Revision {
			return validationError("检测策略已更新，请刷新后再确认。")
		}
		next.Revision++
		if p.Enabled != next.Enabled {
			if err := s.checkFingerprintSwitch(ctx, tx, p, change); err != nil {
				return err
			}
			cycle++
		}
		reset := p.Enabled != next.Enabled || p.ConfidencePercent != next.ConfidencePercent || p.MismatchThreshold != next.MismatchThreshold || p.RecoveryThreshold != next.RecoveryThreshold
		states, err := fingerprintStates(ctx, tx, `FOR UPDATE`)
		if err != nil {
			return err
		}
		for _, row := range states {
			before := row.fingerprintProgress
			// A longer window cannot revive a streak already expired under the old policy.
			row.expire(p, now)
			if reset {
				row.resetEvidence()
			}
			row.expire(next, now)
			if !next.Enabled {
				row.WaitingMS = 0
			} else {
				row.pending(next, now)
			}
			if before.Avoiding && before.PlanEnd == "" && p.Enabled != next.Enabled {
				reason := "disabled"
				if next.Enabled {
					reason = "enabled"
				}
				if err := recordFingerprintAction(ctx, tx, before.AffectingRunID, before.LastRunID, "system", reason, &before.fingerprintEvidence, &row.fingerprintEvidence); err != nil {
					return err
				}
			}
			if row.fingerprintProgress != before {
				if err := saveFingerprintProgress(ctx, tx, row.detectionTarget, row.fingerprintProgress); err != nil {
					return err
				}
			}
		}
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_policy SET enabled=?,cycle=?,settings=? WHERE id=1`, next.Enabled, cycle, string(data))
		return err
	})
	if err == nil {
		s.wakeScheduler()
		signalBackground(s.feishuWake)
	}
	return err
}

type fingerprintAction struct {
	detectionTarget
	Action         string `json:"action"`
	PolicyRevision int64  `json:"policy_revision"`
	PlanLimit      int    `json:"plan_limit"`
	Confirmed      bool   `json:"confirmed"`
	Reason         string `json:"reason"`
	LastRunID      int64  `json:"last_run_id"`
	AffectingRunID int64  `json:"affecting_run_id"`
}

func (s *store) manageFingerprint(in fingerprintAction) error {
	if !in.Confirmed || in.StationID <= 0 || in.GroupID <= 0 || validateGPTModel(in.Model) != nil || in.LastRunID <= 0 || in.AffectingRunID <= 0 {
		return validationError("请确认组合、最近结果和选路影响。")
	}
	if in.Action == "release" {
		if !slices.Contains([]string{"verified", "false_positive", "unsupported", "other"}, in.Reason) {
			return validationError("请选择人工解除原因。")
		}
	} else if in.Reason != "" {
		return validationError("操作原因无效。")
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		p, _, now, err := readFingerprintPolicy(ctx, tx)
		if err != nil {
			return err
		}
		t := in.detectionTarget
		pkg := s.fingerprintCatalog()
		active, err := fingerprintCatalogActive(ctx, tx, pkg)
		if err != nil {
			return err
		}
		state, err := lockFingerprintProgress(ctx, tx, t)
		if err != nil {
			return err
		}
		var latest int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT id FROM model_fingerprint_runs WHERE station_id=? AND group_id=? AND BINARY model=? AND finished_at IS NOT NULL ORDER BY finished_at DESC,id DESC LIMIT 1),?)`, t.StationID, t.GroupID, t.Model, state.LastRunID).Scan(&latest); err != nil {
			return err
		}
		if !state.Avoiding || latest != in.LastRunID || state.AffectingRunID != in.AffectingRunID {
			return validationError("避让状态或最近结果已变化，请刷新后再确认。")
		}
		if active {
			identity, err := fingerprintIdentity(ctx, tx, t, pkg.Version)
			if err != nil {
				return err
			}
			state.reconcileVersion(identity)
		}
		state.expire(p, now)
		before := state.fingerprintEvidence
		switch {
		case in.Action == "pause" && !state.Paused:
			state.Paused = true
		case in.Action == "resume" && state.Paused && state.PlanUsed < state.PlanLimit:
			state.Paused = false
		case in.Action == "restart" && state.PlanUsed >= state.PlanLimit:
			if in.PolicyRevision != p.Revision || in.PlanLimit != p.RecoveryThreshold+2 {
				return validationError("恢复策略或轮次额度已变化，请刷新后重新确认费用。")
			}
			var busy bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_runs WHERE group_id=? AND BINARY model=? AND status='running')`, t.GroupID, t.Model).Scan(&busy); err != nil {
				return err
			}
			if busy {
				return errGroupRunActive
			}
			state.restartPlan(p, now)
		case in.Action == "release":
			state.release("released", now)
			state.EffectiveRunID = in.LastRunID
			state.WaitingMS = 0
			if err = notifyFingerprint(ctx, tx, t, "released", in.AffectingRunID); err != nil {
				return err
			}
			if err = clearQualityOverrides(ctx, tx, t, qualityGrant{fingerprint: true}); err != nil {
				return err
			}
		default:
			return validationError("该操作不适用于当前恢复计划。")
		}
		if in.Action == "pause" || in.Action == "release" {
			if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_cancel_requests(run_id) SELECT id FROM model_fingerprint_runs WHERE station_id=? AND group_id=? AND BINARY model=? AND status='running' AND initiator='recovery'`, t.StationID, t.GroupID, t.Model); err != nil {
				return err
			}
		}
		if err := saveFingerprintProgress(ctx, tx, t, state); err != nil {
			return err
		}
		return recordFingerprintAction(ctx, tx, in.AffectingRunID, in.LastRunID, in.Action, in.Reason, &before, &state.fingerprintEvidence)
	})
	if err == nil {
		s.wakeScheduler()
		signalBackground(s.feishuWake)
	}
	return err
}

func recordFingerprintAction(ctx context.Context, tx *sql.Tx, affecting, last int64, action, reason string, before, after *fingerprintEvidence) error {
	snapshot, err := json.Marshal(fingerprintActionSnapshot{Before: before, After: after})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_actions(affecting_run_id,last_run_id,action,reason,snapshot) VALUES (?,?,?,?,?)`, affecting, last, action, reason, string(snapshot))
	return err
}

type fingerprintActionSnapshot struct {
	Before *fingerprintEvidence `json:"before,omitempty"`
	After  *fingerprintEvidence `json:"after,omitempty"`
}

type fingerprintActionView struct {
	fingerprintActionSnapshot
	Action    string    `json:"action"`
	Reason    string    `json:"reason"`
	LastRunID int64     `json:"last_run_id"`
	CreatedAt time.Time `json:"created_at"`
}

func (h *benchmarkHandler) fingerprintManagement(w http.ResponseWriter, path string, data map[string]json.RawMessage, settingsOnly bool) {
	s, ok := h.store.(*store)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "自动检测暂不可用。")
		return
	}
	if settingsOnly {
		var view fingerprintSettingsView
		err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			p, _, _, err := readFingerprintPolicy(ctx, tx)
			if err != nil {
				return err
			}
			view, err = s.fingerprintSwitchPreview(ctx, tx, p)
			return err
		})
		writeStoreResult(w, 200, view, err)
		return
	}
	if data != nil {
		if path == "/api/model-fingerprint/action" {
			var in fingerprintAction
			if decodeFingerprintInput(data, &in) != nil {
				writeError(w, 400, "操作参数无效。")
				return
			}
			err := s.manageFingerprint(in)
			writeStoreResult(w, 200, map[string]bool{"saved": true}, err)
			return
		}
		var in fingerprintPolicyChange
		if decodeFingerprintInput(data, &in) != nil || (data["quality_policy"] != nil || data["affected_targets"] != nil) && (in.QualityPolicy == "" || in.Affected == nil) {
			writeError(w, 400, "检测策略参数无效。")
			return
		}
		if err := s.applyFingerprintPolicy(in); err != nil {
			writeStoreResult(w, 400, nil, err)
			return
		}
	}
	view, err := s.fingerprintOverview()
	writeStoreResult(w, 200, view, err)
}
