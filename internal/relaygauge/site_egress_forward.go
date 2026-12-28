package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"slices"

	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
)

// An upstream is selected once. A change between selection and sending can
// only abort that attempt, never substitute another credential or destination.
func (s *store) checkRelaySend(station, group int64, model string, snap egressSnapshot, credential [sha256.Size]byte) func(context.Context) error {
	return func(ctx context.Context) error {
		if _, err := s.currentConfig(); err != nil {
			return err
		}
		if until, _ := s.codexRouteFreeze(model, group); !until.IsZero() {
			return responses.ErrUnavailable
		}
		if snap.endpointID == 0 {
			// Legacy routes have no endpoint to recheck.
			return nil
		}
		if err := s.checkEndpointTarget(ctx, snap.baseURL); err != nil {
			if snap.auto && ctx.Err() == nil && resolutionFailed(err) {
				// No HTTP attempt was made: the proxy's trip observer will not run.
				s.observeTrip(trafficKey{station: station, version: snap.version}, snap, &routeTrip{err: relaytransport.ErrUnavailable}, false, 0)
			}
			return responses.ErrUnavailable
		}
		return s.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			current, err := s.siteEgressNode(ctx, tx, station)
			if err != nil {
				return err
			}
			if err := snap.checkCurrent(current); err != nil {
				return err
			}
			if !current.allowsModel(group, model) {
				return responses.ErrUnavailable
			}
			var data, sealed, cached []byte
			err = tx.QueryRowContext(ctx, `SELECT (SELECT routes_json FROM codex_model_routes WHERE id=1),k.ciphertext,m.models_json `+codexGroupSourceSQL+` AND s.id=? AND g.id=? AND b.connection_id=?`, station, group, snap.connectionID).Scan(&data, &sealed, &cached)
			if err != nil || sha256.Sum256(sealed) != credential {
				return responses.ErrUnavailable
			}
			channels, err := loadCodexRouteChannels(ctx, tx, data)
			if err != nil || !slices.Contains(channels[model], group) {
				return responses.ErrUnavailable
			}
			models, err := codexGroupModels(cached)
			if err != nil || !slices.Contains(models, model) {
				return responses.ErrUnavailable
			}
			return nil
		})
	}
}
