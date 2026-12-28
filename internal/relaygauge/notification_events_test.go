package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
)

func TestReviewSubscriptionsMySQL(t *testing.T) {
	entry, _ := openRelayTestStore(t)
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	const endpoint = "/api/notifications/subscriptions"
	type selection struct {
		Enabled bool     `json:"enabled"`
		Events  []string `json:"events"`
	}
	read := func() map[string]selection {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, endpoint, nil), session)
		var result map[string]selection
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &result) != nil {
			t.Fatalf("read subscriptions: HTTP %d", response.Code)
		}
		return result
	}
	defaults := read()
	for _, channel := range []string{"browser", "feishu"} {
		if defaults[channel].Enabled || !slices.Equal(defaults[channel].Events, []string{"first", "expired", "count", "recovery", "auto_failed", "quality_paused", "recovery_exhausted"}) {
			t.Fatalf("unexpected %s defaults", channel)
		}
	}
	post := func(body string, want int) {
		t.Helper()
		if response := callWeb(handler, newWebJSON(endpoint, body), session); response.Code != want {
			t.Fatalf("save subscription: HTTP %d, want %d", response.Code, want)
		}
	}
	post(`{"channel":"browser","enabled":true,"events":["manual"]}`, http.StatusOK)
	post(`{"channel":"feishu","enabled":true,"events":["count","auto_failed"]}`, http.StatusOK)
	post(`{"channel":"browser","enabled":true,"events":["invalid"]}`, http.StatusBadRequest)
	post(`{"channel":"browser","events":[]}`, http.StatusBadRequest)
	post(`{"channel":"unknown","enabled":true,"events":[]}`, http.StatusBadRequest)
	result := read()
	if !result["browser"].Enabled || !result["feishu"].Enabled || !slices.Equal(result["browser"].Events, []string{"manual"}) || !slices.Equal(result["feishu"].Events, []string{"count", "auto_failed"}) {
		t.Fatal("saving a subscription changed the other channel")
	}
}

// Subscription fixtures seed isolated works without routable groups. Give
// each its own synthetic closure to exercise the same claim and delivery.
func notifyQualityPaused(ctx context.Context, tx *sql.Tx, runID int64) error {
	result, err := tx.ExecContext(ctx, `INSERT INTO quality_closures(station_id,group_id,group_key,model,reason,run_id)
		SELECT station_id,id,UNHEX(SHA2(id,256)),model,'manual',id FROM runs WHERE id=?
		ON DUPLICATE KEY UPDATE revision=LAST_INSERT_ID(revision)`, runID)
	if err != nil {
		return err
	}
	revision, err := result.LastInsertId()
	if err != nil {
		return err
	}
	return notifyManualPause(ctx, tx, qualityClosure{Reason: "manual", RunID: runID, Revision: revision})
}

