package relaygauge

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
)

var errRankingPending = errors.New("ranking summary unavailable")

// SUM(BIGINT) is decimal in MySQL. Preserve it through JSON and merges;
// convert to floating point only for the final display metric.
type sampleSum struct{ big.Int }

// JSON_EXTRACT converts integer literals beyond uint64 to doubles. Store
// decimal strings so the channel projection is as exact as the full row.
func (n sampleSum) MarshalJSON() ([]byte, error) { return json.Marshal(n.String()) }

func (n *sampleSum) UnmarshalJSON(data []byte) error {
	var v string
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	return n.Scan(v)
}

func (n *sampleSum) Scan(src any) error {
	var v sql.NullString
	if err := v.Scan(src); err != nil {
		return err
	}
	if _, ok := n.SetString(v.String, 10); !ok {
		return errRankingPending
	}
	return nil
}

func (n *sampleSum) value() float64 {
	v, _ := n.Float64()
	return v
}

type rankStats struct {
	// Version this field with channelRowSQL; missing versions use live rows.
	Stamp []byte `json:"s1,omitempty"`

	Total, Success, Failed                        int64
	Durations, Firsts, Samples                    int64
	Duration, First, Output, Elapsed, Hits, Input sampleSum
	Pricing                                       rankingPricing
}

func (a *rankStats) merge(b *rankStats, sign int64) {
	// Merge disjoint populations with the same digest used by drill-down.
	if a.Total == 0 {
		a.Stamp = make([]byte, sha256.Size)
	}
	if len(a.Stamp) != sha256.Size || len(b.Stamp) != sha256.Size {
		a.Stamp = nil
	} else {
		for i, v := range b.Stamp {
			a.Stamp[i] ^= v
		}
	}
	a.Total += sign * b.Total
	a.Success += sign * b.Success
	a.Failed += sign * b.Failed
	a.Pricing.Count += sign * b.Pricing.Count
	combine := (*big.Int).Add
	if sign < 0 {
		combine = (*big.Int).Sub
	}
	combine(&a.Pricing.Input, &a.Pricing.Input, &b.Pricing.Input)
	combine(&a.Pricing.Hits, &a.Pricing.Hits, &b.Pricing.Hits)
	combine(&a.Duration.Int, &a.Duration.Int, &b.Duration.Int)
	a.Durations += sign * b.Durations
	combine(&a.First.Int, &a.First.Int, &b.First.Int)
	a.Firsts += sign * b.Firsts
	combine(&a.Output.Int, &a.Output.Int, &b.Output.Int)
	combine(&a.Elapsed.Int, &a.Elapsed.Int, &b.Elapsed.Int)
	combine(&a.Hits.Int, &a.Hits.Int, &b.Hits.Int)
	combine(&a.Input.Int, &a.Input.Int, &b.Input.Int)
	a.Samples += sign * b.Samples
	add := (*big.Rat).Add
	if sign < 0 {
		add = (*big.Rat).Sub
	}
	add(&a.Pricing.FullInput, &a.Pricing.FullInput, &b.Pricing.FullInput)
	add(&a.Pricing.CachedInput, &a.Pricing.CachedInput, &b.Pricing.CachedInput)
	add(&a.Pricing.Output, &a.Pricing.Output, &b.Pricing.Output)
}

func (a *rankStats) apply(g *groupRanking) error {
	ratio := func(n, d, scale float64) *float64 {
		if d <= 0 {
			return nil
		}
		v := n * scale / d
		return &v
	}
	g.Total = a.Total
	g.SuccessRate = ratio(float64(a.Success), float64(a.Success+a.Failed), 1)
	g.AvgDurationMS = ratio(a.Duration.value(), float64(a.Durations), 0.001)
	g.AvgFirstByteMS = ratio(a.First.value(), float64(a.Firsts), 0.001)
	g.OutputTPS = ratio(a.Output.value(), a.Elapsed.value(), 1e6)
	g.CacheRate = ratio(a.Hits.value(), a.Input.value(), 1)
	g.CacheSamples = a.Samples
	if a.Pricing.Count < 0 || a.Pricing.Hits.Sign() < 0 || a.Pricing.Input.Cmp(&a.Pricing.Hits) < 0 {
		return errRankingPending
	}
	a.Pricing.apply(g)
	return nil
}
