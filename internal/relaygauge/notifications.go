package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
)

type notificationSummary struct {
	Latest int64 `json:"latest_id"`
	Unread int64 `json:"unread"`
	Judged int64 `json:"judged"`
}

type notification struct {
	sourceNode  string
	ID          int64   `json:"id"`
	Kind        string  `json:"kind"`
	Created     int64   `json:"created_ms"`
	Read        bool    `json:"read"`
	Pending     bool    `json:"pending"`
	Event       string  `json:"event"`
	Round       int     `json:"round"`
	Result      string  `json:"result"`
	Link        string  `json:"link"`
	Run         runView `json:"run"`
	OriginRunID int64   `json:"origin_run_id,omitempty"`
	JudgedRunID int64   `json:"judged_run_id,omitempty"`
	Duration    *int64  `json:"duration_ms"`
}

type notificationPage struct {
	Items   []notification `json:"items"`
	More    bool           `json:"more"`
	Blocked bool           `json:"blocked,omitempty"`
}

type notificationStore interface {
	notificationSummary() (notificationSummary, error)
	queryNotifications(before, after int64, view string, id int64) (notificationPage, error)
	markNotificationsRead(id int64, all bool) error
}

const notificationSummarySQL = `SELECT (SELECT COALESCE(MAX(id),0) FROM workspace_notifications) AS latest,
			COUNT(*) AS unread,(SELECT COUNT(judgment) FROM run_detection) AS judged FROM workspace_notifications n
			LEFT JOIN run_detection d ON n.outcome='success' AND d.run_id=n.source_id
			WHERE n.read_at IS NULL AND (n.outcome<>'success' OR d.judgment IS NULL)`

// Notification writers and explicit reloads use the same work connection.
// Never wait for SQL while holding the monitor lock. Publish only on commit,
// and only one event even when a transaction generated several notifications.
type notificationBatch struct {
	nodeID  string
	ids     []int64
	summary *notificationSummary
	review  bool
}

func (m *workbenchMonitor) publishNotifications(batch notificationBatch) {
	if batch.summary == nil && len(batch.ids) == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	before := m.bell
	if batch.summary != nil {
		m.bell = *batch.summary
	} else {
		for _, id := range batch.ids {
			m.bell.Latest = max(m.bell.Latest, id)
			m.bell.Unread++
		}
	}
	if batch.review {
		m.reviews++
	}
	if batch.review || before != m.bell {
		m.signalLocked()
	}
}

func (s *store) cachedNotifications() notificationSummary {
	s.workbench.mu.Lock()
	defer s.workbench.mu.Unlock()
	return s.workbench.bell
}

// Reconcile shared history on explicit reads and when a write can affect
// several notifications (e.g. both rounds of one reviewed work).
func refreshBell(ctx context.Context, tx *sql.Tx, review bool) error {
	batch := ctx.Value(notificationBatchKey{}).(*notificationBatch)
	batch.review = review
	var summary notificationSummary
	batch.summary = &summary
	return tx.QueryRowContext(ctx, notificationSummarySQL).Scan(&summary.Latest, &summary.Unread, &summary.Judged)
}

func (s *store) notificationSummary() (notificationSummary, error) {
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return refreshBell(ctx, tx, false)
	})
	return s.cachedNotifications(), err
}

var notificationFailureReasons = map[string]string{
	"http": "API 返回错误", "timeout": "请求超时", "idle_timeout": "等待输出超时",
	"connection": "连接失败", "interrupted": "响应中断", "cancelled": "任务已中断",
	"invalid_stream": "响应格式异常", "not_sse": "未收到事件流", "save_failed": "结果保存失败",
	"incomplete": "生成未完成", "empty_output": "返回内容为空", "too_large": "响应超出大小限制",
}

const notificationPageSize = 20

