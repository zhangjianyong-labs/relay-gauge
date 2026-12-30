package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/openai"
	"relaygauge/internal/responses"
)

const reminderEndpoint = "/api/notifications/reminder"

func saveReminder(t *testing.T, entry *store, body string, want int) {
	t.Helper()
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	response := callWeb(handler, newWebJSON(reminderEndpoint, body), session)
	if response.Code != want {
		t.Fatalf("reminder settings save: HTTP %d, want %d", response.Code, want)
	}
}

func TestReviewReminderSettingsMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	handler := newHandler(second, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	check := func(enabled bool, minutes int) {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, reminderEndpoint, nil), session)
		var result struct {
			Enabled  bool `json:"enabled"`
			Interval int  `json:"interval_minutes"`
		}
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Enabled != enabled || result.Interval != minutes {
			t.Fatalf("expected enabled=%v, interval=%d; got HTTP %d, %+v", enabled, minutes, response.Code, result)
		}
	}
	check(true, 15)
	saveReminder(t, first, `{"enabled":true,"interval_minutes":1440}`, http.StatusOK)
	for _, invalid := range []string{
		`{"enabled":true,"interval_minutes":0}`, `{"enabled":false,"interval_minutes":1441}`,
		`{"enabled":true,"interval_minutes":1.5}`, `{"enabled":true,"interval_minutes":"15"}`,
		`{"enabled":null,"interval_minutes":1}`, `{"interval_minutes":1}`, `{"enabled":true}`,
	} {
		saveReminder(t, first, invalid, http.StatusBadRequest)
	}
	check(true, 15)
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(true, 1440)
	saveReminder(t, first, `{"enabled":false,"interval_minutes":1}`, http.StatusOK)
	if err := second.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(false, 1)
}

func setReminderClock(t *testing.T, entry *store, at time.Time) {
	t.Helper()
	if err := entry.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "SET timestamp = ?", at.Unix())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	entry.reviews.mu.Lock()
	entry.reviews.now = func() time.Time { return at }
	entry.reviews.mu.Unlock()
}

