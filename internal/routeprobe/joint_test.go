package routeprobe_test

import (
	"slices"
	"testing"
	"time"

	"relaygauge/internal/routeprobe"
)

func catalog(ms int, models ...string) routeprobe.CatalogSample {
	return routeprobe.CatalogSample{Latency: time.Duration(ms) * time.Millisecond, Models: models}
}

func TestJointCoverageBeforeScoring(t *testing.T) {
	targets := []routeprobe.Target{{ID: 1, Required: true, Models: []string{"a", "b"}}, {ID: 2, Required: true}, {ID: 3}}
	// The fastest candidate never returned the whole set twice. An optional
	// group with no usable sample on one finalist cannot skew the comparison.
	all := []routeprobe.CatalogSample{catalog(50, "a", "b"), catalog(400, "b", "a"), catalog(100, "a", "b")}
	ranking := routeprobe.RankJoint(targets, 3, map[string]routeprobe.Catalogs{
		"direct@1": {1: {catalog(1, "a"), catalog(1, "b"), catalog(1, "a")}, 2: all},
		"direct@2": {1: all, 2: {catalog(200, "a"), catalog(400, "a"), {}}, 3: all},
		"direct@3": {1: all, 2: all, 3: {{}, {}, {}}},
	})
	a, b, c := ranking.Routes["direct@1"], ranking.Routes["direct@2"], ranking.Routes["direct@3"]
	if a.Eligible || !a.Missing || a.Score != 0 || !slices.Equal(a.Groups[0].Missing, []string{"b"}) {
		t.Fatalf("mixed partial catalogs qualified: %+v", a)
	}
	if ranking.Common != 2 || !b.Eligible || !c.Eligible || b.Score != 200*time.Millisecond || c.Score != 100*time.Millisecond || b.Groups[2].Common || b.Groups[1].Successes != 2 {
		t.Fatalf("inconsistent equal-weight comparison: %+v %+v", b, c)
	}
}

func TestJointRouteIdentityAndBudget(t *testing.T) {
	state := routeprobe.State{Current: routeprobe.Direct, EndpointID: 19}
	node, endpoint := routeprobe.SplitRouteKey(state.CurrentKey())
	if node != "direct" || endpoint != 19 || state.CurrentKey() != "direct@19" || routeprobe.RouteKey("proxy", 0) != "proxy" {
		t.Fatal("route identities must distinguish endpoints and keep legacy keys")
	}
	if state.Budget.Period() != 5*time.Minute {
		t.Fatal("default must be balanced")
	}
}

func TestJointDirectoryEvidence(t *testing.T) {
	targets := []routeprobe.Target{{ID: 1, Required: true}, {ID: 2, Required: true}}
	auth := routeprobe.CatalogSample{Status: 401}
	samples := map[string]routeprobe.Catalogs{
		"direct@1": {1: {catalog(4, "a"), catalog(3, "b", "a"), catalog(2, "a", "b")}, 2: {auth, auth, auth}},
	}
	partial := routeprobe.RankJoint(targets, 2, samples)
	if partial.Routes["direct@1"].Eligible {
		t.Fatal("one endpoint cannot waive a necessary group")
	}
	samples["direct@2"] = routeprobe.Catalogs{1: {catalog(1, "a"), catalog(2, "b"), catalog(3, "c")}, 2: {auth, auth, auth}}
	got := routeprobe.RankJoint(targets, 2, samples)
	if got.Common != 1 || !got.Routes["direct@1"].Groups[0].Changed || !slices.Equal(got.Confirmed["direct@1"][1], []string{"a", "b"}) || len(got.Confirmed["direct@2"][1]) != 0 {
		t.Fatal("only a same-round directory quorum may refresh the cache; shared auth failures have a separate diagnosis")
	}
}

func TestJointBudgetPreview(t *testing.T) {
	for _, tc := range []struct {
		preset                            string
		minutes, screen, formal, requests int
	}{{"saving", 10, 20, 4, 90}, {"balanced", 5, 40, 6, 180}, {"performance", 3, 100, 12, 360}} {
		b, ok := (routeprobe.Budget{Preset: tc.preset}).Resolve()
		if !ok || b.Minutes != tc.minutes || b.Screen != tc.screen || b.Formal != tc.formal || b.Catalog != tc.requests {
			t.Fatalf("preset %+v", b)
		}
	}
	b, _ := (routeprobe.Budget{}).Resolve()
	if p := b.Preview(100, 30, 3); p.Headers != 120 || p.Combinations != 2 || p.Requests != 180 || p.Optional != 0 {
		t.Fatalf("preview=%+v", p)
	}
	if p := b.Preview(100, 31, 0); !p.Insufficient || p.Requests != 0 {
		t.Fatalf("partial comparison would spend next round's budget: %+v", p)
	}
	if p := b.Preview(4, 2, 1); p.Combinations != 4 || p.Requests != 36 || p.Headers != 12 {
		t.Fatalf("small pool: %+v", p)
	}
}

