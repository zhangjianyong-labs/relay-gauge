package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Collect only IDs created by this transaction. A rollback, duplicate or
// unknown COMMIT cannot be turned into delivery by another node or restart.
type notificationBatchKey struct{}

func (s *store) notifyingTransaction(ctx context.Context, conn *sql.Conn, action func(context.Context, *sql.Tx) error) error {
	batch := notificationBatch{nodeID: s.nodeID}
	if err := inTransaction(context.WithValue(ctx, notificationBatchKey{}, &batch), conn, action); err != nil {
		return err
	}
	s.workbench.publishNotifications(batch)
	for _, id := range batch.ids {
		s.notificationCommitted(id)
	}
	return nil
}

func recordNotification(ctx context.Context, tx *sql.Tx, result sql.Result, err error) error {
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	return recordLocalNotification(ctx, tx, id)
}

func rememberNotificationID(ctx context.Context, id int64) {
	if batch, ok := ctx.Value(notificationBatchKey{}).(*notificationBatch); ok && id > 0 {
		batch.ids = append(batch.ids, id)
	}
}

type feishuEvent struct {
	id, revision int64
	version      [32]byte
	subscription notificationSubscription
}

type feishuDispatch struct {
	disabledAt atomic.Int64 // Last local configuration revision that stopped delivery.
	once       sync.Once
	mu         sync.Mutex
	pending    []feishuEvent
	wake       chan struct{}
}

// No SQL or network waits on the committing connection.
func (s *store) notificationCommitted(id int64) {
	c, err := s.currentConfig()
	if err != nil || c.feishu.Webhook == "" {
		return
	}
	sub := c.notifications["feishu"]
	if !sub.Enabled || len(sub.Events) == 0 {
		return
	}
	q := &s.feishu
	q.mu.Lock()
	q.pending = append(q.pending, feishuEvent{id: id, revision: c.revision, version: credentialVersion(c.feishu.sealed), subscription: sub})
	q.mu.Unlock()
	signalBackground(q.wake)
}

func (h *benchmarkHandler) dispatchFeishu() {
	s := h.workspace
	q := &s.feishu
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-q.wake:
		}
		q.mu.Lock()
		events := q.pending
		q.pending = nil
		q.mu.Unlock()
		for _, event := range events {
			if s.ctx.Err() != nil {
				return
			}
			if err := h.deliverFeishu(event); err != nil {
				slog.Warn("notification.feishu_failed", "event", "notification.feishu_failed", "notification_id", event.id)
			}
		}
	}
}

func (event feishuEvent) current(s *store, c *nodeConfig) bool {
	return event.revision >= s.feishu.disabledAt.Load() && c.notifications["feishu"].Enabled &&
		credentialVersion(c.feishu.sealed) == event.version
}

func (h *benchmarkHandler) deliverFeishu(event feishuEvent) error {
	s := h.workspace
	// Read only this event, including the original completion time. Recheck
	// pending status here, after any earlier network waits, not at enqueue.
	item := notification{ID: event.id}
	var trigger string
	var automatic bool
	var reasons []byte
	err := s.withConnection(func(ctx context.Context, conn *sql.Conn) error {
		c, err := s.currentConfig()
		if err != nil {
			return err
		}
		if !event.current(s, c) {
			return sql.ErrNoRows
		}
		return conn.QueryRowContext(ctx, `SELECT n.kind,n.outcome,n.source_id,
            CAST(UNIX_TIMESTAMP(COALESCE(first_round.created_at,n.created_at))*1000 AS SIGNED),
            COALESCE(f.station_name,r.station_name),COALESCE(f.group_name,g.group_name),COALESCE(f.model,r.model),
            COALESCE(details.automatic,0),COALESCE(tr.reason,''),merged.reasons
            FROM workspace_notifications n
            JOIN workspace_notification_origins o ON o.notification_id=n.id AND o.source_node_id <=> NULLIF(?,'')
            LEFT JOIN workspace_notifications first_round ON n.kind='review_reminder' AND first_round.kind='detection' AND first_round.source_id=n.source_id
            LEFT JOIN model_fingerprint_notifications f ON f.notification_id=n.id
            LEFT JOIN runs r ON f.notification_id IS NULL AND r.id=n.source_id
            LEFT JOIN run_groups g ON g.run_id=r.id
            LEFT JOIN run_detection d ON d.run_id=r.id
            LEFT JOIN run_request_details details ON details.run_id=r.id
            LEFT JOIN notification_triggers tr ON tr.run_id=r.id
            LEFT JOIN notification_trigger_sets merged ON merged.run_id=r.id
            WHERE n.id=? AND (f.notification_id IS NOT NULL OR g.run_id IS NOT NULL)
            AND (n.outcome<>'success' OR (`+latestPendingRun+`))`, s.nodeID, event.id).Scan(
			&item.Kind, &item.Result, &item.Run.ID, &item.Created, &item.Run.StationName, &item.Run.GroupName, &item.Run.Model, &automatic, &trigger, &reasons)
	})
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if reasons != nil {
		if err := json.Unmarshal(reasons, &item.Run.PelicanReasons); err != nil {
			return err
		}
	}
	item.Pending = item.Result == "success"
	item.classify(automatic, trigger)
	item.Event = event.subscription.deliveryEvent(item)
	if item.Event == "" {
		return nil
	}
	return h.sendFeishu(s.ctx, &event, item)
}

var feishuReasons = map[string]string{
	"first": "首次使用", "expired": "检测过期", "count": "请求量达标", "recovery": "恢复检测", "manual": "手动检测",
}

func (robot feishuRobot) text(item notification, completed int64) string {
	run := item.Run
	summary := "站点：" + robot.field(run.StationName) + "\n分组：" + robot.field(run.GroupName) + "\n模型：" + robot.field(run.Model)
	link := robot.Origin + item.Link
	if title := fingerprintNotificationTitles[item.Event]; title != "" {
		if item.Event != "fingerprint_budget" {
			title += "\n" + summary
		}
		return title + "\n避让与恢复：" + link
	}
	if item.Result == "success" {
		generated := time.UnixMilli(completed).UTC().Format(time.RFC3339)
		return summary + "\n触发原因：" + feishuReasons[item.Event] + "\n生成时间：" + generated + "\n评审：" + link
	}
	result := map[string]string{"timeout": "生成超时", "error": "生成失败", "fail": "人工判定不过关"}[item.Result]
	switch item.Event {
	case "quality_paused":
		result = "因质量暂停转发：无可用渠道"
	case "recovery_exhausted":
		result = "恢复额度耗尽，最后结果：" + result
	case "auto_failed":
		result = "自动任务最终" + result
	case "manual_failed":
		result = "手动检测" + result
	}
	return summary + "\n" + result + "\n处理：" + link
}

func (robot feishuRobot) field(value string) string {
	if strings.ContainsAny(value, "<>\r\n") || strings.Contains(value, "://") ||
		strings.Contains(value, robot.Webhook[strings.LastIndexByte(robot.Webhook, '/')+1:]) ||
		robot.Secret != "" && strings.Contains(value, robot.Secret) {
		return "已隐藏"
	}
	return value
}
