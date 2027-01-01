package relaygauge

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

func TestFingerprintNotificationKeys(t *testing.T) {
	midnight := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC).UnixMilli()
	key := func(kind string, runID, now int64) int64 {
		t.Helper()
		event, source, err := fingerprintNotificationKey(kind, runID, now)
		if err != nil || event != "fingerprint_"+kind {
			t.Fatalf("unexpected notification key for %s: %s, %v", kind, event, err)
		}
		return source
	}
	day := key("budget", 0, midnight)
	if key("budget", 9, midnight-1) == day || key("budget", 10, midnight+time.Hour.Milliseconds()) != day {
		t.Fatal("budget notices must share one key per Shanghai day regardless of run")
	}
	for _, kind := range []string{"avoided", "unsupported", "recovered", "exhausted", "released"} {
		if key(kind, 7, midnight-1) != 7 || key(kind, 7, midnight) != 7 || key(kind, 8, midnight) != 8 {
			t.Fatalf("%s must be keyed by run, not by day", kind)
		}
	}
	if _, _, err := fingerprintNotificationKey("unsupported", 0, midnight); err == nil {
		t.Fatal("accepted missing avoidance run")
	}
	for _, kind := range []string{"unknown", "fallback", "grant_expired"} {
		if _, _, err := fingerprintNotificationKey(kind, 1, midnight); err == nil {
			t.Fatalf("accepted retired or unknown event %s", kind)
		}
	}
}

func TestFingerprintNotificationDelivery(t *testing.T) {
	robot := feishuRobot{Origin: "https://workspace.example", Webhook: "https://example.test/fixture"}
	for _, kind := range []string{"avoided", "recovered", "exhausted", "budget", "unsupported", "released"} {
		event := "fingerprint_" + kind
		item := notification{ID: 42, Kind: event, Result: "alert", Run: runView{ID: 7, StationName: "测试站", GroupName: "<hidden>", Model: "test-model"}}
		if kind == "recovered" || kind == "released" {
			item.Result = "resolved"
		}
		item.classify(true, "recovery")
		if item.Event != event || item.Pending || item.Link != "/#notification=42" {
			t.Fatalf("misclassified %s", event)
		}
		sub := notificationSubscription{Enabled: true, Events: []string{event}}
		if sub.deliveryEvent(item) != event {
			t.Fatalf("subscription missed %s", event)
		}
		sub.Enabled = false
		if sub.deliveryEvent(item) != "" || (notificationSubscription{true, defaultNotificationEvents}).deliveryEvent(item) != "" {
			t.Fatalf("unsolicited %s", event)
		}
		text := robot.text(item, 0)
		if !strings.Contains(text, "模型指纹") || !strings.Contains(text, "避让与恢复："+robot.Origin+item.Link) || strings.Contains(text, "<hidden>") || strings.Contains(text, "评审") {
			t.Fatalf("wrong Feishu text for %s", event)
		}
		if kind == "budget" {
			if item.Run.ID != 0 || strings.Contains(text, "站点") || strings.Contains(text, "test-model") {
				t.Fatal("daily digest identified one target")
			}
		} else if !strings.Contains(text, "测试站") || !strings.Contains(text, "已隐藏") || !strings.Contains(text, "test-model") {
			t.Fatalf("incorrect target for %s", event)
		}
	}
}

func TestFingerprintNotificationMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	boundary := time.Date(2026, 1, 2, 16, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, boundary.Add(-time.Second), first, second)
	target := detectionTarget{StationID: 11, GroupID: 22, Model: "test-model"}
	other := detectionTarget{StationID: 12, GroupID: 23, Model: "other-model"}
	// Force a source ID collision with an unrelated pending pelican work.
	work := robotWork(t, first, 1, "first", "success")
	notify := func(entry *store, target detectionTarget, kind string, runID int64) {
		t.Helper()
		if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
			return notifyFingerprint(ctx, tx, target, kind, runID)
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, channel := range []string{"browser", "feishu"} {
		if err := first.saveNotificationSubscription(channel, notificationSubscription{true, []string{"fingerprint_recovered", "fingerprint_budget"}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, entry := range []*store{first, second} {
		for _, kind := range []string{"avoided", "unsupported", "exhausted", "recovered", "released"} {
			notify(entry, target, kind, work)
		}
		notify(entry, target, "budget", 0)
		notify(entry, other, "budget", work)
	}
	setPelicanTestClock(t, boundary, second)
	notify(second, other, "budget", 0)
	notify(second, target, "unsupported", work+1)
	all, err := first.notificationFeed(0, 0, "all")
	if err != nil || len(all.Items) != 9 {
		t.Fatalf("expected one work and eight unique notices, got %d: %v", len(all.Items), err)
	}
	for _, item := range all.Items[1:] {
		if item.Pending || item.Read || item.Run.Error != nil || len(item.Run.PelicanReasons) != 0 {
			t.Fatalf("fingerprint event mixed with pelican work: %s", item.Event)
		}
		if item.Event != "fingerprint_budget" && (item.Run.StationID != target.StationID || item.Run.GroupID == nil || *item.Run.GroupID != target.GroupID || item.Run.Model != target.Model) {
			t.Fatalf("wrong target for %s", item.Event)
		}
	}
	for view, count := range map[string]int{"exceptions": 6, "pending": 1} {
		page, err := first.notificationFeed(0, 0, view)
		if err != nil || len(page.Items) != count {
			t.Fatalf("%s: got %d events, want %d: %v", view, len(page.Items), count, err)
		}
	}
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := first.notificationSummary(); err != nil {
		t.Fatal(err)
	}
	desktop, err := first.desktopNotifications(0)
	if err != nil || len(desktop.Items) != 2 || desktop.Items[0].Event != "fingerprint_recovered" || desktop.Items[1].Event != "fingerprint_budget" {
		t.Fatalf("unexpected desktop delivery: %v", err)
	}
	if page, err := second.desktopNotifications(0); err != nil || len(page.Items) != 1 || page.Items[0].ID != all.Items[7].ID || page.Items[0].Event != "fingerprint_budget" {
		t.Fatalf("wrong second node delivery: %+v %v", page, err)
	}
	if err := first.markNotificationsRead(all.Items[1].ID, false); err != nil {
		t.Fatal(err)
	}
	if summary, err := second.notificationSummary(); err != nil || summary.Unread != 8 {
		t.Fatalf("unexpected unread count %d: %v", summary.Unread, err)
	}
}
