package relaygauge

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func seedRouteAvoidance(t *testing.T, db *sql.DB, group, runID int64) {
	t.Helper()
	if _, err := db.Exec(`UPDATE model_fingerprint_policy SET enabled=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms)
		SELECT station_id,id,?,JSON_OBJECT('avoiding',true,'affecting_run_id',?),1,?,0 FROM station_groups WHERE id=?`, qualityModel, runID, runID, group); err != nil {
		t.Fatal(err)
	}
}

func manualFallbackFixture(t *testing.T) (*store, *store, int64, int64) {
	t.Helper()
	admin, relay, db := testNodePair(t)
	first := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	second := saveCodexFixtureGroup(t, admin, "backup", qualityModel)
	for _, group := range []int64{first, second} {
		saveCodexRoutePassingWork(t, admin, db, group, qualityModel)
	}
	if err := admin.saveCodexModelChannels(qualityModel, []int64{first, second}); err != nil {
		t.Fatal(err)
	}
	work := saveCodexRouteTestWork(t, db, first, qualityModel, "2026-12-08T01:00:00Z")
	if err := admin.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	seedRouteAvoidance(t, db, second, 42)
	configClient(t, admin)(syncURL, "{}", 200)
	qualityAdmin(t, admin, qualityPrefer, 200)
	configClient(t, relay)(syncURL, "{}", 200)
	return admin, relay, first, second
}

func TestCodexRouteFallbackSnapshotMySQL(t *testing.T) {
	admin, relay, first, second := manualFallbackFixture(t)
	var actual string
	post := qualityRelay(t, relay, func(host string) { actual = host })
	if post().Code != 200 || actual != "primary" {
		t.Fatal("expected first channel to win equal fallback ranks")
	}
	history, err := admin.listCodexRequests()
	if err != nil || len(history) != 1 || history[0].RouteReason == nil || history[0].GroupID != first {
		t.Fatalf("missing fallback request: %v", err)
	}
	var snap codexRouteSnapshot
	if err := json.Unmarshal([]byte(*history[0].RouteReason), &snap); err != nil || snap.SelectedGroupID != first || snap.Status != "fallback_single" {
		t.Fatalf("wrong selected fallback: %v", err)
	}
	if snap.FingerprintBasisGroupID != second || len(snap.Channels) != 2 || snap.Channels[0].Judgment != "fail" || snap.Channels[1].GroupID != second || snap.Channels[1].FingerprintRunID != 42 {
		t.Fatalf("request lost the later fingerprint evidence: %d channels", len(snap.Channels))
	}
}

func TestCodexRouteFallbackEvidence(t *testing.T) {
	q := codexQualitySettings{Policy: qualityPrefer, FingerprintEnabled: true}
	for _, unavailable := range []int{0, 300} {
		channels := make([]responsesRouteGroup, unavailable+2)
		for i := range channels {
			channels[i] = responsesRouteGroup{GroupID: int64(i + 1), Position: i + 1, StationName: strings.Repeat("<", 192), Status: "frozen", FingerprintAvoiding: true}
		}
		winner := &channels[unavailable]
		winner.Status, winner.Judgment, winner.FingerprintAvoiding = "available", "fail", false
		basis := &channels[unavailable+1]
		basis.Status, basis.Judgment, basis.FingerprintRunID = "available", "pass", 42
		choice, status := chooseCodexRoute(channels, q)
		var snap codexRouteSnapshot
		raw := codexRouteReasonSnapshot(channels, q, choice, status)
		if len(raw) > 65535 || json.Unmarshal([]byte(raw), &snap) != nil || len(snap.Channels) < 2 || snap.Omitted+len(snap.Channels) != len(channels) {
			t.Fatal("invalid bounded fallback snapshot")
		}
		last := len(snap.Channels) - 1
		if snap.Channels[0].GroupID != 1 || snap.SelectedGroupID != winner.GroupID || snap.Channels[last-1].GroupID != winner.GroupID ||
			snap.FingerprintBasisGroupID != basis.GroupID || snap.Channels[last].GroupID != basis.GroupID || snap.Channels[last].FingerprintRunID != 42 {
			t.Fatalf("selected=%d status=%s basis=%d snapshot channels=%d", snap.SelectedGroupID, snap.Status, snap.FingerprintBasisGroupID, len(snap.Channels))
		}
	}
}

func routeNotices(t *testing.T, admin *store, event string) []notification {
	t.Helper()
	page, err := admin.notificationFeed(0, 0, "all")
	if err != nil {
		t.Fatal(err)
	}
	var items []notification
	for _, item := range page.Items {
		if item.Event == event {
			items = append(items, item)
		}
	}
	return items
}

func TestCodexRouteFallbackNotificationMySQL(t *testing.T) {
	admin, relay, first, _ := manualFallbackFixture(t)
	post := qualityRelay(t, relay, func(host string) {
		if host != "primary" {
			t.Errorf("expected manual fallback, not the fingerprint evidence channel")
		}
	})
	if post().Code != 200 || post().Code != 200 {
		t.Fatal("expected both requests to succeed via fallback")
	}
	items := routeNotices(t, admin, "fingerprint_fallback")
	if len(items) != 1 || items[0].Run.GroupID == nil || *items[0].Run.GroupID != first || items[0].Run.ID != 0 || items[0].JudgedRunID <= 0 {
		t.Fatal("expected one notice for the selected channel without another channel's fingerprint ID")
	}
}

func TestCodexRoutePartialFallbackNotificationMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	target := pausedQualityTarget(t, admin, db)
	// A fingerprint run and a manual work can have the same numeric ID.
	routes, err := admin.listResponsesRoutes()
	if err != nil || len(routes) != 1 || len(routes[0].Channels) != 1 {
		t.Fatalf("read manual evidence: %v", err)
	}
	work := routes[0].Channels[0].JudgedRunID
	seedRouteAvoidance(t, db, target.GroupID, work)
	qualityAdmin(t, admin, qualityPrefer, 200)
	qualityOverrideRequest(t, admin, target, "POST", `30,"manual":false,"fingerprint":true`, 200)
	post := qualityRelay(t, relay, func(string) {})
	if post().Code != 200 || post().Code != 200 {
		t.Fatal("uncovered manual failure should allow fallback")
	}
	items := routeNotices(t, admin, "fingerprint_fallback")
	if len(items) != 1 || items[0].Run.GroupID == nil || *items[0].Run.GroupID != target.GroupID || items[0].Run.ID != 0 || items[0].JudgedRunID != work {
		t.Fatal("expected one notice for the remaining manual restriction")
	}
	qualityOverrideRequest(t, admin, target, "DELETE", "", 200)
	if post().Code != 200 || post().Code != 200 {
		t.Fatal("expected double fallback after revoking the grant")
	}
	items = routeNotices(t, admin, "fingerprint_fallback")
	if len(items) != 2 || items[1].Run.ID != work || items[1].JudgedRunID != 0 {
		t.Fatal("fingerprint fallback was merged with an unrelated manual work ID")
	}
}

func TestCodexRouteGrantRenewalNotificationMySQL(t *testing.T) {
	mockRecoveryGeneration(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	admin, relay, db := testNodePair(t)
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, admin, relay)
	target := pausedQualityTarget(t, admin, db)
	seedRouteAvoidance(t, db, target.GroupID, 42)
	routes, err := admin.listResponsesRoutes()
	if err != nil {
		t.Fatal(err)
	}
	originalWork := routes[0].Channels[0].JudgedRunID
	const both = `15,"manual":true,"fingerprint":true`
	qualityOverrideRequest(t, admin, target, "POST", both, 200)
	check := func(want int) {
		t.Helper()
		items := routeNotices(t, admin, "fingerprint_grant_expired")
		if len(items) != want {
			t.Fatalf("grant expiry notices: got %d, want %d", len(items), want)
		}
		for _, item := range items {
			if item.OriginRunID != 42 || item.JudgedRunID != originalWork || originalWork == 0 || item.Run.ID != 0 || item.Run.GroupID == nil || *item.Run.GroupID != target.GroupID {
				t.Fatal("wrong grant expiry target or exposed deduplication key")
			}
		}
	}
	qualityOverrideClock(t, relay, start.Add(14*time.Minute))
	qualityOverrideRequest(t, relay, target, "POST", both, 200)
	check(0)
	// Regrant at the exact deadline without running the periodic sweep.
	qualityOverrideClock(t, relay, start.Add(15*time.Minute))
	qualityOverrideRequest(t, relay, target, "POST", both, 200)
	check(1)
	if err := relay.expireQualityOverrides(); err != nil {
		t.Fatal(err)
	}
	check(1)
	// Only renew the manual scope. A sweep of the matching fingerprint
	// deadline on another node must coalesce with the renewal event.
	setPelicanTestClock(t, start.Add(30*time.Minute), admin, relay)
	qualityOverrideRequest(t, admin, target, "POST", "15", 200)
	check(2)
	if err := relay.expireQualityOverrides(); err != nil {
		t.Fatal(err)
	}
	check(2)
}

func TestCodexRouteGrantRevokeAfterExpiryMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, admin, relay)
	target := pausedQualityTarget(t, admin, db)
	seedRouteAvoidance(t, db, target.GroupID, 42)
	qualityOverrideRequest(t, admin, target, "POST", "15", 200)
	qualityOverrideRequest(t, admin, target, "POST", `30,"fingerprint":true`, 200)
	qualityOverrideClock(t, relay, start.Add(15*time.Minute))
	qualityOverrideRequest(t, relay, target, "DELETE", "", 200)
	if items := routeNotices(t, admin, "fingerprint_grant_expired"); len(items) != 1 {
		t.Fatalf("expected expiry only for the elapsed grant, got %d notices", len(items))
	}
}

func TestCodexRouteGrantDeadlineMySQL(t *testing.T) {
	admin, peer, db := testNodePair(t)
	target := pausedQualityTarget(t, admin, db)
	seedRouteAvoidance(t, db, target.GroupID, 42)
	deadline := time.Now().Truncate(time.Second).Add(3 * time.Second)
	setPelicanTestClock(t, deadline.Add(-15*time.Minute), admin)
	qualityOverrideRequest(t, admin, target, "POST", `15,"manual":true,"fingerprint":true`, 200)
	// Discover the peer's grant once, without creating a review reminder.
	signalBackground(peer.reminderWake)
	for time.Now().Before(deadline.Add(time.Second)) {
		if notices := routeNotices(t, peer, "fingerprint_grant_expired"); len(notices) > 0 {
			if time.Now().Before(deadline) || len(notices) != 1 || notices[0].OriginRunID != 42 || notices[0].JudgedRunID == 0 {
				t.Fatal("early, duplicate or incomplete expiry notice")
			}
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	t.Fatal("grant expiry was not published without subsequent requests")
}
