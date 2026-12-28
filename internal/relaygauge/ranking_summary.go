package relaygauge

import (
	"crypto/sha256"
	"errors"
	"math/big"
)

var errRankingPending = errors.New("ranking summary unavailable")

type rankStats struct {
	// Version this field with channelRowSQL; missing versions use live rows.
	Stamp []byte `json:"s1,omitempty"`

	Total, Success, Failed                                                    int64
	Duration, Durations, First, Firsts, Output, Elapsed, Hits, Input, Samples int64
	Pricing                                                                   rankingPricing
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
	a.Pricing.Input += sign * b.Pricing.Input
	a.Pricing.Hits += sign * b.Pricing.Hits
	a.Duration += sign * b.Duration
	a.Durations += sign * b.Durations
	a.First += sign * b.First
	a.Firsts += sign * b.Firsts
	a.Output += sign * b.Output
	a.Elapsed += sign * b.Elapsed
	a.Hits += sign * b.Hits
	a.Input += sign * b.Input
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
	ratio := func(n, d int64, scale float64) *float64 {
		if d <= 0 {
			return nil
		}
		v := float64(n) * scale / float64(d)
		return &v
	}
	g.Total = a.Total
	g.SuccessRate = ratio(a.Success, a.Success+a.Failed, 1)
	g.AvgDurationMS = ratio(a.Duration, a.Durations, 0.001)
	g.AvgFirstByteMS = ratio(a.First, a.Firsts, 0.001)
	g.OutputTPS = ratio(a.Output, a.Elapsed, 1e6)
	g.CacheRate = ratio(a.Hits, a.Input, 1)
	g.CacheSamples = a.Samples
	if a.Pricing.Count < 0 || a.Pricing.Hits < 0 || a.Pricing.Input < a.Pricing.Hits {
		return errRankingPending
	}
	a.Pricing.apply(g)
	return nil
}