func nextNotificationID(ctx context.Context, tx *sql.Tx, cursor, id int64) (bool, error) {
	if id == cursor+1 {
		return true, nil
	}
	var earlier int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM workspace_notifications WHERE id>? AND id<? ORDER BY id LIMIT 1 FOR SHARE NOWAIT`, cursor, id).Scan(&earlier)
	if err == sql.ErrNoRows {
		return true, nil
	}
	var server *mysql.MySQLError
	if errors.As(err, &server) && server.Number == 3572 {
		return false, nil
	}
	return false, err
}

func (s *store) notifications(before, after int64) (notificationPage, error) {
	return s.notificationFeed(before, after, "")
}

const workOrder = `CONVERT_TZ(LEFT(work.created,19),RIGHT(work.created,6),'+00:00') DESC,
        RPAD(SUBSTRING(work.created,21,CHAR_LENGTH(work.created)-26),9,'0') DESC,work.id DESC`
const successfulWorks = `(SELECT id,station_id,model,REPLACE(created_at,'Z','+00:00') AS created FROM runs WHERE status='success'
    ) work JOIN run_groups grp ON grp.run_id=work.id
    LEFT JOIN ` + qualityGroups + ` q ON q.station_id=work.station_id AND q.id=grp.group_id`

const latestWorks = `SELECT work.id,ROW_NUMBER() OVER (
    PARTITION BY work.station_id,q.group_key,IF(q.group_key IS NULL,grp.group_id,NULL),BINARY work.model ORDER BY ` + workOrder + `
    ) AS position_in_group FROM ` + successfulWorks

// Single-work rechecks use the same total order without ranking every group.
const latestPendingRun = `d.judgment IS NULL AND r.id=(SELECT work.id FROM ` + successfulWorks + `
    WHERE work.station_id=r.station_id AND BINARY work.model=BINARY r.model
    AND (grp.group_id=g.group_id OR q.group_key=(SELECT origin.group_key FROM ` + qualityGroups + ` origin
        WHERE origin.station_id=r.station_id AND origin.id=g.group_id))
    ORDER BY ` + workOrder + ` LIMIT 1)`

const pendingWork = `n.outcome='success' AND latest.position_in_group=1 AND d.judgment IS NULL`

func stillPending(ctx context.Context, tx *sql.Tx, item notification) (bool, error) {
	if item.Result != "success" {
		return true, nil
	}
	var pending bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM workspace_notifications n
		JOIN (`+latestWorks+`) latest ON latest.id=n.source_id
		LEFT JOIN run_detection d ON n.outcome='success' AND d.run_id=n.source_id WHERE n.id=? AND `+pendingWork+`)`, item.ID).Scan(&pending)
	return pending, err
}

var notificationViews = map[string]string{
	"":           `(n.outcome='success' AND d.judgment IS NULL OR n.outcome<>'success' AND n.read_at IS NULL)`,
	"pending":    pendingWork + ` AND (n.kind='review_reminder' OR NOT EXISTS(SELECT 1 FROM workspace_notifications reminder WHERE reminder.kind='review_reminder' AND reminder.source_id=n.source_id))`,
	"exceptions": `n.outcome NOT IN ('success','resolved')`,
	"all":        `TRUE`,
}

func (s *store) notificationFeed(before, after int64, view string) (notificationPage, error) {
	return s.queryNotifications(before, after, view, 0)
}

