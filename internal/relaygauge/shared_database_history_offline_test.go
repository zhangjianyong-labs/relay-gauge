package relaygauge

import (
	"strings"
	"testing"
)

func TestOfflineUpgradeRoute(t *testing.T) {
	h := upgradeQualityHistory{station: 11, group: 12, work: 13}
	ch := responsesRouteGroup{
		StationID: 11, GroupID: 12, Status: "available", JudgedRunID: 13, Judgment: "fail",
		FingerprintAvoiding: true, FingerprintRunID: 101,
		Closures: []qualityClosure{{Reason: "manual", RunID: 13, Revision: 2}, {Reason: "fingerprint", RunID: 101, Revision: 3}},
	}
	routes := []responsesRoute{
		{Model: "gpt-5", GroupID: 12, QualityStatus: "paused", Channels: []responsesRouteGroup{ch}},
		{Model: "gpt-5.4", GroupID: 12, Channels: []responsesRouteGroup{{StationID: 11, GroupID: 12}}},
	}
	if err := h.validateRoutes(routes, bothClosed); err != nil {
		t.Fatal(err)
	}
	routes[0].Channels[0].Closures = ch.Closures[1:]
	if h.validateRoutes(routes, bothClosed) == nil {
		t.Fatal("accepted missing manual evidence")
	}
	if err := h.validateRoutes(routes, fingerprintClosed); err != nil {
		t.Fatal(err)
	}
	routes[0].Channels[0].Closures[0].RunID = 102
	if h.validateRoutes(routes, fingerprintClosed) == nil {
		t.Fatal("accepted unrelated fingerprint")
	}
	routes[0].Channels[0] = responsesRouteGroup{StationID: 11, GroupID: 12, JudgedRunID: 13, Judgment: "fail", Status: "available"}
	if h.validateRoutes(routes, allRestored) == nil {
		t.Fatal("accepted still paused available channel after restoration")
	}
	routes[0].SelectedGroupID = 12
	routes[0].QualityStatus = "fail"
	if err := h.validateRoutes(routes, allRestored); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineUpgradeImpact(t *testing.T) {
	h := upgradeQualityHistory{station: 11, group: 12, work: 13}
	got := []upgradeImpact{{"gpt-5-mini", "fingerprint", 103, false}, {"gpt-5", "manual", 13, true}, {"gpt-5", "fingerprint", 101, true}}
	if err := h.validatePreview(got); err != nil {
		t.Fatal(err)
	}
	got[0].paused = true
	if h.validatePreview(got) == nil {
		t.Fatal("unconfigured model incorrectly reported paused")
	}
	got[0] = got[2]
	if h.validatePreview(got) == nil {
		t.Fatal("accepted duplicate evidence")
	}
}

func TestOfflineUpgradeRollbackGate(t *testing.T) {
	want := []string{"epoch:" + strings.Repeat("a", 64), "reviews:" + strings.Repeat("b", 64)}
	if err := validateUpgradeAudit(want, want); err != nil {
		t.Fatal(err)
	}
	for _, got := range [][]string{nil, want[1:], {"epoch:"}, want[:1], {want[0], "reviews:" + strings.Repeat("c", 64)}} {
		if validateUpgradeAudit(got, want) == nil {
			t.Fatal("accepted absent or changed rollback evidence")
		}
	}
	if validateUpgradeAudit(nil, nil) == nil || validateUpgradeAudit(want[1:], nil) == nil {
		t.Fatal("accepted blocked baseline")
	}
}

func TestOfflineUpgradeIsolation(t *testing.T) {
	for _, req := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/api/runs/1/judgment", false},
		{"POST", "/api/model-fingerprint/action", false},
		{"GET", "/api/notifications/browser", false},
		{"POST", "/api/relay/sync/browser/finish", false},
		{"GET", "/api/codex/requests", true},
		{"GET", "/api/model-fingerprint/history", true},
		{"POST", "/v1/responses", true},
	} {
		if allowRollbackRequest(req.method, req.path) != req.want {
			t.Errorf("unexpected rollback access for %s %s", req.method, req.path)
		}
	}
}
