package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCodexRouteFingerprintRanking(t *testing.T) {
	pass := responsesRouteGroup{GroupID: 1, Status: "available", Judgment: "pass"}
	legacy := responsesRouteGroup{GroupID: 2, Status: "available"}
	failed := responsesRouteGroup{GroupID: 3, Status: "available", Judgment: "fail"}
	avoided := responsesRouteGroup{GroupID: 4, Status: "available", Judgment: "pass", FingerprintAvoiding: true}
	both := responsesRouteGroup{GroupID: 5, Status: "available", Judgment: "fail", FingerprintAvoiding: true}
	partial := both
	partial.OverrideUntil = "active"
	complete := partial
	complete.FingerprintOverrideUntil = "active"
	otherPartial := both
	otherPartial.FingerprintOverrideUntil = "active"
	frozen := complete
	frozen.Status = "frozen"
	egress := avoided
	egress.Status = "egress_unavailable"
	fpLegacy := legacy
	fpLegacy.FingerprintAvoiding = true
	type list = []responsesRouteGroup
	for _, tt := range []struct {
		name, policy string
		enabled      bool
		channels     list
		group        int64
		status       string
	}{
		{"strict pass first", qualityStrict, true, list{complete, legacy, pass}, 1, "pass"},
		{"historical first", qualityStrict, true, list{complete, legacy}, 2, "unreviewed"},
		{"full grant", qualityStrict, true, list{complete}, 5, "override"},
		{"manual only", qualityStrict, true, list{partial}, 0, "paused"},
		{"fingerprint only", qualityStrict, true, list{otherPartial}, 0, "paused"},
		{"legacy needs fingerprint", qualityStrict, true, list{fpLegacy}, 0, "paused"},
		{"judgment still required", qualityStrict, false, list{both}, 0, "paused"},
		{"manual grant still valid", qualityStrict, false, list{partial}, 5, "override"},
		{"prefer no active avoidance", qualityPrefer, true, list{failed, legacy}, 3, "fail"},
		{"disabled order", qualityPrefer, false, list{failed, legacy, both}, 3, "fail"},
		{"excluded anomaly", qualityPrefer, true, list{egress, failed, legacy}, 3, "fail"},
		{"prefer reviewed", qualityPrefer, true, list{avoided, legacy, pass}, 1, "pass"},
		{"prefer historical", qualityPrefer, true, list{failed, complete, legacy}, 2, "unreviewed"},
		{"prefer full grants", qualityPrefer, true, list{failed, complete}, 5, "override"},
		{"prefer single", qualityPrefer, true, list{both, avoided, failed}, 4, "fallback_single"},
		{"stable ties", qualityPrefer, true, list{failed, avoided}, 3, "fallback_single"},
		{"partial is not full", qualityPrefer, true, list{partial, failed}, 5, "fallback_single"},
		{"double fallback", qualityPrefer, true, list{both}, 5, "fallback_double"},
		{"notify", qualityNotify, true, list{both, pass}, 5, "fail"},
		{"notify pass despite avoidance", qualityNotify, true, list{avoided, pass}, 4, "pass"},
		{"technical before quality", qualityStrict, true, list{frozen, egress}, 0, "unavailable"},
		{"notify never bypasses egress", qualityNotify, true, list{egress, failed}, 3, "fail"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			choice, status := chooseCodexRoute(tt.channels, codexQualitySettings{Policy: tt.policy, FingerprintEnabled: tt.enabled})
			if tt.policy == qualityNotify && !strings.Contains(choice.Impact, "仅提醒，未改变选路") {
				t.Fatal("notify-only must not imply that the channel was skipped")
			}
			if choice.GroupID != tt.group || status != tt.status {
				t.Fatalf("got %d %s; want %d %s", choice.GroupID, status, tt.group, tt.status)
			}
		})
	}
}

func TestCodexRouteFingerprintGrantInput(t *testing.T) {
	for _, tt := range []struct {
		payload string
		want    qualityGrant
		reject  bool
	}{
		{`{}`, qualityGrant{manual: true}, false},
		{`{"manual":false,"fingerprint":true}`, qualityGrant{fingerprint: true}, false},
		{`{"manual":true,"fingerprint":true}`, qualityGrant{true, true}, false},
		{`{"manual":false,"fingerprint":false}`, qualityGrant{}, true},
		{`{"fingerprint":"true"}`, qualityGrant{}, true},
		{`{"fingerprint":null}`, qualityGrant{}, true},
	} {
		var data map[string]json.RawMessage
		if err := json.Unmarshal([]byte(tt.payload), &data); err != nil {
			t.Fatal(err)
		}
		grant, err := readQualityGrant(data)
		if (err != nil) != tt.reject || !tt.reject && (grant != tt.want || len(data) != 0) {
			t.Fatalf("grant %s: %+v, %v", tt.payload, grant, err)
		}
	}
}

func TestCodexRouteFingerprintSnapshot(t *testing.T) {
	q := codexQualitySettings{Policy: qualityStrict, FingerprintEnabled: true}
	channels := make([]responsesRouteGroup, 300)
	for i := range channels {
		channels[i] = responsesRouteGroup{StationID: 1, GroupID: int64(i + 1), Position: i + 1, StationName: strings.Repeat("测<试>", 120), GroupName: "样本", Status: "available", Judgment: "pass", JudgedRunID: 7, FingerprintAvoiding: true, FingerprintRunID: 42}
	}
	channels[len(channels)-1].FingerprintAvoiding = false
	choice, status := chooseCodexRoute(channels, q)
	raw := codexRouteReasonSnapshot(channels, q, choice, status)
	channels[0].FingerprintAvoiding = false
	var snap codexRouteSnapshot
	if len(raw) > 65535 || json.Unmarshal([]byte(raw), &snap) != nil || snap.Omitted == 0 || snap.Omitted+len(snap.Channels) != len(channels) || snap.SelectedGroupID != 300 || snap.Channels[len(snap.Channels)-1].GroupID != 300 {
		t.Fatal("snapshot must fit TEXT and preserve actual choice")
	}
	first := snap.Channels[0]
	if first.GroupID != 1 || !first.FingerprintAvoiding || first.FingerprintRunID != 42 || first.JudgedRunID != 7 || first.Impact != "质量限制" || !snap.FingerprintEnabled || snap.Policy != qualityStrict {
		t.Fatal("snapshot lost the decision evidence")
	}
}

