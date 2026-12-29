package relaygauge

import "relaygauge/internal/responses"

// Copy both inputs from one generation. Never expose a mutable pointer into
// the configuration to the proxy or to a queued task.
func (c *nodeConfig) detectionPrice(groupID int64, model string) fingerprintPrice {
	var result fingerprintPrice
	if g, ok := c.groups[groupID]; ok && g.active {
		if g.quoteExact.Valid {
			result.Multiplier, result.QuoteUpdatedAt = &g.quoteExact.String, g.quoteAt
		} else if g.connectionID == 0 {
			value := formatPrice(g.Multiplier)
			result.Multiplier = &value
		}
	}
	if p := c.prices[priceModel(model)]; p != nil && p.Active != nil {
		rate := *p.Active
		result.Rate, result.Version = &rate, p.Version
	}
	return result
}

func (c *nodeConfig) captureRequestPrice(snap *responses.CostSnapshot, model string, groupID int64) {
	price := c.detectionPrice(groupID, model)
	snap.GroupMultiplier, snap.QuoteUpdatedAt = price.Multiplier, price.QuoteUpdatedAt
	var rate codexRequestCostSnapshot
	if price.Rate != nil {
		rate = price.Rate.snapshot()
	}
	snap.CachedPrice, snap.LongCachedPrice = rate.CachedPrice, rate.LongCachedPrice
	snap.Currency, snap.PriceVersion = rate.Currency, price.Version
	snap.InputPricePerMillion, snap.OutputPricePerMillion = rate.InputPricePerMillion, rate.OutputPricePerMillion
	snap.LongContext, snap.LongContextThreshold = rate.LongContext, rate.LongContextThreshold
	snap.LongContextInputMultiplier, snap.LongContextOutputMultiplier = rate.LongContextInputMultiplier, rate.LongContextOutputMultiplier
}
