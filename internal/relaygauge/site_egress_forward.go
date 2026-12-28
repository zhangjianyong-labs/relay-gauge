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

	// Used serially by this request's Prepare, BeforeSend and notification.
	previous      *relayTarget
	addressFailed bool
	outage        []responsesRouteGroup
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

func (t *relayTarget) matches(c *nodeConfig, snap egressSnapshot) bool {
	return t.group.sameRelayIdentity(c.groups[t.group.ID]) &&
		(t.snap.endpointID != 0 || c.stations[t.group.stationID].BaseURL == t.base) &&
		t.snap.checkCurrent(snap) == nil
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
	if !slices.Contains(c.channels[t.model], g.ID) {
		return s.rejectRelay(c, t)
	}
	exits := make(map[int64]relayExit)
	candidates := s.relayCandidates(c, t.model, []int64{g.ID}, exits)
	if choice, _ := chooseCodexRoute(candidates); choice.GroupID != g.ID ||
		!t.matches(c, exits[g.stationID].snap) {
		return s.rejectRelay(c, t)
	}
	return nil
}

// Target resolution can block. Do not publish a selection until its
// destination is checked and the candidate still has permission to send.
func (s *store) prepareRelay(t *relayTarget, check func(context.Context) error) func(context.Context) error {
	snap := t.snap
	return func(ctx context.Context) error {
		if err := check(ctx); err != nil || snap.endpointID == 0 {
			return err
		}
		if err := s.checkEndpointTarget(ctx, snap.baseURL); err != nil {
			if canceled := ctx.Err(); canceled != nil {
				return canceled
			}
			t.addressFailed = true
			if snap.auto && resolutionFailed(err) {
				// No HTTP attempt was made: the proxy's trip observer will not run.
				s.observeTrip(trafficKey{station: t.group.stationID, version: snap.version}, snap, &routeTrip{err: relaytransport.ErrUnavailable}, false, 0)
			}
			c, err := s.relayConfig(t)
			if err != nil {
				return err
			}
			return s.rejectRelay(c, t)
		}
		return check(ctx)
	}
}