func reminderWork(t *testing.T, entry *store, at time.Time, target detectionTarget, event string) int64 {
	t.Helper()
	setReminderClock(t, entry, at)
	var runID int64
	err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO runs(station_id,station_name,base_url,model,created_at,status)
			VALUES (?,'站点','https://example.test',?,?,'running')`, target.StationID, target.Model, at.Format(time.RFC3339))
		if err != nil {
			return err
		}
		runID, err = result.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_groups(run_id,group_id,group_name) VALUES (?,?,'分组')`, runID, target.GroupID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_owners(run_id,instance_id) VALUES (?,?)`, runID, entry.instanceID); err != nil {
			return err
		}
		if event != "manual" {
			return setNotificationTrigger(ctx, tx, runID, event)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := entry.writeTaskRun(runTask{id: runID, stationID: target.StationID, groupID: target.GroupID, model: target.Model}, "success", stubPreview, nil, openai.Metrics{}); err != nil {
		t.Fatal(err)
	}
	return runID
}

func reminderUse(t *testing.T, entry *store, at time.Time, target detectionTarget, id string) {
	t.Helper()
	err := entry.recordCodexRequest(responses.RequestRecord{ID: id, CodexCLI: true, Status: "success",
		StationID: target.StationID, GroupID: target.GroupID, Model: target.Model,
		StartedAt: at.Add(-time.Second), FinishedAt: at})
	if err != nil {
		t.Fatal(err)
	}
}

func reminderFeed(t *testing.T, entry *store, after int64) []notification {
	t.Helper()
	page, err := entry.notificationFeed(0, after, "all")
	if err != nil {
		t.Fatal(err)
	}
	return page.Items
}

func TestReviewReminderAfterReadMySQL(t *testing.T) {
	first, second, _ := testNodePair(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	runID := reminderWork(t, first, at, target, "first")
	initial := reminderFeed(t, second, 0)
	if len(initial) != 1 || initial[0].Created != at.UnixMilli() || initial[0].Round != 1 || initial[0].Event != "first" {
		t.Fatal("09:01 should produce an immediate reminder")
	}
	if err := second.markNotificationsRead(initial[0].ID, false); err != nil {
		t.Fatal(err)
	}
	reminderUse(t, first, at.Add(14*time.Minute), target, "still-active")
	due := at.Add(15 * time.Minute)
	if err := first.processReviewReminders(due.Add(-time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if len(reminderFeed(t, first, initial[0].ID)) != 0 {
		t.Fatal("early reminder")
	}
	setReminderClock(t, first, due)
	errs := make(chan error, 2)
	go func() { errs <- first.processReviewReminders(due) }()
	go func() { errs <- first.processReviewReminders(due) }()
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	items := reminderFeed(t, second, initial[0].ID)
	if len(items) != 1 || items[0].Created != due.UnixMilli() || items[0].Run.ID != runID || items[0].Round != 2 || items[0].Event != "first" || !items[0].Pending || items[0].Read {
		t.Fatal("09:16 should produce a single unread reminder on both entries")
	}
	if err := second.processReviewReminders(due.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if len(reminderFeed(t, first, items[0].ID)) != 0 {
		t.Fatal("unexpected third reminder")
	}
}

func TestDetectionNotificationSourceAndReminderInheritanceMySQL(t *testing.T) {
	first, second, db := testNodePair(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	runID := reminderWork(t, first, at, target, "first")
	var detectionNode sql.NullString
	if err := db.QueryRow(`SELECT source_node_id FROM workspace_notification_origins o
		JOIN workspace_notifications n ON n.id=o.notification_id
		WHERE n.kind='detection' AND n.source_id=?`, runID).Scan(&detectionNode); err != nil {
		t.Fatal(err)
	}
	if !detectionNode.Valid || detectionNode.String != first.nodeID {
		t.Fatalf("detection origin = %q (valid %v), want source node", detectionNode.String, detectionNode.Valid)
	}
	if err := second.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return notifyReviewReminder(ctx, tx, runID)
	}); err != nil {
		t.Fatal(err)
	}
	var reminderNode sql.NullString
	if err := db.QueryRow(`SELECT o.source_node_id FROM workspace_notification_origins o
		JOIN workspace_notifications n ON n.id=o.notification_id
		WHERE n.kind='review_reminder' AND n.source_id=?`, runID).Scan(&reminderNode); err != nil {
		t.Fatal(err)
	}
	if !reminderNode.Valid || reminderNode.String != first.nodeID {
		t.Fatalf("reminder origin = %q (valid %v), want detection source node", reminderNode.String, reminderNode.Valid)
	}
}

func TestReviewReminderOriginFailureRollsBackAndRetriesMySQL(t *testing.T) {
	first, second, db := testNodePair(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	runID := reminderWork(t, first, at, target, "first")
	admin := rankingTestAdmin(t, db)
	if _, err := admin.Exec(`CREATE TRIGGER reject_reminder_origin BEFORE INSERT ON workspace_notification_origins
		FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic reminder origin failure'`); err != nil {
		t.Fatal(err)
	}
	triggerInstalled := true
	dropTrigger := func() {
		t.Helper()
		if !triggerInstalled {
			return
		}
		if _, err := admin.Exec(`DROP TRIGGER reject_reminder_origin`); err != nil {
			t.Fatal(err)
		}
		triggerInstalled = false
	}
	t.Cleanup(func() {
		dropTrigger()
		_ = admin.Close()
	})
	createReminder := func() error {
		return second.transaction(func(ctx context.Context, tx *sql.Tx) error {
			return notifyReviewReminder(ctx, tx, runID)
		})
	}
	if err := createReminder(); err == nil {
		t.Fatal("expected reminder origin failure")
	}
	assertCounts := func(wantReminders, wantOrigins int) {
		t.Helper()
		var reminders, origins int
		if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_notifications WHERE kind='review_reminder' AND source_id=?`, runID).Scan(&reminders); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_notification_origins o
			JOIN workspace_notifications n ON n.id=o.notification_id
			WHERE n.kind='review_reminder' AND n.source_id=?`, runID).Scan(&origins); err != nil {
			t.Fatal(err)
		}
		if reminders != wantReminders || origins != wantOrigins {
			t.Fatalf("reminder transaction left %d reminders and %d origins, want %d and %d", reminders, origins, wantReminders, wantOrigins)
		}
	}
	assertCounts(0, 0)
	dropTrigger()
	if err := createReminder(); err != nil {
		t.Fatal(err)
	}
	if err := createReminder(); err != nil {
		t.Fatal(err)
	}
	assertCounts(1, 1)
	var sourceNode string
	if err := db.QueryRow(`SELECT o.source_node_id FROM workspace_notification_origins o
		JOIN workspace_notifications n ON n.id=o.notification_id
		WHERE n.kind='review_reminder' AND n.source_id=?`, runID).Scan(&sourceNode); err != nil {
		t.Fatal(err)
	}
	if sourceNode != first.nodeID {
		t.Fatalf("retried reminder origin = %q, want detection node", sourceNode)
	}
}

