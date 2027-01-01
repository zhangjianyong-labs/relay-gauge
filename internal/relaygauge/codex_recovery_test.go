package relaygauge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestCodexShutdownMySQL(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			s, _ := openRelayTestStore(t)
			ready := make(chan struct{})
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, "data: first\n\n")
					w.(http.Flusher).Flush()
				}
				close(ready)
				<-r.Context().Done()
			}))
			defer up.Close()
			h := newHandler(s, false)
			h.responses = responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
				return responses.Upstream{BaseURL: up.URL + "/v1", APIKey: "test"}, nil
			}, http.DefaultTransport)
			h.responses.SetRecorder(func(record responses.RequestRecord) error {
				if record.Status != "running" {
					time.Sleep(30 * time.Millisecond)
				}
				return s.recordCodexRequest(record)
			})
			base, stop := context.WithCancelCause(t.Context())
			defer stop(nil)
			server := httptest.NewUnstartedServer(h)
			server.Config.BaseContext = func(net.Listener) context.Context { return base }
			server.Start()
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, "POST", server.URL+"/v1/responses", strings.NewReader(fmt.Sprintf(`{"model":"gpt-5","input":"x","stream":%t}`, stream)))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer test")
			req.Header.Set("Idempotency-Key", "failed-save")
			req.Header.Set("Content-Type", "application/json")
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				res, err := server.Client().Do(req)
				if err == nil {
					io.Copy(io.Discard, res.Body)
					res.Body.Close()
				}
			}()
			select {
			case <-ready:
			case <-finished:
				t.Fatal("relay returned before upstream")
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := h.relays.shutdown(server.Config, stop, 20*time.Millisecond); err != nil {
				t.Fatal(err)
			}
			if h.relays.enter() {
				t.Fatal("accepted after shutdown")
			}
			items, err := s.listCodexRequests()
			if err != nil || len(items) != 1 || items[0].Status != "interrupted" || items[0].FinishedAt == nil || items[0].Error != responses.ErrServiceStopping.Error() {
				t.Fatalf("shutdown %+v %v", items, err)
			}
			<-finished
		})
	}
}

func TestCodexRecoveryMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	start := func(dir string) *store {
		t.Helper()
		id, err := loadOrCreateNodeID(dir)
		if err != nil {
			t.Fatal(err)
		}
		s, err := startTestStoreOnNode(t, db, target, key, id)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		return s
	}
	dir := t.TempDir()
	a, b := start(dir), start(t.TempDir())
	now := time.Now().UTC().Add(-time.Hour)
	codexOverviewFixture(t, a, "completed", now, now.Add(time.Second), "success", codexOverviewTokens(42))
	codexOverviewFixture(t, b, "active", now, time.Time{}, "running", nil)
	exec := historyListWriter(t, db)
	exec(`INSERT INTO codex_relay_requests(id, model, group_name, started_at, status)
 VALUES ('legacy', 'gpt-5', '', ?, 'running'), ('unassigned', 'gpt-5', '', ?, 'error')`, now, now)

	// The upstream responds, but its terminal write fails. The durable
	// acceptance must survive until this node starts again.
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	ddl := historyListWriter(t, admin)
	ddl(`CREATE TRIGGER reject_finish BEFORE UPDATE ON codex_relay_requests FOR EACH ROW
 BEGIN IF NEW.status='success' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'; END IF; END`)
	calls := 0
	h := newHandler(a, false)
	h.responses = responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://fixture.example/v1", APIKey: "test"}, nil
	}, relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`)), Request: r}, nil
	}))
	h.responses.SetRecorder(a.recordCodexRequest)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5","input":"x"}`))
	req.Header.Set("Authorization", "Bearer test")
	req.Header.Set("Idempotency-Key", "failed-save")
	if w := callWeb(h, req, nil); w.Code != http.StatusOK || calls != 1 {
		t.Fatalf("relay status=%d calls=%d", w.Code, calls)
	}
	var attempts int
	if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_request_attempt_groups").Scan(&attempts); err != nil || attempts != 0 {
		t.Fatalf("failed save committed %d retry groups: %v", attempts, err)
	}
	ddl("DROP TRIGGER reject_finish")
	// Move just the failed terminal to a previously completed historical day.
	old := beijingDay(time.Now()).Add(-48 * time.Hour)
	exec("UPDATE codex_relay_requests SET started_at=? WHERE node_id=? AND status='active'", old, a.nodeID)
	exec("INSERT INTO codex_daily_state(node_id,start_day,complete) VALUES(?,?,TRUE)", a.nodeID, dayName(old))
	a.close()

	local := func(s *store) codexRequestListResult {
		t.Helper()
		var page codexRequestListResult
		historyReader(t, s)("/api/codex/requests?scope=current", false, 200, &page)
		return page
	}
	restarted := start(dir)
	restarted.close()
	restarted = start(dir)
	var invalid bool
	if err := db.QueryRow("SELECT NOT complete AND revision=1 FROM codex_daily_state WHERE node_id=? AND start_day=?", a.nodeID, dayName(old)).Scan(&invalid); err != nil || !invalid {
		t.Fatal("recovery did not invalidate the start day", err)
	}
	restarted.node = "renamed"
	page := local(restarted)
	if page.Total != 2 || len(page.Requests) != 2 || calls != 1 {
		t.Fatalf("restart history=%d calls=%d", page.Total, calls)
	}
	lost, completed := page.Requests[1], page.Requests[0]
	if lost.Status != "interrupted" || lost.FinishedAt != nil || lost.DurationMS != nil ||
		lost.TotalTokens != nil || lost.Estimate != nil || lost.Billing.Status == "in_progress" {
		t.Fatal("interruption lost or unknown terminal details fabricated")
	}
	if completed.ID != "completed" || completed.Status != "success" || completed.TotalTokens == nil || *completed.TotalTokens != 42 {
		t.Fatal("completed history changed")
	}
	if local(b).Total != 0 {
		t.Fatal("foreign history leaked into peer scope")
	}
	var all codexRequestListResult
	historyReader(t, b)("/api/codex/requests?scope=all", false, 200, &all)
	if all.Total != 3 {
		t.Fatal("all-node history lost unassigned terminal")
	}
	codexOverviewFixture(t, restarted, "orphan", now, time.Time{}, "running", nil)
	restarted.close()
	if err := os.Remove(filepath.Join(dir, nodeIDFileName)); err != nil {
		t.Fatal(err)
	}
	if local(start(dir)).Total != 0 {
		t.Fatal("replacement identity inherited old history")
	}
	var unchanged int
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_requests
 WHERE id IN ('active','legacy','orphan') AND status IN ('running','active') AND finished_at IS NULL`).Scan(&unchanged); err != nil || unchanged != 3 {
		t.Fatalf("other node or legacy request changed: %d %v", unchanged, err)
	}
}

func TestCodexRecoveryAfterNodeShutdownMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	id, err := loadOrCreateNodeID(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	start := func() (*store, error) {
		s, err := startTestStoreOnNode(t, db, target, key, id)
		if err == nil {
			t.Cleanup(s.close)
		}
		return s, err
	}
	first, err := start()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	codexOverviewFixture(t, first, "in-flight", now, time.Time{}, "running", nil)
	for _, state := range []string{"success", "disconnected", "error"} {
		codexOverviewFixture(t, first, state, now, now.Add(time.Second), state, nil)
	}
	var status string
	if err := db.QueryRow("SELECT status FROM codex_relay_requests WHERE id='in-flight'").Scan(&status); err != nil || status != "active" {
		t.Fatalf("live request changed: %s %v", status, err)
	}
	first.close()
	restarted, err := start()
	if err != nil {
		t.Fatalf("restart after shutdown: %v", err)
	}
	stats, err := restarted.listCodexChannelStats(t.Context(), codexChannelFilter{currentNode: true})
	if err != nil || len(stats.Channels) != 2 {
		t.Fatalf("restart channel count=%d: %v", len(stats.Channels), err)
	}
	c, lost := stats.Channels[0], stats.Channels[1]
	if c.Interrupted == 1 {
		c, lost = lost, c
	}
	if lost.Interrupted != 1 || c.Canceled != 1 || c.Running != 0 || c.Success != 1 || c.Failed != 1 || c.SuccessRate == nil || *c.SuccessRate != 0.5 {
		t.Fatal("restart changed channel counts or success rate")
	}
	// A late callback cannot replace a recovered interruption.
	codexOverviewFixture(t, restarted, "in-flight", now, now.Add(time.Second), "disconnected", nil)
	stats, err = restarted.listCodexChannelStats(t.Context(), codexChannelFilter{currentNode: true})
	if err != nil || len(stats.Channels) != 2 || stats.Channels[0].Interrupted+stats.Channels[1].Interrupted != 1 || stats.Channels[0].Canceled+stats.Channels[1].Canceled != 1 {
		t.Fatalf("late result replaced an unknown interruption: %v", err)
	}
}

func TestCodexRecoveryResumeMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	start := func() (*store, error) {
		s, err := startTestStoreOnNode(t, db, target, key, "local")
		if err == nil {
			t.Cleanup(s.close)
		}
		return s, err
	}
	first, err := start()
	if err != nil {
		t.Fatal(err)
	}
	first.close()
	exec := historyListWriter(t, db)
	exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,status)
 WITH RECURSIVE seq AS (SELECT 1 AS n UNION ALL SELECT n+1 FROM seq WHERE n<600)
 SELECT LPAD(n+base,4,'0'),'gpt-5','',UTC_TIMESTAMP(6)-INTERVAL 2 DAY,'running'
 FROM seq CROSS JOIN (SELECT 0 AS base UNION ALL SELECT 600) batches`)
	exec(`INSERT INTO codex_relay_request_nodes(request_id,node_id) SELECT id,'local' FROM codex_relay_requests`)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	ddl := historyListWriter(t, admin)
	ddl(`CREATE TRIGGER reject_batch BEFORE INSERT ON codex_relay_interruptions FOR EACH ROW
 BEGIN IF NEW.request_id='0502' THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'; END IF; END`)
	if _, err := start(); err == nil || strings.Contains(err.Error(), "fixture") {
		t.Fatal("failed recovery admitted service or exposed a database error")
	}
	check := func(done, active int) {
		t.Helper()
		var interrupted, running int
		if err := db.QueryRow(`SELECT SUM(r.status='disconnected' AND i.request_id IS NOT NULL),
 SUM(r.status IN ('running','active') AND i.request_id IS NULL)
 FROM codex_relay_requests r LEFT JOIN codex_relay_interruptions i ON i.request_id=r.id
 WHERE r.finished_at IS NULL`).Scan(&interrupted, &running); err != nil || interrupted != done || running != active {
			t.Fatalf("interrupted=%d running=%d: %v", interrupted, running, err)
		}
	}
	check(500, 700)
	ddl("DROP TRIGGER reject_batch")
	ddl(`CREATE TRIGGER reject_rewrite BEFORE UPDATE ON codex_relay_requests FOR EACH ROW
 BEGIN IF OLD.status NOT IN ('running','active') THEN SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'; END IF; END`)
	s, err := start()
	if err != nil {
		t.Fatal(err)
	}
	check(1200, 0)
	var page historyListResponse
	historyReader(t, s)("/api/codex/requests?summary=1&scope=current", false, 200, &page)
	if page.Total != 1200 {
		t.Fatalf("incomplete local history: %d", page.Total)
	}
}

