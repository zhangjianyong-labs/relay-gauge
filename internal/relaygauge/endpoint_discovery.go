package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/relayprotocol"
)

const endpointDiscoveryDDL = `CREATE TABLE IF NOT EXISTS endpoint_discovery (
 station_id BIGINT PRIMARY KEY, connection_id BIGINT NOT NULL, account_id TEXT NOT NULL,
 status VARCHAR(24) NOT NULL, source VARCHAR(128) NOT NULL, last_valid BIGINT NOT NULL, conflict BOOLEAN NOT NULL,
 FOREIGN KEY (station_id) REFERENCES stations(id) ON DELETE CASCADE
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

type extensionGateway struct {
	Origin            string `json:"origin"`
	OfficialAccountID string `json:"official_account_id"`
	Source            string `json:"source"`
	Gateway           string `json:"gateway"`
	Failed            bool   `json:"failed"`
}

func genericGateway(c relayConnection) bool {
	switch c.PanelURL {
	case browserRelayOrigin, "https://999555999.com", "https://api.999555999.com", "https://tibochatgpt.com", shuaiRelayOrigin, nexoTokenBrowserSite.origin, "https://nexotoken.net":
		return false
	}
	return c.Provider == "sub2api" || c.Provider == browserSub2APIProvider
}

func (x extensionGateway) matches(c relayConnection) bool {
	uid := x.OfficialAccountID
	if !genericGateway(c) || x.Origin != c.PanelURL || x.Source != "api_base_url" || !browserRelayKeyIDPattern.MatchString(uid) {
		return false
	}
	if c.Provider == browserSub2APIProvider {
		return c.AccountID == browserAccountID("sub2api", uid)
	}
	return c.AccountID == uid
}

type endpointDiscoveryInput struct {
	Extension *extensionGateway `json:"extension"`
	Action    string            `json:"action"`
	StationID int64             `json:"station_id"`
	ID        int64             `json:"id"`
	Version   int64             `json:"version"`
}

type endpointDiscoveryView struct {
	Origin    string            `json:"origin,omitempty"`
	Status    string            `json:"status"`
	Source    string            `json:"source"`
	Conflict  bool              `json:"conflict"`
	LastValid int64             `json:"last_valid"`
	Pending   int               `json:"pending"`
	Endpoints []stationEndpoint `json:"endpoints,omitempty"`
}

func (h *benchmarkHandler) endpointDiscovery(w http.ResponseWriter, r *http.Request, data map[string]json.RawMessage) {
	if h.relay == nil || h.relay.db == nil {
		writeError(w, 503, "端点发现暂不可用。")
		return
	}
	var in endpointDiscoveryInput
	if decodeEndpointInput(data, &in) != nil || in.StationID <= 0 {
		writeError(w, 400, "端点发现参数无效。")
		return
	}
	view, err := h.relay.endpointDiscovery(r.Context(), in)
	writeStoreResult(w, 200, view, err)
}

func discoveryConnection(ctx context.Context, tx *sql.Tx, station int64, lock bool) (relayConnection, error) {
	q := `SELECT ` + relayConnectionFields + `,0 FROM relay_connections WHERE station_id=?`
	if lock {
		q += " FOR UPDATE"
	}
	c, err := scanRelayConnection(tx.QueryRowContext(ctx, q, station), new(int))
	if errors.Is(err, sql.ErrNoRows) {
		return relayConnection{StationID: station}, nil
	}
	return c, err
}

func (s *relayService) endpointDiscovery(ctx context.Context, in endpointDiscoveryInput) (endpointDiscoveryView, error) {
	var c relayConnection
	var v endpointDiscoveryView
	err := s.db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		active, err := s.db.endpointsActive(ctx, tx)
		if err != nil {
			return err
		}
		if !active {
			return validationError("请先激活站点端点。")
		}
		c, err = discoveryConnection(ctx, tx, in.StationID, false)
		if err != nil {
			return err
		}
		if in.Action == "status" {
			return s.db.readDiscovery(ctx, tx, c, &v)
		}
		return nil
	})
	if err != nil || in.Action == "status" {
		return v, err
	}
	if in.Action == "ignore" || in.Action == "unignore" {
		from, to := "pending", "ignored"
		if in.Action == "unignore" {
			from, to = to, from
		}
		err = s.db.workbenchWrite(ctx, configChanged, func(ctx context.Context, tx *sql.Tx) error {
			id, account, err := s.db.endpointBinding(ctx, tx, c.StationID)
			if err != nil {
				return err
			}
			if id != c.ID || account != c.AccountID {
				return endpointChanged
			}
			rows, err := s.db.stationEndpoints(ctx, tx, c.StationID, true)
			if err != nil {
				return err
			}
			for _, e := range rows {
				if e.ID != in.ID || e.Version != in.Version || e.Status != from || e.Authorized || e.Default || e.Enabled || e.LegacyGeneration || e.ConnectionID != c.ID || e.AccountID != c.AccountID {
					continue
				}
				e.Status = to
				if err := s.db.saveStationEndpoint(ctx, tx, &e); err != nil {
					return err
				}
				return s.db.readDiscovery(ctx, tx, c, &v)
			}
			return endpointChanged
		})
		return v, err
	}
	if in.Action != "discover" {
		return v, validationError("端点发现操作无效。")
	}
	if in.Extension != nil && !in.Extension.matches(c) {
		return v, validationError("请登录此站点原账号后重新连接扩展。")
	}
	return s.discoverStationEndpoints(ctx, c, in.Extension)
}

func (s *store) readDiscovery(ctx context.Context, tx *sql.Tx, c relayConnection, v *endpointDiscoveryView) error {
	err := tx.QueryRowContext(ctx, `SELECT status,source,last_valid,conflict FROM endpoint_discovery WHERE station_id=? AND connection_id=? AND BINARY account_id=?`, c.StationID, c.ID, c.AccountID).Scan(&v.Status, &v.Source, &v.LastValid, &v.Conflict)
	if errors.Is(err, sql.ErrNoRows) {
		v.Status = "unknown"
	} else if err != nil {
		return err
	}
	v.Pending = 0
	if genericGateway(c) {
		v.Origin = c.PanelURL
	}
	v.Endpoints, err = s.stationEndpoints(ctx, tx, c.StationID, false)
	for i, e := range v.Endpoints {
		v.Endpoints[i].Version = e.editVersion()
		if e.Status == "pending" {
			v.Pending++
		}
	}
	return err
}

// A single api_base_url is only positive evidence. A changed value is not
// evidence that the previous gateway has been withdrawn.
func (s *relayService) publicGateway(ctx context.Context, c relayConnection) (string, string) {
	if !genericGateway(c) {
		return "unsupported", ""
	}
	origin, err := relayprotocol.PanelOrigin(c.PanelURL)
	if err != nil || origin != c.PanelURL {
		return "failed", ""
	}
	client := &http.Client{Transport: s.oauth.client.Transport, Timeout: browserRelayProbeTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	probe := readBrowserRelayProbe(ctx, client, origin+"/api/v1/settings/public")
	if probe.status == 404 || probe.status == 405 {
		return "unsupported", ""
	}
	settings := browserRelaySub2APIFingerprint(probe)
	if settings == nil {
		return "failed", ""
	}
	if backend := settings.Bool("backend_mode_enabled"); backend != nil && *backend {
		return "unsupported", ""
	}
	raw, ok := settings["api_base_url"]
	if !ok {
		return "unsupported", ""
	}
	var declared string
	if json.Unmarshal(raw, &declared) != nil {
		return "failed", ""
	}
	if strings.TrimSpace(declared) == "" {
		return "unsupported", ""
	}
	return "single", declared
}

func (s *store) checkedGateway(ctx context.Context, raw string) string {
	if len(raw) > 2048 || strings.ContainsAny(raw, "?#\\") {
		return ""
	}
	base, err := normalizeEndpointBase(raw)
	if err != nil || s.checkEndpointTarget(ctx, base) != nil {
		return ""
	}
	return base
}

// The adapter must downgrade to partial on any parse error, missing page
// or unclear scope. This type is deliberately not a wire contract.
type gatewayInventory struct {
	Source, Status string
	Addresses      []string
	ExplicitEmpty  bool
}

func (s *relayService) discoverStationEndpoints(ctx context.Context, c relayConnection, x *extensionGateway) (endpointDiscoveryView, error) {
	var list gatewayInventory
	if s.inventory != nil && genericGateway(c) {
		list = s.inventory(ctx, c.PanelURL)
	} else {
		status, raw := s.publicGateway(ctx, c)
		list = gatewayInventory{Source: "public:api_base_url", Status: status}
		if status == "single" {
			list.Addresses = []string{raw}
		}
	}
	v := endpointDiscoveryView{Status: list.Status, Source: list.Source}
	if list.Status == "unsupported" {
		v.Source = ""
	}
	evidence := map[string][]string{}
	if v.Status == "complete" && len(list.Addresses) == 0 && !list.ExplicitEmpty {
		v.Status = "partial"
	}
	for _, raw := range list.Addresses {
		base := s.db.checkedGateway(ctx, raw)
		if base == "" {
			v.Status = "partial"
			continue
		}
		evidence[base] = []string{list.Source}
	}
	if x != nil && x.matches(c) {
		if v.Source != "" {
			v.Source += "、"
		}
		v.Source += "extension:api_base_url"
		if x.Failed {
			v.Status = "partial"
		} else if x.Gateway != "" {
			if base := s.db.checkedGateway(ctx, x.Gateway); base != "" {
				v.Conflict = evidence[base] == nil && (v.Status == "complete" || v.Status == "single" && len(evidence) > 0)
				evidence[base] = append(evidence[base], "extension:api_base_url")
				if v.Status == "unsupported" {
					v.Status = "single"
				} else if v.Status == "failed" {
					v.Status = "partial"
				}
			} else {
				v.Status = "partial"
			}
		}
	}
	if len(evidence) > 0 || v.Status == "complete" {
		v.LastValid = time.Now().UnixMilli()
	} else if v.Status == "partial" && list.Status != "complete" {
		v.Status = "failed"
	}
	return s.db.recordDiscovery(ctx, c, v, evidence)
}

// Evidence is scoped to this connection's model API. Only a server adapter
// with explicit, exhaustive inventory semantics may attest completeness.
// Neither api_base_url nor any extension field has that authority.
func (s *store) recordDiscovery(ctx context.Context, c relayConnection, v endpointDiscoveryView, evidence map[string][]string) (endpointDiscoveryView, error) {
	var removed []int64
	err := s.workbenchWrite(ctx, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		current, err := discoveryConnection(ctx, tx, c.StationID, true)
		if err != nil {
			return err
		}
		if current.ID != c.ID || current.AccountID != c.AccountID || current.PanelURL != c.PanelURL || current.Provider != c.Provider {
			return endpointChanged
		}
		var phase string
		if err := tx.QueryRowContext(ctx, `SELECT phase FROM endpoint_migration WHERE id=1 FOR SHARE`).Scan(&phase); err != nil {
			return err
		}
		if phase != "active" {
			return endpointChanged
		}
		id, account, err := s.endpointBinding(ctx, tx, c.StationID)
		if err != nil {
			return err
		}
		if id != c.ID || account != c.AccountID {
			return endpointChanged
		}
		rows, err := s.stationEndpoints(ctx, tx, c.StationID, true)
		if err != nil {
			return err
		}
		for base, sources := range evidence {
			if err := s.mergeDiscovered(ctx, tx, c, rows, base, sources, &v); err != nil {
				return err
			}
		}
		if v.Conflict {
			v.Status = "partial"
		}
		if v.Status == "complete" {
			for _, e := range rows {
				if e.Compatibility || e.ConnectionID != c.ID || e.AccountID != c.AccountID || evidence[e.BaseURL] != nil || slices.Contains(e.Sources, "manual") || e.Status == "removed" || e.Status == "revoked" || e.Status == "ignored" {
					continue
				}
				if !slices.ContainsFunc(e.Sources, func(source string) bool {
					return source == "public:api_base_url" || source == "extension:api_base_url" || strings.HasPrefix(source, "official:")
				}) {
					continue
				}
				e.Status = "removed"
				e.Authorized, e.Verified, e.ProbeAllowed, e.LegacyGeneration = false, false, false, false
				if err := s.saveStationEndpoint(ctx, tx, &e); err != nil {
					return err
				}
				removed = append(removed, e.ID)
			}
		}
		if len(removed) > 0 {
			if err := s.retireEndpointRoutes(ctx, tx, c.StationID, removed...); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO endpoint_discovery (station_id,connection_id,account_id,status,source,last_valid,conflict) VALUES (?,?,?,?,?,?,?)
 ON DUPLICATE KEY UPDATE last_valid=IF(connection_id=VALUES(connection_id) AND BINARY account_id=VALUES(account_id),GREATEST(last_valid,VALUES(last_valid)),VALUES(last_valid)),connection_id=VALUES(connection_id),account_id=VALUES(account_id),status=VALUES(status),source=VALUES(source),conflict=VALUES(conflict)`, c.StationID, c.ID, c.AccountID, v.Status, v.Source, v.LastValid, v.Conflict)
		if err != nil {
			return err
		}
		return s.readDiscovery(ctx, tx, c, &v)
	})
	if err == nil && len(removed) > 0 {
		s.probes.invalidate(false)
		for _, id := range removed {
			s.cancelEndpointTasks(id)
		}
	}
	return v, err
}

