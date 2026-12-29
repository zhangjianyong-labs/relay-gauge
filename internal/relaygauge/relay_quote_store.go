package relaygauge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"maps"
	"regexp"
	"slices"
	"sync"
	"time"

	"relaygauge/internal/responses"
)

const (
	quoteInterval  = int64(6 * time.Hour / time.Millisecond)
	quoteCooldown  = int64(30 * time.Minute / time.Millisecond)
	quoteLease     = 2 * time.Minute
	quoteChecksDDL = `CREATE TABLE IF NOT EXISTS relay_quote_checks (
 connection_id BIGINT PRIMARY KEY, revision BIGINT NOT NULL, checked_ms BIGINT NOT NULL DEFAULT 0,
 due_ms BIGINT NOT NULL DEFAULT 0, cooldown_ms BIGINT NOT NULL DEFAULT 0,
 reason VARCHAR(24) NOT NULL, failure VARCHAR(40) NOT NULL DEFAULT '',
 task_id CHAR(32) NOT NULL DEFAULT '', lease_ms BIGINT NOT NULL DEFAULT 0,
 changed INT NOT NULL DEFAULT 0, verified INT NOT NULL DEFAULT 0
 ) ENGINE=InnoDB`
	quoteChangesDDL = `CREATE TABLE IF NOT EXISTS relay_quote_changes (
 id BIGINT AUTO_INCREMENT PRIMARY KEY, connection_id BIGINT NOT NULL, group_id BIGINT NOT NULL,
 previous DECIMAL(18,8), multiplier DECIMAL(18,8) NOT NULL,
 source VARCHAR(24) NOT NULL, updated_at DATETIME(6) NOT NULL,
 KEY quote_history(connection_id,id)
 ) ENGINE=InnoDB`
)

// Both full sync and read-only checks use the same transaction as station_groups.
func saveRelayQuote(ctx context.Context, tx *sql.Tx, conn, group int64, value float64, source string) (bool, error) {
	var old sql.NullFloat64
	if err := tx.QueryRowContext(ctx, "SELECT (SELECT multiplier FROM relay_group_quotes WHERE group_id=? FOR UPDATE)", group).Scan(&old); err != nil {
		return false, err
	}
	if old.Valid && old.Float64 == value {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO relay_quote_changes(connection_id,group_id,previous,multiplier,source,updated_at)
  VALUES(?,?,?,?,?,UTC_TIMESTAMP(6))`, conn, group, old, value, source); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO relay_group_quotes(group_id,multiplier) VALUES (?,?)
 ON DUPLICATE KEY UPDATE multiplier=VALUES(multiplier)`, group, value); err != nil {
		return false, err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO relay_quote_times(group_id,multiplier,updated_at)
 VALUES (?,?,UTC_TIMESTAMP(6)) ON DUPLICATE KEY UPDATE multiplier=VALUES(multiplier),updated_at=VALUES(updated_at)`, group, value)
	return true, err
}

func saveFullSyncQuote(ctx context.Context, tx *sql.Tx, c relayConnection, group int64, value float64) error {
	_, err := saveRelayQuote(ctx, tx, c.ID, group, value, "sync")
	return err
}

type quoteStatus struct {
	relaySyncBrowserTask
	Personal   bool         `json:"personal"`
	Checked    int64        `json:"checked_ms"`
	Due        int64        `json:"due_ms"`
	Cooldown   int64        `json:"cooldown_ms"`
	Reason     string       `json:"reason"`
	Failure    string       `json:"failure,omitempty"`
	Running    bool         `json:"running"`
	Deviation  bool         `json:"deviation"`
	Ready      bool         `json:"ready"`
	Overdue    bool         `json:"overdue"`
	Changed    int          `json:"changed"`
	Verified   int          `json:"verified"`
	LastChange *quoteChange `json:"last_change,omitempty"`
}
type quoteChange struct {
	GroupID    int64   `json:"group_id"`
	Name       string  `json:"name"`
	Previous   float64 `json:"previous"`
	Multiplier float64 `json:"multiplier"`
	At         int64   `json:"at_ms"`
	Source     string  `json:"source"`
}

// One row per imported connection. Credentials stay sealed until a check
// actually starts. Only the latest historical change is needed by the UI.
type quoteSite struct {
	station    int64
	sealed     sql.NullString
	issue      bool
	lastChange *quoteChange
}

func (c *nodeConfig) readQuoteSites(ctx context.Context, tx *sql.Tx) error {
	c.quoteSites = make(map[int64]quoteSite)
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.station_id,COALESCE(a.ciphertext,n.ciphertext),COALESCE(a.issue,n.issue,'')<>'',
        COALESCE(h.group_id,0),COALESCE(h.previous,0),COALESCE(h.multiplier,0),
        COALESCE(TIMESTAMPDIFF(MICROSECOND,'1970-01-01',h.updated_at) DIV 1000,0),COALESCE(h.source,'')
        FROM relay_connections r
        LEFT JOIN relay_newapi_access a ON a.connection_id=r.id AND r.provider=?
        LEFT JOIN relay_nexotoken_access n ON n.connection_id=r.id AND r.provider=?
        LEFT JOIN relay_quote_changes h ON h.id=(SELECT x.id FROM relay_quote_changes x JOIN station_groups g ON g.id=x.group_id
            WHERE x.connection_id=r.id AND x.previous IS NOT NULL ORDER BY x.id DESC LIMIT 1)
        WHERE r.station_id IS NOT NULL AND EXISTS(SELECT 1 FROM relay_group_bindings b WHERE b.connection_id=r.id)`,
		browserNewAPIProvider, nexoTokenBrowserSite.provider)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var site quoteSite
		var change quoteChange
		if err := rows.Scan(&id, &site.station, &site.sealed, &site.issue, &change.GroupID, &change.Previous, &change.Multiplier, &change.At, &change.Source); err != nil {
			return err
		}
		if change.GroupID != 0 {
			site.lastChange = &change
		}
		c.quoteSites[id] = site
	}
	return rows.Err()
}

