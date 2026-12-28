package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/big"
	"strings"
)

const estimateDDL = `CREATE TABLE IF NOT EXISTS codex_cache_estimates (
 request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin PRIMARY KEY,
 basis TEXT NOT NULL, calculated_at DATETIME(6) NOT NULL
) ENGINE=InnoDB`

type estimateBasis struct {
	PriceVersion    string  `json:"price_version,omitempty"`
	Version         int     `json:"version"`
	Quote           *string `json:"quote"`
	QuoteUpdatedAt  string  `json:"quote_updated_at,omitempty"`
	CachedPrice     string  `json:"cached_price,omitempty"`
	LongCachedPrice string  `json:"long_cached_price,omitempty"`
	InputPrice      string  `json:"input_price,omitempty"`
	CachePrice      string  `json:"cache_price,omitempty"`
	OutputPrice     string  `json:"output_price,omitempty"`
	Long            bool    `json:"long"`
	Uncached        int64   `json:"uncached"`
	InputAmount     string  `json:"input_amount,omitempty"`
	CacheAmount     string  `json:"cache_amount,omitempty"`
	OutputAmount    string  `json:"output_amount,omitempty"`
	Amount          *string `json:"amount,omitempty"`
	Original        *string `json:"original,omitempty"`
	Warning         string  `json:"warning,omitempty"`
	CalculatedAt    string  `json:"calculated_at,omitempty"`
}

type estimateBatch []any