func (s *store) mergeDiscovered(ctx context.Context, tx *sql.Tx, c relayConnection, rows []stationEndpoint, base string, sources []string, v *endpointDiscoveryView) error {
	for _, e := range rows {
		if e.Compatibility || e.ConnectionID != c.ID || e.AccountID != c.AccountID {
			v.Conflict = true
			return nil
		}
		if e.BaseURL == base {
			n := len(e.Sources)
			for _, source := range sources {
				if !slices.Contains(e.Sources, source) {
					e.Sources = append(e.Sources, source)
				}
			}
			if n == len(e.Sources) {
				return nil
			}
			return s.saveStationEndpoint(ctx, tx, &e)
		}
	}
	var deleted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_endpoints WHERE station_id=? AND status='deleted' AND BINARY base_url=?)`, c.StationID, base).Scan(&deleted); err != nil || deleted {
		return err
	}
	digest := sha256.Sum256([]byte(base))
	var other int64
	err := tx.QueryRowContext(ctx, `SELECT station_id FROM station_endpoints WHERE target_hash=? AND station_id<>? LIMIT 1 FOR UPDATE`, digest[:], c.StationID).Scan(&other)
	if err == nil {
		v.Conflict = true
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.saveStationEndpoint(ctx, tx, &stationEndpoint{StationID: c.StationID, ConnectionID: c.ID, AccountID: c.AccountID, BaseURL: base, Status: "pending", Sources: sources})
}
