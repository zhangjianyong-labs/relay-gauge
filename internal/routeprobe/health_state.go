package routeprobe

import "time"

// RouteHealth is part of the per-instance station snapshot, independent of
// the last comparable scores. All timestamps use Unix milliseconds.
type RouteHealth struct {
	LastSuccess     int64  `json:"last_success,omitempty"`
	PausedAt        int64  `json:"paused_at,omitempty"`
	PauseScope      string `json:"pause_scope,omitempty"`
	Backoff         int    `json:"backoff,omitempty"`
	StableSince     int64  `json:"stable_since,omitempty"`
	NetworkVerified int64  `json:"network_verified,omitempty"`
	PendingCoverage bool   `json:"pending_coverage,omitempty"`
	EmergencyAt     int64  `json:"emergency_at,omitempty"`
}

func (r *Route) CopyHealth(old *Route) {
	if old == nil {
		return
	}
	r.RouteHealth = old.RouteHealth
	r.Failures, r.Until, r.RecoveryFailed = old.Failures, old.Until, old.RecoveryFailed
	if r.Until != 0 {
		r.Reason = old.Reason
	}
}

// EmergencyState survives restarts, configuration edits and mode changes. A
// negative deadline means no outstanding work; zero requests an immediate scan.
type EmergencyState struct {
	EmergencyDue   int64   `json:"emergency_due,omitempty"`
	EmergencyUsage []int64 `json:"emergency_usage,omitempty"`
	ContrastKey    string  `json:"contrast_key,omitempty"`
}

// Contrast schedules a local catalog check. An uncertain observation never
// contributes a failure on its own.
func (s *State) Contrast(key string, now time.Time) {
	r := s.Routes[key]
	if r == nil || r.Removed || r.Until != 0 || s.ContrastKey == key {
		return
	}
	s.ContrastKey, s.EmergencyDue = key, 0
	s.logRoute(now, key, s.Name(key)+" · 等待目录对照确认")
}
