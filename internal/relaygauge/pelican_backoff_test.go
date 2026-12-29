package relaygauge

import (
	"testing"
	"time"
)

func waitPelicanOutcome(t *testing.T, entry *store, count int, status, event string) runView {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		page, err := entry.notificationFeed(0, 0, "all")
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) == count {
			latest := page.Items[count-1]
			if latest.Run.Status != status || latest.Event != event {
				t.Fatalf("notification %d: got %s/%s, want %s/%s", count, latest.Run.Status, latest.Event, status, event)
			}
			return latest.Run
		}
		if len(page.Items) > count || time.Now().After(deadline) {
			t.Fatalf("got %d notifications, want %d", len(page.Items), count)
		}
	}
}

func TestDetectionBackoff(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rules := detectionRules{120, 15, 1}
	var u detectionUsage
	u.observe(rules, now, false)
	for _, delay := range []time.Duration{5, 15, 30, 60, 60} {
		u.failed(now)
		now = now.Add(delay * time.Minute)
		if len(u.observe(rules, now.Add(-time.Second), true)) != 0 || len(u.observe(rules, now, true)) != 2 || u.successes != 1 {
			t.Fatal("technical failure lost usage or incorrect backoff")
		}
	}
	u.completed(now, 1)
	if !u.retryAt.IsZero() || u.failures != 0 || u.successes != 0 {
		t.Fatal("valid result did not clear backoff")
	}
}