func TestJointRotation(t *testing.T) {
	routes := map[string]*routeprobe.Route{"direct@1": {}, "p@1": {}, "direct@2": {}, "p@2": {}, "direct@3": {}, "p@3": {}}
	for round := int64(1); round <= 6; round++ {
		selected := routeprobe.ScreenRoutes(routes, "direct@1", 3)
		if len(selected) != 3 || !slices.Contains(selected, "direct@1") {
			t.Fatalf("pool=%v", selected)
		}
		for _, key := range selected {
			routes[key].Screened = round
		}
	}
	for key, r := range routes {
		if r.Screened == 0 {
			t.Fatalf("starved %s", key)
		}
	}
	times := map[string]time.Duration{"p@2": 4, "direct@2": 6, "p@3": 10, "direct@3": 9}
	for i, want := range []string{"p@2", "direct@3"} {
		keys := routeprobe.FormalRoutes(times, "direct@1", 2, int64(i))
		if !slices.Equal(keys, []string{"direct@1", want}) {
			t.Fatalf("formal=%v", keys)
		}
	}
}

func TestJointManualModelOnlyWarns(t *testing.T) {
	target := routeprobe.Target{ID: 1, Required: true, Models: []string{"a"}, Manual: "b"}
	result := routeprobe.RankJoint([]routeprobe.Target{target}, 1, map[string]routeprobe.Catalogs{
		"direct@1": {1: {catalog(1, "a"), catalog(2, "a"), catalog(3, "a")}},
	})
	r := result.Routes["direct@1"]
	if !r.Eligible || r.Missing || r.Groups[0].Reason != "手动检测默认模型缺失" {
		t.Fatalf("manual generation default must remain advisory: %+v", r)
	}
}

func TestJointRateLimitDoesNotWaiveCoverage(t *testing.T) {
	limited := routeprobe.CatalogSample{Status: 429}
	ok := catalog(10, "a")
	groups := routeprobe.Catalogs{1: {limited, limited, limited}, 2: {ok, ok, ok}}
	ranking := routeprobe.RankJoint([]routeprobe.Target{{ID: 1, Required: true}, {ID: 2, Required: true}}, 2, map[string]routeprobe.Catalogs{"direct@1": groups, "direct@2": groups})
	if ranking.Common != 0 || ranking.Routes["direct@1"].Eligible || ranking.Routes["direct@1"].Groups[0].Reason != "全部端点限流，暂停分组测速" {
		t.Fatal("rate limiting is not evidence of coverage or a credential exclusion")
	}
}

func TestJointRecoveryNeedsUsableGroup(t *testing.T) {
	limited := routeprobe.CatalogSample{Status: 429}
	groups := routeprobe.Catalogs{1: {limited, limited, limited}}
	if _, ok := groups.NetworkRecovery(); ok {
		t.Fatal("rate limit must not escalate network backoff")
	}
	groups[2] = []routeprobe.CatalogSample{catalog(1, "a"), catalog(1, "a"), {}}
	if count, ok := groups.NetworkRecovery(); !ok || count != 2 {
		t.Fatal("a different group can establish network recovery")
	}
}

func TestJointRegularWindowSurvivesRescheduling(t *testing.T) {
	now := time.Now()
	var state routeprobe.State
	first := state.ReserveRegular(now)
	state.SettleRegular(first, routeprobe.Coverage{Screened: 40, Compared: 6, Requests: 18})
	state.Next = 0 // A configuration wakeup is not a budget renewal.
	remaining := state.ReserveRegular(now.Add(time.Minute))
	if remaining.Screen != 0 || remaining.Formal != 0 || remaining.Catalog != 162 || !remaining.Preview(6, 1, 0).Insufficient {
		t.Fatal("rescheduling reissued occupied screening or comparison slots")
	}
	if next := state.ReserveRegular(now.Add(5 * time.Minute)); next != first {
		t.Fatal("next window did not renew the full allowance")
	}
}

func TestJointEventKeepsOriginalPairAndChallenger(t *testing.T) {
	now := time.Now()
	state := routeprobe.State{Chosen: true, Current: "direct", EndpointID: 1, Routes: map[string]*routeprobe.Route{"direct@1": {}, "direct@2": {}}}
	apply := func(ms int) {
		state.Apply(now, map[string]*routeprobe.Route{
			"direct@1": {Name: "直连", EndpointID: 1, EndpointName: "同名", EndpointURL: "https://a.example/v1", Eligible: true, Score: 100 * time.Millisecond, Tested: now.UnixMilli()},
			"direct@2": {Name: "直连", EndpointID: 2, EndpointName: "同名", EndpointURL: "https://b.example/v1", Eligible: true, Score: time.Duration(ms) * time.Millisecond, Tested: now.UnixMilli()},
		}, nil, true)
	}
	apply(90)
	state.LastNormalAt = now.UnixMilli()
	apply(60)
	state.LastNormalAt = 0
	apply(60)
	state.Routes["direct@2"].EndpointURL = "https://edited.example/v1"
	if len(state.History) != 3 {
		t.Fatal("retained comparisons were lost")
	}
	switchEvent := state.History[0]
	if switchEvent.From == nil || switchEvent.To == nil || switchEvent.From.Key != "direct@1" || switchEvent.To.EndpointURL != "https://b.example/v1" {
		t.Fatal("switch lacked immutable identities")
	}
	for _, event := range state.History[1:] {
		if event.Candidate == nil || event.Candidate.EndpointID != 2 || event.To == nil || event.To.EndpointID != 1 {
			t.Fatal("retained event lacked the rejected candidate")
		}
	}
}
