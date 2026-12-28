package relaygauge

import (
	"time"
)

// Automatic sampling is a separate, opt-in budget, not a pelican retry mode.
type fingerprintPolicy struct {
	Revision          int64 `json:"revision"`
	ConfidencePercent int   `json:"confidence_percent"`
	MismatchThreshold int   `json:"mismatch_threshold"`
	RecoveryThreshold int   `json:"recovery_threshold"`
	WindowHours       int   `json:"window_hours"`
	Enabled           bool  `json:"enabled"`
	AllClients        bool  `json:"all_clients"`
	ValidityMinutes   int   `json:"validity_minutes"`
	SuccessThreshold  int   `json:"success_threshold"`
	CooldownMinutes   int   `json:"cooldown_minutes"`
	ReviewMinutes     int   `json:"review_minutes"`
	DailyLimit        int   `json:"daily_limit"`
	TargetLimit       int   `json:"target_limit"`
	ReservePercent    int   `json:"reserve_percent"`
	Concurrency       int   `json:"concurrency"`
}

func defaultFingerprintPolicy() fingerprintPolicy {
	return fingerprintPolicy{ConfidencePercent: 90, MismatchThreshold: 2, RecoveryThreshold: 2, WindowHours: 24, ValidityMinutes: 120, SuccessThreshold: 200, CooldownMinutes: 15, ReviewMinutes: 5, DailyLimit: 30, TargetLimit: 12, ReservePercent: 20, Concurrency: 2}
}

func (p fingerprintPolicy) validate() error {
	switch {
	case p.ConfidencePercent < 80 || p.ConfidencePercent > 100 || p.MismatchThreshold < 2 || p.MismatchThreshold > 5 || p.RecoveryThreshold < 2 || p.RecoveryThreshold > 5 || p.WindowHours < 1 || p.WindowHours > 168:
		return validationError("置信度须为 80～100%，连续次数 2～5 次，证据窗口 1～168 小时。")
	case !validPelicanValidity(p.ValidityMinutes):
		return validationError(invalidValidity)
	case !validPelicanCooldown(p.CooldownMinutes, p.ValidityMinutes):
		return validationError(invalidCooldown)
	case p.SuccessThreshold < 1 || p.SuccessThreshold > 1000000:
		return validationError("成功请求数须为 1～1000000。")
	case p.ReviewMinutes < 1 || p.ReviewMinutes > 1440:
		return validationError("复核间隔须为 1～1440 分钟。")
	case p.DailyLimit < 1 || p.DailyLimit > 100000 || p.TargetLimit < 1 || p.TargetLimit > 100000:
		return validationError("每日自动检测上限须为 1～100000 轮。")
	case p.ReservePercent < 0 || p.ReservePercent > 100:
		return validationError("预留比例须为 0～100%。")
	case p.Concurrency < 1 || p.Concurrency > 4:
		return validationError("指纹检测默认并发须为 1～4。")
	}
	return nil
}

const (
	fpFirst    = "first"
	fpExpired  = "expired"
	fpCount    = "count"
	fpReview   = "review"
	fpRecovery = "recovery"
)

// Counters belong to actual starts, not proposals. Reserved capacity is a
// ceiling on ordinary starts; review/recovery also count against the total.
type fingerprintQuota struct {
	Used     int `json:"used"`
	Ordinary int `json:"ordinary"`
	Target   int `json:"target"`
}

func (p fingerprintPolicy) ordinaryLimit() int { return p.DailyLimit * (100 - p.ReservePercent) / 100 }
func (p fingerprintPolicy) allowance(q fingerprintQuota, reason string) string {
	if q.Used >= p.DailyLimit {
		return "daily_limit"
	}
	if q.Target >= p.TargetLimit {
		return "target_limit"
	}
	switch reason {
	case fpReview, fpRecovery:
		return ""
	case fpFirst, fpExpired, fpCount:
		if q.Ordinary >= p.ordinaryLimit() {
			return "reserved"
		}
		return ""
	default:
		return "invalid_reason"
	}
}