func TestConcurrentCrossNodeReviewReminderKeepsDetectionOriginMySQL(t *testing.T) {
	first, second, db := testNodePair(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	runID := reminderWork(t, first, at, detectionTarget{11, 22, "gpt-5"}, "first")
	start := make(chan struct{})
	results := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for _, entry := range []*store{first, second} {
		entry := entry
		go func() {
			ready.Done()
			<-start
			results <- entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
				return notifyReviewReminder(ctx, tx, runID)
			})
		}()
	}
	ready.Wait()
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	var reminders, origins int
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_notifications WHERE kind='review_reminder' AND source_id=?`, runID).Scan(&reminders); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_notification_origins o
		JOIN workspace_notifications n ON n.id=o.notification_id
		WHERE n.kind='review_reminder' AND n.source_id=?`, runID).Scan(&origins); err != nil {
		t.Fatal(err)
	}
	var sourceNode string
	if err := db.QueryRow(`SELECT o.source_node_id FROM workspace_notification_origins o
		JOIN workspace_notifications n ON n.id=o.notification_id
		WHERE n.kind='review_reminder' AND n.source_id=?`, runID).Scan(&sourceNode); err != nil {
		t.Fatal(err)
	}
	if reminders != 1 || origins != 1 || sourceNode != first.nodeID {
		t.Fatalf("concurrent reminder state: reminders=%d origins=%d source=%q; want one reminder and origin from detection node", reminders, origins, sourceNode)
	}
}

func TestLegacyDetectionNotificationOriginRemainsUnknownMySQL(t *testing.T) {
	entry, db := openRelayTestStore(t)
	work := reminderWork(t, entry, time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC), detectionTarget{11, 22, "gpt-5"}, "first")
	// A pre-upgrade event has no origin row. Its reminder must remain unknown
	// instead of inheriting the node that happens to write it later.
	var detectionID int64
	if err := db.QueryRow(`SELECT id FROM workspace_notifications WHERE kind='detection' AND source_id=?`, work).Scan(&detectionID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`DELETE FROM workspace_notification_origins WHERE notification_id=?`, detectionID); err != nil {
		t.Fatal(err)
	}
	if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return notifyReviewReminder(ctx, tx, work)
	}); err != nil {
		t.Fatal(err)
	}
	var reminderNode sql.NullString
	if err := db.QueryRow(`SELECT o.source_node_id FROM workspace_notification_origins o
		JOIN workspace_notifications n ON n.id=o.notification_id
		WHERE n.kind='review_reminder' AND n.source_id=?`, work).Scan(&reminderNode); err != nil {
		t.Fatal(err)
	}
	if reminderNode.Valid {
		t.Fatalf("legacy reminder origin = %q, want explicitly unknown", reminderNode.String)
	}
}

