package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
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
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i, source := range []*store{first, second} {
		peer := second
		if i == 1 {
			peer = first
		}
		id := int64(i + 1)
		work := robotWork(t, source, i+1, "first", "success")
		if summary, err := peer.notificationSummary(); err != nil || summary.Latest != id {
			t.Fatal("missing shared summary", err)
		}
		if feed, err := peer.notificationFeed(0, id-1, "all"); err != nil || len(feed.Items) != 1 || feed.Items[0].Run.ID != work || !feed.Items[0].Pending {
			t.Fatal("missing shared review", err)
		}
		check := func(node *store, binding string, count int) {
			t.Helper()
			page, err := node.desktopDelivery(id-1, binding, 0)
			if err != nil || len(page.Items) != count || page.Cursor != id || count == 1 && page.Items[0].ID != id {
				t.Fatalf("source %d: received %+v, want %d items: %v", i, page, count, err)
			}
		}
		for _, binding := range []string{"", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"} {
			check(peer, binding, 0)
			check(source, binding, 1)
			check(source, binding, 0)
		}
		if err := peer.markNotificationsRead(id, false); err != nil {
			t.Fatal(err)
		}
		if feed, err := source.notificationFeed(0, id-1, "all"); err != nil || len(feed.Items) != 1 || !feed.Items[0].Read || !feed.Items[0].Pending {
			t.Fatal("read state or review changed", err)
		}
	}
	// Two concurrent polls for one authorization on the same source must serialize.
	robotWork(t, first, 3, "first", "success")
	const binding = "00000000-0000-4000-8000-000000000004"
	pages := make(chan desktopPage, 2)
	for range 2 {
		go func() {
			page, err := first.desktopDelivery(2, binding, 0)
			if err != nil {
				t.Error(err)
			}
			pages <- page
		}()
	}
	a, b := <-pages, <-pages
	if a.Cursor != 3 || b.Cursor != 3 || len(a.Items)+len(b.Items) != 1 {
		t.Fatalf("same source duplicate: %+v %+v", a, b)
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
	if _, err := deferred.Exec("INSERT INTO workspace_notification_origins VALUES(LAST_INSERT_ID(),?)", first.nodeID); err != nil {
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
	const sub = "00000000-0000-4000-8000-000000000001"
	for _, node := range []*store{first, second} {
		if page, err := node.desktopDelivery(1, sub, 0); err != nil || page.Cursor != 1 || len(page.Items) != 0 {
			t.Fatalf("advanced past unresolved ID: %+v %v", page, err)
		}
	}
	if err := deferred.Commit(); err != nil {
		t.Fatal(err)
	}
	for i, node := range []*store{first, second} {
		page, err := node.desktopDelivery(1, sub, 0)
		if err != nil || page.Cursor != 3 || len(page.Items) != 1 || page.Items[0].ID != int64(i+2) || page.Items[0].Round != 2-i {
			t.Fatalf("lost out-of-order event: %+v %v", page, err)
		}
	}
}

func TestBrowserNotificationsMySQL(t *testing.T) {
	entry, _, db := testNodePair(t)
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
	seed(`INSERT INTO workspace_notification_origins(notification_id,source_node_id) VALUES (1,'node-a')`)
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
	seed(`INSERT INTO workspace_notification_origins(notification_id,source_node_id) VALUES
		(2,'node-a'),(3,'node-a'),(4,'node-a'),(5,'node-a')`)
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
	entry, _, _ := testNodePair(t)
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

func TestDesktopDeliveryIsSourceNodeLocalAndSurvivesRestartMySQL(t *testing.T) {
	first, second, db := testNodePair(t)
	if err := first.saveNotificationSubscription("browser", notificationSubscription{true, []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	firstWork := robotWork(t, first, 1, "first", "success")
	secondWork := robotWork(t, second, 2, "first", "success")
	if _, err := first.notificationSummary(); err != nil {
		t.Fatal(err)
	}
	if _, err := second.notificationSummary(); err != nil {
		t.Fatal(err)
	}
	var firstID, secondID int64
	if err := db.QueryRow(`SELECT id FROM workspace_notifications WHERE kind='detection' AND source_id=?`, firstWork).Scan(&firstID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT id FROM workspace_notifications WHERE kind='detection' AND source_id=?`, secondWork).Scan(&secondID); err != nil {
		t.Fatal(err)
	}
	const subscriber = "00000000-0000-4000-8000-000000000001"
	const otherSubscriber = "00000000-0000-4000-8000-000000000002"
	type deliveryResult struct {
		node string
		page desktopPage
		err  error
	}
	start := make(chan struct{})
	results := make(chan deliveryResult, 2)
	for _, entry := range []*store{first, second} {
		entry := entry
		go func() {
			<-start
			page, err := entry.desktopDelivery(0, subscriber, 0)
			results <- deliveryResult{entry.nodeID, page, err}
		}()
	}
	close(start)
	pages := map[string]desktopPage{}
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		pages[result.node] = result.page
	}
	firstPage, secondPage := pages[first.nodeID], pages[second.nodeID]
	if len(firstPage.Items) != 1 || firstPage.Items[0].ID != firstID || len(secondPage.Items) != 1 || secondPage.Items[0].ID != secondID {
		t.Fatalf("concurrent same-authorization delivery crossed source nodes: first=%+v second=%+v", firstPage, secondPage)
	}
	if firstPage.Cursor != secondID || secondPage.Cursor != secondID {
		t.Fatalf("source-local cursors did not scan shared history: first=%d second=%d", firstPage.Cursor, secondPage.Cursor)
	}
	if page, err := first.desktopDelivery(0, otherSubscriber, 0); err != nil || len(page.Items) != 1 || page.Items[0].ID != firstID {
		t.Fatalf("independent authorization did not receive source-node event: %+v, %v", page, err)
	}
	// The second notification has not been polled by the first node yet.
	pending := robotWork(t, first, 3, "first", "success")
	first.close()
	restarted, err := startTestStoreOnNode(t, db, first.target, bytes.Repeat([]byte{73}, 32), first.nodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.close)
	if page, err := restarted.desktopDelivery(0, subscriber, 0); err != nil || len(page.Items) != 1 || page.Items[0].ID != secondID+1 {
		t.Fatalf("restart lost pending reminder for work %d or replayed history: %+v %v", pending, page, err)
	}
	if page, err := restarted.desktopDelivery(0, subscriber, 0); err != nil || len(page.Items) != 0 {
		t.Fatalf("same-node restart replayed committed desktop delivery: %+v, %v", page, err)
	}
	if err := restarted.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM workspace_notification_origins WHERE notification_id IN (?,?)`, firstID, secondID+1)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const unknownSubscriber = "00000000-0000-4000-8000-000000000003"
	if page, err := restarted.desktopDelivery(0, unknownSubscriber, 0); err != nil || len(page.Items) != 0 {
		t.Fatalf("unknown-source notification was delivered: %+v, %v", page, err)
	}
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
	s, err := startTestStoreOnNode(t, pool, cfg.Target, key, "desktop-test-node")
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
			get(desktop+cursor+"&source_node="+s.nodeID, &page)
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
	first, second, db := testNodePair(t)
	if err := first.saveNotificationSubscription("browser", notificationSubscription{true, []string{"first"}}); err != nil {
		t.Fatal(err)
	}
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	a, b := newHandler(first, false), newHandler(second, false)
	poll := func(h *benchmarkHandler, query string, cursor int64, ids ...int64) desktopPage {
		t.Helper()
		session := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
		req := httptest.NewRequest(http.MethodGet, "/api/notifications/browser"+query, nil)
		resp := callWeb(h, req, session)
		var page desktopPage
		if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &page) != nil || page.Cursor != cursor || len(page.Items) != len(ids) {
			t.Fatalf("HTTP %d, cursor=%d items=%d; want cursor=%d items=%d", resp.Code, page.Cursor, len(page.Items), cursor, len(ids))
		}
		if page.SourceNode != h.workspace.nodeID {
			t.Fatal("wrong desktop source")
		}
		if query == "" && !page.Independent {
			t.Fatal("desktop bootstrap must advertise per-binding delivery")
		}
		for i, id := range ids {
			if page.Items[i].ID != id {
				t.Fatalf("item %d: got %d, want %d", i, page.Items[i].ID, id)
			}
		}
		return page
	}
	robotWork(t, first, 1, "first", "success")
	poll(a, "?after=0", 1, 1) // Shared claim committed; the extension never received the response.
	poll(b, "", 1)            // Upgrade captures the shared boundary, not the other node's cached watermark.
	const upgraded = "&subscriber=00000000-0000-4000-8000-000000000001"
	poll(b, "?after=0"+upgraded+"&legacy_through=1", 1)
	poll(a, "?after=0"+upgraded, 1, 1) // The event remains deliverable only from its source node.
	poll(b, "?after=0&subscriber=00000000-0000-4000-8000-000000000002", 1)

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
	for _, source := range []string{"", second.nodeID} {
		if !poll(a, "?after=1"+upgraded+"&source_node="+source, 3).Independent {
			t.Fatal("unexpected source must initialize without consuming")
		}
		requireUpgradeCount(t, db, 1, "SELECT COUNT(*) FROM desktop_notification_node_cursors WHERE source_node_id=? AND subscriber=? AND through_id=1", first.nodeID, "00000000-0000-4000-8000-000000000001")
	}
	matched := "?after=1" + upgraded + "&source_node=" + first.nodeID
	if poll(a, matched, 3, 2, 3).Independent {
		t.Fatal("matching source unexpectedly bootstrapped")
	}
	poll(a, matched, 3)
}
