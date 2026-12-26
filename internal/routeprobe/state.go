package routeprobe

import (
	"fmt"
	"slices"
	"time"
)

const Direct = "direct"
const Period = 5 * time.Minute

// Health is retained independently of whether the latest round was comparable.
// Timestamps are Unix milliseconds; durations are nanoseconds.
type Route struct {
	// Local admission only. An empty set is distinct from a legacy snapshot.
	Admitted map[int64][]string `json:"admitted,omitzero"`
	RouteHealth
	EndpointID      int64         `json:"endpoint_id,omitempty"`
	EndpointURL     string        `json:"endpoint_url,omitempty"`
	EndpointName    string        `json:"endpoint_name,omitempty"`
	Eligible        bool          `json:"eligible,omitempty"`
	Missing         bool          `json:"missing,omitempty"`
	ScreenAttempted bool          `json:"screen_attempted,omitempty"`
	Screened        int64         `json:"screened,omitempty"`
	Name            string        `json:"name"`
	Header          time.Duration `json:"header"`
	Score           time.Duration `json:"score"`
	Tested          int64         `json:"tested"`
	Groups          []Group       `json:"groups,omitempty"`
	Reason          string        `json:"reason,omitempty"`
	Failures        []int64       `json:"failures,omitempty"`
	Until           int64         `json:"until"`
	RecoveryFailed  bool          `json:"recovery_failed,omitempty"`
	Removed         bool          `json:"removed,omitempty"`
}
type Group struct {
	ID        int64         `json:"id,omitempty"`
	Required  bool          `json:"required,omitempty"`
	Common    bool          `json:"common,omitempty"`
	Changed   bool          `json:"changed,omitempty"`
	Stale     bool          `json:"stale,omitempty"`
	Missing   []string      `json:"missing,omitempty"`
	Name      string        `json:"name"`
	Score     time.Duration `json:"score"`
	Successes int           `json:"successes"`
	Reason    string        `json:"reason"`
}
type RouteSnapshot struct {
	Key          string `json:"key"`
	Name         string `json:"name"`
	EndpointID   int64  `json:"endpoint_id"`
	EndpointName string `json:"endpoint_name"`
	EndpointURL  string `json:"endpoint_url"`
}