func TestDetectionOriginFailureRollsBackTerminalTransactionMySQL(t *testing.T) {
	entry, db := openRelayTestStore(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	var runID int64
	if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO runs(station_id,station_name,base_url,model,created_at,status)
			VALUES (?,'站点','https://example.test',?,?,'running')`, target.StationID, target.Model, at.Format(time.RFC3339))
		if err != nil {
			return err
		}
		runID, err = result.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_groups(run_id,group_id,group_name) VALUES (?,?,'分组')`, runID, target.GroupID); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO run_owners(run_id,instance_id) VALUES (?,?)`, runID, entry.instanceID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec(`CREATE TRIGGER reject_notification_origin BEFORE INSERT ON workspace_notification_origins
		FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='synthetic origin failure'`); err != nil {
		t.Fatal(err)
	}
	err := entry.writeTaskRun(runTask{id: runID, stationID: target.StationID, groupID: target.GroupID, model: target.Model},
		"success", stubPreview, nil, openai.Metrics{})
	if err == nil {
		t.Fatal("expected notification origin failure")
	}
	var status string
	var notices int
	if err := db.QueryRow(`SELECT status FROM runs WHERE id=?`, runID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM workspace_notifications WHERE kind='detection' AND source_id=?`, runID).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if status != "running" || notices != 0 {
		t.Fatalf("terminal transaction partially committed: status=%q notifications=%d", status, notices)
	}
}

