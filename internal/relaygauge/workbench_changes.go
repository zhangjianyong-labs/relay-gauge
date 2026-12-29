package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// History revisions are shared. Keep writing the legacy config counter for
// compatibility, but report only this node's published catalog revision.
const (
	configChanged  = `UPDATE workbench_versions SET config=config+1 WHERE id=1`
	worksChanged   = `UPDATE workbench_versions SET works=works+1 WHERE id=1`
	reviewsChanged = `UPDATE workbench_versions SET reviews=reviews+1 WHERE id=1`
)

type workbenchMonitor struct {
	mu                                                   sync.Mutex
	changes                                              chan struct{}
	revision                                             uint64
	reads                                                map[string]*workbenchFlight
	bell                                                 notificationSummary
	desktop                                              map[string]int64
	works, reviews, prices, requests, fingerprintResults uint64
}

func (s *store) workbenchWrite(parent context.Context, change string, action func(context.Context, *sql.Tx) error) error {
	if change == configChanged {
		return s.editStations(parent, func(ctx context.Context, tx *sql.Tx, _, _ *nodeConfig) error { return action(ctx, tx) })
	}
	err := s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		if err := action(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, change)
		return err
	})
	if err == nil {
		s.workbench.advance(&s.workbench.works)
	}
	return err
}

func (s *store) editStations(parent context.Context, action func(context.Context, *sql.Tx, *nodeConfig, *nodeConfig) error) error {
	return s.editConfig(parent, configStations|configEgress, func(ctx context.Context, tx *sql.Tx, local, db *nodeConfig) error {
		if err := allowEndpointWrites(ctx, tx); err != nil {
			return err
		}
		if err := action(ctx, tx, local, db); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, configChanged)
		return err
	})
}

func (s *store) signalWorkbench() {
	s.workbench.advance(nil)
}

func (m *workbenchMonitor) advance(topic *uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if topic != nil {
		(*topic)++
	}
	m.signalLocked()
}

func (m *workbenchMonitor) signalLocked() {
	m.revision++
	if m.changes != nil {
		close(m.changes)
		m.changes = nil
	}
}

func (m *workbenchMonitor) watch() (<-chan struct{}, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.changes == nil {
		m.changes = make(chan struct{})
	}
	return m.changes, m.revision
}

func (h *benchmarkHandler) workbenchEvents(w http.ResponseWriter, r *http.Request) {
	s := h.workspace
	flusher, ok := w.(http.Flusher)
	if !ok || s == nil || s.ctx == nil || s.ctx.Err() != nil {
		writeError(w, 503, "工作台事件暂不可用。")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	var sent uint64
	name := "ready"
	for h.active(sessionToken(r)) {
		ch, revision := s.workbench.watch()
		// A tick and a publication may be ready together.
		if name == "heartbeat" && revision != sent {
			name = "change"
		}
		sent = revision
		if err := writeActiveRequestEvent(w, flusher, name, revision); err != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			name = "heartbeat"
		case <-ch:
			name = "change"
		}
	}
}

type workbenchQuery func(context.Context, *sql.Tx) (any, error)

func (s *store) workbenchRead(r *http.Request, read workbenchQuery) (any, error) {
	u := *r.URL
	if u.Path == "/api/workbench/config" {
		return s.configView()
	}
	if u.Path == "/api/workbench/changes" {
		return s.workChanges()
	}
	return s.shareWorkbenchRead(r, func(ctx context.Context, _ uint64) (any, error) {
		return pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (any, error) {
			return s.workbenchSession(ctx, conn, u, read)
		})
	})
}

// All authenticated workbench readers have the same administrator scope. The
// monitor belongs to one store/node; never retain results beyond the flight.
func (s *store) shareWorkbenchRead(r *http.Request, read func(context.Context, uint64) (any, error)) (any, error) {
	if s.ctx == nil || s.ctx.Err() != nil {
		return nil, errStoreUnavailable
	}
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	m := &s.workbench
	m.mu.Lock()
	rev := m.revision
	key := strconv.FormatUint(rev, 10) + ":" + r.URL.Path + "?" + r.URL.Query().Encode()
	if m.reads == nil {
		m.reads = make(map[string]*workbenchFlight)
	}
	f := m.reads[key]
	refresh := workspaceRefresh(r)
	if f == nil || refresh && !f.refresh {
		// Keep request values but give each caller its own deadline. The shared
		// read ends at the store timeout or when the last waiter departs.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), storeTimeout)
		f = &workbenchFlight{refresh: refresh, done: make(chan struct{}), cancel: cancel}
		m.reads[key] = f
		go func() {
			defer cancel()
			stop := context.AfterFunc(s.ctx, cancel)
			defer stop()
			f.run(ctx, rev, read)
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.reads[key] == f {
				delete(m.reads, key)
			}
			close(f.done)
		}()
	}
	f.waiters++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		f.waiters--
		if f.waiters == 0 {
			// A refresh may have replaced this flight. Stop the abandoned
			// read without detaching its replacement.
			if m.reads[key] == f {
				delete(m.reads, key)
			}
			f.cancel()
		}
	}()
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-s.ctx.Done():
		return nil, errStoreUnavailable
	case <-f.done:
		if f.panicValue != nil {
			panic(f.panicValue)
		}
		if s.ctx.Err() != nil {
			return nil, errStoreUnavailable
		}
		return f.value, f.err
	}
}

