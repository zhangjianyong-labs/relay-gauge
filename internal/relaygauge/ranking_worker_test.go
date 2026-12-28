package relaygauge

import (
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

func rankingTestAdmin(t *testing.T, db *sql.DB) *sql.DB {
	t.Helper()
	cfg := mysqlTestAdminConfig(t)
	if err := db.QueryRow("SELECT DATABASE()").Scan(&cfg.DBName); err != nil || !strings.HasPrefix(cfg.DBName, "pelican_test_") {
		t.Fatal("expected disposable test schema")
	}
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	return admin
}

func rankingBackfillFixture(t *testing.T, count int) (*store, *sql.DB) {
	t.Helper()
	s, db := openRelayTestStore(t)
	group := rankingWriteTarget(t, s, db).GroupID
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status)
 WITH RECURSIVE n AS (SELECT 1 i UNION ALL SELECT i+1 FROM n WHERE i<?)
 SELECT CONCAT('fill-',i),'gpt-write-fill',?,'fixture',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6),'success' FROM n`, count, group); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,cached_tokens)
 SELECT id,'responses','fixture',100000,10000,50000 FROM codex_relay_requests`,
		`INSERT INTO codex_relay_request_costs(request_id,group_multiplier) SELECT id,1 FROM codex_relay_requests`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	s.rankingDB, s.rankingSummary = db, true
	return s, db
}

