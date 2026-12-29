package relaygauge

import (
	"bytes"
	"slices"
	"sync"
	"time"

	"relaygauge/internal/responses"
)

type channelKey struct {
	model   string
	groupID int64
}

type routeAlertKey struct {
	manualRevision, fingerprintRun int64
}

type routeAlert struct {
	key       routeAlertKey
	pendingID int64 // Only set when a lost COMMIT receipt could not be reconciled.
}

type codexHealth struct {
	alerts   map[string]*routeAlert
	mu       sync.Mutex
	channels map[channelKey]*channelHealth
}

type channelHealth struct {
	previous, latest time.Time
	until            time.Time
	reason           string
}

func (a nodeGroup) sameRelayIdentity(b nodeGroup) bool {
	return a.stationID == b.stationID && a.connectionID == b.connectionID &&
		a.remoteID == b.remoteID && a.remoteKeyID == b.remoteKeyID &&
		a.credential == b.credential && bytes.Equal(a.identity, b.identity)
}

// Publish under the health lock so a new selection cannot inherit a removed
// channel's observer, even when the same group is immediately added back.
func (s *store) publishRouteConfig(previous, next *nodeConfig) {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	for model := range h.alerts {
		if len(next.channels[model]) == 0 {
			delete(h.alerts, model)
		}
	}
	for key := range h.channels {
		a, b := previous.groups[key.groupID], next.groups[key.groupID]
		if !slices.Contains(next.channels[key.model], key.groupID) ||
			!a.sameRelayIdentity(b) {
			delete(h.channels, key)
		}
	}
	s.config.current.Store(next)
}

func (s *store) codexRouteFreeze(model string, groupID int64) (time.Time, string) {
	h := &s.health
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.channels[channelKey{model, groupID}].freeze(time.Now())
}

func (h *channelHealth) freeze(now time.Time) (time.Time, string) {
	if h != nil && h.until.After(now) {
		return h.until, h.reason
	}
	return time.Time{}, ""
}

func (s *store) codexRouteHealthObserver(c *nodeConfig, model string, groupID int64) func(responses.HealthResult) {
	h := &s.health
	key := channelKey{model, groupID}
	h.mu.Lock()
	defer h.mu.Unlock()
	if current, err := s.currentConfig(); err != nil || c != current || !slices.Contains(c.channels[model], groupID) {
		return nil
	}
	if h.channels == nil {
		h.channels = make(map[channelKey]*channelHealth)
	}
	state := h.channels[key]
	if state == nil {
		state = new(channelHealth)
		h.channels[key] = state
	}
	// A request that reached the upstream attempt (even a 4xx) proves
	// availability. A final veto or a late result from before the outage does not.
	alert := h.alerts[model]
	return func(result responses.HealthResult) {
		h.mu.Lock()
		if alert != nil && h.alerts[model] == alert && h.channels[key] == state &&
			(result.Outcome == "success" || result.Kind != "") {
			delete(h.alerts, model)
		}
		frozen := h.channels[key] == state && state.observe(time.Now(), result)
		h.mu.Unlock()
		if frozen {
			s.signalWorkbench()
		}
	}
}

func (h *channelHealth) observe(now time.Time, result responses.HealthResult) bool {
	if h.until.After(now) {
		return false
	}
	if result.Outcome == "success" {
		*h = channelHealth{}
		return false
	}
	if result.Outcome != "error" {
		return false
	}
	switch result.Kind {
	case "connect", "timeout", "upstream_idle_timeout", "upstream_timeout", "format", "stream":
	case "http":
		if result.HTTPStatus != 408 && result.HTTPStatus != 429 && result.HTTPStatus < 500 {
			return false
		}
	default:
		return false
	}
	// Only the two latest failures can contribute to the next threshold.
	// Keep the newer one even when the older one falls out of the window.
	if h.previous.IsZero() || now.Sub(h.previous) >= time.Minute {
		h.previous, h.latest = h.latest, now
		return false
	}
	*h = channelHealth{until: now.Add(5 * time.Minute), reason: result.Kind}
	return true
}
