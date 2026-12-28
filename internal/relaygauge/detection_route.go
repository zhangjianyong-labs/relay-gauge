package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"slices"
	"strings"
)

// Compare a version of the sealed value, not the cleartext: rotating back to
// a former key must not revive a queued task. Never put it into history.
func credentialVersion(sealed []byte) [32]byte { return sha256.Sum256(sealed) }

// A detection always uses one published generation. Re-resolution only
// authorizes the frozen target; it must never redirect a pending request.
type detectionPlan struct {
	station  stationView
	group    nodeGroup
	base     string
	route    egressSnapshot
	endpoint endpointHistory
	safe     bool
}

func (s *store) planDetection(c *nodeConfig, station, group int64, model string, automatic bool) (detectionPlan, error) {
	p := detectionPlan{station: c.stations[station], group: c.groups[group]}
	if p.station.ID == 0 || p.group.stationID != station || !p.group.active || p.group.key == "" {
		return p, validationError("指定分组不存在、已停用或缺少凭据。")
	}
	if p.group.RelayUnavailable {
		return p, errRelayGroupUnavailable
	}
	if err := validateGPTModel(model); err != nil {
		return p, err
	}
	var err error
	p.route, err = s.configEgressNode(c, station)
	if err != nil {
		return p, err
	}
	p.base = p.station.GenerationBaseURL
	relay := p.group.connectionID != 0 || p.base != ""
	if p.base == "" {
		p.base = p.station.BaseURL
	}
	if automatic && (!slices.Contains(c.channels[model], group) || relay && !slices.Contains(p.group.Models, model) || !p.route.allowsModel(group, model)) {
		return p, errRelayGroupUnavailable
	}
	p.endpoint, p.safe, err = s.configDetectionEndpoint(c, station, p.route, p.base, relay)
	if p.route.endpointID != 0 {
		p.base = p.endpoint.EndpointURL
	}
	return p, err
}

func (s *store) recheckPelican(ctx context.Context, _ *sql.Tx, task runTask) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	if task.automatic && (!c.auto.Enabled || task.autoGeneration != c.auto.Generation) {
		return errRelayGroupUnavailable
	}
	p, err := s.planDetection(c, task.stationID, task.groupID, task.model, task.automatic)
	if err != nil {
		return err
	}
	if p.group.credential != task.credential {
		return errRelayGroupUnavailable
	}
	if err := task.route.checkCurrent(p.route); err != nil {
		return err
	}
	if p.endpoint.EndpointID != task.endpoint.EndpointID || p.endpoint.EndpointVersion != task.endpoint.EndpointVersion || p.safe != task.relay || p.base != task.baseURL {
		return endpointChanged
	}
	return ctx.Err()
}

// Reservation and a failed catalog check do not dispose of the old purpose.
func (ep stationEndpoint) keepsLegacyDetection() bool {
	return ep.LegacyGeneration && (ep.Status == "pending" || strings.HasPrefix(ep.Status, "failed_"))
}

// Keep the selected pair for revalidation, even if this generation is
// grandfathered to a different address. Never report that traffic as health
// evidence for the selected pair.
func (s *store) detectionEndpoint(ctx context.Context, tx *sql.Tx, station int64, route egressSnapshot, oldBase string, relay bool) (endpointHistory, bool, error) {
	c, err := s.currentConfig()
	if err != nil {
		return endpointHistory{}, false, err
	}
	return s.configDetectionEndpoint(c, station, route, oldBase, relay)
}

func (s *store) configDetectionEndpoint(c *nodeConfig, station int64, route egressSnapshot, oldBase string, relay bool) (endpointHistory, bool, error) {
	h := endpointHistory{InstanceID: s.nodeID, EndpointID: route.endpointID, EndpointName: route.endpointName, EndpointVersion: route.endpointVersion, EndpointURL: route.baseURL, RouteVersion: route.version, SelectionVersion: route.selectionVersion}
	if route.endpointID == 0 {
		h.EndpointURL, _ = normalizeEndpointBase(oldBase)
		return h, relay, nil
	}
	list := c.endpoints[station]
	safe := true
	for _, ep := range list {
		if ep.ID == route.endpointID && ep.Status == "local" && ep.Compatibility && ep.ConnectionID == 0 && !relay {
			safe = false
		}
		if !ep.keepsLegacyDetection() {
			continue
		}
		base, err := normalizeEndpointBase(oldBase)
		if err != nil || base != ep.BaseURL {
			continue
		}
		conn := c.connections[station]
		if conn.ID == 0 || conn.ID != ep.ConnectionID || strings.TrimSpace(conn.AccountID) == "" || conn.AccountID != ep.AccountID {
			return h, false, endpointChanged
		}
		h.EndpointID, h.EndpointVersion, h.EndpointName, h.EndpointURL = ep.ID, ep.Version, ep.Name, ep.BaseURL
		return h, true, nil
	}
	return h, safe, nil
}

func (s *store) checkDetectionTarget(ctx context.Context, h endpointHistory, safe bool) error {
	if h.EndpointID != 0 && safe {
		return s.checkEndpointTarget(ctx, h.EndpointURL)
	}
	return ctx.Err()
}
