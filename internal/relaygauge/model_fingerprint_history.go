package relaygauge

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"math"
	"strings"
	"time"
)

const fingerprintCancelledReason = "模型指纹运行已取消。"

func fingerprintHistoryStatus(status, reason string) string {
	if status == "error" && reason == fingerprintCancelledReason {
		return "cancelled"
	}
	return status
}

type fingerprintHistoryQuery struct {
	Summary  bool
	Known    string
	RunID    int64
	WorkID   int64
	GroupID  int64
	BeforeID int64
	Source   string
	BatchID  string
	Model    string
}

type fingerprintHistoryPage struct {
	Unchanged bool                 `json:"unchanged,omitempty"`
	IDs       []int64              `json:"ids,omitempty"`
	Version   string               `json:"version,omitempty"`
	Runs      []fingerprintRunView `json:"runs"`
	HasMore   bool                 `json:"has_more"`
}

func (s *store) fingerprintRunsForWork(workID int64) ([]fingerprintRunView, error) {
	if workID <= 0 {
		return nil, validationError("作品编号无效。")
	}
	page, err := s.fingerprintHistory(fingerprintHistoryQuery{WorkID: workID})
	return page.Runs, err
}

func (s *store) fingerprintHistory(q fingerprintHistoryQuery) (fingerprintHistoryPage, error) {
	var page fingerprintHistoryPage
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		page, err = readFingerprintHistory(ctx, tx, q)
		return err
	})
	return page, err
}

type fingerprintLatestStatus struct {
	StationID       int64  `json:"station_id"`
	GroupID         int64  `json:"group_id"`
	Status          string `json:"status"`
	CancelRequested bool   `json:"cancel_requested"`
}

