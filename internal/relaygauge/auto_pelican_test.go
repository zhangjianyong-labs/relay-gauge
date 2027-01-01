package relaygauge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestAutoPelicanSettingsAPIValidation(t *testing.T) {
	h := newHandler(nil, false)
	h.store = &stubHTTPStore{}
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	snapshot, err := json.Marshal(autoPelicanSettings{ValidityMinutes: 120, CooldownMinutes: 15, RequestThreshold: 200})
	if err != nil {
		t.Fatal(err)
	}
	for index, fields := range []string{
		`"expected_auto_pelican":` + string(snapshot), `"auto_pelican_enabled":true,"expected_auto_pelican":null`,
		`"auto_pelican_enabled":true,"expected_auto_pelican":{}`,
		`"auto_pelican_enabled":null`, `"auto_pelican_enabled":"false"`,
		`"auto_pelican_enabled":true,"auto_pelican_interval_minutes":5`,
		`"auto_pelican_mode":"requests","auto_pelican_request_threshold":2`,
		`"auto_pelican_mode":"time","auto_pelican_enabled":true,"auto_pelican_interval_minutes":5,"auto_pelican_request_threshold":200`,
		`"auto_pelican_retry_count":1,"extra":true`, `"auto_pelican_retry_count":-1`,
		`"auto_pelican_retry_count":11`, `"auto_pelican_retry_count":1.5`, `"auto_pelican_retry_count":null`,
		`"auto_pelican_request_threshold":0`, `"auto_pelican_request_threshold":-1`,
		`"auto_pelican_request_threshold":1.5`, `"auto_pelican_request_threshold":null`,
		`"auto_pelican_request_threshold":4294967296`, `"auto_pelican_concurrency":4`,
	} {
		resp := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,`+fields+`}`), cookie)
		if resp.Code != 400 {
			t.Errorf("invalid settings case %d returned %d", index, resp.Code)
		}
	}
	for _, fields := range []string{
		`"auto_pelican_enabled":true,"expected_auto_pelican":` + string(snapshot),
		`"auto_pelican_enabled":true`, `"auto_pelican_request_threshold":4294967295`,
		`"auto_pelican_enabled":false,"auto_pelican_request_threshold":1,"auto_pelican_retry_count":10`,
		`"auto_pelican_validity_minutes":5,"auto_pelican_cooldown_minutes":5,"auto_pelican_retry_count":0`,
	} {
		resp := callWeb(h, newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,`+fields+`}`), cookie)
		if resp.Code != 200 {
			t.Errorf("valid settings %s returned %d", fields, resp.Code)
		}
	}
}

func TestAutoPelicanThresholdAndToggleKeepProgressMySQL(t *testing.T) {
	first, peer, _ := testNodePair(t)
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	now := time.Now().UTC()
	setPelicanTestClock(t, now, first, peer)
	// Each node needs a recent reviewed sample to isolate the count trigger.
	setCountThreshold(t, first, 4)
	configClient(t, peer)(syncURL, "{}", 200)
	for index, node := range []*store{first, peer} {
		if _, err := node.startDetectionRun(target); err != nil {
			t.Fatal(err)
		}
		work := waitPelicanWorks(t, node, index+1, "success")
		if err := node.saveDetectionJudgment(work.ID, "pass"); err != nil {
			t.Fatal(err)
		}
	}
	setPelicanTestClock(t, now.Add(15*time.Minute), first, peer)
	for index := range 3 {
		if err := first.recordCodexRequest(countBusinessRecord(fmt.Sprintf("volume-%d", index), target)); err != nil {
			t.Fatal(err)
		}
	}
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":false`)
	if err := first.recordCodexRequest(countBusinessRecord("disabled", target)); err != nil {
		t.Fatal(err)
	}
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":true`)
	first.wakeScheduler()
	waitPelicanWorks(t, first, 2, "success")
	configClient(t, first)(syncURL, "{}", 200)
	setPelicanTestClock(t, now.Add(16*time.Minute), first, peer)
	reviewBusinessRequest(t, first, target, 400)
	waitPelicanWorks(t, first, 2, "success")

	autoSettingsAPI(t, first, `,"auto_pelican_request_threshold":3,"auto_pelican_retry_count":2`)
	first.wakeScheduler()
	waitPelicanWorks(t, first, 2, "success")
	reviewBusinessRequest(t, first, target, 400)
	run := waitPelicanWorks(t, first, 3, "success")
	if len(run.PelicanReasons) != 1 || run.PelicanReasons[0] != "count" {
		t.Fatal("progress was lost or misattributed")
	}
	if err := first.saveDetectionJudgment(run.ID, "pass"); err != nil {
		t.Fatal(err)
	}

	// The peer still needs four successes until explicitly synchronized.
	for range 3 {
		reviewBusinessRequest(t, peer, target, 200)
	}
	reviewBusinessRequest(t, peer, target, 400)
	waitPelicanWorks(t, peer, 3, "success")
	configClient(t, peer)(syncURL, "{}", 200)
	waitPelicanWorks(t, peer, 3, "success")
	reviewBusinessRequest(t, peer, target, 400)
	if run := waitPelicanWorks(t, peer, 4, "success"); len(run.PelicanReasons) != 1 || run.PelicanReasons[0] != "count" {
		t.Fatal("peer failed to apply the synchronized threshold")
	}
}

