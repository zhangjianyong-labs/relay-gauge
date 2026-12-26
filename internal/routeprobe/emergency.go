package routeprobe

import (
	"cmp"
	"slices"
	"time"
)

const emergencyWindow = 5 * time.Minute
const emergencyLimit = 30

// PlanEmergency is called under the station lock with no other round active.
// Charge before handing work to the worker: cancellation, config churn and a
// restart cannot return unaccounted requests to the rolling allowance.
func (s *State) PlanEmergency(now time.Time, required int) (keys []string, limit int, next time.Time) {
	cutoff := now.Add(-emergencyWindow).UnixMilli()
	s.EmergencyUsage = slices.DeleteFunc(s.EmergencyUsage, func(t int64) bool { return t <= cutoff })
	// A cancelled reservation can have a later deadline than a subsequent
	// completed job. Quota renewal below uses chronological order.
	slices.Sort(s.EmergencyUsage)
	s.EmergencyDue = -1
	if required == 0 {
		return
	}
	wait := func(ms int64) {
		if s.EmergencyDue < 0 || ms < s.EmergencyDue {
			s.EmergencyDue = ms
			next = time.UnixMilli(ms)
		}
	}
	current := s.CurrentKey()
	if s.ContrastKey != current || s.Blocked || s.Routes[current] == nil || s.Routes[current].Until != 0 || s.Routes[current].Removed {
		s.ContrastKey = ""
	}
	limit = emergencyLimit - len(s.EmergencyUsage)
	var due, controls []string
	for id, r := range s.Routes {
		if r.Removed {
			continue
		}
		switch {
		case r.Until > now.UnixMilli():
			wait(r.Until)
		case r.Until != 0:
			due = append(due, id)
		case s.ContrastKey != "" && id != current:
			controls = append(controls, id)
		case s.Blocked || r.PendingCoverage:
			if retry := r.EmergencyAt + time.Minute.Milliseconds(); r.EmergencyAt > 0 && retry > now.UnixMilli() {
				wait(retry)
			} else if needed := 3 * required; needed > limit {
				// Do not start a partial coverage sweep or reset the normal budget.
				if r.EmergencyAt == 0 || r.EmergencyAt <= now.Add(-s.Budget.Period()).UnixMilli() {
					s.Early = true
					r.EmergencyAt = now.UnixMilli()
				}
				if needed <= emergencyLimit {
					wait(s.EmergencyUsage[needed-limit-1] + emergencyWindow.Milliseconds())
				}
			} else {
				due = append(due, id)
			}
		}
	}
	if len(due) == 0 && s.ContrastKey == "" {
		return nil, 0, next
	}
	if limit < 3 {
		// Revisit when a complete three-sample check fits, not at every tick.
		s.EmergencyDue = s.EmergencyUsage[2-limit] + emergencyWindow.Milliseconds()
		return nil, 0, time.UnixMilli(s.EmergencyDue)
	}
	if s.ContrastKey != "" {
		keys = []string{current}
		if len(controls) > 0 && limit >= 6 {
			slices.SortFunc(controls, func(a, b string) int {
				_, ea := SplitRouteKey(a)
				_, eb := SplitRouteKey(b)
				if (ea == s.EndpointID) != (eb == s.EndpointID) {
					if ea == s.EndpointID {
						return -1
					}
					return 1
				}
				return cmp.Or(cmp.Compare(s.Routes[b].LastSuccess, s.Routes[a].LastSuccess), cmp.Compare(a, b))
			})
			keys = append(keys, controls[0])
		}
		s.ContrastKey = ""
	} else {
		slices.SortFunc(due, func(a, b string) int {
			if a != b {
				if a == current {
					return -1
				}
				if b == current {
					return 1
				}
			}
			return cmp.Or(cmp.Compare(s.Routes[a].EmergencyAt, s.Routes[b].EmergencyAt), cmp.Compare(a, b))
		})
		first := due[0]
		keys = []string{first}
		if scope := s.Routes[first].PauseScope; scope != "" && limit >= 6 {
			for _, id := range due[1:] {
				if s.Routes[id].PauseScope == scope && sameAxis(scope, first, id) {
					keys = append(keys, id)
					break
				}
			}
		}
	}
	for _, id := range keys {
		s.Routes[id].EmergencyAt = now.UnixMilli()
	}
	// Reserve at most one triple per required group per combination. Count
	// lost results at the latest possible end of this round, but keep the
	// rest of the quota available for other failures.
	limit = min(limit, 3*required*len(keys))
	for range limit {
		s.EmergencyUsage = append(s.EmergencyUsage, now.Add(s.Budget.Period()*4/5).UnixMilli())
	}
	s.EmergencyDue = now.Add(time.Minute).UnixMilli()
	return keys, limit, time.UnixMilli(s.EmergencyDue)
}