func TestRecoveredDetectionNotificationKeepsStableNodeOriginMySQL(t *testing.T) {
	entry, _, db := testNodePair(t)
	var runID int64
	err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO runs(station_id,station_name,base_url,model,created_at,status)
			VALUES (11,'站点','https://example.test','gpt-5','2030-01-02T09:01:00Z','running')`)
		if err != nil {
			return err
		}
		runID, err = result.LastInsertId()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO run_owners(run_id,instance_id) VALUES (?,?)`, runID, entry.instanceID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := entry.recoverDetections(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	var nodeID string
	if err := db.QueryRow(`SELECT o.source_node_id FROM workspace_notification_origins o
		JOIN workspace_notifications n ON n.id=o.notification_id
		WHERE n.kind='detection' AND n.source_id=? AND n.outcome='error'`, runID).Scan(&nodeID); err != nil {
		t.Fatal(err)
	}
	if nodeID != entry.nodeID {
		t.Fatalf("recovered detection origin = %q, want source node", nodeID)
	}
}

func TestReviewReminderRescheduleAndDisableMySQL(t *testing.T) {
	database := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	identity := enrollTestDatabase(t, database, key)
	open := func() *store {
		t.Helper()
		entry, err := startTestStore(t, database, identity, key)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
	entry := open()
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	reminderWork(t, entry, at, target, "expired")
	reminderUse(t, entry, at.Add(time.Second), target, "in-use")
	saveReminder(t, entry, `{"enabled":true,"interval_minutes":1}`, http.StatusOK)
	check := func(after time.Duration, count int) {
		t.Helper()
		if err := entry.processReviewReminders(at.Add(after)); err != nil {
			t.Fatal(err)
		}
		if items := reminderFeed(t, entry, 0); len(items) != count {
			t.Fatalf("at +%s got %d notifications, want %d", after, len(items), count)
		}
	}
	check(time.Minute-time.Millisecond, 1)
	check(time.Minute, 2)
	entry.close()
	entry = open()
	check(15*time.Minute, 2)
	reminderWork(t, entry, at.Add(16*time.Minute), target, "recovery")
	reminderUse(t, entry, at.Add(17*time.Minute), target, "active-again")
	saveReminder(t, entry, `{"enabled":true,"interval_minutes":30}`, http.StatusOK)
	check(31*time.Minute, 3)
	saveReminder(t, entry, `{"enabled":false,"interval_minutes":30}`, http.StatusOK)
	check(46*time.Minute, 3)
	reminderWork(t, entry, at.Add(47*time.Minute), target, "manual")
	reminderUse(t, entry, at.Add(48*time.Minute), target, "active-disabled")
	saveReminder(t, entry, `{"enabled":true,"interval_minutes":30}`, http.StatusOK)
	check(80*time.Minute, 4)
	reminderWork(t, entry, at.Add(81*time.Minute), target, "manual")
	reminderUse(t, entry, at.Add(82*time.Minute), target, "before-restart")
	entry.close()
	entry = open()
	check(111*time.Minute, 5)
}

func TestReviewReminderLatestActiveWorkMySQL(t *testing.T) {
	first, peer, _ := testNodePair(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	reminderUse(t, first, at.Add(-time.Second), target, "last-use")
	reminderWork(t, first, at, target, "count")
	for _, request := range []responses.RequestRecord{{ID: "not-cli", Status: "success"}, {ID: "failed", Status: "error", CodexCLI: true}} {
		request.StationID, request.GroupID, request.Model = target.StationID, target.GroupID, target.Model
		request.StartedAt, request.FinishedAt = at, at.Add(time.Minute)
		if err := first.recordCodexRequest(request); err != nil {
			t.Fatal(err)
		}
	}
	for index, other := range []detectionTarget{{12, 22, "gpt-5"}, {11, 23, "gpt-5"}, {11, 22, "GPT-5"}} {
		reminderUse(t, first, at.Add(time.Minute), other, fmt.Sprintf("other-%d", index))
	}
	judged := detectionTarget{11, 24, "gpt-5"}
	reviewed := reminderWork(t, first, at, judged, "recovery")
	reminderUse(t, first, at.Add(time.Minute), judged, "reviewed")
	if err := peer.saveDetectionJudgment(reviewed, "pass"); err != nil {
		t.Fatal(err)
	}
	replaced := detectionTarget{11, 25, "gpt-5"}
	old := reminderWork(t, first, at, replaced, "expired")
	newest := reminderWork(t, first, at.Add(time.Minute), replaced, "manual")
	reminderUse(t, first, at.Add(14*time.Minute), replaced, "replaced")
	if err := first.processReviewReminders(at.Add(15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(reminderFeed(t, peer, 0)) != 4 {
		t.Fatal("inactive, reviewed or superseded works must not receive a second round")
	}
	reminderUse(t, first, at.Add(16*time.Minute), target, "resumed-too-late")
	if err := first.processReviewReminders(at.Add(16 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if items := reminderFeed(t, peer, 0); len(items) != 5 || items[4].Run.ID != newest || items[4].Round != 2 {
		t.Fatal("only the latest work should have a second reminder")
	}
	if err := peer.saveDetectionJudgment(old, "fail"); err != nil {
		t.Fatal(err)
	}
}

func TestReviewReminderSubscriptionsMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	for _, channel := range []string{"browser", "feishu"} {
		sub, err := entry.notificationSubscription(channel)
		if err != nil {
			t.Fatal(err)
		}
		sub.Enabled = true
		if channel == "feishu" {
			sub.Events = []string{"count", "recovery"}
		}
		if err := entry.saveNotificationSubscription(channel, sub); err != nil {
			t.Fatal(err)
		}
	}
	for index, event := range []string{"first", "expired", "count", "recovery", "manual"} {
		target := detectionTarget{11, int64(index + 1), "gpt-5"}
		reminderWork(t, entry, at, target, event)
		reminderUse(t, entry, at.Add(15*time.Minute), target, event)
	}
	if err := entry.processReviewReminders(at.Add(15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	items := reminderFeed(t, entry, 0)
	if len(items) != 10 {
		t.Fatalf("got %d station notifications, want 5 per round", len(items))
	}
	for channel, want := range map[string][]string{
		"browser": {"first:1", "expired:1", "count:1", "recovery:1", "first:2", "expired:2", "count:2", "recovery:2"},
		"feishu":  {"count:1", "recovery:1", "count:2", "recovery:2"},
	} {
		sub, err := entry.notificationSubscription(channel)
		if err != nil {
			t.Fatal(err)
		}
		var received []string
		for _, item := range items {
			if item.Pending && sub.Accepts(item.Event) {
				received = append(received, fmt.Sprintf("%s:%d", item.Event, item.Round))
			}
		}
		if !slices.Equal(received, want) {
			t.Fatalf("%s received %v, want %v", channel, received, want)
		}
	}
}

func TestReviewReminderLocalOnlyMySQL(t *testing.T) {
	db := newTestDatabase(t)
	first, meter := meteredRequestStore(t, db)
	peer, err := startTestStoreOnNode(t, db, first.target, bytes.Repeat([]byte{73}, 32), "peer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.close)
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	target := detectionTarget{11, 22, "gpt-5"}
	reminderWork(t, first, at, target, "manual")
	reminderUse(t, peer, at.Add(time.Minute), target, "peer-success")
	reminderUse(t, first, at, target, "same-time")
	reminderUse(t, first, at.Add(15*time.Minute+time.Millisecond), target, "too-late")
	meter.Drain()
	if err := first.processReviewReminders(at.Add(15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if counts := meter.Drain().Total; counts.SQL != 0 || counts.Received != 0 || counts.Sent != 0 {
		t.Fatalf("inactive reminder generated traffic: %+v", counts)
	}
	if len(reminderFeed(t, peer, 0)) != 1 {
		t.Fatal("peer activity caused a reminder")
	}
}

func TestReviewReminderReimportMySQL(t *testing.T) {
	first, peer, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, first, "reminder", qualityModel, "gpt-5-mini")
	list, err := first.listRelayConnections()
	if err != nil {
		t.Fatal(err)
	}
	c := list[0]
	target := detectionTarget{c.StationID, group, qualityModel}
	at := time.Date(2030, 1, 2, 9, 1, 0, 0, time.UTC)
	old := reminderWork(t, first, at, target, "manual")
	other := detectionTarget{c.StationID, group, "gpt-5-mini"}
	active := reminderWork(t, first, at, other, "manual")
	reminderUse(t, first, at.Add(time.Minute), target, "fixture-use")
	if _, err := db.Exec("UPDATE relay_group_bindings SET remote_hash=NULL,unavailable=1 WHERE group_id=?", group); err != nil {
		t.Fatal(err)
	}
	fresh, err := first.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: c.ID, Revision: c.Revision,
		RemoteID: "reminder", RemoteKeyID: "new-id", Name: "renamed", Model: qualityModel,
		Models: []string{qualityModel, other.Model}, APIKey: "fixture-replacement", Multiplier: 1, StableID: true})
	if err != nil || fresh.ID == group {
		t.Fatalf("reimport: %v", err)
	}
	target.GroupID, other.GroupID = fresh.ID, fresh.ID
	reminderUse(t, first, at.Add(time.Minute), other, "fixture-new-id")
	newer := reminderWork(t, peer, at.Add(2*time.Minute), target, "manual")
	if err := first.processReviewReminders(at.Add(15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	items := reminderFeed(t, peer, 0)
	if len(items) < 3 || items[0].Run.ID != old || items[0].Pending || items[2].Run.ID != newer || !items[2].Pending {
		t.Fatal("reimport left an obsolete work pending")
	}
	if len(items) != 4 || items[3].Round != 2 || items[3].Run.ID != active {
		t.Fatal("only the still-current work with local activity should receive a second reminder")
	}
}