func TestCodexRouteFingerprintImpactMySQL(t *testing.T) {
	admin, relay, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	saveCodexRoutePassingWork(t, admin, db, group, qualityModel)
	if err := admin.saveCodexModelRoute(qualityModel, group); err != nil {
		t.Fatal(err)
	}
	var station int64
	if err := db.QueryRow(`SELECT station_id FROM station_groups WHERE id=?`, group).Scan(&station); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO model_fingerprint_progress(station_id,group_id,model,state_json,avoiding,affecting_run_id,due_ms) VALUES (?,?,?,JSON_OBJECT('avoiding',true,'affecting_run_id',42),1,42,0)`, station, group, qualityModel); err != nil {
		t.Fatal(err)
	}
	if err := admin.transaction(func(ctx context.Context, tx *sql.Tx) error {
		models, err := admin.fingerprintRouteImpact(ctx, tx, true)
		if err == nil && !slices.Equal(models, []string{qualityModel}) {
			t.Errorf("impact = %v", models)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	post := qualityRelay(t, relay, func(string) {})
	if post().Code != 200 {
		t.Fatal("disabled avoidance must be ignored")
	}
	if _, err := db.Exec(`UPDATE model_fingerprint_policy SET enabled=1 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	response := post()
	if response.Code != 503 || !strings.Contains(response.Body.String(), "relay_quality_unavailable") || strings.Contains(response.Body.String(), "primary") {
		t.Fatal("quality pause must not disclose internal channel details")
	}
	target := detectionTarget{station, group, qualityModel}
	assertNotice := func(kind string) {
		t.Helper()
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_notifications WHERE kind=?`, "fingerprint_"+kind).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s notices: %d, %v", kind, count, err)
		}
	}
	if post().Code != 503 {
		t.Fatal("pause lost")
	}
	assertNotice("paused")
	if _, err := db.Exec(`UPDATE codex_quality_settings SET policy="prefer_pass" WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if post().Code != 200 || post().Code != 200 {
		t.Fatal("expected fallback")
	}
	assertNotice("fallback")
	if _, err := db.Exec(`UPDATE codex_quality_settings SET policy="strict" WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	qualityOverrideClock(t, admin, start)
	qualityOverrideClock(t, relay, start)
	qualityOverrideRequest(t, admin, target, http.MethodPost, "30", 400)
	qualityOverrideRequest(t, admin, target, http.MethodPost, `30,"manual":false,"fingerprint":true`, 200)
	if post().Code != 200 {
		t.Fatal("fingerprint grant did not apply")
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-10T09:01:00Z")
	if err := admin.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	if post().Code != 503 {
		t.Fatal("fingerprint grant cannot cover a later manual failure")
	}
	qualityOverrideRequest(t, admin, target, http.MethodPost, `15,"manual":true`, 200)
	if post().Code != 200 {
		t.Fatal("both grants should apply")
	}
	qualityOverrideClock(t, relay, start.Add(15*time.Minute))
	if post().Code != 503 {
		t.Fatal("partial grant must pause immediately at the first deadline")
	}
	for range 2 {
		if err := relay.expireQualityOverrides(); err != nil {
			t.Fatal(err)
		}
	}
	assertNotice("grant_expired")
	qualityOverrideRequest(t, admin, target, http.MethodDelete, "", 200)
	routes, err := admin.listResponsesRoutes()
	if err != nil || len(routes) != 1 || routes[0].Channels[0].FingerprintOverrideUntil != "" || routes[0].Channels[0].OverrideUntil != "" {
		t.Fatal("early revoke must end both scopes")
	}
}

func TestCodexRouteFingerprintWindowMySQL(t *testing.T) {
	one, two, db, target := fingerprintAutoFixture(t, nil)
	now := time.Date(2026, 1, 2, 1, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, now, one, two)
	if _, err := db.Exec(`UPDATE model_fingerprint_policy SET settings=JSON_OBJECT('window_hours',1) WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		avoiding bool
		age      time.Duration
		want     string
	}{
		{false, 59 * time.Minute, "疑似异常，未避让"},
		{false, time.Hour, "证据已过期，未避让"},
		{true, 59 * time.Minute, "恢复观察，仍避让"},
		{true, time.Hour, "避让中"},
	} {
		if err := one.transaction(func(ctx context.Context, tx *sql.Tx) error {
			row, err := lockFingerprintProgress(ctx, tx, target)
			if err != nil {
				return err
			}
			row.fingerprintEvidence = fingerprintEvidence{Avoiding: tc.avoiding, SinceMS: now.Add(-tc.age).UnixMilli()}
			if tc.avoiding {
				row.Matches = 1
			} else {
				row.Mismatches = 1
			}
			if err := saveFingerprintProgress(ctx, tx, target, row); err != nil {
				return err
			}
			channels, err := one.routeCandidates(ctx, tx, target.Model, []int64{target.GroupID}, nil)
			if err == nil && (len(channels) != 1 || channels[0].FingerprintStatus != tc.want || channels[0].FingerprintAvoiding != tc.avoiding) {
				t.Errorf("unexpected route status at %s, want %q", tc.age, tc.want)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}