func (s *State) SettleEmergency(reserved, requests int, now time.Time) {
	if reserved <= 0 || reserved > len(s.EmergencyUsage) {
		return
	}
	s.EmergencyUsage = s.EmergencyUsage[:len(s.EmergencyUsage)-reserved]
	for range min(requests, reserved) {
		s.EmergencyUsage = append(s.EmergencyUsage, now.UnixMilli())
	}
	s.EmergencyDue = 0
}

// ApplyEmergency accepts only combinations still in their original pause
// state. The scheduler additionally fences the instance, round and inputs.
// Emergency confirmations never contribute scores to a normal ranking.
func (s *State) ApplyEmergency(now time.Time, keys []string, paused map[string]bool, recovered map[string]int, results map[string]*Route, health map[string]bool) {
	observations := make(map[string]bool)
	var fresh []string
	for _, id := range keys {
		r := s.Routes[id]
		if r == nil || r.Removed || (r.Until != 0) != paused[id] {
			continue
		}
		if paused[id] {
			count, ok := recovered[id]
			if r.Until > now.UnixMilli() {
				continue
			}
			if !ok {
				r.Until = now.Add(time.Minute).UnixMilli()
				r.Reason = "恢复采样未完成，等待重试"
				s.logRoute(now, id, s.Name(id)+" · "+r.Reason)
				continue
			}
			s.Recover(id, count, now)
		} else if success, ok := health[id]; ok {
			observations[id] = success
		}
		fresh = append(fresh, id)
	}
	// Check all results after recovery, since a second network success can
	// release a pair together. Invalidate newly missing backups before failover.
	var confirmed []string
	for _, id := range fresh {
		r, result := s.Routes[id], results[id]
		if r.Until != 0 {
			continue
		}
		switch {
		case result != nil && result.Missing:
			r.Eligible, r.Missing, r.Score = false, true, 0
			r.Groups = result.Groups
			r.Reason = "缺少必要模型，暂不接管"
			s.logRoute(now, id, s.Name(id)+" · "+r.Reason)
		case result != nil && result.Eligible:
			confirmed = append(confirmed, id)
			r.Admitted = result.Admitted
			if !r.Eligible || r.PendingCoverage || r.Missing || s.Blocked {
				// This may be the only usable control if the same check
				// disqualifies the incumbent. Do not revive an old score.
				r.Score = 0
				r.Missing, r.PendingCoverage, r.Eligible = false, false, true
				r.Groups = result.Groups
				r.Reason = "必要分组及模型覆盖验证通过"
				s.logRoute(now, id, s.Name(id)+" · "+r.Reason)
			}
		case r.PendingCoverage || s.Blocked:
			r.Reason = "覆盖待复验，等待常规探测"
			s.Early = true
		default:
			if _, ok := observations[id]; !ok && id == s.CurrentKey() {
				s.logRoute(now, id, s.Name(id)+" · 站点异常，证据不足，保留当前组合")
			}
		}
	}
	s.ObserveRound(observations, now)
	if r := s.Routes[s.CurrentKey()]; !s.Blocked && r != nil && r.Missing {
		s.Failover(now, "当前组合缺必要模型")
	}
	if s.Blocked {
		for _, id := range confirmed {
			if r := s.Routes[id]; r.Until == 0 && r.Eligible {
				s.choose(now, id, "必要分组及模型确认通过，恢复服务")
				break
			}
		}
	}
}
