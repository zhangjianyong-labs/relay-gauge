package relaygauge

import (
	"context"
	"database/sql"
	"net/http"
	"regexp"
	"strconv"
)

type desktopEvent struct {
	ID     int64  `json:"id"`
	Event  string `json:"event"`
	Round  int    `json:"round"`
	Result string `json:"result"`
}

type desktopPage struct {
	SourceNode  string         `json:"source_node,omitempty"`
	Cursor      int64          `json:"cursor"`
	Items       []desktopEvent `json:"items"`
	More        bool           `json:"more"`
	Independent bool           `json:"independent,omitempty"`
}

// New extensions send their existing random workspace binding. It separates
// delivery cursors only; the administrator session is still mandatory.
var desktopSubscriber = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (h *benchmarkHandler) browserNotifications(w http.ResponseWriter, r *http.Request) {
	if h.workspace == nil {
		writeStoreResult(w, http.StatusOK, nil, errStoreUnavailable)
		return
	}
	query := r.URL.Query()
	after := int64(-1)
	if query.Has("after") {
		var err error
		after, err = strconv.ParseInt(query.Get("after"), 10, 64)
		if err != nil || after < 0 {
			writeError(w, http.StatusBadRequest, "通知游标无效。")
			return
		}
	}
	subscriber := query.Get("subscriber")
	if query.Has("subscriber") && !desktopSubscriber.MatchString(subscriber) {
		writeError(w, http.StatusBadRequest, "通知订阅编号无效。")
		return
	}
	var legacyThrough int64
	if query.Has("legacy_through") {
		var err error
		legacyThrough, err = strconv.ParseInt(query.Get("legacy_through"), 10, 64)
		if err != nil || subscriber == "" || after < 0 || legacyThrough <= after {
			writeError(w, http.StatusBadRequest, "通知升级游标无效。")
			return
		}
	}
	// A workspace URL may now route to a different node. Never apply
	// the previous source's cursor or upgrade window to this one.
	if query.Has("source_node") && query.Get("source_node") != h.workspace.nodeID {
		after, legacyThrough = -1, 0
	}
	page, err := h.workspace.desktopDelivery(after, subscriber, legacyThrough)
	page.SourceNode = h.workspace.nodeID
	page.Independent = after < 0
	writeStoreResult(w, http.StatusOK, page, err)
}

func (s *store) desktopNotifications(after int64) (desktopPage, error) {
	return s.desktopDelivery(after, "", 0)
}

func (s *store) desktopDelivery(after int64, subscriber string, legacyThrough int64) (desktopPage, error) {
	m := &s.workbench
	cursorKey := s.nodeID + ":" + subscriber
	m.mu.Lock()
	summary := m.bell
	if after >= 0 && subscriber != "" && s.nodeID != "" {
		after = max(after, m.desktop[cursorKey])
	}
	m.mu.Unlock()
	var err error
	if after < 0 {
		summary, err = s.notificationSummary()
	}
	page := desktopPage{Cursor: max(after, summary.Latest), Items: []desktopEvent{}}
	if err != nil || after < 0 || after >= summary.Latest {
		return page, err
	}
	sub, err := s.notificationSubscription("browser")
	if err != nil || !sub.Enabled {
		return page, err
	}
	feed, err := s.notificationFeed(0, after, "all")
	if err != nil {
		return page, err
	}
	page.More = feed.More
	page.Cursor = after
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		// Only real deltas reach this transaction. Serialize competing polls
		// for one binding on this source node, not across other nodes or
		// unrelated subscribers.
		var delivered int64
		if subscriber != "" && s.nodeID != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO desktop_notification_node_cursors(source_node_id,subscriber,through_id) VALUES (?,?,0)
				ON DUPLICATE KEY UPDATE through_id=through_id`, s.nodeID, subscriber); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, `SELECT through_id FROM desktop_notification_node_cursors
				WHERE source_node_id=? AND subscriber=? FOR UPDATE`, s.nodeID, subscriber).Scan(&delivered); err != nil {
				return err
			}
			page.Cursor = max(page.Cursor, delivered)
		}
		for _, item := range feed.Items {
			if item.ID <= page.Cursor {
				continue
			}
			page.Cursor = item.ID
			// Shared history remains visible through the workbench, but desktop
			// alerts are never claimed or exposed by a non-source node. Unknown
			// legacy origins stay unknown rather than being attributed locally.
			if s.nodeID == "" || item.sourceNode != s.nodeID {
				continue
			}
			event := sub.deliveryEvent(item)
			if event == "" {
				continue
			}
			// Old claims carry no binding. Keep shared ownership only through
			// the upgrade boundary, in the same transaction as the new cursor.
			if subscriber == "" || item.ID <= legacyThrough {
				result, err := tx.ExecContext(ctx, `INSERT IGNORE INTO desktop_notification_claims(notification_id) VALUES (?)`, item.ID)
				if err != nil {
					return err
				}
				changed, err := result.RowsAffected()
				if err != nil {
					return err
				}
				if changed == 0 {
					continue
				}
			}
			valid, err := stillPending(ctx, tx, item)
			if err != nil {
				return err
			}
			if valid {
				page.Items = append(page.Items, desktopEvent{item.ID, event, item.Round, item.Result})
			}
		}
		if subscriber != "" && s.nodeID != "" && page.Cursor > delivered {
			_, err := tx.ExecContext(ctx, `UPDATE desktop_notification_node_cursors SET through_id=?
				WHERE source_node_id=? AND subscriber=?`, page.Cursor, s.nodeID, subscriber)
			return err
		}
		return nil
	})
	// Repeated checks (including a lost response) need no SQL. Eviction
	// only costs a cursor lookup: the durable cursor still prevents duplicates.
	if err == nil && subscriber != "" && s.nodeID != "" && page.Cursor > after {
		m.mu.Lock()
		if m.desktop == nil || len(m.desktop) >= 512 {
			m.desktop = make(map[string]int64)
		}
		m.desktop[cursorKey] = max(m.desktop[cursorKey], page.Cursor)
		m.mu.Unlock()
	}
	return page, err
}
