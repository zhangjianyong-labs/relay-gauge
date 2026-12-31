package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"hash/crc32"
	"strings"
	"sync"
	"time"

	"relaygauge/internal/dbtraffic"
)

const beijingOffset = 8 * time.Hour

func beijingDay(t time.Time) time.Time {
	return t.UTC().Add(beijingOffset).Truncate(24 * time.Hour).Add(-beijingOffset)
}

func dayName(t time.Time) string { return t.UTC().Add(beijingOffset).Format(time.DateOnly) }

type dailyRuntime struct {
	mu            sync.Mutex
	closedThrough time.Time
	writers       map[time.Time]*dailyWriters
	pending       map[time.Time][]string
	builds        map[dailyBuildKey]*dailyBuild
	openCountDay  time.Time
	openCount     int
}
type dailyBuildKey struct {
	node string
	day  time.Time
}
type dailyWriters struct {
	count int
	done  chan struct{}
}
type dailyBuild struct {
	done chan struct{}
	err  error
}

// Only today's terminals can omit durable invalidation. Register before
// borrowing a connection and release after COMMIT and outcome reconciliation.
// A new day's arrivals must not hide the previous day's outstanding writers.
func (d *dailyRuntime) register(start time.Time) (bool, func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	day := beijingDay(start)
	if !day.After(d.closedThrough) || !day.Equal(beijingDay(time.Now())) {
		return true, func() {}
	}
	if d.writers == nil {
		d.writers = make(map[time.Time]*dailyWriters)
	}
	w := d.writers[day]
	if w == nil {
		w = &dailyWriters{done: make(chan struct{})}
		d.writers[day] = w
	}
	w.count++
	return false, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		w.count--
		if w.count == 0 {
			delete(d.writers, day)
			close(w.done)
		}
	}
}

// Wake the ranking worker only after a material batch of current-day writes.
// Open-day reads remain exact from live details between these batches, so an
// ordinary request does not add a database read or a background poll.
func (d *dailyRuntime) noteOpenTerminal(start time.Time) bool {
	day := beijingDay(start)
	if !day.Equal(beijingDay(time.Now())) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.openCountDay.Equal(day) {
		d.openCountDay = day
		d.openCount = 0
	}
	d.openCount++
	if d.openCount < dailyOpenRefreshRows {
		return false
	}
	d.openCount %= dailyOpenRefreshRows
	return true
}

func (d *dailyRuntime) uncertain(start time.Time, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending == nil {
		d.pending = make(map[time.Time][]string)
	}
	day := beijingDay(start)
	d.pending[day] = append(d.pending[day], id)
}

// Called only after closing the day and draining its writers. Each point
// read takes just the request lock and releases it before any day lock.
// Retain the fence on timeout; a later build retries, never the upstream.
func (d *dailyRuntime) settle(ctx context.Context, conn *sql.Conn, day time.Time) error {
	d.mu.Lock()
	ids := d.pending[day]
	d.mu.Unlock()
	for _, id := range ids {
		var status string
		if err := conn.QueryRowContext(ctx, "SELECT status FROM codex_relay_requests WHERE id=? FOR SHARE", id).Scan(&status); err != nil {
			return err
		}
	}
	d.mu.Lock()
	delete(d.pending, day)
	d.mu.Unlock()
	return nil
}

// No database session or lock is held while draining writers or sharing
// another caller's result. Once closed, all new writes invalidate in SQL.
func (s *store) rebuildDay(ctx context.Context, day time.Time, force bool) error {
	if s.nodeID == "" || !day.Before(beijingDay(time.Now())) {
		return validationError("只能汇总本节点已结束的北京时间日期。")
	}
	return s.rebuildNodeDay(ctx, s.nodeID, day, force)
}

// Daily summaries for a closed owner/day are shared database history, not
// runtime state. Every node may repair them without changing the request's
// stored owner or synchronizing another node's live state.
func (s *store) rebuildNodeDay(ctx context.Context, nodeID string, day time.Time, force bool) error {
	if !day.Before(beijingDay(time.Now())) {
		return validationError("只能汇总已结束的北京时间日期。")
	}
	lock, err := s.namedLock(ctx, "daily-owner-day", nodeID+"/"+dayName(day), true)
	if err != nil {
		return err
	}
	defer lock.release()
	daily := &s.sharedDaily
	if nodeID != "" && nodeID == s.nodeID {
		daily = &s.daily
	}
	return daily.build(ctx, nodeID, day, true, func() error { return s.computeNodeDay(ctx, nodeID, day, force) })
}

const dailyOpenRefreshRows = 500