func TestAutoPelicanCountKeepsSuccessAfterFailedReplayMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	fixture := newRequestRetryFixture(t, entry, 2, 0, map[string]int{"gpt-5": 1, "gpt-5-mini": 1})
	station := fixture.station(t, "replay")
	setPelicanTestRoutes(t, entry, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5-mini"})
	now := time.Now().UTC()
	for _, status := range []string{"success", "error"} {
		if err := entry.recordCodexRequest(responses.RequestRecord{ID: "replayed", CodexCLI: true, StationID: station.ID,
			GroupID: station.Groups[0].ID, Model: "gpt-5", Status: status, StartedAt: now.Add(-time.Second), FinishedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	fixture.record(t, station, "gpt-5-mini", "gpt-5", "gpt-5-mini")
	waitRequestRetryResults(t, entry, map[string]string{"gpt-5": "success", "gpt-5-mini": "success"})
}

func autoSettingsAPI(t *testing.T, store *store, fields string) map[string]any {
	t.Helper()
	handler := newHandler(store, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	request := newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000`+fields+`}`)
	response := callWeb(handler, request, cookie)
	if response.Code != 200 {
		t.Fatalf("settings response status %d", response.Code)
	}
	var result map[string]any
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestAutoPelicanSettingsSharedMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	initial, err := first.workspaceSettings()
	if err != nil || initial.Enabled || initial.ValidityMinutes != 120 || initial.CooldownMinutes != 15 || initial.RequestThreshold != 200 || initial.RetryCount != 3 || !initial.PendingLimit {
		t.Fatalf("unexpected new installation defaults: %v", err)
	}
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":7,"auto_pelican_validity_minutes":1440`)
	if local, err := second.workspaceSettings(); err != nil || local.Enabled || local.RequestThreshold != 200 {
		t.Fatalf("peer changed before sync: %v", err)
	}
	configClient(t, second)(syncURL, "{}", 200)
	autoSettingsAPI(t, second, `,"auto_pelican_retry_count":0`)
	configClient(t, first)(syncURL, "{}", 200)
	current := autoSettingsAPI(t, first, "")
	if current["auto_pelican_enabled"] != true || current["auto_pelican_request_threshold"] != 7.0 || current["auto_pelican_retry_count"] != 0.0 || current["auto_pelican_validity_minutes"] != 1440.0 {
		t.Fatal("partial saves overwrote shared settings")
	}
	for _, field := range []string{"auto_pelican_mode", "auto_pelican_interval_minutes", "auto_pelican_next_check_ms"} {
		if _, exists := current[field]; exists {
			t.Errorf("obsolete field %s", field)
		}
	}
}

func TestAutoPelicanSettingsInterleavedMySQL(t *testing.T) {
	first, peer, _ := testNodePair(t)
	initial, err := first.workspaceSettings()
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := json.Marshal(initial.autoPelicanSettings)
	if err != nil {
		t.Fatal(err)
	}
	// A timeout-only save lands after the automatic form's preflight read.
	h := newHandler(first, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	post := func(body string, want int) {
		t.Helper()
		if got := callWeb(h, newWebJSON("/api/workspace-settings", body), cookie).Code; got != want {
			t.Fatalf("settings status = %d, want %d", got, want)
		}
	}
	post(`{"proxy_url":"","total_timeout_ms":900000,"idle_timeout_ms":90000}`, 200)
	body := `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,"auto_pelican_retry_count":2,"expected_auto_pelican":` + string(snapshot) + `}`
	post(body, 200)
	current, err := first.workspaceSettings()
	if err != nil || current.RetryCount != 2 || current.Detection.TotalTimeoutMS != 900000 || current.Detection.IdleTimeoutMS != 90000 {
		t.Fatalf("automatic save overwrote node timeouts: %v", err)
	}
	// A different node updates the shared settings before another stale form submits.
	configClient(t, peer)(syncURL, "{}", 200)
	autoSettingsAPI(t, peer, `,"auto_pelican_retry_count":5`)
	// A form captured after A's first save must still conflict with B's edit.
	currentSnapshot, err := json.Marshal(current.autoPelicanSettings)
	if err != nil {
		t.Fatal(err)
	}
	post(`{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,"auto_pelican_retry_count":4,"expected_auto_pelican":`+string(currentSnapshot)+`}`, 400)
	if local, err := first.workspaceSettings(); err != nil || local.RetryCount != 2 || local.Detection != current.Detection {
		t.Fatalf("conflict changed local settings: %v", err)
	}
	configClient(t, first)(syncURL, "{}", 200)
	current, err = first.workspaceSettings()
	if err != nil || current.RetryCount != 5 || current.Detection.TotalTimeoutMS != 900000 || current.Detection.IdleTimeoutMS != 90000 {
		t.Fatalf("stale automatic save overwrote newer settings: %v", err)
	}
}