func (c *nodeConfig) quoteConnection(id int64) (relayConnection, bool) {
	site, ok := c.quoteSites[id]
	conn := c.connections[site.station]
	if !ok || conn.ID != id {
		return relayConnection{}, false
	}
	conn.Personal = site.sealed.Valid
	conn.Name = c.stations[site.station].Name
	_, ok = browserRelaySiteForConnection(conn)
	return conn, ok
}

type quoteRuntime struct {
	mu       sync.Mutex
	stations map[int64]stationQuote
	clock    func() time.Time
}

func (r *quoteRuntime) now() int64 {
	if r.clock != nil {
		return r.clock().UnixMilli()
	}
	return time.Now().UnixMilli()
}

type stationQuote struct {
	status   quoteStatus
	revision int64
	job      *quoteJob
}

type quoteJob struct {
	taskID    string
	expires   int64
	conn      relayConnection
	sealed    sql.NullString
	reason    string
	groups    map[int64]quoteBinding
	finishing bool
}

// Drop expired browser work and obsolete associations on workspace reads.
// Even an abandoned task must not retain a removed site's sealed credential.
func (r *quoteRuntime) prune(config *nodeConfig, now int64) {
	for id, state := range r.stations {
		c, ok := config.quoteConnection(id)
		if !ok || state.revision != c.Revision {
			delete(r.stations, id)
		} else if job := state.job; job != nil && !job.finishing && job.expires <= now {
			state.job = nil
			r.stations[id] = state
		}
	}
}

// Callers hold quotes.mu only for in-memory state, never for MySQL or HTTP.
func (s *store) quoteStatusLocked(config *nodeConfig, c relayConnection, now int64) quoteStatus {
	site, _ := browserRelaySiteForConnection(c)
	source := config.quoteSites[c.ID]
	state := s.quotes.stations[c.ID]
	q := state.status
	q.relaySyncBrowserTask = relaySyncBrowserTask{ConnectionID: c.ID, StationID: c.StationID, StationName: c.Name, SiteID: site.id, Origin: site.origin}
	q.Personal = c.Personal
	q.LastChange = nil
	if source.lastChange != nil {
		change := *source.lastChange
		change.Name = config.groups[change.GroupID].Name
		q.LastChange = &change
	}
	if source.issue {
		q.Failure = "token"
	} else if q.Failure == "token" {
		q.Failure = ""
		q.Due = 0
		q.Cooldown = 0
	}
	q.Running = state.job != nil
	q.Overdue = q.Checked == 0 || q.Checked+quoteInterval <= now
	q.Deviation = s.hasQuoteHint(c, q.Checked) && !q.Overdue
	paused := q.Failure == "token" || q.Failure == "login_required" || q.Failure == "permission_required" || q.Failure == "account_changed" ||
		q.Failure == "device_verification_required" || q.Failure == "site_permission_denied"
	q.Ready = !paused && !q.Running && now >= q.Cooldown && (q.Due <= now || q.Deviation)
	return q
}

