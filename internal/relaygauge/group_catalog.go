package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"relaygauge/internal/relayprotocol"
)

// Capture the binding and route in the same read as the key. In particular,
// never combine the address supplied by the browser with a new proxy choice.
type catalogSnapshot struct {
	station, group       int64
	connection, revision int64
	browser              bool
	base                 string
	safe                 bool
	route                egressSnapshot
	version              catalogVersion
}

type catalogVersion struct {
	connection  int64
	remoteKey   string
	credential  [32]byte
	observed    int64
	unavailable bool
}

type catalogFetchError struct{ error }

func (c catalogSnapshot) groupVersion(ctx context.Context, tx *sql.Tx, lock bool) (catalogVersion, error) {
	var v catalogVersion
	if c.group == 0 {
		return v, nil
	}
	var sealed []byte
	query := `SELECT k.ciphertext,COALESCE(b.connection_id,0),COALESCE(b.remote_key_id,''),COALESCE(b.unavailable,0),COALESCE(d.observed_at,0)
 FROM station_groups g JOIN station_group_secrets k ON k.group_id=g.id
 LEFT JOIN relay_group_bindings b ON b.group_id=g.id
 LEFT JOIN endpoint_group_catalogs d ON d.group_id=g.id AND d.endpoint_id=?
 WHERE g.id=? AND g.station_id=? AND g.active AND (b.connection_id IS NULL OR ?=0 OR b.connection_id=?)`
	if lock {
		query += " FOR UPDATE"
	}
	err := tx.QueryRowContext(ctx, query, c.route.endpointID, c.group, c.station, c.connection, c.connection).Scan(&sealed, &v.connection, &v.remoteKey, &v.unavailable, &v.observed)
	v.credential = credentialVersion(sealed)
	return v, err
}

func (s *store) snapshotCatalog(ctx context.Context, tx *sql.Tx, c *catalogSnapshot) error {
	var err error
	c.route, err = s.siteEgressNode(ctx, tx, c.station)
	if err != nil {
		return err
	}
	if c.route.endpointID != 0 {
		if c.connection != 0 && c.connection != c.route.connectionID {
			return relayConnectionChanged
		}
		c.safe = true
		if c.route.connectionID == 0 {
			ep, err := s.authorizedEndpoint(ctx, tx, c.station, c.route.endpointID)
			if err != nil {
				return err
			}
			c.safe = !(ep.Status == "local" && ep.Compatibility)
		}
	}
	c.version, err = c.groupVersion(ctx, tx, false)
	return err
}

// The locks only span the final check and the cache update, never network I/O.
func (s *store) recheckCatalog(ctx context.Context, tx *sql.Tx, c catalogSnapshot) error {
	if c.connection != 0 {
		conn, err := requireRelayConnectionMode(ctx, tx, c.connection, c.revision, c.browser)
		if err != nil {
			return err
		}
		if conn.StationID != c.station {
			return relayConnectionChanged
		}
	}
	v, err := c.groupVersion(ctx, tx, true)
	if err != nil {
		return err
	}
	if v != c.version {
		return endpointChanged
	}
	if _, err := s.stationEndpoints(ctx, tx, c.station, true); err != nil {
		return err
	}
	if _, err := s.readEgress(ctx, tx, c.station, true); err != nil {
		return err
	}
	if c.connection == 0 {
		if _, _, err := s.readGroupCredentials(ctx, tx, c.station, c.group, c.base); err != nil {
			return err
		}
	}
	return s.recheckEgressTx(ctx, tx, c.station, c.route)
}

type catalogTransport struct {
	store    *store
	snapshot catalogSnapshot
	next     http.RoundTripper
}

func (t catalogTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := t.snapshot
	if c.route.endpointID != 0 && c.safe {
		if err := t.store.checkEndpointTarget(r.Context(), c.route.baseURL); err != nil {
			return nil, err
		}
	}
	if err := t.store.relayStationTransaction(r.Context(), func(ctx context.Context, tx *sql.Tx) error { return t.store.recheckCatalog(ctx, tx, c) }); err != nil {
		return nil, err
	}
	return t.next.RoundTrip(r)
}

