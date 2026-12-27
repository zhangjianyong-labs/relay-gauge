package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"

	"relaygauge/internal/relayprotocol"
)

// A new connection has no station or saved group yet. Approval is for one
// concrete address and one revision of that panel/account identity. It can
// only bootstrap the first group, never replace an existing endpoint.
type endpointApproval struct {
	ConnectionID int64  `json:"connection_id"`
	Revision     int64  `json:"revision"`
	BaseURL      string `json:"base_url"`
	Origin       string `json:"origin"`
	Name         string `json:"name"`
}

const pausedEndpointImport = validationError("同步已暂停：没有可用的已授权入口，请在连接设置中审核并验证端点。")

func (s *store) discoveryActive(ctx context.Context) (active bool, err error) {
	err = s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var phase string
		if err := tx.QueryRowContext(ctx, `SELECT phase FROM endpoint_migration WHERE id=1`).Scan(&phase); err != nil {
			return err
		}
		if phase == "frozen" {
			return endpointChanged
		}
		active = phase == "active"
		return nil
	})
	return
}

func (s *store) reviewImport(ctx context.Context, c relayConnection, approval *endpointApproval) (*endpointApproval, error) {
	if c.StationID != 0 {
		return nil, s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			snap, err := s.siteEgressNode(ctx, tx, c.StationID)
			if err != nil || snap.endpointID == 0 || snap.connectionID != c.ID {
				return pausedEndpointImport
			}
			return nil
		})
	}
	base := s.checkedGateway(ctx, c.BaseURL)
	if base == "" {
		return nil, errRelayAddress
	}
	review := endpointApproval{ConnectionID: c.ID, Revision: c.Revision, BaseURL: base, Origin: c.PanelURL, Name: c.Name}
	err := s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// DNS validation ran outside the transaction. Reject a concurrent
		// rebind, first save or revised draft before preparing or sending.
		var connected bool
		current, err := scanRelayConnection(tx.QueryRowContext(ctx, `SELECT `+relayConnectionFields+`,0 FROM relay_connections WHERE id=? FOR UPDATE`, c.ID), &connected)
		if err != nil {
			return err
		}
		if current.StationID != 0 || c.AccountID != current.AccountID {
			return endpointChanged
		}
		return review.checkInitial(ctx, tx, current)
	})
	if err != nil {
		return nil, err
	}
	if approval == nil || *approval != review {
		return &review, nil
	}
	return nil, nil
}

func (a *endpointApproval) checkInitial(ctx context.Context, tx *sql.Tx, c relayConnection) error {
	base, err := normalizeEndpointBase(c.BaseURL)
	if err != nil || a == nil || a.ConnectionID != c.ID || a.Revision != c.Revision || a.BaseURL != base || a.Origin != c.PanelURL || c.AccountID == "" {
		return pausedEndpointImport
	}
	hash := sha256.Sum256([]byte(base))
	var conflict bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_endpoints WHERE target_hash=? FOR UPDATE)`, hash[:]).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return browserRelayStationConflict
	}
	return nil
}

func (s *store) saveInitialEndpoint(ctx context.Context, tx *sql.Tx, c relayConnection, base string, input relayGroupInput, group groupView) error {
	active, err := s.endpointsActive(ctx, tx)
	if err != nil || !active {
		return err
	}
	if err := input.initial.checkInitial(ctx, tx, c); err != nil {
		return err
	}
	if base != c.BaseURL || len(input.Models) == 0 {
		return endpointChanged
	}
	e := stationEndpoint{StationID: c.StationID, ConnectionID: c.ID, AccountID: c.AccountID, BaseURL: base, Sources: []string{"api"}, Status: "ready", Default: true, Authorized: true, Verified: true, Enabled: true, ProbeAllowed: true}
	if err := s.saveStationEndpoint(ctx, tx, &e); err != nil {
		return err
	}
	return s.saveEndpointCatalog(ctx, tx, c.StationID, e.ID, group.ID, group.Models)
}

// Re-read the connection just before the directory request. As soon as any
// group has committed, all subsequent reads must use the current route.
func (s *relayService) importModels(ctx context.Context, protocol relayprotocol.Protocol, input *relayGroupInput, key string) ([]string, error) {
	active, err := s.db.discoveryActive(ctx)
	if err != nil {
		return nil, err
	}
	if !active {
		return protocol.Models(ctx, key)
	}
	var c relayConnection
	err = s.db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var err error
		c, err = requireRelayConnectionMode(ctx, tx, input.ConnectionID, input.Revision, input.Browser)
		return err
	})
	if err != nil {
		return nil, err
	}
	if c.StationID != 0 {
		input.initial = nil
		return s.db.relayGroupCatalog(ctx, protocol, input, key)
	}
	review, err := s.db.reviewImport(ctx, c, input.initial)
	if err != nil {
		return nil, err
	}
	if review != nil {
		return nil, pausedEndpointImport
	}
	// A panel protocol's Models method hardcodes /v1. Bootstrap directly
	// against the reviewed base so a custom path cannot silently change.
	return relayprotocol.FetchCatalog(ctx, input.initial.BaseURL, key, safeRelayTransport)
}

func (s *relayService) syncDiscovery(ctx context.Context, c relayConnection, x *extensionGateway) {
	if c.StationID == 0 {
		return
	}
	// An unavailable source must not prevent sync. The independent authorization
	// gate (not the discovery outcome) decides whether credentials can be sent.
	_, _ = s.discoverStationEndpoints(ctx, c, x)
}
