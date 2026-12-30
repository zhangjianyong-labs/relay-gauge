package relaygauge

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

// A real MySQL session performs the operation; only its acknowledgement
// is lost. The rollback case models disconnect just before COMMIT.
type requestFaultConnector struct {
	driver.Connector
	fault   atomic.Int32
	reads   atomic.Int32
	pending func() error
}

const (
	loseAdmission int32 = iota + 1
	loseCommit
	loseBeforeCommit
	delayCommit
	failRecheck
)

type requestFaultConn struct {
	dbtraffic.MySQLConn
	faults   *requestFaultConnector
	terminal bool
	detached bool
}

func (f *requestFaultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := f.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &requestFaultConn{MySQLConn: c.(dbtraffic.MySQLConn), faults: f}, nil
}
func (c *requestFaultConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	result, err := c.MySQLConn.ExecContext(ctx, q, args)
	if err == nil && strings.HasPrefix(q, "INSERT INTO codex_relay_requests") && c.faults.fault.CompareAndSwap(loseAdmission, 0) {
		return nil, driver.ErrBadConn
	}
	if strings.HasPrefix(q, "UPDATE codex_relay_requests SET") {
		c.terminal = true
	}
	return result, err
}
func (c *requestFaultConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(q, "finish_id") {
		c.faults.reads.Add(1)
		if c.faults.fault.CompareAndSwap(failRecheck, 0) {
			return nil, io.ErrUnexpectedEOF
		}
	}
	return c.MySQLConn.QueryContext(ctx, q, args)
}
func (c *requestFaultConn) BeginTx(ctx context.Context, opt driver.TxOptions) (driver.Tx, error) {
	tx, err := c.MySQLConn.BeginTx(ctx, opt)
	if err != nil {
		return nil, err
	}
	c.terminal = false
	return &requestFaultTx{tx, c}, nil
}

type requestFaultTx struct {
	driver.Tx
	c *requestFaultConn
}

func (c *requestFaultConn) Close() error {
	if c.detached {
		return nil
	}
	return c.MySQLConn.Close()
}

func (tx *requestFaultTx) Commit() error {
	if tx.c.terminal && tx.c.faults.fault.CompareAndSwap(delayCommit, failRecheck) {
		// The caller loses its connection but MySQL still owns the row lock.
		tx.c.detached = true
		tx.c.faults.pending = func() error {
			defer tx.c.MySQLConn.Close()
			return tx.Tx.Commit()
		}
		return driver.ErrBadConn
	}
	if tx.c.terminal && tx.c.faults.fault.CompareAndSwap(loseBeforeCommit, 0) {
		if err := tx.Tx.Rollback(); err != nil {
			return err
		}
		return driver.ErrBadConn
	}
	err := tx.Tx.Commit()
	if err == nil && tx.c.terminal && tx.c.faults.fault.CompareAndSwap(loseCommit, 0) {
		return driver.ErrBadConn
	}
	return err
}