func (s *store) fetchCatalog(ctx context.Context, c catalogSnapshot, key string) ([]string, error) {
	ctx, release := s.watchEndpoint(ctx, c.route.endpointID)
	defer release()
	transport, err := stationNodeTransportSnapshot(c.route.node, c.safe)
	if err != nil {
		return nil, err
	}
	if c.route.auto {
		transport = &catalogTrip{routeTrip: routeTrip{rt: transport}, station: c.station, snap: c.route, s: s}
	}
	guarded := catalogTransport{s, c, transport}
	base := c.base
	if c.route.endpointID != 0 {
		base = c.route.baseURL
	}
	if c.connection != 0 {
		return relayprotocol.FetchCatalog(ctx, base, key, guarded)
	}
	return fetchModelsWithTransport(ctx, base, key, guarded)
}

func (s *store) refreshGroupModels(parent context.Context, input modelsRequest) ([]string, error) {
	c := catalogSnapshot{station: input.StationID, group: input.GroupID, base: input.BaseURL}
	var key string
	err := s.relayStationTransaction(parent, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		key, c.safe, err = s.readGroupCredentials(ctx, tx, c.station, c.group, c.base)
		if err != nil {
			return err
		}
		return s.snapshotCatalog(ctx, tx, &c)
	})
	if err != nil {
		return nil, err
	}
	models, err := s.fetchCatalog(parent, c, key)
	if err != nil {
		return nil, catalogFetchError{err}
	}
	if len(models) == 0 {
		return models, nil
	}
	err = s.workbenchWrite(parent, configChanged, func(ctx context.Context, tx *sql.Tx) error {
		if err := s.recheckCatalog(ctx, tx, c); err != nil {
			return err
		}
		if c.route.endpointID == 0 {
			return saveGroupModelCache(ctx, tx, c.group, c.base, models)
		}
		return s.saveEndpointCatalog(ctx, tx, c.station, c.route.endpointID, c.group, models)
	})
	return models, err
}

// Management traffic stays on the panel protocol. Only the group catalog
// uses the selected pair. An active station must never fall back to the panel.
func (s *store) relayGroupCatalog(ctx context.Context, protocol relayprotocol.Protocol, input *relayGroupInput, key string) ([]string, error) {
	c := catalogSnapshot{connection: input.ConnectionID, revision: input.Revision, group: input.LocalGroupID, browser: input.Browser, safe: true}
	err := s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		active, err := s.endpointsActive(ctx, tx)
		if err != nil || !active {
			return err
		}
		conn, err := requireRelayConnectionMode(ctx, tx, c.connection, c.revision, c.browser)
		if err != nil {
			return err
		}
		if conn.StationID == 0 {
			return validationError("请先确认并授权站点 API 端点。")
		}
		c.station = conn.StationID
		return s.snapshotCatalog(ctx, tx, &c)
	})
	if err != nil {
		return nil, err
	}
	if c.station == 0 {
		return protocol.Models(ctx, key)
	}
	models, err := s.fetchCatalog(ctx, c, key)
	if err != nil {
		return nil, err
	}
	input.catalog = &c
	return models, nil
}

// Sealing uses fresh nonces. Re-sealing the same key on every routine sync
// would invalidate all endpoint facts and queued jobs even without a rotation.
func (s *store) saveSyncedKey(ctx context.Context, tx *sql.Tx, group int64, key string) error {
	var prior []byte
	err := tx.QueryRowContext(ctx, `SELECT ciphertext FROM station_group_secrets WHERE group_id=? FOR UPDATE`, group).Scan(&prior)
	if err == nil {
		old, err := s.decryptGroupKey(group, prior)
		if err == nil && old == key {
			return nil
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	sealed, err := s.encryptGroupKey(group, key)
	if err != nil {
		return err
	}
	return saveGroupSecret(ctx, tx, group, sealed)
}
