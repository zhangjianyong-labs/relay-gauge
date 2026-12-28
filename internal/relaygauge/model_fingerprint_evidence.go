package relaygauge

import (
	"time"
)

const fpMinute = int64(time.Minute / time.Millisecond)

type fingerprintPlan struct {
	BlockedBy     string `json:"blocked_by,omitempty"`
	PlanID        string `json:"plan_id,omitempty"`
	PlanCreatedMS int64  `json:"plan_created_ms,omitempty"`
	PlanStartedMS int64  `json:"plan_started_ms,omitempty"`
	PlanEndedMS   int64  `json:"plan_ended_ms,omitempty"`
	PlanEnd       string `json:"plan_end,omitempty"`
}

type fingerprintEvidence struct {
	fingerprintPlan
	Avoiding         bool   `json:"avoiding"`
	AffectingRunID   int64  `json:"affecting_run_id"`
	LastRunID        int64  `json:"last_run_id"`
	LastVerdict      string `json:"last_verdict"`
	EffectiveRunID   int64  `json:"effective_run_id"`
	EffectiveVerdict string `json:"effective_verdict"`
	Mismatches       int    `json:"mismatches"`
	Matches          int    `json:"matches"`
	SinceMS          int64  `json:"since_ms"`
	NextMS           int64  `json:"next_ms"`
	RegularMS        int64  `json:"regular_ms"`
	Step             int    `json:"step"`
	PlanLimit        int    `json:"plan_limit"`
	PlanUsed         int    `json:"plan_used"`
	Paused           bool   `json:"paused"`
}

type fingerprintDecision struct {
	fingerprintEvidence
	Verdict           string   `json:"verdict"`
	Reason            string   `json:"reason"`
	ConfidencePercent int      `json:"confidence_percent"`
	Triggers          []string `json:"triggers"`
}

func (e *fingerprintEvidence) resetEvidence() {
	e.NextMS = 0
	e.Matches, e.Mismatches, e.SinceMS = 0, 0, 0
}
func (e *fingerprintEvidence) expire(p fingerprintPolicy, now int64) {
	if e.SinceMS > 0 && now-e.SinceMS >= int64(p.WindowHours)*60*fpMinute {
		e.resetEvidence()
	}
}

// The runner has already validated all three questions and the entire ranking.
// Compare the original probability, not the rounded percentage displayed by the UI.
func (d *fingerprintDecision) classify(p fingerprintPolicy, model string, r fingerprintResult) {
	d.ConfidencePercent = p.ConfidencePercent
	d.Verdict, d.Reason = "ignored", "未收录或校准不可用"
	if r.RequestedMatch != "exact" || r.Calibration != "calibrated" || len(r.Questions) != 3 || len(r.Ranking) == 0 || r.Ranking[0].Probability == nil {
		return
	}
	top := r.Ranking[0]
	switch {
	case *top.Probability < float64(p.ConfidencePercent)/100:
		d.Verdict, d.Reason = "uncertain", "首位置信度不足"
	case top.ID == model:
		d.Verdict, d.Reason = "match", "第一候选与请求模型一致"
	default:
		d.Verdict, d.Reason = "mismatch", "第一候选与请求模型不一致"
	}
}

// A review consumes its one scheduled attempt at start. Only another valid
// mismatch can schedule a further review, never an inconclusive answer.
func (s *fingerprintProgress) apply(p fingerprintPolicy, now, id int64, source, verdict string) string {
	s.expire(p, now)
	s.LastRunID, s.LastVerdict = id, verdict
	if verdict == "match" || verdict == "mismatch" {
		s.EffectiveVerdict, s.EffectiveRunID = verdict, id
	}
	switch verdict {
	case "mismatch":
		if s.Mismatches == 0 {
			s.SinceMS = now
		}
		s.Mismatches++
		if s.Mismatches >= p.MismatchThreshold {
			s.resetEvidence()
			s.Avoiding, s.AffectingRunID = true, id
			return "avoided"
		}
		if !s.Avoiding {
			s.NextMS = now + int64(p.ReviewMinutes)*fpMinute
		}
	case "match":
		s.resetEvidence()
	}
	return ""
}
func (s fingerprintProgress) due() int64 {
	if s.Avoiding {
		return 0
	}
	if s.Mismatches > 0 {
		return s.NextMS
	}
	return s.WaitingMS
}
func (s *fingerprintProgress) reasons(p fingerprintPolicy, now int64) []string {
	s.expire(p, now)
	if !p.Enabled || s.due() == 0 || s.due() > now {
		return nil
	}
	if s.Mismatches > 0 {
		return []string{fpReview}
	}
	return s.pending(p, now)
}
