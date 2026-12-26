package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"relaygauge/internal/relaytransport"
	"relaygauge/internal/routeprobe"
)

// The count is an advisory, not permission to switch. Use the same admission
// rules for endpoint management and the inline station panel.
func (s *store) egressBackupCount(ctx context.Context, tx *sql.Tx, station int64) (int, error) {
	e, err := s.readEgress(ctx, tx, station, false)
	if err != nil {
		return 0, err
	}
	return s.countRanked(ctx, tx, e, time.Now(), e.EndpointID)
}

func (s *store) countRanked(ctx context.Context, tx *sql.Tx, e siteEgress, now time.Time, excludeEndpoint int64) (int, error) {
	if e.Mode != "auto" || !e.Chosen {
		return 0, nil
	}
	var targets []routeprobe.Target
	if e.EndpointID != 0 {
		inputs, err := s.probeInputs(ctx, tx, e.StationID, false)
		if err != nil {
			return 0, err
		}
		targets = inputs.targets
		if inputs.fingerprint != e.fingerprint {
			return 0, nil
		}
	}
	count := 0
	for key, r := range e.Routes {
		if key == e.CurrentKey() || !e.Ranked(key, now) {
			continue
		}
		if excludeEndpoint != 0 && (r.EndpointID == excludeEndpoint || !fullyCovered(r, targets)) {
			continue
		}
		count++
	}
	return count, nil
}

func (s *store) populateEgressView(ctx context.Context, tx *sql.Tx, e *siteEgress, now time.Time) error {
	endpoints, err := s.stationEndpoints(ctx, tx, e.StationID, false)
	if err != nil {
		return err
	}
	byID := make(map[int64]stationEndpoint, len(endpoints))
	for _, ep := range endpoints {
		if ep.Name == "" {
			ep.Name = ep.BaseURL
		}
		byID[ep.ID] = ep
		if ep.Default {
			e.DefaultEndpointID, e.DefaultEndpointName = ep.ID, ep.Name
		}
	}
	e.EndpointName = byID[e.EndpointID].Name
	for id, r := range e.Routes {
		_, ep := routeprobe.SplitRouteKey(id)
		endpoint, ok := byID[ep]
		if ep == 0 {
			delete(e.Routes, id)
			continue
		}
		if ok {
			r.EndpointName = endpoint.Name
		}
		// Keep historical details for a locked route, without advertising
		// scores of a disabled or revoked destination as a live ranking.
		if !ok || !endpoint.Enabled || !endpoint.Authorized || !endpoint.Verified || !endpoint.ProbeAllowed || endpoint.LegacyGeneration {
			r.Removed, r.Eligible = true, false
			r.Reason = "端点已退出候选，历史成绩仅供参考"
			continue
		}
		if r.Until != 0 {
			e.PausedCount++
		}
	}
	if _, err := s.siteEgressNode(ctx, tx, e.StationID); err != nil {
		if !errors.Is(err, relaytransport.ErrNoRoute) {
			return err
		}
		e.Blocked = true
	}
	if err := markCatalogAge(ctx, tx, e, now); err != nil {
		return err
	}
	e.BackupCount, err = s.countRanked(ctx, tx, *e, now, 0)
	return err
}