func (s *store) queryNotifications(before, after int64, view string, id int64) (notificationPage, error) {
	page := notificationPage{Items: []notification{}}
	// Incremental reads move forward even when more than a page arrived between polls.
	order := "n.id < ? ORDER BY n.id DESC"
	cursor := before
	if after >= 0 {
		order = "n.id > ? ORDER BY n.id ASC"
		cursor = after
	}
	if id > 0 {
		order, cursor = "n.id = ?", id
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT n.id,n.kind,CAST(UNIX_TIMESTAMP(n.created_at)*1000 AS SIGNED),
			n.read_at IS NOT NULL OR (n.outcome='success' AND d.judgment IS NOT NULL),
			n.source_id,n.outcome,COALESCE(f.station_id,r.station_id),COALESCE(f.station_name,r.station_name,''),
			COALESCE(f.group_id,g.group_id),COALESCE(f.group_name,g.group_name,''),
			COALESCE(g.multiplier,0),COALESCE(f.model,r.model),COALESCE(r.created_at,''),d.judgment,`+judgmentRevisionSQL+`,m.duration_ms,COALESCE(m.failure_kind, ''),
			COALESCE((`+pendingWork+`),0),COALESCE(details.automatic,0),COALESCE(tr.reason,''),merged.reasons,COALESCE(grant_source.judged_run_id,0),COALESCE(grant_source.fingerprint_run_id,0),COALESCE(o.source_node_id,'')
			FROM workspace_notifications n LEFT JOIN model_fingerprint_notifications f ON f.notification_id=n.id
 LEFT JOIN workspace_notification_origins o ON o.notification_id=n.id
 LEFT JOIN codex_quality_grant_evidence grant_source ON n.kind='fingerprint_grant_expired' AND grant_source.expiry_key=n.source_id
			LEFT JOIN runs r ON f.notification_id IS NULL AND r.id=n.source_id
			LEFT JOIN run_groups g ON g.run_id=r.id LEFT JOIN run_detection d ON d.run_id=r.id`+judgmentRevisionJoin+`
			LEFT JOIN (`+latestWorks+`) latest ON latest.id=r.id
			LEFT JOIN run_request_details details ON details.run_id=r.id
			LEFT JOIN notification_triggers tr ON tr.run_id=r.id
			LEFT JOIN notification_trigger_sets merged ON merged.run_id=r.id
			LEFT JOIN run_generation_metrics m ON m.run_id=r.id
			WHERE (f.notification_id IS NOT NULL OR g.run_id IS NOT NULL) AND `+notificationViews[view]+` AND `+order+" LIMIT ?", cursor, notificationPageSize+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(page.Items) == notificationPageSize {
				page.More = true
				break
			}
			var item notification
			var failure, trigger string
			var reasons []byte
			var automatic bool
			r := &item.Run
			if err := rows.Scan(&item.ID, &item.Kind, &item.Created, &item.Read, &r.ID, &item.Result,
				&r.StationID, &r.StationName, &r.GroupID, &r.GroupName, &r.Multiplier, &r.Model, &r.CreatedAt, &r.Judgment, &r.JudgmentRevision, &item.Duration, &failure,
				&item.Pending, &automatic, &trigger, &reasons, &item.JudgedRunID, &item.OriginRunID, &item.sourceNode); err != nil {
				return err
			}
			if reasons != nil {
				if err := json.Unmarshal(reasons, &r.PelicanReasons); err != nil {
					return err
				}
			}
			item.classify(automatic, trigger)
			if r.Status != "" && r.Status != "success" {
				// Never copy upstream error text into the global feed.
				reason := notificationFailureReasons[failure]
				if reason == "" {
					reason = "请查看分组中的失败记录"
				}
				r.Error = &reason
			}
			page.Items = append(page.Items, item)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Auto-increment allocation is not commit order. An all-events
		// cursor must not skip a lower ID still being committed by a peer.
		if after >= 0 && view == "all" {
			for i, item := range page.Items {
				next, err := nextNotificationID(ctx, tx, after, item.ID)
				if err != nil {
					return err
				}
				if !next {
					page.Items, page.More, page.Blocked = page.Items[:i], false, true
					break
				}
				after = item.ID
			}
		}
		return nil
	})
	return page, err
}

func (s *store) markNotificationsRead(id int64, all bool) error {
	predicate := "id = ?"
	if all {
		predicate = "id <= ?"
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE workspace_notifications SET read_at=CURRENT_TIMESTAMP(3) WHERE read_at IS NULL AND "+predicate, id)
		if err != nil {
			return err
		}
		return refreshBell(ctx, tx, false)
	})
}

func (h *benchmarkHandler) getNotifications(w http.ResponseWriter, r *http.Request) {
	db, ok := h.store.(notificationStore)
	if !ok {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	if r.URL.Path == "/api/notifications/summary" {
		if h.workspace != nil && !workspaceRefresh(r) {
			writeJSON(w, http.StatusOK, h.workspace.cachedNotifications())
			return
		}
		result, err := db.notificationSummary()
		writeStoreResult(w, http.StatusOK, result, err)
		return
	}
	q := r.URL.Query()
	before, after := int64(1<<63-1), int64(-1)
	var err error
	if q.Has("before") {
		before, err = strconv.ParseInt(q.Get("before"), 10, 64)
	}
	if q.Has("after") {
		after, err = strconv.ParseInt(q.Get("after"), 10, 64)
	}
	if err != nil || before <= 0 || (q.Has("after") && (after < 0 || q.Has("before"))) {
		writeError(w, http.StatusBadRequest, "通知分页参数无效。")
		return
	}
	view := q.Get("view")
	var id int64
	if q.Has("id") {
		id, err = strconv.ParseInt(q.Get("id"), 10, 64)
		if err != nil || id <= 0 || q.Has("before") || q.Has("after") || q.Has("view") {
			writeError(w, http.StatusBadRequest, "通知编号无效。")
			return
		}
		view = "all"
	}
	if _, exists := notificationViews[view]; !exists {
		writeError(w, http.StatusBadRequest, "通知分类无效。")
		return
	}
	page, err := db.queryNotifications(before, after, view, id)
	writeStoreResult(w, http.StatusOK, page, err)
}

func (h *benchmarkHandler) readNotifications(w http.ResponseWriter, action string, data map[string]json.RawMessage) {
	var id int64
	var err error
	all := action == "read-all"
	if all {
		err = json.Unmarshal(data["through_id"], &id)
	} else if raw, ok := strings.CutSuffix(action, "/read"); ok {
		id, err = strconv.ParseInt(raw, 10, 64)
	} else {
		writeError(w, http.StatusNotFound, "接口不存在。")
		return
	}
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "通知编号无效。")
		return
	}
	db, ok := h.store.(notificationStore)
	if !ok {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	writeStoreResult(w, http.StatusOK, map[string]bool{"read": true}, db.markNotificationsRead(id, all))
}
