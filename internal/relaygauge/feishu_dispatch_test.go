package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const robotSubscription = `{"channel":"feishu","enabled":true,"events":["first","expired","count","recovery","auto_failed","quality_paused","recovery_exhausted"]}`
const subscriptionsPath = "/api/notifications/subscriptions"

func TestFeishuSubscriptionEvents(t *testing.T) {
	data, err := os.ReadFile("../../testdata/pelican-events.json")
	if err != nil {
		t.Fatal(err)
	}
	var events struct {
		Triggers   map[string]string
		Exceptions []string
	}
	if err := json.Unmarshal(data, &events); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(feishuReasons, events.Triggers) {
		t.Error("Feishu trigger labels differ from the shared list")
	}
	for _, event := range events.Exceptions {
		events.Triggers[event] = ""
	}
	if len(events.Triggers) != len(defaultNotificationEvents)+2 {
		t.Fatal("unexpected number of subscription events")
	}
	for _, event := range append(defaultNotificationEvents, "manual", "manual_failed") {
		if _, ok := events.Triggers[event]; !ok {
			t.Errorf("missing subscription event %q", event)
		}
	}
}

func robotWork(t *testing.T, entry *store, group int, trigger, outcome string) int64 {
	t.Helper()
	var runID int64
	err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		status := outcome
		if status == "timeout" {
			status = "error"
		}
		created, err := tx.ExecContext(ctx, `INSERT INTO runs(station_id,station_name,base_url,model,created_at,status,html)
			VALUES(1,'测试站','https://fixture-only.example.test','gpt-test','2026-12-25T09:00:00Z',?,?)`, status, stubPreview)
		if err != nil {
			return err
		}
		runID, err = created.LastInsertId()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO run_groups(run_id,group_id,group_name) VALUES(?,?,?)`, runID, group, fmt.Sprintf("分组%d", group)); err != nil {
			return err
		}
		if trigger != "manual" {
			if err := setNotificationTrigger(ctx, tx, runID, trigger); err != nil {
				return err
			}
		}
		completed := time.Date(2026, 12, 25, 9, 1, 0, 0, time.UTC)
		notice, err := tx.ExecContext(ctx, `INSERT INTO workspace_notifications(kind,source_id,outcome,created_at)
			VALUES('detection',?,?,FROM_UNIXTIME(?))`, runID, outcome, completed.Unix())
		return recordNotification(ctx, tx, notice, err)
	})
	if err != nil {
		t.Fatal(err)
	}
	return runID
}

func nextRobotText(t *testing.T, received <-chan string) string {
	t.Helper()
	select {
	case text := <-received:
		return text
	case <-time.After(5 * time.Second):
		t.Fatal("missing background robot message")
		return ""
	}
}

func TestFeishuPendingAtDeliveryMySQL(t *testing.T) {
	messages := make(chan string, 8)
	resume := make(chan struct{})
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		messages <- robotText(t, req, true)
		select {
		case <-resume:
		case <-req.Context().Done():
			t.Error("blocked notification")
		}
		io.WriteString(w, `{"code":0}`)
	})
	first, second, _ := testNodePair(t)
	admin := robotAdmin(t, first)
	admin(robotPath, robotConfig, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	robotWork(t, first, 4, "first", "success")
	nextRobotText(t, messages)
	reviewed := robotWork(t, first, 1, "first", "success")
	if err := first.transaction(func(ctx context.Context, tx *sql.Tx) error { return notifyReviewReminder(ctx, tx, reviewed) }); err != nil {
		t.Fatal(err)
	}
	robotWork(t, first, 2, "first", "success")
	if err := second.saveDetectionJudgment(reviewed, "pass"); err != nil {
		t.Fatal(err)
	}
	robotWork(t, second, 2, "manual", "success")
	robotWork(t, first, 3, "first", "success")
	close(resume)
	if !strings.Contains(nextRobotText(t, messages), "分组3") {
		t.Fatal("sent stale or reviewed work")
	}
}

func TestFeishuSharedDeliveryMySQL(t *testing.T) {
	received := make(chan string, 16)
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		received <- robotText(t, req, true)
		io.WriteString(w, `{"code":0}`)
	})
	first, second, _ := testNodePair(t)
	admin, other := robotAdmin(t, first), robotAdmin(t, second)
	admin(robotPath, robotConfig, 200)
	robotWork(t, first, 1, "expired", "success")
	other(subscriptionsPath, `{"channel":"browser","enabled":true,"events":["manual"]}`, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	robotWork(t, second, 2, "manual", "success")
	work := robotWork(t, first, 3, "first", "success")
	const expected = "站点：测试站\n分组：分组3\n模型：gpt-test\n触发原因：首次使用\n生成时间：2026-12-25T09:01:00Z\n评审：https://workspace.example.test/#notification="
	if nextRobotText(t, received) != expected+"3" {
		t.Fatal("expected only subscribed pending work, summary fields and login-protected link")
	}
	for _, node := range []*store{first, second} {
		if err := node.transaction(func(ctx context.Context, tx *sql.Tx) error {
			return notifyReviewReminder(ctx, tx, work)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if nextRobotText(t, received) != expected+"4" {
		t.Fatal("expected one second round linked to the reminder")
	}
	if err := second.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	for _, node := range []*store{first, second} {
		if err := node.transaction(func(ctx context.Context, tx *sql.Tx) error {
			return notifyQualityPaused(ctx, tx, work)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(nextRobotText(t, received), "质量暂停") {
		t.Fatal("missing merged pause")
	}
	if err := first.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return notifyRecoveryExhausted(ctx, tx, work)
	}); err != nil {
		t.Fatal(err)
	}
	last := nextRobotText(t, received)
	if !strings.Contains(last, "恢复额度耗尽") || !strings.Contains(last, "不过关") || !strings.Contains(last, "处理：https://workspace.example.test/#notification=") {
		t.Fatal("exhaustion must include final result and action link")
	}
	// Use another subscribed event as an ordered barrier behind the prior
	// deliveries. An extra dispatch would arrive before this marker.
	robotWork(t, first, 4, "first", "success")
	if !strings.Contains(nextRobotText(t, received), "分组4") {
		t.Fatal("duplicate delivery before marker")
	}
	if got := len(reminderFeed(t, second, 0)); got != 7 {
		t.Fatalf("expected seven unique notifications, got %d", got)
	}
}

func TestFeishuFailureAndRestartMySQL(t *testing.T) {
	received := make(chan string, 8)
	resume := make(chan struct{})
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		text := robotText(t, req, true)
		received <- text
		select {
		case <-resume:
		case <-req.Context().Done():
			t.Error("review or detection blocked by notification delivery")
		}
		if strings.Contains(text, "分组7") {
			io.WriteString(w, `{"code":0}`)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"msg":"fixture-signature"}`)
	})
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func() *store {
		t.Helper()
		entry, err := startTestStoreOnNode(t, db, target, key, "feishu-node")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(entry.close)
		return entry
	}
	entry := open()
	admin := robotAdmin(t, entry)
	waitForResult := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			if strings.Contains(admin(robotPath, "", 200).LastResult, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("push result %q not recorded", want)
			}
		}
	}
	admin(robotPath, robotConfig, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	robotWork(t, entry, 1, "first", "timeout")
	if !strings.Contains(nextRobotText(t, received), "自动任务最终生成超时") {
		t.Fatal("automatic timeout was not reported")
	}
	work := robotWork(t, entry, 2, "count", "success")
	if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return notifyReviewReminder(ctx, tx, work)
	}); err != nil {
		t.Fatal(err)
	}
	if err := entry.saveDetectionJudgment(work, "pass"); err != nil {
		t.Fatal(err)
	}
	robotWork(t, entry, 3, "expired", "success")
	robotWork(t, entry, 3, "manual", "success")
	close(resume)
	waitForResult("503")
	entry.close()
	// Commit an eligible notification before the dispatcher is attached.
	// Closing the node now leaves a real unsent event, unlike filtered work.
	offline := open()
	robotWork(t, offline, 8, "first", "success")
	offline.close()
	restarted := open()
	admin = robotAdmin(t, restarted)
	if !strings.Contains(admin(robotPath, "", 200).LastResult, "503") {
		t.Fatal("lost failure result on restart")
	}
	robotWork(t, restarted, 4, "recovery", "success")
	if !strings.Contains(nextRobotText(t, received), "触发原因：恢复检测") {
		t.Fatal("restart replayed failure, reviewed or superseded work")
	}
	admin(subscriptionsPath, `{"channel":"feishu","enabled":false,"events":["manual"]}`, 200)
	robotWork(t, restarted, 5, "manual", "success")
	admin(subscriptionsPath, `{"channel":"feishu","enabled":true,"events":["manual"]}`, 200)
	robotWork(t, restarted, 6, "first", "success")
	robotWork(t, restarted, 7, "manual", "success")
	if !strings.Contains(nextRobotText(t, received), "分组7") {
		t.Fatal("re-enabling replayed history or ignored the new subscription")
	}
	waitForResult("发送成功")
}

