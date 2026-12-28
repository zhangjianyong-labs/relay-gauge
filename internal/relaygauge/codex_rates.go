package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/big"
	"sync"
	"time"
)

type codexRates struct {
	AsOf time.Time   `json:"as_of"`
	RPM  int64       `json:"rpm"`
	TPM  json.Number `json:"tpm"`
}

// Keep both partial seconds for the inclusive completion-time window.
// A late commit may arrive out of order; it must not evict a newer second.
type codexRateWindow struct {
	mu      sync.RWMutex
	seconds [61]rateSecond
}

type rateSecond struct {
	unix    int64
	total   big.Int
	samples []rateSample
}

type rateSample struct {
	at     int64
	tokens int64
}

func (w *codexRateWindow) observe(at time.Time, tokens *int64) {
	sample := rateSample{at: at.UnixMicro()}
	if tokens != nil {
		sample.tokens = *tokens
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	unix := at.Unix()
	bucket := &w.seconds[uint64(unix)%uint64(len(w.seconds))]
	if bucket.unix != unix {
		if len(bucket.samples) > 0 && bucket.unix > unix {
			return
		}
		*bucket = rateSecond{unix: unix}
	}
	bucket.samples = append(bucket.samples, sample)
	bucket.total.Add(&bucket.total, big.NewInt(sample.tokens))
}

func (w *codexRateWindow) snapshot(now time.Time) codexRates {
	result := codexRates{AsOf: now.UTC().Truncate(time.Microsecond)}
	start := now.Add(-time.Minute)
	var sum, n big.Int
	w.mu.RLock()
	defer w.mu.RUnlock()
	for i := range w.seconds {
		bucket := &w.seconds[i]
		if bucket.unix < start.Unix() || bucket.unix > now.Unix() {
			continue
		}
		if bucket.unix > start.Unix() && bucket.unix < now.Unix() {
			sum.Add(&sum, &bucket.total)
			result.RPM += int64(len(bucket.samples))
			continue
		}
		// Only the two edge buckets need per-sample comparisons.
		for _, v := range bucket.samples {
			if v.at >= start.UnixMicro() && v.at <= now.UnixMicro() {
				result.RPM++
				sum.Add(&sum, n.SetInt64(v.tokens))
			}
		}
	}
	result.TPM = json.Number(sum.String())
	return result
}

// Called once before admission opens. A failed or partial read fails startup.
func (s *store) loadCodexRates(ctx context.Context, now time.Time) error {
	rows, err := s.conn.QueryContext(ctx, `SELECT r.finished_at,IF(r.node_id IS NULL,d.total_tokens,r.total_tokens)
 FROM codex_relay_requests r`+codexRequestDetailsJoin+`
 WHERE r.status='success' AND r.finished_at BETWEEN ? AND ? AND `+codexNodeScopeSQL, now.Add(-time.Minute), now, s.nodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var at time.Time
		var tokens sql.NullInt64
		if err := rows.Scan(&at, &tokens); err != nil {
			return err
		}
		s.rates.observe(at, &tokens.Int64)
	}
	return rows.Err()
}
