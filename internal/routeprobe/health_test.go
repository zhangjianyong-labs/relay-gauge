package routeprobe_test

import (
	"strings"
	"testing"
	"time"

	"relaygauge/internal/routeprobe"
)

func TestCombinationBackoffAndStableRecovery(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	const key = "p@1"
	r := &routeprobe.Route{Name: "A"}
	s := routeprobe.State{Routes: map[string]*routeprobe.Route{key: r}}
	fail := func() {
		for range 3 {
			s.Observe(key, false, now)
		}
	}
	fail()
	for _, minutes := range []int{1, 2, 5, 10, 30} {
		now = now.Add(time.Duration(minutes) * time.Minute)
		if r.Until != now.UnixMilli() {
			t.Fatalf("expected %d min pause; next recovery %v", minutes, time.UnixMilli(r.Until))
		}
		if minutes == 30 {
			s.Recover(key, 2, now)
			break
		}
		s.Recover(key, 1, now)
	}
	now = now.Add(29 * time.Minute)
	s.Observe(key, true, now)
	fail()
	if r.Until != now.Add(30*time.Minute).UnixMilli() {
		t.Fatal("reset before stable for 30 minutes")
	}
	now = time.UnixMilli(r.Until)
	s.Recover(key, 3, now)
	now = now.Add(30 * time.Minute)
	s.Observe(key, true, now)
	fail()
	if r.Until != now.Add(time.Minute).UnixMilli() {
		t.Fatal("backoff did not reset after stable success")
	}
}

func TestCombinationRequiresCrossEvidence(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	for _, tc := range []struct{ name, a, b, otherA, otherB, affected string }{
		{"endpoint", "p@1", "q@1", "p@2", "q@2", "direct@1"},
		{"node", "p@1", "p@2", "direct@1", "direct@2", "p@3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			station := func() routeprobe.State {
				return routeprobe.State{Routes: map[string]*routeprobe.Route{
					tc.a: {}, tc.b: {}, tc.otherA: {}, tc.otherB: {}, tc.affected: {}, "q@3": {},
				}}
			}
			s := station()
			s.Observe(tc.otherA, true, now)
			for range 3 {
				s.Observe(tc.a, false, now)
				s.Observe(tc.b, false, now)
			}
			if s.Routes[tc.affected].Until != 0 {
				t.Fatal("one successful control expanded isolation")
			}
			s.Observe(tc.otherB, true, now)
			if s.Routes[tc.affected].Until == 0 || s.Routes["q@3"].Until != 0 {
				t.Fatal("cross-confirmed outage not localized to affected scope")
			}
			due := now.Add(time.Minute)
			s.Recover(tc.a, 3, due)
			if s.Routes[tc.a].Until == 0 {
				t.Fatal("single recovery lifted cross-confirmed outage")
			}
			s.Recover(tc.b, 2, due)
			for _, key := range []string{tc.a, tc.b} {
				r := s.Routes[key]
				if r.Until != 0 || !r.PendingCoverage || r.Eligible {
					t.Fatal("cross-confirmed recovery must still await full coverage")
				}
			}
			if s.Routes[tc.affected].Until == 0 {
				t.Fatal("unverified combination resumed")
			}
			s = station()
			s.Observe(tc.affected, true, now.Add(-119*time.Second))
			s.Observe(tc.otherA, true, now)
			s.Observe(tc.otherB, true, now)
			for range 3 {
				s.Observe(tc.a, false, now)
				s.Observe(tc.b, false, now)
			}
			if s.Routes[tc.affected].Until != 0 {
				t.Fatal("ignored recent success on affected scope")
			}
			s = station()
			s.Routes[tc.affected].Until = now.UnixMilli()
			s.Recover(tc.affected, 2, now)
			for range 3 {
				s.ObserveRound(map[string]bool{tc.a: false, tc.b: false, tc.otherA: true, tc.otherB: true}, now)
			}
			if s.Routes[tc.affected].Until != 0 {
				t.Fatal("recent verified network recovery also contradicts a wider outage")
			}
		})
	}
}

func TestCombinationEmergencyQuota(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := routeprobe.State{Current: "p", EndpointID: 1, CatalogUsed: 180, Routes: map[string]*routeprobe.Route{"p@1": {}, "q@1": {}, "p@2": {Until: now.UnixMilli()}}}
	for i := range 5 {
		s.Contrast("p@1", now)
		keys, limit, _ := s.PlanEmergency(now, 1)
		if len(keys) < 2 || keys[0] != "p@1" || keys[1] != "q@1" || limit < 6 || limit > 30-i*6 {
			t.Fatalf("fault comparison %d not prioritized or charged correctly: %v limit %d", i, keys, limit)
		}
		s.SettleEmergency(limit, 6, now)
		now = now.Add(time.Second)
	}
	keys, _, next := s.PlanEmergency(now, 1)
	if len(keys) != 0 || !next.Equal(time.Unix(1_000_300, 0)) {
		t.Fatalf("exceeded rolling quota or lost recovery: %v next %v", keys, next)
	}
	keys, limit, _ := s.PlanEmergency(next, 1)
	if len(keys) == 0 || keys[0] != "p@2" || limit < 3 || limit > 6 || s.CatalogUsed != 180 {
		t.Fatalf("recovery should use independent replenished quota: %v limit %d", keys, limit)
	}
	// A rate-limited check may have no outgoing samples. Avoid a busy retry
	// without escalating the failure count or reopening the route.
	s.SettleEmergency(limit, 0, next)
	s.ApplyEmergency(next, keys, map[string]bool{"p@2": true}, nil, nil, nil)
	if again, _, later := s.PlanEmergency(next, 1); len(again) > 0 || !later.After(next) || s.Routes["p@2"].RecoveryFailed {
		t.Fatal("unexecuted recovery retried immediately or treated as failure")
	}
	// Eleven necessary groups cannot be confirmed with the emergency allowance.
	large := routeprobe.State{Blocked: true, Current: "p", EndpointID: 1, Routes: map[string]*routeprobe.Route{"p@1": {}}}
	keys, _, _ = large.PlanEmergency(now, 11)
	if len(keys) != 0 || !large.Early {
		t.Fatal("insufficient emergency allowance should prioritize a normal comparison")
	}
}

