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
	page, err := h.workspace.desktopDelivery(after, subscriber, legacyThrough)
	page.Independent = after < 0
	writeStoreResult(w, http.StatusOK, page, err)
}

func (s *store) desktopNotifications(after int64) (desktopPage, error) {
	return s.desktopDelivery(after, "", 0)
}

func (s *store) desktopDelivery(after int64, subscriber string, legacyThrough int64) (desktopPage, error) {
	m := &s.workbench
	m.mu.Lock()
	summary := m.bell
	if after >= 0 && subscriber != "" {
		after = max(after, m.desktop[subscriber])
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
		// for one binding across nodes, not across unrelated subscribers.
		var delivered int64
		if subscriber != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO desktop_notification_cursors(subscriber,through_id) VALUES (?,0)
				ON DUPLICATE KEY UPDATE through_id=through_id`, subscriber); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, "SELECT through_id FROM desktop_notification_cursors WHERE subscriber=? FOR UPDATE", subscriber).Scan(&delivered); err != nil {
				return err
			}
			page.Cursor = max(page.Cursor, delivered)
		}
		for _, item := range feed.Items {
			if item.ID <= page.Cursor {
				continue
			}
			page.Cursor = item.ID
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
		if subscriber != "" && page.Cursor > delivered {
			_, err := tx.ExecContext(ctx, "UPDATE desktop_notification_cursors SET through_id=? WHERE subscriber=?", page.Cursor, subscriber)
			return err
		}
		return nil
	})
	// Repeated checks (including a lost response) need no SQL. Eviction
	// only costs a cursor lookup: the cross-node transaction owns dedup.
	if err == nil && subscriber != "" && page.Cursor > after {
		m.mu.Lock()
		if m.desktop == nil || len(m.desktop) >= 512 {
			m.desktop = make(map[string]int64)
		}
		m.desktop[subscriber] = max(m.desktop[subscriber], page.Cursor)
		m.mu.Unlock()
	}
	return page, err
}