func TestReviewEventsMySQL(t *testing.T) {
	entry, db := openRelayTestStore(t)
	handler := newHandler(entry, false)
	session := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	read := func(query string) []notification {
		t.Helper()
		response := callWeb(handler, httptest.NewRequest(http.MethodGet, "/api/notifications?"+query, nil), session)
		var page notificationPage
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &page) != nil {
			t.Fatalf("notification page: HTTP %d", response.Code)
		}
		return page.Items
	}
	seed := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	events := []string{"first", "expired", "count", "recovery", "manual", "auto_failed", "manual_failed"}
	for index, event := range events {
		id, status := index+1, "success"
		if index >= 5 {
			status = "error"
		}
		seed(`INSERT INTO runs(id,station_id,station_name,base_url,model,created_at,status,html)
			VALUES (?,1,'站点','https://example.test','gpt-5','2026-12-07T00:00:00Z',?,?)`, id, status, stubPreview)
		seed(`INSERT INTO run_groups(run_id,group_id,group_name) VALUES (?,?,'分组')`, id, id)
		seed(`INSERT INTO run_request_details(run_id,automatic,node_name,egress_mode) VALUES (?,?,'test','direct')`, id, index != 4 && index != 6)
		if index < 4 {
			if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
				return setNotificationTrigger(ctx, tx, int64(id), event)
			}); err != nil {
				t.Fatal(err)
			}
		}
		seed(`INSERT INTO workspace_notifications(kind,source_id,outcome) VALUES ('detection',?,?)`, id, status)
	}
	items := read("view=all&after=0")
	if len(items) != len(events) {
		t.Fatalf("got %d initial events", len(items))
	}
	for index, item := range items {
		if item.Event != events[index] || item.Round != 1 || item.Pending != (index < 5) || item.Link != fmt.Sprintf("/#notification=%d", item.ID) {
			t.Fatalf("unexpected event %d: %s", index, item.Event)
		}
	}
	if err := entry.saveDetectionJudgment(1, "fail"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := entry.transaction(func(ctx context.Context, tx *sql.Tx) error {
			if err := notifyQualityPaused(ctx, tx, 1); err != nil {
				return err
			}
			if err := notifyRecoveryExhausted(ctx, tx, 6); err != nil {
				return err
			}
			return notifyReviewReminder(ctx, tx, 2)
		}); err != nil {
			t.Fatal(err)
		}
	}
	alerts := read("view=exceptions")
	if len(alerts) != 4 || alerts[0].Event != "recovery_exhausted" || alerts[0].Result != "error" || alerts[1].Event != "quality_paused" {
		t.Fatal("expected one merged pause and one exhaustion alongside two final failures")
	}
	if pending := read("view=pending"); len(pending) != 4 || pending[0].Round != 2 || pending[0].Event != "expired" {
		t.Fatal("reminder should not duplicate pending work")
	}
	if linked := read(fmt.Sprintf("id=%d", items[0].ID)); len(linked) != 1 || linked[0].Run.ID != 1 || linked[0].Pending {
		t.Fatal("link did not resolve the reviewed work")
	}
}