func faultWriter(t *testing.T) (*store, *requestFaultConnector, *sql.DB) {
	t.Helper()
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
	faults := &requestFaultConnector{Connector: connector}
	pool := sql.OpenDB(faults)
	t.Cleanup(func() { pool.Close() })
	s, err := startTestStoreOnNode(t, pool, target, key, "writer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s, faults, db
}

func TestGroupRankingsDailyPendingCommitMySQL(t *testing.T) {
	s, faults, db := faultWriter(t)
	now := time.Now().UTC()
	day := beijingDay(now)
	faults.fault.Store(delayCommit)
	err := s.recordCodexRequest(responses.RequestRecord{ID: "delayed", StartedAt: now, FinishedAt: now, Status: "success"})
	if err == nil || faults.pending == nil || faults.fault.Load() != 0 {
		t.Fatal("expected unknown terminal and failed verification")
	}
	// Enter the same build barrier as midnight, without advancing the host clock.
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	done := make(chan error, 1)
	go func() {
		done <- s.daily.build(t.Context(), s.nodeID, day, true, func() error { return s.computeDay(t.Context(), day, true) })
	}()
	defer func() {
		if faults.pending != nil {
			faults.pending()
		}
	}()
	waitRankingBlocked(t, admin, "codex_relay_requests")
	if err := faults.pending(); err != nil {
		t.Fatal(err)
	}
	faults.pending = nil
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := db.QueryRow("SELECT complete AND requests=1 FROM codex_daily_state JOIN codex_daily_stats USING(node_id,start_day)").Scan(&ok); err != nil || !ok {
		t.Fatal("lost delayed terminal", err)
	}
}

func TestCodexRequestUncertainCommitMySQL(t *testing.T) {
	s, faults, db := faultWriter(t)
	peer := secondRelayTestStore(t, db)
	h := newHandler(s, false)
	calls := 0
	h.responses = responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://fixture.example/v1", StationID: 1, GroupID: 1, EgressMode: "direct"}, nil
	}, relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[]}`))}, nil
	}))
	var terminal responses.RequestRecord
	h.responses.SetRecorder(func(r responses.RequestRecord) error {
		if r.Status != "running" {
			terminal = r
		}
		return s.recordCodexRequest(r)
	})
	clientKey := rand.Text()
	for i, mode := range []int32{loseAdmission, loseCommit, loseBeforeCommit} {
		faults.fault.Store(mode)
		faults.reads.Store(0)
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5"}`))
		req.Header.Set("Authorization", "Bearer "+clientKey)
		req.Header.Set("Idempotency-Key", "ambiguous")
		res := callWeb(h, req, nil)
		if calls != i || faults.fault.Load() != 0 {
			t.Fatalf("mode=%d calls=%d fault not consumed=%v", mode, calls, faults.fault.Load() != 0)
		}
		if i == 0 {
			var n int
			if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_requests WHERE status='active' AND node_id='writer'").Scan(&n); err != nil || n != 1 || res.Code != 503 {
				t.Fatalf("unknown admission: active=%d HTTP=%d err=%v", n, res.Code, err)
			}
			if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_requests WHERE status='running' AND finished_at IS NULL").Scan(&n); err != nil || n != 0 {
				t.Fatalf("legacy recovery could see %d rows: %v", n, err)
			}
			continue
		}
		if res.Code != 200 || faults.reads.Load() != 1 {
			t.Fatalf("unknown commit: HTTP=%d verification reads=%d", res.Code, faults.reads.Load())
		}
		if err := s.recordCodexRequest(terminal); err != nil {
			t.Fatal(err)
		}
		if err := peer.recordCodexRequest(terminal); err == nil {
			t.Fatal("foreign callback accepted")
		}
		var n, seq int
		if err := db.QueryRow(`SELECT a.attempt_count,r.retry_attempt FROM codex_relay_requests r
 JOIN codex_relay_request_attempt_groups a USING(retry_group) WHERE r.id=? AND r.status='success'`, terminal.ID).Scan(&n, &seq); err != nil || n != i || seq != i {
			t.Fatalf("mode=%d committed=%d seq=%d err=%v", mode, n, seq, err)
		}
	}
	s.close()
	peer.close()
	if err := applyRequestRollback(t, db); err == nil {
		t.Fatal("rollback allowed an unconfirmed admission")
	}
	var untouched int
	if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_requests WHERE node_id='writer'").Scan(&untouched); err != nil || untouched != 3 {
		t.Fatalf("failed rollback lost ownership: %d %v", untouched, err)
	}
}

func TestCodexRequestFailureWritesMySQL(t *testing.T) {
	db := newTestDatabase(t)
	s, meter := meteredRequestStore(t, db)
	h := newHandler(s, false)
	var stop context.CancelFunc
	calls := 0
	h.responses = responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://fixture.example/v1", StationID: 1, GroupID: 1, EgressMode: "direct"}, nil
	}, relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			stop()
			return nil, context.Canceled
		}
		stream := strings.Repeat("data: {\"type\":\"response.output_text.delta\",\"delta\":\"chunk\"}\n\n", 1500)
		return &http.Response{Request: r, StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(io.MultiReader(strings.NewReader(stream), iotest.ErrReader(io.ErrUnexpectedEOF)))}, nil
	}))
	h.responses.SetRecorder(s.recordCodexRequest)
	for i, want := range []string{"error", "disconnected", "error"} {
		ctx, cancel := context.WithCancel(t.Context())
		stop = cancel
		req := httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", strings.NewReader(`{"model":"gpt-5","stream":true}`))
		req.Header.Set("Authorization", "Bearer "+rand.Text())
		if i == 0 {
			req.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF))
		}
		meter.Drain()
		callWeb(h, req, nil)
		cancel()
		var writes int64
		for _, row := range meter.Drain().Rows {
			if row.Kind == "write" && (row.Business == "requests" || row.Business == "cost") {
				writes += row.SQL
			}
		}
		var status string
		err := db.QueryRow("SELECT status FROM codex_relay_requests WHERE finished_at IS NOT NULL AND error IS NOT NULL ORDER BY started_at DESC LIMIT 1").Scan(&status)
		if err != nil || status != want || writes != 2 || calls != i {
			t.Fatalf("case %d writes=%d calls=%d status=%s err=%v", i, writes, calls, status, err)
		}
	}
}