func TestCombinationRecoveryNeedsFullCoverage(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	const key = "p@1"
	paused := map[string]bool{key: true}
	s := routeprobe.State{Current: "p", EndpointID: 1, Blocked: true, Routes: map[string]*routeprobe.Route{key: {Until: now.UnixMilli()}}}
	apply := func(r *routeprobe.Route) {
		s.ApplyEmergency(now, []string{key}, paused, map[string]int{key: 2}, map[string]*routeprobe.Route{key: r}, nil)
	}
	apply(&routeprobe.Route{Missing: true})
	if !s.Blocked || !s.Routes[key].Missing || s.Routes[key].Until != 0 {
		t.Fatal("network-only result bypassed missing model")
	}
	apply(&routeprobe.Route{Eligible: true})
	if !s.Blocked {
		t.Fatal("stale recovery result resurrected eligibility")
	}
	paused[key] = false
	apply(&routeprobe.Route{Eligible: true})
	if s.Blocked || !s.Routes[key].Eligible || s.Routes[key].PendingCoverage {
		t.Fatal("full confirmation did not restore service")
	}
}

func TestCombinationHealthTimelineAndFailover(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	route := func(id int64, score time.Duration) *routeprobe.Route {
		return &routeprobe.Route{Name: "proxy", EndpointName: map[int64]string{1: "primary", 2: "backup"}[id], EndpointID: id, Score: score, Tested: now.UnixMilli(), Eligible: true}
	}
	s := routeprobe.State{Current: "p", EndpointID: 1, Chosen: true, LastNormalAt: now.UnixMilli(), Routes: map[string]*routeprobe.Route{
		"p@1": route(1, 100*time.Millisecond), "p@2": route(2, 200*time.Millisecond), "q@1": route(1, 300*time.Millisecond),
	}}
	fail := func() { s.ObserveRound(map[string]bool{"p@1": false}, now) }
	fail()
	if len(s.History) == 0 || !strings.Contains(s.History[0].Message, "primary") || !strings.Contains(s.History[0].Message, "保留") {
		t.Fatal("first anomaly not shown beside current combination")
	}
	fail()
	s.Observe("p@1", true, now)
	fail()
	fail()
	if s.CurrentKey() != "p@1" || s.Blocked {
		t.Fatal("success did not clear consecutive count")
	}
	fail()
	if s.CurrentKey() != "p@2" || s.Blocked || !strings.Contains(s.LastSwitch.Message, "primary") || !strings.Contains(s.LastSwitch.Message, "backup") {
		t.Fatal("did not log both sides of fastest eligible takeover during cooldown")
	}
}

func TestCombinationEmergencyInterruption(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := routeprobe.State{Current: "p", EndpointID: 1, Routes: map[string]*routeprobe.Route{"p@1": {}, "q@1": {}}}
	s.Contrast("p@1", now)
	keys, _, _ := s.PlanEmergency(now, 1)
	if len(keys) != 2 {
		t.Fatal("missing fault comparison")
	}
	// No result was published. Even if all six samples were sent, there is
	// still enough quota for urgent recovery on the other combination.
	s.Blocked = true
	now = now.Add(time.Minute)
	keys, limit, _ := s.PlanEmergency(now, 1)
	if len(keys) == 0 || limit < 3 || limit > 24 {
		t.Fatal("interrupted contrast lost the remaining emergency allowance")
	}
}

func TestCombinationConfirmedControlCanRestoreService(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	s := routeprobe.State{Current: "p", EndpointID: 1, Chosen: true, Routes: map[string]*routeprobe.Route{
		"p@1": {EndpointID: 1}, "q@1": {EndpointID: 1},
	}}
	// A control with complete coverage, but no comparable ranking, cannot
	// displace a working incumbent. If this same check proves the incumbent
	// unusable, no further probe is needed to start serving on the control.
	results := map[string]*routeprobe.Route{"p@1": {Eligible: true}, "q@1": {Eligible: true, Score: time.Millisecond}}
	check := func() {
		s.ApplyEmergency(now, []string{"p@1", "q@1"}, nil, nil, results, map[string]bool{"p@1": true, "q@1": true})
	}
	check()
	if s.Blocked || s.CurrentKey() != "p@1" || s.Ranked("q@1", now) {
		t.Fatal("emergency coverage substituted for a normal ranking")
	}
	results["p@1"] = &routeprobe.Route{Missing: true}
	check()
	if s.Blocked || s.CurrentKey() != "q@1" || !s.Routes["q@1"].Eligible || s.Ranked("q@1", now) {
		t.Fatal("fully confirmed control did not restore service after loss of current coverage")
	}
}