// Asia/Shanghai has a fixed +08:00 offset throughout the service's lifetime.
// Use the same UTC database instant on all nodes, independent of host time zone.
func fingerprintDay(nowMS int64) int64 {
	return (nowMS + 8*time.Hour.Milliseconds()) / (24 * time.Hour).Milliseconds()
}

// Progress is scoped to one station/group/request model. A due time is not
// itself a demand: a new business request must arm an ordinary check.
type fingerprintProgress struct {
	fingerprintEvidence
	LastValidMS int64  `json:"last_valid_ms"`
	Successes   int64  `json:"successes"`
	LastUseMS   int64  `json:"last_use_ms"`
	WaitingMS   int64  `json:"waiting_ms"`
	Failures    int    `json:"failures"`
	BackoffMS   int64  `json:"backoff_ms"`
	Version     string `json:"version"`
}

func (s *fingerprintProgress) reconcileVersion(version string) {
	if s.Version == version {
		return
	}
	s.Version = version
	s.EffectiveVerdict, s.EffectiveRunID = "", 0
	s.resetEvidence()
	s.LastValidMS, s.WaitingMS = 0, 0
}

func (s fingerprintProgress) ordinaryReasons(p fingerprintPolicy, now int64) []string {
	if !p.Enabled || now < s.BackoffMS {
		return nil
	}
	var reasons []string
	elapsed := now - s.LastValidMS
	if s.LastValidMS == 0 {
		reasons = append(reasons, fpFirst)
	} else if elapsed >= int64(p.ValidityMinutes)*time.Minute.Milliseconds() {
		reasons = append(reasons, fpExpired)
	}
	if s.Successes >= int64(p.SuccessThreshold) && (s.LastValidMS == 0 || elapsed >= int64(p.CooldownMinutes)*time.Minute.Milliseconds()) {
		reasons = append(reasons, fpCount)
	}
	return reasons
}

func (s *fingerprintProgress) observe(p fingerprintPolicy, now int64, success bool) {
	if !p.Enabled {
		return
	}
	if success {
		s.Successes++
		// Finishing a request is not a new selection. In particular a slow
		// response must not arm an otherwise idle, newly expired target.
		if s.Successes != int64(p.SuccessThreshold) || s.LastUseMS == 0 || s.LastUseMS < s.BackoffMS || s.LastValidMS != 0 && s.LastUseMS-s.LastValidMS < int64(p.CooldownMinutes)*time.Minute.Milliseconds() {
			return
		}
	} else {
		s.LastUseMS = now
	}
	if !s.Avoiding && s.Mismatches == 0 && s.WaitingMS == 0 && len(s.ordinaryReasons(p, now)) > 0 {
		s.WaitingMS = now
	}
}

func (s *fingerprintProgress) pending(p fingerprintPolicy, now int64) []string {
	if s.WaitingMS == 0 {
		return nil
	}
	if now-s.LastUseMS > 30*time.Minute.Milliseconds() {
		s.WaitingMS = 0
		return nil
	}
	reasons := s.ordinaryReasons(p, now)
	if len(reasons) == 0 {
		s.WaitingMS = 0
	}
	return reasons
}

func (s *fingerprintProgress) failed(now int64) {
	delays := [...]int64{5, 15, 30, 60}
	s.BackoffMS = now + delays[min(s.Failures, len(delays)-1)]*time.Minute.Milliseconds()
	s.Failures = min(s.Failures+1, len(delays))
	s.WaitingMS = 0
}

func (s *fingerprintProgress) scored(now, snapshot int64) {
	s.LastValidMS = now
	s.Successes = max(0, s.Successes-snapshot)
	s.BackoffMS, s.Failures, s.WaitingMS = 0, 0, 0
}