func latestFingerprintStatuses(ctx context.Context, tx *sql.Tx, model string) (any, error) {
	// Reduce all sources to one ID per combination before joining stop/cancel records.
	rows, err := tx.QueryContext(ctx, `SELECT r.station_id,r.group_id,
 IF(r.status='error' AND BINARY COALESCE(st.reason,r.error)=?, 'cancelled',r.status),c.run_id IS NOT NULL
 FROM (SELECT MAX(id) AS id FROM model_fingerprint_runs WHERE BINARY model=? GROUP BY station_id,group_id) latest
 JOIN model_fingerprint_runs r ON r.id=latest.id
 LEFT JOIN model_fingerprint_stops st ON st.run_id=r.id
 LEFT JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id ORDER BY r.station_id,r.group_id`, fingerprintCancelledReason, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	latest := []fingerprintLatestStatus{}
	for rows.Next() {
		var last fingerprintLatestStatus
		if err := rows.Scan(&last.StationID, &last.GroupID, &last.Status, &last.CancelRequested); err != nil {
			return nil, err
		}
		latest = append(latest, last)
	}
	return map[string]any{"latest": latest}, rows.Err()
}

func readFingerprintHistory(ctx context.Context, tx *sql.Tx, q fingerprintHistoryQuery) (fingerprintHistoryPage, error) {
	page := fingerprintHistoryPage{Runs: []fingerprintRunView{}}
	if q.GroupID < 0 || q.BeforeID < 0 || q.BatchID != "" && !validFingerprintSubmissionID(q.BatchID) || q.Model != "" && validateGPTModel(q.Model) != nil {
		return page, validationError("指纹历史筛选条件无效。")
	}
	var args []any
	query := ` WHERE 1=1`
	if q.RunID > 0 {
		query += ` AND r.id=?`
		args = append(args, q.RunID)
	} else if q.WorkID > 0 {
		// Preserve the complete ascending history expected by the preview.
		query += ` AND r.source_work_id=? ORDER BY r.id`
		args = append(args, q.WorkID)
	} else {
		if q.GroupID > 0 {
			query += ` AND r.group_id=?`
			args = append(args, q.GroupID)
		}
		if q.Model != "" {
			query += ` AND BINARY r.model=?`
			args = append(args, q.Model)
		}
		if q.Source == "work" {
			query += ` AND r.source_work_id IS NOT NULL`
		} else if q.Source != "" {
			query += ` AND r.source_work_id IS NULL AND BINARY r.initiator=?`
			args = append(args, q.Source)
		}
		if q.BatchID != "" {
			query += ` AND b.batch_id=?`
			args = append(args, strings.ToLower(q.BatchID))
		}
		if q.BeforeID > 0 {
			query += ` AND r.id<?`
			args = append(args, q.BeforeID)
		}
		query += ` ORDER BY r.id DESC`
		if !q.Summary || q.BatchID == "" {
			query += ` LIMIT 101`
		}
	}
	fields := `r.source_egress_json,r.sampling_egress_json,r.parameters_json,r.price_json,COALESCE(r.result_json,'null'),
  r.queue_timeout_ms,r.total_timeout_ms,r.idle_timeout_ms`
	if q.Summary {
		changed, err := fingerprintHistoryChanges(ctx, tx, q, query, args, &page)
		if err != nil || len(changed) == 0 {
			return page, err
		}
		ids, err := json.Marshal(changed)
		if err != nil {
			return page, err
		}
		query = ` JOIN JSON_TABLE(?, '$[*]' COLUMNS (id BIGINT PATH '$')) selected ON selected.id=r.id ORDER BY r.id DESC`
		args = []any{string(ids)}
		fields = `'null','null','null','null',` + fingerprintResultSummarySQL + `,0,0,0`
	}
	query = `SELECT r.id,COALESCE(r.source_work_id,0),r.station_id,r.group_id,r.model,r.status,COALESCE(st.reason,r.error),
  CAST(UNIX_TIMESTAMP(r.created_at)*1000 AS SIGNED),CAST(UNIX_TIMESTAMP(r.started_at)*1000 AS SIGNED),
  CAST(UNIX_TIMESTAMP(r.finished_at)*1000 AS SIGNED),
  r.package_version,` + fields + `,c.run_id IS NOT NULL,
  COALESCE(b.batch_id,''),COALESCE(b.round_number,1),IF(r.source_work_id IS NULL,r.initiator,'work'),
  COALESCE(e.decision,'null'),` + fingerprintWorkAvailableSQL + `
  FROM model_fingerprint_runs r
  LEFT JOIN model_fingerprint_evidence e ON e.run_id=r.id
  LEFT JOIN model_fingerprint_stops st ON st.run_id=r.id
  LEFT JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id
  LEFT JOIN model_fingerprint_batch_runs b ON b.run_id=r.id` + query
	err := scanFingerprintHistory(ctx, tx, query, args, &page, q)
	return page, err
}

const fingerprintWorkAvailableSQL = `EXISTS(SELECT 1 FROM runs w WHERE w.id=r.source_work_id AND w.status='success' AND w.html IS NOT NULL)`
const fingerprintVersionWidth = 16 // 12 bytes, raw URL base64; at most 4800 characters per batch.

// Compare in display order within the same read-only snapshot as the changed
// rows. Success is immutable; running and failed samples can gain late usage.
// Action count also catches out-of-order commits below an already visible ID.
func fingerprintHistoryChanges(ctx context.Context, tx *sql.Tx, q fingerprintHistoryQuery, filter string, args []any, page *fingerprintHistoryPage) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT r.id,LEFT(UNHEX(SHA2(CONCAT_WS(':',r.id,r.status,c.run_id IS NOT NULL,
  `+fingerprintWorkAvailableSQL+`,(SELECT COUNT(*) FROM model_fingerprint_actions a WHERE a.last_run_id=r.id),
  IF(r.status IN ('running','error') AND r.started_at IS NOT NULL,SHA2(r.result_json,256),NULL)),256)),12)
  FROM model_fingerprint_runs r LEFT JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id
  LEFT JOIN model_fingerprint_batch_runs b ON b.run_id=r.id`+filter, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var changed []int64
	var version strings.Builder
	for rows.Next() {
		if q.BatchID == "" && len(page.IDs) == 100 {
			page.HasMore = true
			break
		}
		var id int64
		var stamp []byte
		if err := rows.Scan(&id, &stamp); err != nil {
			return nil, err
		}
		page.IDs = append(page.IDs, id)
		start := version.Len()
		part := base64.RawURLEncoding.EncodeToString(stamp)
		version.WriteString(part)
		if version.Len() > len(q.Known) || q.Known[start:version.Len()] != part {
			changed = append(changed, id)
		}
	}
	if q.Known != "" && q.Known == version.String() {
		page.Unchanged = true
		page.IDs = nil
	} else {
		page.Version = version.String()
	}
	return changed, rows.Err()
}

// Keep candidate metadata, question details and admission snapshots out of list
// reads. Validate probabilities across the entire ranking, not just its leader.
const fingerprintResultSummarySQL = `IF(r.result_json IS NULL,'null',JSON_OBJECT(
 'estimate_usd',JSON_EXTRACT(r.result_json,'$.estimate_usd'), 'send_unknown',JSON_EXTRACT(r.result_json,'$.send_unknown'),
 'completed',JSON_EXTRACT(r.result_json,'$.questions[*].completed'), 'ids',JSON_EXTRACT(r.result_json,'$.ranking[*].id'),
 'requested_match',JSON_EXTRACT(r.result_json,'$.requested_match'), 'requested_rank',JSON_EXTRACT(r.result_json,'$.requested_rank'),
 'count',JSON_EXTRACT(r.result_json,'$.candidate_count'), 'size',JSON_LENGTH(r.result_json,'$.ranking'),
 'ranks',JSON_EXTRACT(r.result_json,'$.ranking[*].rank'),
 'calibration',JSON_EXTRACT(r.result_json,'$.calibration'), 'probabilities',JSON_EXTRACT(r.result_json,'$.ranking[*].probability')))`

type fingerprintResultSummary struct {
	Estimate             *string  `json:"estimate_usd"`
	SendUnknown          bool     `json:"send_unknown,omitempty"`
	Completed            int      `json:"completed"`
	First                string   `json:"first,omitempty"`
	Probability          *float64 `json:"probability,omitempty"`
	RequestedMatch       string   `json:"requested_match,omitempty"`
	RequestedRank        int      `json:"requested_rank,omitempty"`
	RequestedProbability *float64 `json:"requested_probability,omitempty"`
	RequestedReason      string   `json:"requested_reason,omitempty"`
}

func summarizeFingerprintResult(raw json.RawMessage, model, status string) (json.RawMessage, error) {
	var data struct {
		Estimate       *string `json:"estimate_usd"`
		SendUnknown    bool    `json:"send_unknown"`
		Completed      []bool
		IDs            []string
		Ranks          []int
		RequestedMatch string `json:"requested_match"`
		RequestedRank  int    `json:"requested_rank"`
		Calibration    string
		Count, Size    int
		Probabilities  json.RawMessage
	}
	err := json.Unmarshal(raw, &data)
	result := fingerprintResultSummary{Estimate: data.Estimate, SendUnknown: data.SendUnknown}
	for _, done := range data.Completed {
		if done {
			result.Completed++
		}
	}
	if status != "success" {
		result.RequestedReason = status
		return json.Marshal(result)
	}
	result.RequestedReason = "insufficient_history"
	if err != nil || data.Size <= 0 || data.Size != data.Count || len(data.IDs) != data.Size || len(data.Ranks) != 0 && len(data.Ranks) != data.Size {
		return json.Marshal(result)
	}
	// Older runs may omit ranks and membership. Only the saved ID order
	// can fill those gaps, never aliases, response names or the current package.
	seen := make(map[string]bool, data.Size)
	rank := 0
	for i, id := range data.IDs {
		if strings.TrimSpace(id) == "" || seen[id] || len(data.Ranks) != 0 && data.Ranks[i] != i+1 {
			return json.Marshal(result)
		}
		seen[id] = true
		if id == model {
			rank = i + 1
		}
	}
	result.First = data.IDs[0]
	probabilities := fingerprintSummaryProbabilities(data.Calibration, data.Size, data.Probabilities)
	if probabilities != nil {
		result.Probability = probabilities[0]
	}
	switch data.RequestedMatch {
	case "not_in_reference":
		if rank == 0 && (data.RequestedRank == -1 || data.RequestedRank == 0) {
			result.RequestedMatch, result.RequestedRank = "not_in_reference", -1
			result.RequestedReason = "not_in_reference"
		}
		return json.Marshal(result)
	case "exact":
		if data.RequestedRank != rank {
			return json.Marshal(result)
		}
	case "":
		if data.RequestedRank != 0 && data.RequestedRank != rank {
			return json.Marshal(result)
		}
	default:
		return json.Marshal(result)
	}
	if rank > 0 {
		result.RequestedMatch, result.RequestedRank = "exact", rank
		switch {
		case probabilities != nil:
			result.RequestedProbability = probabilities[rank-1]
			result.RequestedReason = ""
		case data.Calibration == "unavailable":
			result.RequestedReason = "uncalibrated"
		case data.Calibration == "calibrated":
			result.RequestedReason = "invalid_distribution"
		}
	}
	return json.Marshal(result)
}

func fingerprintSummaryProbabilities(calibration string, size int, raw json.RawMessage) []*float64 {
	var probabilities []*float64
	if calibration != "calibrated" || json.Unmarshal(raw, &probabilities) != nil || len(probabilities) != size {
		return nil
	}
	var sum float64
	for _, p := range probabilities {
		if p == nil || *p < 0 || *p > 1 {
			return nil
		}
		sum += *p
	}
	if math.Abs(sum-1) > 1e-9 {
		return nil
	}
	return probabilities
}

// MySQL renders TIMESTAMP in the session time zone, while the driver parses
// date fields as UTC. Read epoch milliseconds and preserve missing events.
func fingerprintTime(ms *int64) *time.Time {
	if ms == nil {
		return nil
	}
	t := time.UnixMilli(*ms).UTC()
	return &t
}

func scanFingerprintHistory(ctx context.Context, tx *sql.Tx, query string, args []any, page *fingerprintHistoryPage, q fingerprintHistoryQuery) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if !q.Summary && q.WorkID == 0 && len(page.Runs) == 100 {
			page.HasMore = true
			break
		}
		var run fingerprintRunView
		var createdMS int64
		var startedMS, finishedMS *int64
		if err := rows.Scan(&run.ID, &run.WorkID, &run.StationID, &run.GroupID, &run.Model, &run.Status,
			&run.Error, &createdMS, &startedMS, &finishedMS, &run.PackageVersion, &run.SourceRoute,
			&run.SamplingRoute, &run.Parameters, &run.Price, &run.Result, &run.QueueMS, &run.TotalMS, &run.IdleMS,
			&run.CancelRequested, &run.BatchID, &run.Round, &run.Source, &run.Decision, &run.WorkAvailable); err != nil {
			return err
		}
		run.CreatedAt = time.UnixMilli(createdMS).UTC()
		run.StartedAt, run.FinishedAt = fingerprintTime(startedMS), fingerprintTime(finishedMS)
		if run.Error != nil {
			run.Status = fingerprintHistoryStatus(run.Status, *run.Error)
		}
		if q.Summary {
			run.Result, err = summarizeFingerprintResult(run.Result, run.Model, run.Status)
			if err != nil {
				return err
			}
		}
		// Queue cancellation/timeout can finish without the runner's decision
		// transaction. Preserve the admission-time threshold, if one exists.
		if run.FinishedAt != nil && run.StartedAt == nil && run.Error != nil && string(run.Decision) != "null" {
			var d fingerprintDecision
			if err := json.Unmarshal(run.Decision, &d); err != nil {
				return err
			}
			if d.Verdict == "" {
				d.Verdict, d.Reason = "ignored", *run.Error
				run.Decision, err = json.Marshal(d)
				if err != nil {
					return err
				}
			}
		}
		page.Runs = append(page.Runs, run)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(page.Runs) == 0 {
		return nil
	}
	ids := make([]int64, len(page.Runs))
	byID := make(map[int64]*fingerprintRunView, len(ids))
	for i := range page.Runs {
		ids[i] = page.Runs[i].ID
		byID[ids[i]] = &page.Runs[i]
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	actions, err := tx.QueryContext(ctx, `SELECT a.last_run_id,a.action,a.reason,CAST(UNIX_TIMESTAMP(a.created_at)*1000 AS SIGNED),a.snapshot FROM model_fingerprint_actions a
   JOIN JSON_TABLE(?, '$[*]' COLUMNS (id BIGINT PATH '$')) selected ON selected.id=a.last_run_id ORDER BY a.id`, string(raw))
	if err != nil {
		return err
	}
	defer actions.Close()
	for actions.Next() {
		var action fingerprintActionView
		var createdMS int64
		var snapshot []byte
		if err := actions.Scan(&action.LastRunID, &action.Action, &action.Reason, &createdMS, &snapshot); err != nil {
			return err
		}
		action.CreatedAt = time.UnixMilli(createdMS).UTC()
		if err := json.Unmarshal(snapshot, &action.fingerprintActionSnapshot); err != nil {
			return err
		}
		if action.Before == nil && action.After == nil { // Previous records stored only the pre-action state.
			if err := json.Unmarshal(snapshot, &action.Before); err != nil {
				return err
			}
		}
		run := byID[action.LastRunID]
		run.Actions = append(run.Actions, action)
	}
	return actions.Err()
}