func TestCodexConflictingOwnersMySQL(t *testing.T) {
	for _, first := range []string{"node-a", "node-b"} {
		t.Run(first, func(t *testing.T) {
			a, b, db := testNodePair(t)
			target := a.target
			key := bytes.Repeat([]byte{73}, 32)
			a.close()
			b.close()
			exec := historyListWriter(t, db)
			exec(`INSERT INTO codex_relay_requests(id,node_id,model,group_name,started_at,status) VALUES
('conflict','node-a','m','g','2026-01-02','active'),('terminal','node-a','m','g','2026-01-02','success')`)
			exec("INSERT INTO codex_relay_request_nodes VALUES ('conflict','node-b'),('terminal','node-b')")
			exec("INSERT INTO codex_daily_state(node_id,start_day,complete) VALUES('node-a','2026-01-02',TRUE),('node-b','2026-01-02',TRUE)")
			check := func() {
				t.Helper()
				var n int
				if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_requests r JOIN codex_relay_request_nodes n ON n.request_id=r.id
WHERE r.id='conflict' AND r.node_id='node-a' AND n.node_id='node-b' AND r.status='active' AND r.finished_at IS NULL AND NOT r.interrupted AND r.error IS NULL
AND NOT EXISTS(SELECT 1 FROM codex_relay_interruptions)
AND (SELECT COUNT(*) FROM codex_daily_state WHERE complete AND revision=0)=2`).Scan(&n); err != nil || n != 1 {
					t.Fatal("startup claimed a conflicting request or invalidated its day", err)
				}
			}
			second := "node-b"
			if first == second {
				second = "node-a"
			}
			for _, node := range []string{first, second} {
				s, err := startTestStoreOnNode(t, db, target, key, node)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(s.close)
				check()
				read := historyReader(t, s)
				var period codexPeriodResult
				read("/api/codex/overview/period?period=all&scope=current", true, 200, &period)
				if period.Requests.Total != 0 {
					t.Fatal("conflicting request included in node statistics")
				}
				for _, filter := range []string{"", "&status=running"} {
					var page codexRequestListResult
					read("/api/codex/requests?scope=current"+filter, false, 200, &page)
					if page.Total != 0 {
						t.Fatal("conflicting request assigned to current node")
					}
					read("/api/codex/requests?scope=all"+filter, false, 200, &page)
					if page.Total != 1 || len(page.Requests) != 1 || page.Requests[0].InstanceID != "" {
						t.Fatal("conflicting request not preserved without attribution")
					}
				}
				s.close()
			}
			exec("DELETE FROM independent_node_cutover")
			dir := t.TempDir()
			for _, node := range []string{first, second, first} {
				s, err := connectStore(t.Context(), db, key)
				if err != nil {
					t.Fatal(err)
				}
				s.nodeID = node
				if err = s.verifyDatabase(t.Context(), target); err != nil {
					t.Fatal(err)
				}
				writeTestCutover(t, dir, target, node)
				err = s.startWithConfig(t.Context(), target.Database, dir)
				if err == nil {
					s.close()
				}
				if err == nil || !strings.Contains(err.Error(), "归属冲突") {
					t.Fatalf("conflicting activity did not block cutover: %v", err)
				}
				check()
			}
		})
	}
}