func (s *store) quoteStatuses() ([]quoteStatus, error) {
	s.quotes.mu.Lock()
	defer s.quotes.mu.Unlock()
	config, err := s.currentConfig()
	if err != nil {
		return nil, err
	}
	result := make([]quoteStatus, 0, len(config.quoteSites))
	now := s.quotes.now()
	s.quotes.prune(config, now)
	for _, id := range slices.Sorted(maps.Keys(config.quoteSites)) {
		if c, ok := config.quoteConnection(id); ok {
			result = append(result, s.quoteStatusLocked(config, c, now))
		}
	}
	return result, nil
}

func (s *store) recordSyncQuote(id, revision int64) {
	s.quotes.mu.Lock()
	defer s.quotes.mu.Unlock()
	now := s.quotes.now()
	if s.quotes.stations == nil {
		s.quotes.stations = make(map[int64]stationQuote)
	}
	s.quotes.stations[id] = stationQuote{revision: revision, status: quoteStatus{Checked: now, Due: now + quoteInterval, Cooldown: now + quoteCooldown, Reason: "sync", Verified: 1}}
}

// One volatile reminder per station. No per-request SQL or wake-up.
type quoteHint struct {
	connection, captured int64
	account              string
}

var quoteDecimal = regexp.MustCompile(`^[0-9]{1,10}(\.[0-9]{1,8})?$`)

func (s *store) observeQuote(r responses.RequestRecord) {
	q, e := r.CostSnapshot, r.QuoteEvidence
	if !e.Verified || e.Basis != responses.AccountGroupRate || q.QuoteCapturedAt.IsZero() ||
		q.Provider == "" || q.Provider != e.Provider || q.ConnectionID <= 0 || q.ConnectionID != e.ConnectionID ||
		q.StationID <= 0 || q.StationID != r.StationID || q.StationID != e.StationID ||
		q.AccountIDHash == "" || q.AccountIDHash != e.AccountIDHash ||
		r.GroupID <= 0 || q.RemoteGroupID == "" || q.RemoteGroupID != e.RemoteGroupID ||
		q.GroupMultiplier == nil || !quoteDecimal.MatchString(*q.GroupMultiplier) || !quoteDecimal.MatchString(e.Multiplier) {
		return
	}
	quoted, _ := requestDecimal(q.GroupMultiplier)
	observed, _ := requestDecimal(&e.Multiplier)
	if quoted.Cmp(observed) == 0 {
		return
	}
	s.quoteHintMu.Lock()
	defer s.quoteHintMu.Unlock()
	if s.quoteHints == nil {
		s.quoteHints = make(map[int64]quoteHint)
	}
	if at := q.QuoteCapturedAt.UnixMilli(); at > s.quoteHints[q.StationID].captured {
		s.quoteHints[q.StationID] = quoteHint{connection: q.ConnectionID, captured: at, account: q.AccountIDHash}
	}
}

func (s *store) hasQuoteHint(c relayConnection, checked int64) bool {
	s.quoteHintMu.Lock()
	defer s.quoteHintMu.Unlock()
	hint, ok := s.quoteHints[c.StationID]
	if !ok {
		return false
	}
	identity := relayIdentity(c.Provider, c.PanelURL, c.AccountID)
	if hint.captured <= checked || hint.connection != c.ID || hint.account != hex.EncodeToString(identity[:]) {
		delete(s.quoteHints, c.StationID)
		return false
	}
	return true
}