func (batch *estimateBatch) add(id string, result codexRequestCostEstimate) error {
	result.Basis.Amount = result.EstimateAmount
	raw, err := json.Marshal(result.Basis)
	if err == nil {
		*batch = append(*batch, id, string(raw))
	}
	return err
}
func (batch estimateBatch) save(ctx context.Context, tx *sql.Tx) error {
	if len(batch) == 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES `+
		strings.TrimSuffix(strings.Repeat("(?,?,UTC_TIMESTAMP(6)),", len(batch)/2), ","), batch...)
	return err
}

func (s *store) saveRankingBackfill(ctx context.Context, tx *sql.Tx, batch estimateBatch, ids ...any) error {
	if err := batch.save(ctx, tx); err != nil || !s.rankingSummary {
		return err
	}

	for i := 0; i < len(batch); i += 2 {
		ids = append(ids, batch[i])
	}
	return s.queueRanking(ctx, tx, ids...)
}

// Only activated versions can supply historical cache prices. The current
// version may also carry metadata added to a seed after initial installation.
func estimatePrices(ctx context.Context, tx *sql.Tx, models ...string) (map[[2]string]priceRate, error) {
	rates := map[[2]string]priceRate{}
	filter, args := priceFilter(models)
	rows, err := tx.QueryContext(ctx, "SELECT model,data FROM official_model_price_history"+filter+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var model string
		var raw []byte
		var c priceChange
		if err := rows.Scan(&model, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			return nil, err
		}
		if c.Price != nil && (c.Event == "seed" || c.Event == "enabled" || c.Event == "confirmed") {
			rates[[2]string{model, c.Version}] = *c.Price
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	prices, err := readPriceRows(ctx, tx, filter, args...)
	if err != nil {
		return nil, err
	}
	for model, p := range prices {
		if p.Active != nil {
			rates[[2]string{model, p.Version}] = *p.Active
		}
	}
	return rates, nil
}

// Current requests store their basis inline. For legacy rows do a nonlocking
// candidate read, then lock the request before checking the original cost
// and the absence of a cache basis again. Never replace another writer's basis.
func (s *store) backfillCacheEstimates(ctx context.Context, tx *sql.Tx) (int, error) {
	const sources = `codex_relay_requests r JOIN codex_relay_request_costs f ON f.request_id=r.id
 LEFT JOIN codex_cache_estimates e ON e.request_id=r.id`
	const eligible = `r.node_id IS NULL AND e.request_id IS NULL AND f.estimate_amount IS NOT NULL AND r.finished_at IS NOT NULL`
	rows, err := tx.QueryContext(ctx, `SELECT /*+ NO_BNL() NO_BKA() */ STRAIGHT_JOIN
 candidate.id,COALESCE(owner.node_id,''),COALESCE(DATE_FORMAT(r.started_at + INTERVAL 8 HOUR,'%Y-%m-%d'),''),
 COALESCE(r.model,''),COALESCE(f.price_version,''),f.group_multiplier,COALESCE(f.estimate_amount,''),
 d.input_tokens,d.output_tokens,d.cached_tokens,COALESCE(u.cached_status,''),COALESCE(u.input_status,''),
 f.standard_amount,f.currency,f.input_price_per_million,f.output_price_per_million
 FROM (SELECT r.id FROM `+sources+` WHERE `+eligible+` ORDER BY r.id LIMIT 200) candidate
 LEFT JOIN (`+sources+`) ON r.id=candidate.id AND `+eligible+`
 LEFT JOIN codex_relay_request_nodes owner ON owner.request_id=r.id
 LEFT JOIN codex_relay_request_details d ON d.request_id=r.id
 LEFT JOIN codex_relay_request_usage u ON u.request_id=r.id
 ORDER BY candidate.id FOR UPDATE`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type old struct {
		id, model, version, original, cacheState, inputState string
		quote, standard, currency, inPrice, outPrice         *string
		input, output, cached                                *int64
	}
	var models []string
	var items []old
	var days []priceDay
	processed := 0
	for rows.Next() {
		var t old
		var day priceDay
		if err := rows.Scan(&t.id, &day.nodeID, &day.day, &t.model, &t.version, &t.quote, &t.original, &t.input, &t.output, &t.cached, &t.cacheState, &t.inputState, &t.standard, &t.currency, &t.inPrice, &t.outPrice); err != nil {
			return 0, err
		}
		processed++
		if day.day == "" {
			continue
		}
		days = append(days, day)
		models = append(models, priceModel(t.model))
		items = append(items, t)
	}
	if err := rows.Err(); err != nil || len(items) == 0 {
		return processed, err
	}
	rates, err := estimatePrices(ctx, tx, models...)
	if err != nil {
		return 0, err
	}
	var batch estimateBatch
	for _, t := range items {
		rate, found := rates[[2]string{priceModel(t.model), t.version}]
		snap := rate.snapshot()
		snap.GroupMultiplier = t.quote
		snap.CachedTokens = t.cached
		snap.CacheInvalid = t.cacheState == "invalid"
		result := estimateCodexRequestCost(snap, t.input, t.output)
		priceMatches := found && t.version != "" && t.currency != nil && *t.currency == "USD" &&
			samePrice(t.inPrice, rate.Input) && samePrice(t.outPrice, rate.Output) &&
			result.StandardAmount != nil && samePrice(t.standard, *result.StandardAmount)
		if !priceMatches || result.EstimateAmount == nil || result.Basis.Warning != "" ||
			t.inputState == "invalid" || t.cacheState == "missing" {
			result = codexRequestCostEstimate{Basis: estimateBasis{Version: 1, Quote: t.quote, Warning: "historical_basis_missing"}, EstimateAmount: &t.original}
		} else {
			result.Basis.Original = &t.original
		}
		result.Basis.PriceVersion = t.version
		if err := batch.add(t.id, result); err != nil {
			return 0, err
		}
	}
	if err = s.saveRankingBackfill(ctx, tx, batch); err != nil {
		return 0, err
	}
	return processed, s.invalidatePriceDays(ctx, tx, days)
}
func samePrice(raw *string, value string) bool {
	if raw == nil {
		return false
	}
	a, ok := new(big.Rat).SetString(*raw)
	b, valid := new(big.Rat).SetString(value)
	return ok && valid && a.Cmp(b) == 0
}
