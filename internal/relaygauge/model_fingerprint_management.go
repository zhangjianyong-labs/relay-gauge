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
	LastResult     json.RawMessage `json:"last_result,omitempty"`
	LastStatus     string          `json:"last_status,omitempty"`
	LastSource     string          `json:"last_source,omitempty"`
	LastFinishedAt *time.Time      `json:"last_finished_at,omitempty"`
	Available      bool            `json:"available"`
	Supported      bool            `json:"supported"`
	TargetUsed     int             `json:"target_used"`
	Reason         string          `json:"reason"`
	Judgment       string          `json:"judgment,omitempty"`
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

// A cancelled, ineligible or switch-off round belongs to history, not to the
// scheduling state. Only project it onto the read model, never back into state.
func addFingerprintLatest(ctx context.Context, tx *sql.Tx, targets map[detectionTarget]fingerprintManagementTarget) error {
	rows, err := tx.QueryContext(ctx, `WITH latest AS (
 SELECT id, ROW_NUMBER() OVER(PARTITION BY station_id,group_id,BINARY model ORDER BY finished_at DESC,id DESC) AS pos
 FROM model_fingerprint_runs WHERE finished_at IS NOT NULL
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
		row.LastRunID, row.LastVerdict = id, verdict
		row.LastStatus, row.LastSource, row.LastFinishedAt = fingerprintHistoryStatus(status, reason), source, fingerprintTime(finishedMS)
		row.LastResult, err = summarizeFingerprintResult(result, t.Model, row.LastStatus)
		if err != nil {
			return err
		}
		targets[t] = row
	}
	return rows.Err()
}

func (s *store) fingerprintOverview() (fingerprintManagement, error) {
	view := fingerprintManagement{Targets: []fingerprintManagementTarget{}}
	pkg := s.fingerprintCatalog()
	c, err := s.currentConfig()
	if err != nil {
		return view, err
	}
	routes := s.routesFromConfig(c)
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		p := c.fingerprint
		view.Policy = p
		var now int64
		if err := tx.QueryRowContext(ctx, "SELECT CAST(UNIX_TIMESTAMP(CURRENT_TIMESTAMP(3))*1000 AS SIGNED)").Scan(&now); err != nil {
			return err
		}
		view.QualityPolicy = c.quality.Policy
		q, counts, err := fingerprintUsage(ctx, tx, now)
		if err != nil {
			return err
		}
		view.Used, view.Ordinary = q.Used, q.Ordinary
		if err := view.costs(ctx, tx, now); err != nil {
			return err
		}
		targets := map[detectionTarget]fingerprintManagementTarget{}
		view.PausedModels = []string{}
		for _, route := range routes {
			for _, c := range route.Channels {
				if c.StationID == 0 {
					continue
				}
				t := detectionTarget{c.StationID, c.GroupID, route.Model}
				row := targets[t]
				row.detectionTarget = t
				row.Available = c.Status == "available"

				row.Judgment = c.Judgment
				targets[t] = row
			}
		}
		if err := addFingerprintLatest(ctx, tx, targets); err != nil {
			return err
		}
		for t, row := range targets {
			state := c.fpProgress[t]
			state.reconcileVersion(c.fingerprintIdentity(t, pkg.Version))
			state.expire(p, time.Now().UnixMilli())
			state.LastRunID, state.LastVerdict = row.LastRunID, row.LastVerdict
			v, closed := c.closures[c.groups[t.GroupID].qualityKey(t, "fingerprint")]
			state.Avoiding, state.AffectingRunID = closed, v.RunID
			row.fingerprintProgress = state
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
	// The local scheduler holds queueMu. Read it after releasing the connection.
	if scheduler, ok := any(s).(interface {
		localFingerprintProgress(detectionTarget, *fingerprintProgress)
	}); ok && err == nil {
		for i := range view.Targets {
			row := &view.Targets[i]
			scheduler.localFingerprintProgress(row.detectionTarget, &row.fingerprintProgress)
		}
	}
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

type fingerprintPolicyChange struct {
	Policy        fingerprintPolicy           `json:"policy"`
	Confirmed     bool                        `json:"confirmed"`
	Paused        []string                    `json:"paused_models"`
	QualityPolicy string                      `json:"quality_policy"`
	Affected      []fingerprintAffectedTarget `json:"affected_targets"`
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
		p, cycle, _, err := readFingerprintPolicy(ctx, tx)
		if err != nil {
			return err
		}
		if p.Revision != next.Revision {
			return validationError("检测策略已更新，请刷新后再确认。")
		}
		next.Revision++
		if p.Enabled != next.Enabled {
			cycle++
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
		c, err := s.currentConfig()
		var view fingerprintSettingsView
		if err == nil {
			view = fingerprintSettingsView{Policy: c.fingerprint, Targets: []fingerprintSettingsTarget{}, PausedModels: []string{}, QualityPolicy: c.quality.Policy}
		}
		writeStoreResult(w, 200, view, err)
		return
	}
	if data != nil {
		if path == "/api/model-fingerprint/action" {
			writeError(w, 404, "请在路由中按关闭修订手动恢复。")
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
