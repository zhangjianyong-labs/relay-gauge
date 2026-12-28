package relaygauge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relaygauge/internal/dbtraffic"
)

func TestBrowserNotificationsSharedClaimMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	if err := first.saveNotificationSubscription("browser", notificationSubscription{true, []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	robotWork(t, first, 1, "first", "success")
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := second.notificationSummary(); err != nil {
		t.Fatal(err)
	}
	for _, subscriber := range []string{"", "00000000-0000-4000-8000-000000000001"} {
		pages := make(chan desktopPage, 2)
		for _, entry := range []*store{first, second} {
			go func() {
				page, err := entry.desktopDelivery(0, subscriber, 0)
				if err != nil {
					t.Error(err)
				}
				pages <- page
			}()
		}
		left, right := <-pages, <-pages
		if left.Cursor != 1 || right.Cursor != 1 || len(left.Items)+len(right.Items) != 1 {
			t.Fatalf("expected one shared desktop delivery: %+v %+v", left, right)
		}
	}
}

func TestBrowserNotificationsCommitGapMySQL(t *testing.T) {
	first, second, database := testNodePair(t)
	if err := first.saveNotificationSubscription("browser", notificationSubscription{true, []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	work := robotWork(t, first, 1, "first", "success")
	deferred, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer deferred.Rollback()
	if _, err := deferred.Exec(`INSERT INTO workspace_notifications(kind,source_id,outcome) VALUES ('review_reminder',?,'success')`, work); err != nil {
		t.Fatal(err)
	}
	robotWork(t, second, 2, "first", "success")
	if _, err := first.notificationSummary(); err != nil {
		t.Fatal(err)
	}
	feed, err := first.notificationFeed(0, 1, "all")
	if err != nil || !feed.Blocked || len(feed.Items) != 0 {
		t.Fatal("bell advanced past an unresolved notification")
	}
	page, err := first.desktopNotifications(1)
	if err != nil || page.Cursor != 1 || len(page.Items) != 0 {
		t.Fatalf("advanced past an unresolved notification: %+v %v", page, err)
	}
	if err := deferred.Commit(); err != nil {
		t.Fatal(err)
	}
	page, err = second.desktopNotifications(page.Cursor)
	if err != nil || len(page.Items) != 2 || page.Items[0].Round != 2 || page.Items[1].Round != 1 {
		t.Fatalf("missed out-of-order event: %+v %v", page, err)
	}
}

func TestBrowserNotificationsMySQL(t *testing.T) {
	entry, db := openRelayTestStore(t)
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	const endpoint = "/api/notifications/browser"
	if callWeb(handler, httptest.NewRequest(http.MethodGet, endpoint, nil), nil).Code != http.StatusUnauthorized {
		t.Fatal("anonymous desktop poll accepted")
	}
	type delivery struct {
		Cursor int64 `json:"cursor"`
		Items  []struct {
			ID    int64  `json:"id"`
			Event string `json:"event"`
			Round int    `json:"round"`
		} `json:"items"`
	}
	read := func(query string) delivery {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, endpoint+query, nil), session)
		var page delivery
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil || strings.Contains(response.Body.String(), "private-label") {
			t.Fatalf("invalid or unredacted desktop poll: HTTP %d", response.Code)
		}
		return page
	}
	seed := func(query string) {
		t.Helper()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	seed(`INSERT INTO runs(id,station_id,station_name,base_url,model,created_at,status,html) VALUES
		(1,1,'private-label','https://example.test','gpt-5','2026-12-07T00:00:00Z','success',''),
		(2,1,'private-label','https://example.test','gpt-5','2026-12-07T00:01:00Z','success',''),
		(3,1,'private-label','https://example.test','gpt-5','2026-12-07T00:02:00Z','success','')`)
	seed(`INSERT INTO run_groups(run_id,group_id,group_name) VALUES (1,1,'one'),(2,1,'one'),(3,2,'two')`)
	seed(`INSERT INTO notification_triggers(run_id,reason) VALUES (1,'first'),(2,'expired')`)
	seed(`INSERT INTO workspace_notifications(id,kind,source_id,outcome) VALUES (1,'detection',1,'success')`)
	if _, err := entry.notificationSummary(); err != nil {
		t.Fatal(err)
	}
	if page := read("?after=0"); page.Cursor != 1 || len(page.Items) != 0 {
		t.Fatal("disabled poll should skip history")
	}
	if callWeb(handler, newWebJSON("/api/notifications/subscriptions", `{"channel":"browser","enabled":true,"events":["first","expired"]}`), session).Code != http.StatusOK {
		t.Fatal("could not enable browser subscription")
	}
	seed(`INSERT INTO workspace_notifications(id,kind,source_id,outcome) VALUES
		(2,'review_reminder',1,'success'),(3,'detection',2,'success'),(4,'review_reminder',2,'success'),(5,'detection',3,'success')`)
	if page := read(""); page.Cursor != 5 || len(page.Items) != 0 {
		t.Fatal("initial grant replayed history")
	}
	page := read("?after=1")
	if page.Cursor != 5 || len(page.Items) != 2 || page.Items[0].ID != 3 || page.Items[0].Event != "expired" || page.Items[1].Round != 2 {
		t.Fatal("expected only both rounds of the latest subscribed work")
	}
	if err := entry.saveDetectionJudgment(2, "pass"); err != nil {
		t.Fatal(err)
	}
	if page := read("?after=3"); page.Cursor != 5 || len(page.Items) != 0 {
		t.Fatal("reviewed work still produced a reminder")
	}
}

func TestDesktopIndependentSubscribersMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	if err := entry.saveNotificationSubscription("browser", notificationSubscription{true, []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	robotWork(t, entry, 1, "first", "success")
	check := func(binding string, count int) {
		t.Helper()
		const path = "/api/notifications/browser?after=0&subscriber="
		resp := callWeb(handler, httptest.NewRequest(http.MethodGet, path+binding, nil), session)
		var page desktopPage
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &page) != nil || page.Cursor != 1 || len(page.Items) != count {
			t.Fatalf("desktop status=%d cursor=%d items=%d, want %d", resp.Code, page.Cursor, len(page.Items), count)
		}
	}
	const a = "00000000-0000-4000-8000-000000000001"
	const b = "00000000-0000-4000-8000-000000000002"
	check(a, 1)
	check(b, 1)
	check(a, 0)
	check(b, 0)
}

func TestWorkbenchNotificationTrafficMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	cfg := preflightTestTarget(t, db)
	cfg.Target = enrollTestDatabase(t, db, key)
	cfg.meter = new(dbtraffic.Meter)
	policy, err := connectionPolicyFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := cfg.openRuntimePool(policy, key)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	s, err := startTestStore(t, pool, cfg.Target, key)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	h := newHandler(s, false)
	session := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	if err := s.saveNotificationSubscription("browser", notificationSubscription{true, []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	get := func(path string, out any) {
		t.Helper()
		resp := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), session)
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), out) != nil {
			t.Fatalf("%s: HTTP %d", path, resp.Code)
		}
	}
	const desktop = "/api/notifications/browser?subscriber=00000000-0000-4000-8000-000000000001&after="
	var page desktopPage
	idle := func(cursor string, want notificationSummary) {
		t.Helper()
		cfg.meter.Drain()
		for range 2 {
			var summary notificationSummary
			get("/api/notifications/summary", &summary)
			var snapshot struct{ Notifications notificationSummary }
			get("/api/workbench/changes", &snapshot)
			if snapshot.Notifications != want {
				t.Fatal("inconsistent event summary")
			}
			get("/api/workbench/detections", new(map[string]any))
			get("/api/workbench/config", new(map[string]any))
			get("/api/codex/overview/rates?scope=current", new(any))
			get("/api/site-egress", new(any))
			get("/api/official-prices", new(any))
			get(desktop+cursor, &page)
			if summary != want || page.Cursor != want.Latest || len(page.Items) != 0 {
				t.Fatalf("bell=%+v, cursor=%d, items=%d", summary, page.Cursor, len(page.Items))
			}
		}
		if cost := cfg.meter.Drain().Total; cost.SQL != 0 || cost.Received != 0 || cost.Sent != 0 {
			t.Fatalf("idle SQL=%d received=%d sent=%d", cost.SQL, cost.Received, cost.Sent)
		}
	}
	idle("0", notificationSummary{})
	idle("0&legacy_through=1", notificationSummary{}) // Another node supplied the upgrade boundary.
	id := robotWork(t, s, 1, "first", "success")
	get(desktop+"0", &page)
	if len(page.Items) != 1 || cfg.meter.Drain().Total.SQL == 0 {
		t.Fatal("expected a real delivery")
	}
	idle("0", notificationSummary{Latest: 1, Unread: 1}) // A retry after a lost response is not another delivery.
	idle("0&legacy_through=1", notificationSummary{Latest: 1, Unread: 1})
	idle("1", notificationSummary{Latest: 1, Unread: 1})
	if err := s.saveDetectionJudgment(id, "pass"); err != nil {
		t.Fatal(err)
	}
	idle("1", notificationSummary{Latest: 1, Judged: 1})
	robotWork(t, s, 2, "first", "error")
	idle("2", notificationSummary{Latest: 2, Judged: 1, Unread: 1})
	if resp := callWeb(h, newWebJSON("/api/notifications/read-all", `{"through_id":2}`), session); resp.Code != 200 {
		t.Fatal(resp.Code)
	}
	idle("2", notificationSummary{Latest: 2, Judged: 1})
}

func TestDesktopUpgradeMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	if err := first.saveNotificationSubscription("browser", notificationSubscription{true, []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	a, b := newHandler(first, false), newHandler(second, false)
	poll := func(h *benchmarkHandler, query string, cursor int64, ids ...int64) {
		t.Helper()
		session := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
		req := httptest.NewRequest(http.MethodGet, "/api/notifications/browser"+query, nil)
		resp := callWeb(h, req, session)
		var page desktopPage
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &page) != nil || page.Cursor != cursor || len(page.Items) != len(ids) {
			t.Fatalf("HTTP %d, cursor=%d items=%d; want cursor=%d items=%d", resp.Code, page.Cursor, len(page.Items), cursor, len(ids))
		}
		if query == "" && !page.Independent {
			t.Fatal("desktop bootstrap must advertise per-binding delivery")
		}
		for i, id := range ids {
			if page.Items[i].ID != id {
				t.Fatalf("item %d: got %d, want %d", i, page.Items[i].ID, id)
			}
		}
	}
	robotWork(t, first, 1, "first", "success")
	poll(a, "?after=0", 1, 1) // Shared claim committed; the extension never received the response.
	poll(b, "", 1)            // Upgrade captures the shared boundary, not the other node's cached watermark.
	const upgraded = "&subscriber=00000000-0000-4000-8000-000000000001"
	poll(b, "?after=0"+upgraded+"&legacy_through=1", 1)
	poll(a, "?after=0"+upgraded, 1) // The reconciled cursor must survive a retry on another node.
	poll(b, "?after=0&subscriber=00000000-0000-4000-8000-000000000002", 1, 1)

	// Normal upgrade: the next page straddles the boundary. Only the
	// backlog is still shared, even if an old client polls first.
	robotWork(t, first, 2, "first", "success")
	poll(a, "", 2)
	robotWork(t, first, 3, "first", "success")
	poll(a, "?after=2", 3, 3)
	const transition = "?after=1&subscriber=00000000-0000-4000-8000-000000000003&legacy_through=2"
	poll(a, transition, 3, 2, 3)
	poll(a, "?after=1", 3)
	poll(b, "", 3)
	poll(b, transition, 3)
	poll(a, "?after=1"+upgraded, 3, 2, 3)
}
