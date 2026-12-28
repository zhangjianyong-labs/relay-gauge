package relaygauge

import (
	"context"
	"crypto/subtle"
	"slices"

	"relaygauge/internal/relaytransport"
	"relaygauge/internal/responses"
)

// Keep only this attempt's authorization, not a whole configuration generation.
type relayTarget struct {
	digest      []byte
	model, base string
	channels    []int64
	group       nodeGroup
	snap        egressSnapshot
}

// Only original channels are eligible. The same group is a backup only
// after an automatic switch to another qualified exit or endpoint.
func (t *relayTarget) allowsBackup(g nodeGroup, snap egressSnapshot) bool {
	if g.ID != t.group.ID {
		return slices.Contains(t.channels, g.ID)
	}
	return t.snap.auto && snap.auto && t.snap.version == snap.version &&
		t.snap.routeKey != snap.routeKey && t.group.sameRelayIdentity(g)
}

func (s *store) relayConfig(t *relayTarget) (*nodeConfig, error) {
	c, err := s.currentConfig()
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare(t.digest, c.digest) != 1 {
		return nil, responses.ErrUnauthorized
	}
	return c, nil
}

// A pending request may only use its original credentials and destination.
func (s *store) checkRelaySend(ctx context.Context, t *relayTarget) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, err := s.relayConfig(t)
	if err != nil {
		return err
	}
	g := t.group
	if !slices.Contains(c.channels[t.model], g.ID) || !g.sameRelayIdentity(c.groups[g.ID]) ||
		t.snap.endpointID == 0 && c.stations[g.stationID].BaseURL != t.base {
		return responses.ErrUnavailable
	}
	exits := make(map[int64]relayExit)
	candidates := s.relayCandidates(c, t.model, []int64{g.ID}, exits)
	if choice, _ := chooseCodexRoute(candidates, c.quality); choice.GroupID != g.ID ||
		t.snap.checkCurrent(exits[g.stationID].snap) != nil {
		return responses.ErrUnavailable
	}
	return nil
}

// Target resolution can block. Do not publish a selection until its
// destination is checked and the candidate still has permission to send.
func (s *store) prepareRelay(station int64, snap egressSnapshot, check func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := check(ctx); err != nil || snap.endpointID == 0 {
			return err
		}
		if err := s.checkEndpointTarget(ctx, snap.baseURL); err != nil {
			if snap.auto && ctx.Err() == nil && resolutionFailed(err) {
				// No HTTP attempt was made: the proxy's trip observer will not run.
				s.observeTrip(trafficKey{station: station, version: snap.version}, snap, &routeTrip{err: relaytransport.ErrUnavailable}, false, 0)
			}
			return responses.ErrUnavailable
		}
		return check(ctx)
	}
}