func TestFeishuSourceOnlyMySQL(t *testing.T) {
	received := make(chan string, 8)
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		received <- robotText(t, req, true)
		io.WriteString(w, `{"code":0}`)
	})
	first, peer, _ := testNodePair(t)
	admin := robotAdmin(t, first)
	admin(robotPath, robotConfig, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	// The peer hasn't adopted this subscription. Its history is shared,
	// but the next local notification must not pick up the peer's work.
	robotWork(t, peer, 1, "first", "success")
	work := robotWork(t, first, 2, "first", "success")
	if !strings.Contains(nextRobotText(t, received), "分组2") {
		t.Fatal("another node took over delivery")
	}
	if len(reminderFeed(t, peer, 0)) != 2 {
		t.Fatal("shared history lost")
	}
	if err := peer.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	robotAdmin(t, peer)
	if err := peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return notifyReviewReminder(ctx, tx, work)
	}); err != nil {
		t.Fatal(err)
	}
	robotWork(t, peer, 3, "first", "success")
	if !strings.Contains(nextRobotText(t, received), "分组3") {
		t.Fatal("peer sent a reminder owned by the detection node")
	}
	if len(reminderFeed(t, first, 0)) != 4 {
		t.Fatal("expected one shared reminder and three works")
	}
}

func TestFeishuDisabledTrafficMySQL(t *testing.T) {
	mockRobot(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected delivery") })
	entry, meter := meteredRequestStore(t, newTestDatabase(t))
	admin := robotAdmin(t, entry)
	admin(robotPath, robotConfig, 200)
	meter.Drain()
	robotWork(t, entry, 1, "first", "success")
	// BEGIN, five fixture inserts including the source and COMMIT. No cursor, settings or payload read.
	if got := meter.Drain().Total; got.SQL != 7 || got.Affected != 5 {
		t.Fatalf("disabled notification traffic: %+v", got)
	}
	err := entry.commitConfig(t.Context(), func(_ context.Context, tx *sql.Tx, _ *nodeConfig) error { return tx.Rollback() })
	if err != errConfigPending {
		t.Fatal("expected uncertain config")
	}
	meter.Drain()
	admin(robotPath+"/test", `{}`, http.StatusServiceUnavailable)
	if got := meter.Drain().Total; got.SQL != 0 || got.Sent != 0 || got.Received != 0 {
		t.Fatalf("pending config caused a database fallback: %+v", got)
	}
}

func TestReviewReminderRelayMySQL(t *testing.T) {
	received := make(chan string, 4)
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.String() == robotURL:
			received <- robotText(t, r, true)
			io.WriteString(w, `{"code":0}`)
		case r.URL.Host == "reminder.fixture.example":
			writeGenerationStream(w, stubPreview)
		default:
			t.Error("unexpected outbound request")
		}
	})
	s, db := openRelayTestStore(t)
	const model = "gpt-5.5"
	group := saveCodexFixtureGroup(t, s, "reminder", model)
	saveCodexRoutePassingWork(t, s, db, group, model)
	if err := s.saveCodexModelRoute(model, group); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.currentConfig()
	if err != nil {
		t.Fatal(err)
	}
	admin := robotAdmin(t, s)
	admin(robotPath, robotConfig, 200)
	admin(subscriptionsPath, `{"channel":"feishu","enabled":true,"events":["manual"]}`, 200)
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	at := time.Now().UTC().Truncate(time.Second).Add(-30 * time.Second)
	setReminderClock(t, s, at)
	body := fmt.Sprintf(`{"station_id":%d,"group_id":%d,"model":%q}`, c.groups[group].stationID, group, model)
	if result := callWeb(h, newWebJSON("/api/detection/runs", body), cookie); result.Code != http.StatusAccepted {
		t.Fatalf("generation HTTP %d", result.Code)
	}
	first := nextRobotText(t, received)
	h.responses.SetTransportOverride(relayTestTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`)), Request: r}, nil
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5.5","input":[]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Originator", "codex-tui")
	req.Header.Set("User-Agent", "codex-tui/1.0")
	if result := callWeb(h, req, nil); result.Code != http.StatusOK {
		t.Fatalf("relay HTTP %d", result.Code)
	}
	// Advance to just before the revised deadline. The real timer must fire
	// without any subsequent request, manual tick or database poll.
	start := time.Now()
	s.reviews.mu.Lock()
	s.reviews.now = func() time.Time { return at.Add(time.Minute - 100*time.Millisecond + time.Since(start)) }
	s.reviews.mu.Unlock()
	saveReminder(t, s, `{"enabled":true,"interval_minutes":1}`, http.StatusOK)
	second := nextRobotText(t, received)
	result := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/notifications?view=all&after=0", nil), cookie)
	var page notificationPage
	if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &page) != nil || len(page.Items) != 2 {
		t.Fatal("expected both rounds in workbench history")
	}
	for _, item := range page.Items {
		if item.Run.ID != page.Items[0].Run.ID || !item.Pending || item.Event != "manual" || item.Round < 1 || item.Round > 2 ||
			!strings.HasSuffix([]string{first, second}[item.Round-1], item.Link) {
			t.Fatal("workbench and robot rounds differ")
		}
	}
}

func TestFeishuQueuedBeforeDisableMySQL(t *testing.T) {
	messages := make(chan string, 4)
	resume := make(chan struct{})
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		messages <- robotText(t, req, true)
		select {
		case <-resume:
		case <-req.Context().Done():
			return
		}
		io.WriteString(w, `{"code":0}`)
	})
	entry, _ := openRelayTestStore(t)
	admin := robotAdmin(t, entry)
	admin(robotPath, robotConfig, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	robotWork(t, entry, 1, "first", "success")
	nextRobotText(t, messages)
	robotWork(t, entry, 2, "first", "success")
	admin(subscriptionsPath, `{"channel":"feishu","enabled":false,"events":["first"]}`, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	robotWork(t, entry, 3, "first", "success")
	close(resume)
	if !strings.Contains(nextRobotText(t, messages), "分组3") {
		t.Fatal("re-enabling replayed a queued notification")
	}
}
