package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"net/url"
	"strings"

	"relaygauge/internal/openai"
	"relaygauge/internal/relaytransport"
)

const endpointDDL = `CREATE TABLE IF NOT EXISTS station_endpoints (
 id BIGINT AUTO_INCREMENT PRIMARY KEY, station_id BIGINT NOT NULL,
 connection_id BIGINT NOT NULL, account_id TEXT NOT NULL, version BIGINT NOT NULL,
 name TEXT NOT NULL, base_url TEXT NOT NULL, target_hash BINARY(32) NULL,
 sources JSON NOT NULL, status VARCHAR(32) NOT NULL,
 enabled BOOLEAN NOT NULL, is_default BOOLEAN NOT NULL, authorized BOOLEAN NOT NULL,
 verified BOOLEAN NOT NULL, probe_allowed BOOLEAN NOT NULL,
 legacy_generation BOOLEAN NOT NULL, compatibility BOOLEAN NOT NULL,
 UNIQUE KEY station_target(station_id,target_hash), KEY by_target(target_hash),
 FOREIGN KEY (station_id) REFERENCES stations(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

const endpointMigrationDDL = `CREATE TABLE IF NOT EXISTS endpoint_migration (
 id TINYINT PRIMARY KEY, phase VARCHAR(16) NOT NULL, baseline BINARY(32) NULL
) ENGINE=InnoDB`

type stationEndpoint struct {
	ID               int64    `json:"id"`
	StationID        int64    `json:"station_id"`
	ConnectionID     int64    `json:"-"`
	AccountID        string   `json:"-"`
	Version          int64    `json:"version"`
	Name             string   `json:"name"`
	BaseURL          string   `json:"base_url"`
	Sources          []string `json:"sources"`
	Status           string   `json:"status"`
	Enabled          bool     `json:"enabled"`
	Default          bool     `json:"default"`
	Authorized       bool     `json:"authorized"`
	Verified         bool     `json:"verified"`
	ProbeAllowed     bool     `json:"probe_allowed"`
	LegacyGeneration bool     `json:"legacy_generation"`
	Compatibility    bool     `json:"compatibility"`
}

// Match the actual OpenAI client paths. A historical full chat URL can only
// lose its suffix if rebuilding the request yields the same resource.
func normalizeEndpointBase(raw string) (string, error) {
	chat, err := openai.ChatEndpoint(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	u, err := url.Parse(chat)
	if err != nil || strings.HasSuffix(u.Host, ":") {
		return "", errRelayAddress
	}
	u.Host = strings.ToLower(u.Host)
	if relaytransport.PublicURL(u) {
		chat = relaytransport.Origin(u) + u.EscapedPath()
	} else {
		chat = u.String()
	}
	base := strings.TrimSuffix(chat, "/chat/completions")
	rebuilt, err := openai.ChatEndpoint(base)
	if err != nil || rebuilt != chat {
		return "", errRelayAddress
	}
	return base, nil
}

func (s *store) endpointsActive(ctx context.Context, tx *sql.Tx) (bool, error) {
	var active bool
	err := tx.QueryRowContext(ctx, `SELECT phase IN ('active','frozen') FROM endpoint_migration WHERE id=1`).Scan(&active)
	return active, err
}

const endpointColumns = `id,connection_id,account_id,version,name,base_url,sources,status,enabled,is_default,authorized,verified,probe_allowed,legacy_generation,compatibility`

func scanStationEndpoint(row interface{ Scan(...any) error }, stationID int64) (stationEndpoint, error) {
	e := stationEndpoint{StationID: stationID}
	var sources []byte
	fields := []any{&e.ID, &e.ConnectionID, &e.AccountID, &e.Version, &e.Name, &e.BaseURL, &sources, &e.Status, &e.Enabled, &e.Default, &e.Authorized, &e.Verified, &e.ProbeAllowed, &e.LegacyGeneration, &e.Compatibility}
	if stationID == 0 {
		fields = append(fields, &e.StationID)
	}
	if err := row.Scan(fields...); err != nil {
		return stationEndpoint{}, err
	}
	if err := json.Unmarshal(sources, &e.Sources); err != nil {
		return stationEndpoint{}, err
	}
	return e, nil
}

func (s *store) stationEndpoints(ctx context.Context, tx *sql.Tx, stationID int64, lock bool) ([]stationEndpoint, error) {
	q := `SELECT ` + endpointColumns + ` FROM station_endpoints WHERE station_id=? AND status<>'deleted' ORDER BY id`
	if lock {
		q += " FOR UPDATE"
	}
	rows, err := tx.QueryContext(ctx, q, stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	endpoints := []stationEndpoint{}
	for rows.Next() {
		e, err := scanStationEndpoint(rows, stationID)
		if err != nil {
			return nil, err
		}
		endpoints = append(endpoints, e)
	}
	return endpoints, rows.Err()
}

const endpointChanged = validationError("端点配置已变更，请刷新后重试。")

// Only routable endpoints need separate edit and send preconditions. Pending
// discovery and verification must still invalidate their own writes on rename.
func (e stationEndpoint) canFreezeTarget() bool {
	return e.Enabled && e.Authorized && e.Verified || e.keepsLegacyDetection()
}

// The management API echoes a content tag, not the version used by send locks.
// Keep it exactly representable by JavaScript and bind it to the route epoch:
// revocation and reauthorization must invalidate even a matching display name.
func (e stationEndpoint) editVersion() int64 {
	if !e.canFreezeTarget() {
		return e.Version
	}
	buf := binary.BigEndian.AppendUint64(nil, uint64(e.Version))
	digest := sha256.Sum256(append(buf, e.Name...))
	return int64(binary.BigEndian.Uint64(digest[:])>>12) | 1<<52
}

func checkEndpointWritePhase(ctx context.Context, tx *sql.Tx) error {
	var phase string
	if err := tx.QueryRowContext(ctx, `SELECT phase FROM endpoint_migration WHERE id=1 FOR SHARE`).Scan(&phase); err != nil {
		return err
	}
	if phase != "active" {
		return validationError("端点尚未激活或已冻结，不能修改。")
	}
	return nil
}

func (s *store) saveStationEndpoint(ctx context.Context, tx *sql.Tx, e *stationEndpoint) error {
	if err := checkEndpointWritePhase(ctx, tx); err != nil {
		return err
	}
	return writeStationEndpoint(ctx, tx, e)
}

func writeStationEndpoint(ctx context.Context, tx *sql.Tx, e *stationEndpoint) error {
	var hash any
	if e.Status != "deleted" {
		base, err := normalizeEndpointBase(e.BaseURL)
		if err != nil {
			return errRelayAddress
		}
		e.BaseURL = base
		digest := sha256.Sum256([]byte(base))
		hash = digest[:]
	} else {
		e.Enabled, e.Default, e.Authorized, e.Verified, e.ProbeAllowed, e.LegacyGeneration = false, false, false, false, false, false
	}
	sources, err := json.Marshal(e.Sources)
	if err != nil {
		return err
	}
	fields := `connection_id=?,account_id=?,name=?,base_url=?,target_hash=?,sources=?,status=?,enabled=?,is_default=?,authorized=?,verified=?,probe_allowed=?,legacy_generation=?,compatibility=?`
	args := []any{e.ConnectionID, e.AccountID, e.Name, e.BaseURL, hash, string(sources), e.Status, e.Enabled, e.Default, e.Authorized, e.Verified, e.ProbeAllowed, e.LegacyGeneration, e.Compatibility, e.StationID}
	if e.ID == 0 {
		result, err := tx.ExecContext(ctx, `INSERT INTO station_endpoints SET `+fields+`,station_id=?,version=1`, args...)
		if err != nil {
			return err
		}
		e.ID, err = result.LastInsertId()
		e.Version = 1
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE station_endpoints SET `+fields+`,version=version+1 WHERE station_id=? AND id=? AND version=? AND status<>'deleted'`, append(args, e.ID, e.Version)...)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return endpointChanged
	}
	e.Version++
	return nil
}