func TestCodexRouteAlertReclosedMySQL(t *testing.T) {
	admin, peer, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	if err := admin.saveCodexModelRoute(qualityModel, group); err != nil {
		t.Fatal(err)
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T01:00:00Z")
	judge := func(verdict string) {
		t.Helper()
		if err := admin.saveDetectionJudgment(work, verdict); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	post := qualityRelay(t, admin, func(string) { calls++ })
	for cycle := 1; cycle <= 3; cycle++ {
		if cycle > 1 {
			restoreManualRoute(t, admin, group)
			if cycle == 2 {
				// The peer still uses the first closure. It must not reclaim
				// the released shared pause slot ahead of the next revision.
				if qualityRelay(t, peer, func(string) { calls++ })().Code != 503 {
					t.Fatal("unsynced peer should still reject")
				}
			}
			if cycle == 3 && post().Code != 200 {
				t.Fatal("expected a successful request between pauses")
			}
			judge("pass")
		}
		judge("fail")
		if cycle == 1 {
			if err := peer.syncConfig(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		for range 2 {
			if post().Code != 503 {
				t.Fatal("closed channel did not reject")
			}
		}
		page, err := admin.notificationFeed(0, 0, "exceptions")
		if err != nil || len(page.Items) != cycle {
			t.Fatalf("expected one alert per pause: cycle %d, got %d, %v", cycle, len(page.Items), err)
		}
		item := page.Items[cycle-1]
		if item.Kind != "quality_paused" || item.Event != "quality_paused" || item.Run.ID != work || item.Read {
			t.Fatal("expected a new unread alert linking the same work")
		}
		if err := admin.markNotificationsRead(item.ID, false); err != nil {
			t.Fatal(err)
		}
	}
	if err := peer.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if qualityRelay(t, peer, func(string) { calls++ })().Code != 503 || calls != 1 {
		t.Fatal("only the restored request may reach the upstream")
	}
	if page, err := peer.notificationFeed(0, 0, "exceptions"); err != nil || len(page.Items) != 3 || !page.Items[2].Read {
		t.Fatalf("another node repeated the same pause: %d, %v", len(page.Items), err)
	}
}

// Drop one COMMIT receipt without losing the dedicated MySQL connection.
type alertFault struct {
	driver.Connector
	writes, reads      atomic.Int32
	rollback, failRead atomic.Bool
}

type alertConn struct {
	dbtraffic.MySQLConn
	f     *alertFault
	alert bool
}

func (f *alertFault) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := f.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &alertConn{MySQLConn: c.(dbtraffic.MySQLConn), f: f}, nil
}

func (c *alertConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(q, "INSERT INTO workspace_notifications") {
		c.alert = c.f.writes.Add(1) == 1
	}
	return c.MySQLConn.ExecContext(ctx, q, args)
}

func (c *alertConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(q, "FROM workspace_notifications") {
		c.f.reads.Add(1)
		if c.f.failRead.Swap(false) {
			return nil, context.DeadlineExceeded
		}
	}
	return c.MySQLConn.QueryContext(ctx, q, args)
}

func (c *alertConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.MySQLConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.alert = false
	return &alertTx{tx, c}, nil
}

type alertTx struct {
	driver.Tx
	c *alertConn
}

func (tx *alertTx) Commit() error {
	if !tx.c.alert {
		return tx.Tx.Commit()
	}
	finish := tx.Tx.Commit
	if tx.c.f.rollback.Load() {
		finish = tx.Tx.Rollback
	}
	if err := finish(); err != nil {
		return err
	}
	return context.DeadlineExceeded
}

func TestCodexRouteAlertReceiptMySQL(t *testing.T) {
	for _, scenario := range []string{"committed", "rollback", "uncertain"} {
		t.Run(scenario, func(t *testing.T) {
			db := newTestDatabase(t)
			key := bytes.Repeat([]byte{73}, 32)
			settings := preflightTestTarget(t, db)
			target := enrollTestDatabase(t, db, key)
			cfg := mysql.NewConfig()
			cfg.Net, cfg.Addr = "unix", settings.Socket
			cfg.DBName, cfg.User, cfg.Passwd = settings.Database, settings.User, settings.Password
			cfg.InterpolateParams, cfg.ParseTime = true, true
			connector, err := mysql.NewConnector(cfg)
			if err != nil {
				t.Fatal(err)
			}
			fault := &alertFault{Connector: connector}
			pool := sql.OpenDB(fault)
			defer pool.Close()
			s, err := startTestStoreOnNode(t, pool, target, key, "writer")
			if err != nil {
				t.Fatal(err)
			}
			defer s.close()
			group := saveCodexFixtureGroup(t, s, "primary", qualityModel)
			if err := s.saveCodexModelRoute(qualityModel, group); err != nil {
				t.Fatal(err)
			}
			post := qualityRelay(t, s, func(string) { t.Error("replayed rejected request") })
			freezeCodexRouteForTest(t, s, qualityModel, group)
			fault.reads.Store(0)
			fault.failRead.Store(scenario == "uncertain")
			fault.rollback.Store(scenario == "rollback")
			for range 3 {
				if post().Code != 503 {
					t.Fatal("expected outage")
				}
			}
			want := int32(1)
			if scenario == "rollback" {
				want++
			}
			if fault.writes.Load() != want || fault.reads.Load() == 0 || fault.failRead.Load() {
				t.Fatalf("after receipt loss: %d notification writes, %d reads", fault.writes.Load(), fault.reads.Load())
			}
			page, err := s.notificationFeed(0, 0, "exceptions")
			if err != nil || len(page.Items) != 1 || page.Items[0].Event != "route_unavailable" {
				t.Fatalf("expected one alert after receipt loss: %d, %v", len(page.Items), err)
			}
		})
	}
}