type Event struct {
	From      *RouteSnapshot `json:"from,omitempty"`
	To        *RouteSnapshot `json:"to,omitempty"`
	Candidate *RouteSnapshot `json:"candidate,omitempty"`
	At        int64          `json:"at"`
	Message   string         `json:"message"`
}
type ProbeStatus struct {
	Staggered   bool   `json:"staggered,omitempty"`
	Status      string `json:"status,omitempty"`
	Phase       string `json:"phase,omitempty"`
	StartedAt   int64  `json:"started_at,omitempty"`
	UpdatedAt   int64  `json:"updated_at,omitempty"`
	CompletedAt int64  `json:"completed_at,omitempty"`
	Done        int    `json:"done,omitempty"`
	Total       int    `json:"total,omitempty"`
	Error       string `json:"error,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// Older snapshots only persisted the descriptive phase.
func (p ProbeStatus) AwaitingMigrationProbe() bool {
	return p.Staggered || p.Phase == "迁移后待复测"
}

type Comparison struct {
	TestedAt     int64         `json:"tested_at,omitempty"`
	Comparable   bool          `json:"comparable"`
	Best         string        `json:"best,omitempty"`
	BestScore    time.Duration `json:"best_score,omitempty"`
	Current      string        `json:"current,omitempty"`
	CurrentScore time.Duration `json:"current_score,omitempty"`
	ThresholdMet bool          `json:"threshold_met"`
	Switched     bool          `json:"switched"`
	Decision     string        `json:"decision,omitempty"`
}
type State struct {
	EmergencyState
	Locked           bool              `json:"locked,omitempty"`
	LastNormalAt     int64             `json:"last_normal_at,omitempty"`
	LastSwitch       Event             `json:"last_switch,omitzero"`
	SelectionVersion int64             `json:"selection_version,omitempty"`
	Qualification    string            `json:"qualification,omitempty"`
	Budget           Budget            `json:"budget,omitzero"`
	Coverage         Coverage          `json:"coverage,omitzero"`
	Early            bool              `json:"early,omitempty"`
	RegularUntil     int64             `json:"regular_until,omitempty"`
	ScreenUsed       int               `json:"screen_used,omitempty"`
	FormalUsed       int               `json:"formal_used,omitempty"`
	CatalogUsed      int               `json:"catalog_used,omitempty"`
	Rotation         int64             `json:"rotation,omitempty"`
	EndpointID       int64             `json:"endpoint_id,omitempty"`
	Current          string            `json:"current"` // last effective route, even when blocked
	Blocked          bool              `json:"blocked"`
	Chosen           bool              `json:"chosen"`
	Routes           map[string]*Route `json:"routes"`
	History          []Event           `json:"history"`
	Decision         string            `json:"decision"`
	Next             int64             `json:"next"`
	Probe            ProbeStatus       `json:"probe,omitempty"`
	Comparison       Comparison        `json:"comparison,omitempty"`
}

func (s *State) Prune(now time.Time) {
	cutoff := now.Add(-30 * 24 * time.Hour).UnixMilli()
	if s.LastSwitch.At <= cutoff {
		s.LastSwitch = Event{}
	}
	s.History = slices.DeleteFunc(s.History, func(e Event) bool { return e.At <= cutoff })
	if len(s.History) > 100 {
		s.History = s.History[:100]
	}
}
func (s *State) Log(now time.Time, message string) {
	s.logRoute(now, s.CurrentKey(), message)
}

func (s *State) snapshot(key string) *RouteSnapshot {
	_, id := SplitRouteKey(key)
	if id == 0 {
		return nil
	} // Legacy events did not capture an endpoint.
	v := &RouteSnapshot{Key: key, EndpointID: id}
	if r := s.Routes[key]; r != nil {
		v.Name, v.EndpointName, v.EndpointURL = r.Name, r.EndpointName, r.EndpointURL
	}
	return v
}

func (s *State) logRoute(now time.Time, key, message string) {
	s.record(now, Event{Message: message, To: s.snapshot(key)})
}

func (s *State) record(now time.Time, event Event) {
	event.At = now.UnixMilli()
	s.History = append([]Event{event}, s.History...)
	s.Prune(now)
}
func (s *State) Name(id string) string {
	if id == Direct {
		return "直连"
	}
	if r := s.Routes[id]; r != nil && r.Name != "" {
		if r.EndpointName != "" {
			return r.Name + " × " + r.EndpointName
		}
		return r.Name
	}
	return id[:min(len(id), 8)]
}

// Ranked checks admission to a new selection. Age alone never invalidates
// the working route, and a legacy score cannot qualify a joint route.
func (s *State) Ranked(key string, now time.Time) bool {
	r := s.Routes[key]
	if r == nil || r.Removed || r.Until != 0 || r.PendingCoverage || r.Missing || r.Score <= 0 || r.Tested <= 0 {
		return false
	}
	_, ep := SplitRouteKey(key)
	if (ep != 0 && (!r.Eligible || ep != r.EndpointID)) || (ep == 0 && s.EndpointID != 0) {
		return false
	}
	ttl := Period // Pre-activation node-only scores use the original one-period lifetime.
	if ep != 0 {
		ttl = min(2*s.Budget.Period(), 15*time.Minute)
	}
	return r.Tested > now.Add(-ttl).UnixMilli()
}
func (s *State) best(now time.Time) string {
	best, current := "", s.CurrentKey()
	for id, r := range s.Routes {
		if !s.Ranked(id, now) {
			continue
		}
		preferTie := id == current || (best != current && id < best)
		if best == "" || r.Score < s.Routes[best].Score || (r.Score == s.Routes[best].Score && preferTie) {
			best = id
		}
	}
	return best
}
func (s *State) choose(now time.Time, id, reason string) {
	s.Decision = reason
	if id == "" {
		if !s.Blocked {
			s.record(now, Event{From: s.snapshot(s.CurrentKey()), Message: "暂无可用代理路线 · " + reason})
			s.SelectionVersion++
		}
		s.Blocked = true
		return
	}
	current := s.CurrentKey()
	if id != current || s.Blocked || !s.Chosen {
		s.record(now, Event{From: s.snapshot(current), To: s.snapshot(id), Message: s.Name(current) + " → " + s.Name(id) + " · " + reason})
		if id != current || s.Blocked {
			s.LastSwitch = s.History[0]
		}
		s.SelectionVersion++
	}
	s.Current, s.EndpointID = SplitRouteKey(id)
	s.Chosen, s.Blocked = true, false
}
func (s *State) Failover(now time.Time, why string) {
	before := s.CurrentKey()
	s.choose(now, s.best(now), why)
	if s.EndpointID != 0 {
		if s.Blocked {
			s.EmergencyDue = 0
		} else if s.CurrentKey() != before {
			s.Contrast(s.CurrentKey(), now)
		}
	}
}

// Apply publishes an entire comparison, never mixing in scores measured
// against another set of common groups. Keep health independent of scoring.
func (s *State) Apply(now time.Time, results map[string]*Route, health map[string]bool, complete bool) {
	if !complete {
		return
	}
	before := s.CurrentKey()
	s.Comparison = Comparison{TestedAt: now.UnixMilli(), Current: before}
	defer func() { s.Comparison.Switched = s.CurrentKey() != before; s.Comparison.Decision = s.Decision }()
	comparable := false
	for _, r := range results {
		if r.Score > 0 {
			comparable = true
			break
		}
	}
	if comparable {
		for key, old := range s.Routes {
			if old.Until != 0 || old.Removed {
				continue
			}
			result := results[key]
			if result == nil {
				old.Score = 0
				old.Eligible = false
				continue
			}
			result.CopyHealth(old)
			if !result.Eligible && key == before {
				result.Admitted = old.Admitted
			}
			if result.Eligible {
				result.PendingCoverage = false
			}
			s.Routes[key] = result
		}
	}
	version := s.SelectionVersion
	s.ObserveRound(health, now)
	if !comparable {
		if s.SelectionVersion == version {
			s.Decision = "没有共同有效分组，等待下一轮"
		}
		return
	}
	best := s.best(now)
	if r := s.Routes[before]; r != nil {
		s.Comparison.CurrentScore = r.Score
	}
	if best != "" {
		s.Comparison.Comparable = true
		s.Comparison.Best = best
		s.Comparison.BestScore = s.Routes[best].Score
	}
	// Health can take over during this same round. Keep its reason and
	// publish the ranking, but do not immediately optimize a second time.
	if s.SelectionVersion != version {
		return
	}
	current := s.Routes[before]
	switch {
	case current == nil, current.Missing, current.PendingCoverage, current.Until != 0, current.Removed:
		s.Failover(now, "当前组合失去资格，改选合格备用")
	case best == "":
		s.Decision = "没有共同有效分组，等待下一轮"
	case s.Blocked:
		s.choose(now, best, "已取得可用组合，恢复中转")
	case !s.Chosen:
		if s.EndpointID != 0 && best != before {
			s.LastNormalAt = now.UnixMilli()
		}
		s.choose(now, best, "按共同分组等权均值选出最快路线")
	case !s.Ranked(before, now):
		s.Decision = "缺少有效对照，保持当前路线"
	case before == best:
		s.Decision = "当前路线最快，保持当前路线"
	case s.EndpointID != 0 && !ShouldSwitch(current.Score, s.Routes[best].Score):
		s.retain(now, best, "未达切换条件：须同时快至少 20 ms 和 10%")
	case s.EndpointID != 0 && s.LastNormalAt != 0 && now.Before(time.UnixMilli(s.LastNormalAt).Add(s.Budget.Period())):
		s.retain(now, best, "未达切换条件：距上次正常切换不足一个探测周期")
	default:
		s.Comparison.ThresholdMet = true
		if s.EndpointID != 0 {
			s.LastNormalAt = now.UnixMilli()
		}
		s.choose(now, best, fmt.Sprintf("候选路线更快 · %s → %s", current.Score.Round(time.Microsecond), s.Routes[best].Score.Round(time.Microsecond)))
	}
}

func (s *State) retain(now time.Time, best, reason string) {
	s.Decision = reason
	current := s.snapshot(s.CurrentKey())
	s.record(now, Event{From: current, To: current, Candidate: s.snapshot(best), Message: reason + "，保留当前组合"})
}