// Forward panics to the waiting HTTP handlers rather than terminating the process.
func (f *workbenchFlight) run(ctx context.Context, revision uint64, read func(context.Context, uint64) (any, error)) {
	defer func() { f.panicValue = recover() }()
	f.value, f.err = read(ctx, revision)
}

type workbenchFlight struct {
	refresh    bool
	panicValue any
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	value      any
	err        error
}

// Both a borrowed connection and its read-only transaction can run the
// identity check and single-statement workbench reads.
type workbenchReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type workbenchSettings struct {
	autocommit bool
	isolation  string
}

func (s *store) workbenchSession(ctx context.Context, conn *sql.Conn, u url.URL, read workbenchQuery) (any, error) {
	var single func(workbenchReader) (any, error)
	switch u.Path {
	case "/api/workbench/summary":
		single = func(db workbenchReader) (any, error) { return workSummary(ctx, db, u.Query()) }
	case "/api/workbench/filter":
		single = func(db workbenchReader) (any, error) { return workFilter(ctx, db, u.Query().Get("history_group")) }
	}
	var settings workbenchSettings
	err := s.checkWorkbenchSession(ctx, conn, &settings)
	if !settings.autocommit {
		// Never return an implicit transaction to the pool, even on rejection.
		defer discardConnection(conn)
	}
	if err != nil {
		return nil, err
	}
	canReadCommittedSnapshot := settings.autocommit && (settings.isolation == "READ-COMMITTED" || settings.isolation == "REPEATABLE-READ")
	if single != nil && canReadCommittedSnapshot {
		return single(conn)
	}
	if !settings.autocommit {
		// End the identity read before BeginTx sets the next isolation level.
		if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
			return nil, err
		}
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if !canReadCommittedSnapshot {
		// The initial identity read may have used a stale or dirty snapshot.
		if err := s.checkWorkbenchSession(ctx, tx, nil); err != nil {
			return nil, err
		}
	}
	if single != nil {
		return single(tx)
	}
	return read(ctx, tx)
}

func (s *store) checkWorkbenchSession(ctx context.Context, db workbenchReader, settings *workbenchSettings) error {
	var server, database, account, id string
	var sealed []byte
	query := `SELECT @@server_uuid,DATABASE(),CURRENT_USER(),database_id,key_check`
	dest := []any{&server, &database, &account, &id, &sealed}
	if settings != nil {
		query += `,@@autocommit,@@transaction_isolation`
		dest = append(dest, &settings.autocommit, &settings.isolation)
	}
	err := db.QueryRowContext(ctx, query+`
 FROM relaygauge_database_identity WHERE id=1`).Scan(dest...)
	if err != nil {
		if disconnected(err) {
			return err
		}
		if (errors.Is(err, sql.ErrNoRows) || missingTable(err)) && s.guard != nil {
			return s.guard.reject(errIdentityMissing)
		}
		return errStoreUnavailable
	}
	if err = s.target.matchConnection(server, database, account); err != nil {
		return s.guard.reject(err)
	}
	if err = s.matchIdentity(s.target, id, sealed); err != nil {
		return s.guard.reject(err)
	}
	return nil
}

// Read the marker first: if a producer races this snapshot its newer
// revision will still trigger a follow-up. Never hold mu across queueMu.
func (s *store) workChanges() (any, error) {
	m := &s.workbench
	m.mu.Lock()
	data := map[string]any{
		"revision": m.revision, "works": m.works, "reviews": m.reviews,
		"prices": m.prices, "fingerprint_results": m.fingerprintResults,
		"notifications": m.bell, "requests": m.requests,
	}
	m.mu.Unlock()
	c, err := s.currentConfig()
	if err != nil {
		return nil, err
	}
	data["config"] = c.catalogRevision
	for key, v := range s.localDetections() {
		data[key] = v
	}
	return data, nil
}