func (s *store) rebuildOpenNodeDay(ctx context.Context, nodeID string, day time.Time) error {
	if !day.Equal(beijingDay(time.Now())) {
		return validationError("只能汇总当前北京时间日期的未封账前缀。")
	}
	lock, err := s.namedLock(ctx, "daily-owner-day", nodeID+"/"+dayName(day), true)
	if err != nil {
		return err
	}
	defer lock.release()
	daily := &s.sharedDaily
	if nodeID != "" && nodeID == s.nodeID {
		daily = &s.daily
	}
	var covered time.Time
	var complete bool
	var revision, published, cursorRevision int64
	err = lock.conn.QueryRowContext(ctx, `SELECT s.complete,s.revision,s.published_revision,c.revision,c.covered_before
 FROM codex_daily_state s JOIN codex_daily_coverage c USING(node_id,start_day)
 WHERE s.node_id=? AND s.start_day=?`, nodeID, dayName(day)).Scan(&complete, &revision, &published, &cursorRevision, &covered)
	if err == nil && complete && revision == published && cursorRevision == published {
		var pending int64
		if err := lock.conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM codex_relay_requests r`+dailyOwnerJoin+`
 WHERE `+dailyOwner+`=? AND r.started_at>=? AND r.started_at<? AND `+codexTerminalSQL,
			nodeID, covered, day.Add(24*time.Hour)).Scan(&pending); err != nil {
			return err
		}
		if pending < dailyOpenRefreshRows {
			return nil
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return daily.build(ctx, nodeID, day, false, func() error {
		through := time.Now().UTC().Add(-storeTimeout).Truncate(time.Microsecond)
		return s.computeDailyNodeDay(ctx, nodeID, day, true, through)
	})
}

func (d *dailyRuntime) build(ctx context.Context, nodeID string, day time.Time, closeWrites bool, compute func() error) error {
	key := dailyBuildKey{node: nodeID, day: day}
	d.mu.Lock()
	if b := d.builds[key]; b != nil {
		d.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-b.done:
			return b.err
		}
	}
	if d.builds == nil {
		d.builds = make(map[dailyBuildKey]*dailyBuild)
	}
	b := &dailyBuild{done: make(chan struct{})}
	d.builds[key] = b
	if closeWrites && day.After(d.closedThrough) {
		d.closedThrough = day
	}
	writers := d.writers[day]
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.builds, key)
		close(b.done)
		d.mu.Unlock()
	}()
	if writers != nil {
		select {
		case <-ctx.Done():
			b.err = ctx.Err()
			return b.err
		case <-writers.done:
		}
	}
	b.err = compute()
	return b.err
}

const dailyStatsDDL = `CREATE TABLE IF NOT EXISTS codex_daily_stats(
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 start_day DATE NOT NULL, part INT NOT NULL, parts INT NOT NULL, requests BIGINT NOT NULL,
 station_id BIGINT NOT NULL, group_id BIGINT NOT NULL, model BLOB NOT NULL,
 protocol VARBINARY(64) NOT NULL, currency VARBINARY(64) NOT NULL, data MEDIUMBLOB NOT NULL, data_crc INT UNSIGNED NOT NULL DEFAULT 0,
 PRIMARY KEY(node_id,start_day,part), KEY by_date(start_day,node_id)
) ENGINE=InnoDB`

// Open-day summaries cover only requests that started before covered_before.
// The independent cursor keeps this partial boundary out of the existing
// request and summary schemas and is published with the same state revision.
const dailyCoverageDDL = `CREATE TABLE IF NOT EXISTS codex_daily_coverage(
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 start_day DATE NOT NULL, covered_before DATETIME(6) NOT NULL, revision BIGINT NOT NULL,
 PRIMARY KEY(node_id,start_day)
) ENGINE=InnoDB`

const dailyScanDDL = `CREATE TABLE IF NOT EXISTS codex_daily_scan_boundary(
 id TINYINT NOT NULL PRIMARY KEY, scanned_before DATETIME NOT NULL
) ENGINE=InnoDB`

func (s *store) computeDay(parent context.Context, day time.Time, force bool) error {
	return s.computeNodeDay(parent, s.nodeID, day, force)
}

func (s *store) computeNodeDay(parent context.Context, nodeID string, day time.Time, force bool) error {
	return s.computeDailyNodeDay(parent, nodeID, day, force, time.Time{})
}

func (s *store) computeDailyNodeDay(parent context.Context, nodeID string, day time.Time, force bool, coveredBefore time.Time) error {
	daily := &s.sharedDaily
	if nodeID != "" && nodeID == s.nodeID {
		daily = &s.daily
	}
	ctx, cancel := context.WithTimeout(dbtraffic.Ranking.Context(parent), storeTimeout)
	defer cancel()
	db := s.rankingDB
	if db == nil {
		db = s.db
	}
	if s.poolFallback {
		ctx = dbtraffic.PoolFallback.Context(ctx)
	}
	conn, release, err := s.borrow(ctx, db, true)
	if err != nil {
		return err
	}
	defer release()
	defer conn.Close()
	if s.guard == nil {
		if err := s.target.checkConnection(ctx, conn); err != nil {
			return err
		}
	}
	if err := daily.settle(ctx, conn, day); err != nil {
		return err
	}
	id, date := nodeID, dayName(day)
	// Commit the incomplete marker separately. Crashes or failed publications
	// leave a recoverable day, never a mixture of new and old parts.
	_, err = conn.ExecContext(ctx, `INSERT INTO codex_daily_state(node_id,start_day) VALUES(?,?)
 ON DUPLICATE KEY UPDATE complete=IF(? OR published_revision<>revision
 OR EXISTS(SELECT 1 FROM codex_daily_coverage WHERE node_id=? AND start_day=?) OR NOT EXISTS
 (SELECT 1 FROM codex_daily_stats p WHERE p.node_id=? AND p.start_day=? GROUP BY p.node_id,p.start_day HAVING `+intactDay+`),FALSE,complete)`, id, date, force, id, date, id, date)
	if err != nil {
		return err
	}
	read, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer read.Rollback()
	var revision int64
	to := day.Add(24 * time.Hour)
	if !coveredBefore.IsZero() {
		to = coveredBefore
	}
	// Another node may have started a terminal write before the cutoff
	// and be committing without invalidation. Check its admission in the
	// aggregation snapshot. Leave the state incomplete until a later pass.
	var complete bool
	var pending sql.NullTime
	err = read.QueryRowContext(ctx, `SELECT revision,complete,(
 SELECT MIN(started_at) FROM codex_relay_requests WHERE node_id=? AND status='active' AND started_at>=? AND started_at<?)
 FROM codex_daily_state WHERE node_id=? AND start_day=?`, id, day, to, id, date).Scan(&revision, &complete, &pending)
	if err != nil || complete {
		return err
	}
	if pending.Valid && coveredBefore.IsZero() {
		if force {
			return validationError("当天仍有在途请求，请稍后重算。")
		}
		return nil
	}
	if pending.Valid {
		// An open prefix can still cover work before the first active row.
		to, coveredBefore = pending.Time, pending.Time
	}
	parts, err := aggregateDaily(ctx, read, dailyRange{node: id, unowned: id == "", from: day, to: to, pricing: true}, false)
	if err != nil {
		return err
	}
	if err = read.Commit(); err != nil {
		return err
	}
	// Encode before taking any locks. Publication takes only the state row
	// then its parts, never request or price locks.
	// An explicit empty part distinguishes a successfully computed zero
	// from a partial restore that lost all parts.
	var values [][]any
	if len(parts) == 0 {
		values = append(values, []any{id, date, 0, 1, 0, 0, 0, "", "", "", "", 0})
	}
	for i := range parts {
		p := &parts[i]
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		values = append(values, []any{id, date, i, len(parts), p.Stats.Total, p.Station, p.Group, p.Model, p.Protocol, p.Currency, raw, crc32.ChecksumIEEE(raw)})
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE codex_daily_state SET complete=TRUE,published_revision=revision
 WHERE node_id=? AND start_day=? AND revision=? AND NOT complete`, id, date, revision)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("汇总期间明细已变化，请重算")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM codex_daily_stats WHERE node_id=? AND start_day=?", id, date); err != nil {
		return err
	}
	for len(values) > 0 {
		n := min(len(values), 100)
		args := make([]any, 0, n*12)
		for _, v := range values[:n] {
			args = append(args, v...)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO codex_daily_stats(node_id,start_day,part,parts,requests,station_id,group_id,model,protocol,currency,data,data_crc) VALUES `+
			strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?,?,?,?,?,?),", n), ","), args...)
		if err != nil {
			return err
		}
		values = values[n:]
	}
	if coveredBefore.IsZero() {
		if _, err := tx.ExecContext(ctx, "DELETE FROM codex_daily_coverage WHERE node_id=? AND start_day=?", id, date); err != nil {
			return err
		}
	} else if _, err := tx.ExecContext(ctx, `INSERT INTO codex_daily_coverage(node_id,start_day,covered_before,revision)
 VALUES(?,?,?,?) ON DUPLICATE KEY UPDATE covered_before=VALUES(covered_before),revision=VALUES(revision)`, id, date, coveredBefore, revision); err != nil {
		return err
	}
	return tx.Commit()
}
