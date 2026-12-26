package routeprobe

import (
	"fmt"
	"slices"
	"time"
)

const evidenceWindow = 2 * time.Minute

// Preserve single-target behavior until the shared endpoint migration activates.
func (r *Route) pause(now time.Time, joint bool) int {
	minutes := 1
	if joint {
		steps := [...]int{1, 2, 5, 10, 30}
		r.Backoff = min(r.Backoff+1, len(steps))
		minutes = steps[r.Backoff-1]
	}
	r.Until = now.Add(time.Duration(minutes) * time.Minute).UnixMilli()
	r.Failures = nil
	r.Score = 0
	r.Eligible = false
	r.StableSince = 0
	r.NetworkVerified = 0
	return minutes
}

func (s *State) Observe(id string, success bool, now time.Time) {
	s.ObserveRound(map[string]bool{id: success}, now)
}

// The caller aggregates formal samples per combination. Apply the entire
// batch before expanding a pause or selecting a backup: neither operation
// may depend on Go map iteration order.
func (s *State) ObserveRound(health map[string]bool, now time.Time) {
	if len(health) == 0 {
		return
	}
	for id, success := range health {
		s.observe(id, success, now)
	}
	s.expandPauses(now)
	if r := s.Routes[s.CurrentKey()]; r != nil && r.Until != 0 && !s.Blocked {
		s.Failover(now, "当前路线暂停，改选有效候选")
	}
}

func (s *State) observe(id string, success bool, now time.Time) {
	r := s.Routes[id]
	if r == nil || r.Removed || r.Until != 0 {
		return
	}
	_, endpoint := SplitRouteKey(id)
	if r.StableSince > 0 && r.StableSince <= now.Add(-30*time.Minute).UnixMilli() && (success || r.LastSuccess >= r.StableSince) {
		r.Backoff, r.StableSince = 0, 0
	}
	if success {
		r.Failures = nil
		if endpoint != 0 {
			r.LastSuccess = now.UnixMilli()
		}
		return
	}
	if r.Backoff > 0 {
		r.StableSince = now.UnixMilli()
	}
	r.Failures = slices.DeleteFunc(r.Failures, func(ms int64) bool { return ms < now.Add(-evidenceWindow).UnixMilli() })
	r.Failures = append(r.Failures, now.UnixMilli())
	if len(r.Failures) < 3 {
		if endpoint != 0 && id == s.CurrentKey() && !s.Blocked {
			s.Log(now, fmt.Sprintf("%s · 站点异常，连续连接失败 %d/3，保留当前组合", s.Name(id), len(r.Failures)))
		}
		return
	}
	minutes := r.pause(now, endpoint != 0)
	r.PausedAt = now.UnixMilli()
	r.Reason = fmt.Sprintf("2 分钟内连续失败 3 次，组合暂停 %d 分钟", minutes)
	s.logRoute(now, id, s.Name(id)+" · "+r.Reason)
	if endpoint != 0 {
		s.EmergencyDue = 0
	}
}

// A failed cell supports a wider outage only if the other axis has a
// successful control. Cells paused by inference are never evidence.
func (s *State) expandPauses(now time.Time) {
	cutoff := now.Add(-evidenceWindow).UnixMilli()
	goodNode, goodEndpoint := map[string]bool{}, map[int64]bool{}
	var failed []string
	for id, r := range s.Routes {
		if r.Removed {
			continue
		}
		if success := max(r.LastSuccess, r.NetworkVerified); success > 0 && success >= cutoff {
			node, endpoint := SplitRouteKey(id)
			goodNode[node], goodEndpoint[endpoint] = true, true
		}
		if r.Until != 0 && r.PausedAt > 0 && r.PausedAt >= cutoff && r.PauseScope == "" {
			failed = append(failed, id)
		}
	}
	if len(failed) < 2 {
		return
	}
	nodes, endpoints := map[string]int{}, map[int64]int{}
	for _, id := range failed {
		node, endpoint := SplitRouteKey(id)
		if endpoint == 0 {
			continue
		}
		if !goodEndpoint[endpoint] && goodNode[node] {
			endpoints[endpoint]++
		}
		if node != Direct && !goodNode[node] && goodEndpoint[endpoint] {
			nodes[node]++
		}
	}
	for id, r := range s.Routes {
		if r.Removed || r.PauseScope != "" {
			continue
		}
		node, endpoint := SplitRouteKey(id)
		if endpoint == 0 {
			continue
		}
		switch {
		case endpoints[endpoint] >= 2:
			r.PauseScope = "本站端点"
		case nodes[node] >= 2:
			r.PauseScope = "本站节点"
		default:
			continue
		}
		if r.Until == 0 {
			r.pause(now, true)
		}
		r.Reason = "交叉验证异常，暂停" + r.PauseScope
		if r.PausedAt > 0 {
			s.logRoute(now, id, s.Name(id)+" · "+r.Reason)
		}
		s.EmergencyDue = 0
	}
}

func (s *State) Recover(id string, successes int, now time.Time) {
	r := s.Routes[id]
	if r == nil || r.Removed || r.Until == 0 || r.Until > now.UnixMilli() {
		return
	}
	_, endpoint := SplitRouteKey(id)
	r.RecoveryFailed = successes < 2
	if r.RecoveryFailed {
		minutes := r.pause(now, endpoint != 0)
		r.Reason = fmt.Sprintf("恢复验证失败，再暂停 %d 分钟", minutes)
		s.logRoute(now, id, s.Name(id)+" · "+r.Reason)
		return
	}
	if r.PauseScope == "" {
		s.networkRestored(id, now)
		return
	}
	// A wider outage needs two independent recoveries on its failed axis.
	// Keep the first result isolated while waiting for the other exit/endpoint.
	r.NetworkVerified = now.UnixMilli()
	r.Until = now.Add(evidenceWindow).UnixMilli()
	scope := r.PauseScope
	var affected, verified []string
	for key, other := range s.Routes {
		if other.Removed || other.PauseScope != scope || !sameAxis(scope, id, key) {
			continue
		}
		affected = append(affected, key)
		if other.NetworkVerified > 0 && other.NetworkVerified >= now.Add(-evidenceWindow).UnixMilli() {
			verified = append(verified, key)
		}
	}
	if len(verified) < 2 {
		r.Reason = scope + "恢复待交叉验证"
		s.logRoute(now, id, s.Name(id)+" · "+r.Reason)
		return
	}
	for _, key := range affected {
		other := s.Routes[key]
		other.PauseScope = ""
		other.PausedAt = 0
		other.Reason = "交叉验证通过，等待组合恢复验证"
	}
	for _, key := range verified {
		s.networkRestored(key, now)
	}
}

func sameAxis(scope, a, b string) bool {
	n1, e1 := SplitRouteKey(a)
	n2, e2 := SplitRouteKey(b)
	return scope == "本站端点" && e1 == e2 || scope == "本站节点" && n1 == n2
}

func (s *State) networkRestored(id string, now time.Time) {
	r := s.Routes[id]
	r.Until, r.PausedAt = 0, 0
	r.Failures = nil
	r.Reason = "已恢复，等待排名"
	if _, endpoint := SplitRouteKey(id); endpoint != 0 {
		r.StableSince = now.UnixMilli()
		r.NetworkVerified = now.UnixMilli()
		r.PendingCoverage = true
		r.Reason = "网络恢复，等待必要分组和在用模型验证"
		s.EmergencyDue = 0
	} else {
		s.Next = 0
	}
	s.logRoute(now, id, s.Name(id)+" · "+r.Reason)
}
