package relaygauge

import (
	"context"
	"errors"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/relaytransport"
	"relaygauge/internal/routeprobe"
)

// Waiting for rate-limit windows must not occupy the instance's network
// permits. Keep the embargo across rounds, including emergency confirmations.
func (p *probeScheduler) waitEndpoint(ctx context.Context, id int64) bool {
	for {
		p.mu.Lock()
		until := p.retry[id]
		if !time.Now().Before(until) {
			delete(p.retry, id)
			p.mu.Unlock()
			return true
		}
		p.mu.Unlock()
		timer := time.NewTimer(time.Until(until))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}
func (p *probeScheduler) delayEndpoint(id int64, raw string) {
	until, err := http.ParseTime(raw)
	if err != nil {
		seconds, err := strconv.ParseUint(raw, 10, 32)
		if err != nil {
			seconds = 1
		}
		until = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.retry == nil {
		p.retry = map[int64]time.Time{}
	}
	if until.After(p.retry[id]) {
		p.retry[id] = until
	}
}

// A transient resolution failure is local to this route. Safety refusals,
// task cancellation and stale credentials are not network observations.
func resolutionFailed(err error) bool {
	var dns *net.DNSError
	return errors.Is(err, relaytransport.ErrUnavailable) || errors.As(err, &dns)
}

// Check after all waits and target validation, immediately before RoundTrip.
// The same fence applies to legacy probes, including credentialed recovery.
func (j *probeJob) checkSend(ctx context.Context, ep stationEndpoint, node string, group int64, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := &j.db.probes
	p.mu.Lock()
	defer p.mu.Unlock()
	c, err := j.db.currentConfig()
	if err != nil {
		return err
	}
	site := p.sites[j.station]
	if p.jobs[j.station] != j || site == nil || site.Mode != "auto" || site.Version != j.version || site.seq != j.seq || site.inputs.frozen ||
		site.inputs.fingerprint != j.inputs.fingerprint || site.SelectionVersion != j.state.SelectionVersion {
		return endpointChanged
	}
	if node != routeprobe.Direct && (c.nodes[node] == nil || !reflect.DeepEqual(c.nodes[node], j.inputs.nodes[node])) {
		return endpointChanged
	}
	if j.inputs.joint {
		current, ok := c.endpoint(j.station, ep.ID)
		if !ok || current.Version != ep.Version || current.BaseURL != ep.BaseURL || !current.ProbeAllowed || current.Compatibility {
			return endpointChanged
		}
	} else if c.stations[j.station].BaseURL != j.inputs.base {
		return endpointChanged
	}
	if group != 0 || key != "" {
		g := c.groups[group]
		if !g.active || g.stationID != j.station || g.RelayUnavailable || key == "" || key != g.key {
			return endpointChanged
		}
	}
	return nil
}

func copyProbeNode(node *proxysub.Node) *proxysub.Node {
	if node == nil {
		return nil
	}
	n := *node
	if n.VLESS != nil {
		v := *n.VLESS
		n.VLESS = &v
	}
	return &n
}
