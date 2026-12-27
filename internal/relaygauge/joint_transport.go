package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"relaygauge/internal/relaytransport"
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

// Check the actual target, account and credential together just before the
// send. Never retain the transaction while waiting for an upstream response.
func (j *probeJob) checkSend(ctx context.Context, ep stationEndpoint, node string, group int64, key string) error {
	return j.db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
		current, err := j.db.authorizedEndpoint(ctx, tx, j.station, ep.ID)
		if err != nil {
			return err
		}
		if current.Version != ep.Version || current.BaseURL != ep.BaseURL || !current.ProbeAllowed || current.Compatibility {
			return endpointChanged
		}
		var allowed bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM station_egress_settings e JOIN endpoint_migration m ON m.id=1 AND m.phase='active'
  WHERE e.station_id=? AND e.node_id=? AND e.mode='auto' AND e.config_version=? AND e.sequence_no=?
  AND (?='direct' OR EXISTS(SELECT 1 FROM proxy_nodes p WHERE p.node_id=e.node_id AND p.id=? AND p.available=1)))`, j.station, j.db.nodeID, j.version, j.seq, node, node).Scan(&allowed)
		if err != nil {
			return err
		}
		if !allowed {
			return endpointChanged
		}
		if group != 0 {
			saved, _, err := j.db.readGroupCredentials(ctx, tx, j.station, group, j.inputs.base)
			if err != nil {
				return err
			}
			if saved == "" || saved != key {
				return endpointChanged
			}
		}
		return nil
	})
}