func TestGroupRankingsBackfillLockOrderMySQL(t *testing.T) {
	s, db := rankingBackfillFixture(t, 201)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	var writers sync.WaitGroup
	defer writers.Wait() // Roll back the blocker first on test failure.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE codex_relay_request_costs SET standard_amount='77' WHERE request_id='fill-1'`); err != nil {
		t.Fatal(err)
	}
	writers.Go(func() {
		if ran, err := s.runPriceBatch(s.backfillPrices); err != nil || ran == 0 {
			t.Errorf("first price batch processed=%d: %v", ran, err)
		}
	})
	waitRankingBlocked(t, admin, "codex_relay_request_costs")
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	writers.Wait()
	if t.Failed() {
		return
	}
	var filled int
	if err := db.QueryRow("SELECT COUNT(*) FROM official_price_backfills").Scan(&filled); err != nil || filled != 199 {
		t.Fatalf("processed %d: %v", filled, err)
	}
	// A concurrent price made the first candidate ineligible. The remaining
	// page still has work, and that price must not be overwritten.
	if ran, err := s.runPriceBatch(s.backfillPrices); err != nil || ran == 0 {
		t.Fatalf("second price batch processed=%d: %v", ran, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_request_costs
 WHERE standard_amount=IF(request_id='fill-1','77','1.2')`).Scan(&n); err != nil || n != 201 {
		t.Fatalf("correct prices=%d want 201: %v", n, err)
	}

	if err := compareRankingWindows(t.Context(), db, false); err != nil {
		t.Fatal(err)
	}
}

// Synchronize real transactions, without sleeping to guess their order.
func waitRankingBlocked(t *testing.T, admin *sql.DB, table string) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var blocked bool
		if err := admin.QueryRow(`SELECT EXISTS(SELECT 1 FROM performance_schema.data_lock_waits w
 JOIN performance_schema.data_locks l ON w.requesting_engine_lock_id=l.engine_lock_id
 WHERE l.OBJECT_SCHEMA=DATABASE() AND l.OBJECT_NAME=?)`, table).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			return
		}
	}
	t.Fatalf("expected concurrent writer waiting on %s", table)
}

func TestGroupRankingsBackfillLateCostMySQL(t *testing.T) {
	s, db := rankingBackfillFixture(t, 2)
	if _, err := db.Exec(`DELETE FROM codex_relay_request_costs WHERE request_id='fill-1'`); err != nil {
		t.Fatal(err)
	}

	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	// Hold the second cost until the first, missing one has been read. RC
	// allows the same transaction to insert the first cost before committing.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	defer writers.Wait()
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE codex_relay_request_costs SET group_multiplier=2 WHERE request_id='fill-2'`); err != nil {
		t.Fatal(err)
	}
	var batchErr error
	writers.Go(func() { _, batchErr = s.runPriceBatch(s.backfillPrices) })
	waitRankingBlocked(t, admin, "codex_relay_request_costs")
	if _, err := tx.Exec(`INSERT INTO codex_relay_request_costs(request_id,standard_amount) VALUES ('fill-1','0')`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	writers.Wait()
	var intact bool
	if err := db.QueryRow(`SELECT standard_amount='0' AND price_version IS NULL
	 FROM codex_relay_request_costs WHERE request_id='fill-1'`).Scan(&intact); err != nil || !intact {
		t.Fatalf("lost concurrent zero price: %v", err)
	}
	requireRankingMySQLError(t, batchErr, 1062)
	checkRollback := func() {
		t.Helper()
		if err := db.QueryRow(`SELECT NOT EXISTS(SELECT 1 FROM official_price_backfills)
		 AND NOT EXISTS(SELECT 1 FROM codex_cache_estimates) AND NOT EXISTS(SELECT 1 FROM codex_daily_state)
		 AND (SELECT standard_amount IS NULL FROM codex_relay_request_costs WHERE request_id='fill-2')
		`).Scan(&intact); err != nil || !intact {
			t.Fatalf("price batch did not roll back: %v", err)
		}
	}
	checkRollback()
	// Fail the final invalidation, after all price and cache writes have succeeded.
	if _, err := admin.Exec(`CREATE TRIGGER reject_invalidation BEFORE INSERT ON codex_daily_state
	 FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'`); err != nil {
		t.Fatal(err)
	}
	_, err = s.runPriceBatch(s.backfillPrices)
	requireRankingMySQLError(t, err, 1644)
	checkRollback()
	if _, err := admin.Exec(`DROP TRIGGER reject_invalidation`); err != nil {
		t.Fatal(err)
	}
	if ran, err := s.runPriceBatch(s.backfillPrices); err != nil || ran == 0 {
		t.Fatalf("retry processed=%d: %v", ran, err)
	}
	if err := db.QueryRow(`SELECT (SELECT GROUP_CONCAT(request_id) FROM official_price_backfills)='fill-2'
	 AND (SELECT standard_amount='0' FROM codex_relay_request_costs WHERE request_id='fill-1')
	`).Scan(&intact); err != nil || !intact {
		t.Fatalf("retry failed to preserve late zero price: %v", err)
	}

	if err := compareRankingWindows(t.Context(), db, false); err != nil {
		t.Fatal(err)
	}
}

func requireRankingMySQLError(t *testing.T, err error, code uint16) {
	t.Helper()
	var server *mysql.MySQLError
	if !errors.As(err, &server) || server.Number != code {
		t.Fatalf("expected MySQL error %d, got %v", code, err)
	}
}

// Block the consistent aggregation (not the state lock) after reading the
// revision. A peer can still finish a real price backfill in this window.
func TestGroupRankingsConcurrentBackfillMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := rankingWriteTarget(t, a, db).GroupID
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	date := dayName(day)
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{"INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status) VALUES ('old','gpt-write-fill',?,'fixture',?,?,'success')", []any{group, day, day.Add(time.Second)}},
		{"INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES ('old',?)", []any{a.nodeID}},
		{"INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,cached_tokens) VALUES ('old','responses','fixture',100000,10000,50000)", nil},
		{"INSERT INTO codex_relay_request_costs(request_id,group_multiplier) VALUES ('old',1)", nil},
	} {
		if _, err := db.Exec(stmt.sql, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	rebuildErr := duringDailySnapshot(t, db, a, day, func() {
		if n, err := b.runPriceBatch(b.backfillPrices); err != nil || n != 1 {
			t.Fatalf("peer backfilled %d: %v", n, err)
		}
	})
	var pending bool
	if err := db.QueryRow("SELECT COUNT(*)=1 AND MAX(node_id)=? AND MAX(start_day)=? AND MAX(revision)=1 AND NOT MAX(complete) FROM codex_daily_state", a.nodeID, date).Scan(&pending); err != nil || !pending || rebuildErr == nil {
		t.Fatalf("lost peer invalidation: query=%v rebuild=%v", err, rebuildErr)
	}
	for range 2 {
		var ranked groupRankings
		historyReader(t, a)("/api/group-rankings?period=all&page_size=5", true, 200, &ranked)
		if len(ranked.Groups) != 1 || ranked.Groups[0].EstimatedCount != 1 {
			t.Fatal("lost or duplicated backfilled sample")
		}
		if err := a.rebuildDay(t.Context(), day, true); err != nil {
			t.Fatal(err)
		}
	}
}

// Hold the first detail read after the revision read pins the RR snapshot.
func duringDailySnapshot(t *testing.T, db *sql.DB, a *store, day time.Time, mutate func()) error {
	t.Helper()
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	blocker, err := admin.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	if _, err = blocker.ExecContext(t.Context(), "LOCK TABLES codex_relay_interruptions WRITE"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	defer blocker.ExecContext(t.Context(), "UNLOCK TABLES")
	var rebuildErr error
	wg.Go(func() { rebuildErr = a.rebuildDay(t.Context(), day, true) })
	for deadline := time.Now().Add(4 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var blocked bool
		if err := admin.QueryRow("SELECT EXISTS(SELECT 1 FROM performance_schema.metadata_locks WHERE OBJECT_SCHEMA=DATABASE() AND OBJECT_NAME='codex_relay_interruptions' AND LOCK_STATUS='PENDING')").Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("aggregation did not reach snapshot read")
		}
	}
	mutate()
	if _, err = blocker.ExecContext(t.Context(), "UNLOCK TABLES"); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	return rebuildErr
}
