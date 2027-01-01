package relaygauge

import (
	"bytes"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func TestPelicanReviewSettingsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	saved := autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":17,"auto_pelican_validity_minutes":45,"auto_pelican_cooldown_minutes":9,"auto_pelican_retry_count":1`)
	if saved["auto_pelican_pass_slowdown"] != nil || saved["auto_pelican_pending_limit"] != true {
		t.Fatal("unexpected review options")
	}
	configClient(t, second)(syncURL, "{}", 200)
	saved = autoSettingsAPI(t, second, `,"auto_pelican_pending_limit":false`)
	if saved["auto_pelican_pending_limit"] != false {
		t.Fatal("pending limit did not change")
	}
	check := func(node *store, pending bool) {
		t.Helper()
		settings, err := node.workspaceSettings()
		if err != nil || settings.PendingLimit != pending || !settings.Enabled || settings.RequestThreshold != 17 || settings.ValidityMinutes != 45 || settings.CooldownMinutes != 9 || settings.RetryCount != 1 {
			t.Fatalf("independent updates changed the schedule or pending limit: %v", err)
		}
	}
	check(second, false)
	check(first, true)
	configClient(t, first)(syncURL, "{}", 200)
	check(first, false)
	handler := newHandler(second, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	for _, field := range []string{`"auto_pelican_pass_slowdown":null`, `"auto_pelican_pending_limit":1`} {
		request := newWebJSON("/api/workspace-settings", `{"proxy_url":"","total_timeout_ms":600000,"idle_timeout_ms":120000,`+field+`}`)
		if response := callWeb(handler, request, cookie); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid review switch %s accepted", field)
		}
	}
}

func openReviewWorkspace(t *testing.T) func() *store {
	t.Helper()
	database := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	identity := enrollTestDatabase(t, database, key)
	return func() *store {
		t.Helper()
		entry, err := startTestStoreOnNode(t, database, identity, key, "first")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
}

func reviewBusinessRequest(t *testing.T, entry *store, target detectionTarget, status int) {
	t.Helper()
	if code := pelicanBusinessRequest(entry, target, true, func() int { return status }); code != status {
		t.Fatalf("business response %d, want %d", code, status)
	}
}

func TestPelicanReviewPendingMySQL(t *testing.T) {
	open := openReviewWorkspace(t)
	entry := open()
	start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	at := func(minutes int) { setPelicanTestClock(t, start.Add(time.Duration(minutes)*time.Minute), entry) }
	at(0)
	var calls atomic.Int32
	target := pelicanTestTarget(t, entry, func(response http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	setCountThreshold(t, entry, 1)
	if _, err := entry.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	manual := waitPelicanWorks(t, entry, 1, "success")
	entry.close()
	entry = open()
	at(15)
	reviewBusinessRequest(t, entry, target, 200)
	waitPelicanWorks(t, entry, 1, "success")
	if err := entry.saveDetectionJudgment(manual.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	reviewBusinessRequest(t, entry, target, 400)
	second := waitPelicanWorks(t, entry, 2, "success")
	if !slices.Equal(second.PelicanReasons, []string{"count"}) {
		t.Fatal("review should release the retained count on the next selection")
	}
	at(30)
	reviewBusinessRequest(t, entry, target, 200)
	reviewBusinessRequest(t, entry, target, 400)
	waitPelicanWorks(t, entry, 2, "success")
	at(135)
	reviewBusinessRequest(t, entry, target, 400)
	third := waitPelicanWorks(t, entry, 3, "success")
	if !slices.Equal(third.PelicanReasons, []string{"expired"}) || third.Judgment != nil {
		t.Fatal("pending work should block only the count trigger")
	}
	if err := entry.saveDetectionJudgment(second.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	at(150)
	reviewBusinessRequest(t, entry, target, 200)
	waitPelicanWorks(t, entry, 3, "success")
	autoSettingsAPI(t, entry, `,"auto_pelican_pending_limit":false`)
	waitPelicanWorks(t, entry, 3, "success")
	reviewBusinessRequest(t, entry, target, 400)
	fourth := waitPelicanWorks(t, entry, 4, "success")
	if !slices.Equal(fourth.PelicanReasons, []string{"count"}) || calls.Load() != 4 {
		t.Fatal("disabling pending limit should release retained count once")
	}
}

func TestPelicanReviewFixedThresholdMySQL(t *testing.T) {
	open := openReviewWorkspace(t)
	entry := open()
	start := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	at := func(minutes int) { setPelicanTestClock(t, start.Add(time.Duration(minutes)*time.Minute), entry) }
	at(0)
	var calls atomic.Int32
	target := pelicanTestTarget(t, entry, func(response http.ResponseWriter, request *http.Request) {
		if calls.Add(1) == 5 {
			response.WriteHeader(http.StatusBadGateway)
			return
		}
		writeGenerationStream(response, "<html><svg>pelican</svg></html>")
	})
	setCountThreshold(t, entry, 1)
	manual := func(count int, status string) runView {
		t.Helper()
		if _, err := entry.startDetectionRun(target); err != nil {
			t.Fatal(err)
		}
		return waitPelicanWorks(t, entry, count, status)
	}
	judge := func(work runView, verdict string) {
		t.Helper()
		if err := entry.saveDetectionJudgment(work.ID, verdict); err != nil {
			t.Fatal(err)
		}
	}
	generate := func(count, requests int, previous string) runView {
		t.Helper()
		for range requests - 1 {
			reviewBusinessRequest(t, entry, target, 200)
			waitPelicanWorks(t, entry, count-1, previous)
		}
		reviewBusinessRequest(t, entry, target, 200)
		work := waitPelicanWorks(t, entry, count, "success")
		if calls.Load() != int32(count) || !slices.Equal(work.PelicanReasons, []string{"count"}) {
			t.Fatalf("expected generation %d by count, got %d calls, reasons %v", count, calls.Load(), work.PelicanReasons)
		}
		return work
	}
	history := manual(1, "success")
	judge(manual(2, "success"), "pass")
	judge(manual(3, "success"), "pass")
	at(15)
	judge(generate(4, 1, "success"), "pass")
	judge(history, "fail")
	manual(5, "error")
	entry.close()
	entry = open()
	at(30)
	for count := 6; count <= 11; count++ {
		at(30 + 15*(count-6))
		judge(generate(count, 1, "success"), "pass")
	}
	at(120)
	generate(12, 1, "success")
}
