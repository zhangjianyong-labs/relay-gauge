package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"relaygauge/internal/relaytransport"
)

// Compare a version of the sealed value, not the cleartext: rotating back to
// a former key must not revive a queued task. Never put it into history.
func credentialVersion(sealed []byte) [32]byte { return sha256.Sum256(sealed) }

// Lock the station before the group, as enqueueGenerationRuns does. Another
// instance may still be checking a duplicate submission for this same group.
func (s *store) recheckPelican(ctx context.Context, tx *sql.Tx, task runTask) error {
	var sealed []byte
	var base string
	var relay, unavailable bool
	err := tx.QueryRowContext(ctx, `SELECT k.ciphertext,COALESCE(d.base_url,s.base_url),b.group_id IS NOT NULL OR d.base_url IS NOT NULL,COALESCE(b.unavailable,0)
 FROM stations s JOIN station_groups g ON s.id=g.station_id JOIN station_group_secrets k ON k.group_id=g.id
 LEFT JOIN station_generation_settings d ON d.station_id=s.id LEFT JOIN relay_group_bindings b ON b.group_id=g.id
 WHERE s.id=? AND g.id=? AND g.active=1 FOR UPDATE`, task.stationID, task.groupID).Scan(&sealed, &base, &relay, &unavailable)
	if err != nil {
		return err
	}
	if unavailable || credentialVersion(sealed) != task.credential {
		return errRelayGroupUnavailable
	}
	if task.automatic {
		var data []byte
		if err := tx.QueryRowContext(ctx, `SELECT routes_json FROM codex_model_routes WHERE id=1`).Scan(&data); err != nil {
			return err
		}
		channels, err := loadCodexRouteChannels(ctx, tx, data)
		if err != nil {
			return err
		}
		if !slices.Contains(channels[task.model], task.groupID) {
			return errRelayGroupUnavailable
		}
		if relay {
			if err := checkPelicanRelayModel(ctx, tx, task.groupID, task.model); err != nil {
				return err
			}
		}
	}
	if err := s.recheckEgressTx(ctx, tx, task.stationID, task.route); err != nil {
		return err
	}
	h, safe, err := s.detectionEndpoint(ctx, tx, task.stationID, task.route, base, relay)
	if err != nil {
		return err
	}
	if h.EndpointID != task.endpoint.EndpointID || h.EndpointVersion != task.endpoint.EndpointVersion || h.EndpointURL != task.endpoint.EndpointURL || safe != task.relay || h.EndpointID == 0 && base != task.baseURL {
		return endpointChanged
	}
	return nil
}

// Reservation and a failed catalog check do not dispose of the old purpose.
func (ep stationEndpoint) keepsLegacyDetection() bool {
	return ep.LegacyGeneration && (ep.Status == "pending" || strings.HasPrefix(ep.Status, "failed_"))
}

// Keep the selected pair for revalidation, even if this generation is
// grandfathered to a different address. Never report that traffic as health
// evidence for the selected pair.
func (s *store) detectionEndpoint(ctx context.Context, tx *sql.Tx, station int64, route egressSnapshot, oldBase string, relay bool) (endpointHistory, bool, error) {
	h := endpointHistory{InstanceID: s.nodeID, EndpointID: route.endpointID, EndpointName: route.endpointName, EndpointVersion: route.endpointVersion, EndpointURL: route.baseURL, RouteVersion: route.version, SelectionVersion: route.selectionVersion}
	if route.endpointID == 0 {
		h.EndpointURL, _ = normalizeEndpointBase(oldBase)
		return h, relay, nil
	}
	list, err := s.stationEndpoints(ctx, tx, station, false)
	if err != nil {
		return h, false, err
	}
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
		connection, account, err := s.endpointBinding(ctx, tx, station)
		if err != nil {
			// A missing station or conflicting binding invalidates the target;
			// a failed read only prevents this attempt from proceeding.
			var invalid validationError
			if errors.Is(err, sql.ErrNoRows) || errors.As(err, &invalid) {
				return h, false, endpointChanged
			}
			return h, false, err
		}
		if connection == 0 || connection != ep.ConnectionID || account != ep.AccountID {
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

// A saved work settles its station/group/model demand, snapshot and recovery
// plan regardless of a later route change. This does not publish route health.
// Only failures need the stale-task guard against applying a new backoff.
func (s *store) finishDetection(ctx context.Context, tx *sql.Tx, task runTask, outcome string) error {
	if outcome != "success" && task.endpoint.EndpointID != 0 {
		if _, err := s.stationEndpoints(ctx, tx, task.stationID, true); err != nil {
			return err
		}
		if _, err := s.readEgress(ctx, tx, task.stationID, true); err != nil {
			return err
		}
		if err := s.recheckPelican(ctx, tx, task); err != nil {
			var invalid validationError
			if !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, relaytransport.ErrNoRoute) && !errors.As(err, &invalid) {
				return err
			}
			var recovering bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pelican_recovery_plans WHERE active_task=? AND phase='running')`, task.id).Scan(&recovering); err != nil {
				return err
			}
			if recovering {
				return finishPelicanRun(ctx, tx, task.id, "error")
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM auto_pelican_targets WHERE run_id=?`, task.id)
			return err
		}
	}
	return finishPelicanRun(ctx, tx, task.id, outcome)
}
