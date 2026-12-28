package relaygauge

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

const priceBackfillDDL = `CREATE TABLE IF NOT EXISTS official_price_backfills (
 request_id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
 model VARCHAR(191) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
 version VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 kind VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 at DATETIME(6) NOT NULL,
 observed_at VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 input_price VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 output_price VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 KEY official_backfill_model (model, version)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`

type priceBackfillView struct {
	Version    string `json:"version"`
	Kind       string `json:"kind"`
	At         string `json:"at"`
	ObservedAt string `json:"observed_at"`
	Input      string `json:"input"`
	Output     string `json:"output"`
}

// Price presence, rather than estimate_reason, identifies eligibility because usage
// errors take precedence over missing prices in older cost snapshots.
const missingOfficialPriceSQL = `IF(r.node_id IS NULL,
 fees.price_version IS NULL AND fees.input_price_per_million IS NULL AND fees.output_price_per_million IS NULL
 AND fees.standard_amount IS NULL AND fees.estimate_amount IS NULL,
 r.price_version IS NULL AND r.input_price_per_million IS NULL AND r.output_price_per_million IS NULL
 AND r.standard_amount IS NULL AND r.estimate_amount IS NULL)`

const backfillSources = `codex_relay_requests r
 LEFT JOIN codex_relay_request_details d ON r.node_id IS NULL AND d.request_id = r.id
 JOIN official_model_prices p ON p.model = CASE WHEN LOWER(TRIM(r.model)) LIKE 'openai/%'
 THEN SUBSTRING(LOWER(TRIM(r.model)), 8) ELSE LOWER(TRIM(r.model)) END
 LEFT JOIN codex_relay_request_usage u ON r.node_id IS NULL AND u.request_id = r.id
 LEFT JOIN codex_relay_request_costs fees ON r.node_id IS NULL AND fees.request_id = r.id`

const backfillEligibility = `r.status NOT IN ('active','running') AND r.finished_at IS NOT NULL
 AND IF(r.node_id IS NULL,d.input_tokens,r.input_tokens) >= 0 AND IF(r.node_id IS NULL,d.output_tokens,r.output_tokens) >= 0
 AND COALESCE(IF(r.node_id IS NULL,u.input_status,r.input_status), 'valid') = 'valid'
 AND ` + missingOfficialPriceSQL + `
 AND JSON_EXTRACT(p.data, '$.active') IS NOT NULL AND JSON_TYPE(JSON_EXTRACT(p.data, '$.active')) <> 'NULL'`

// Return candidates processed, including any that changed before the locking
// read. Otherwise a full page can look short and stop the sweep prematurely.
func (s *store) backfillPrices(ctx context.Context, tx *sql.Tx) (int, error) {
	// Discover without locks: a locking scan can hold even already-priced
	// details while waiting for the request row held by a concurrent writer.
	// LIMIT materializes the candidates. Lock request first, then recheck
	// eligibility and use only the current values from the locking read.
	rows, err := tx.QueryContext(ctx, `SELECT /*+ NO_BNL() NO_BKA() */ STRAIGHT_JOIN
 candidate.id, COALESCE(r.node_id,owner.node_id,''),COALESCE(DATE_FORMAT(r.started_at + INTERVAL 8 HOUR,'%Y-%m-%d'),''), COALESCE(p.model,''), COALESCE(IF(r.node_id IS NULL,d.input_tokens,r.input_tokens),0), COALESCE(IF(r.node_id IS NULL,d.output_tokens,r.output_tokens),0),
 r.node_id IS NOT NULL,fees.request_id IS NOT NULL,IF(r.node_id IS NULL,fees.group_multiplier,r.group_multiplier),
 IF(r.node_id IS NULL,d.cached_tokens,r.cached_tokens),COALESCE(IF(r.node_id IS NULL,u.cached_status,r.cached_status),'')
 FROM (SELECT r.id FROM `+backfillSources+` WHERE `+backfillEligibility+`
 ORDER BY r.id LIMIT 200) candidate
 LEFT JOIN (`+backfillSources+`) ON r.id=candidate.id AND `+backfillEligibility+`
 LEFT JOIN codex_relay_request_nodes owner ON r.node_id IS NULL AND owner.request_id=r.id
 ORDER BY candidate.id FOR UPDATE OF r,d,u,fees,owner`)
	if err != nil {
		return 0, err
	}
	type candidate struct {
		day             priceDay
		id, model       string
		input, output   int64
		inline, hasCost bool
		multiplier      sql.NullString
		cached          *int64
		cacheState      string
	}
	var models []string
	var candidates []candidate
	var processed int
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.id, &item.day.nodeID, &item.day.day, &item.model, &item.input, &item.output, &item.inline, &item.hasCost, &item.multiplier, &item.cached, &item.cacheState); err != nil {
			rows.Close()
			return 0, err
		}
		processed++
		if item.model != "" {
			models = append(models, item.model)
			candidates = append(candidates, item)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(candidates) == 0 {
		return processed, nil
	}
	// A check can publish many prices in model order. Take shared price
	// locks in that same order, after obtaining all request locks, and
	// calculate from the version current at this second read.
	filter, args := priceFilter(models)
	prices, err := readPriceRows(ctx, tx, filter+" ORDER BY model FOR SHARE", args...)
	if err != nil {
		return 0, err
	}
	days := make([]priceDay, 0, len(candidates))
	var batch estimateBatch
	var existing, missing, records, inline []any
	var inlineCount int
	for _, item := range candidates {
		days = append(days, item.day)
		price := prices[item.model]
		if price == nil || price.Active == nil || price.Version == "" {
			return 0, fmt.Errorf("invalid active official price for %s", item.model)
		}
		snapshot := price.Active.snapshot()
		snapshot.CachedTokens = item.cached
		snapshot.CacheInvalid = item.cacheState == "invalid"
		if item.multiplier.Valid {
			snapshot.GroupMultiplier = &item.multiplier.String
		}
		result := estimateCodexRequestCost(snapshot, &item.input, &item.output)
		result.Basis.PriceVersion = price.Version
		if result.StandardAmount == nil {
			return 0, fmt.Errorf("invalid official price for %s", item.model)
		}
		row := []any{item.id, price.Version, snapshot.InputPricePerMillion, snapshot.OutputPricePerMillion, snapshot.LongContext, snapshot.LongContextThreshold,
			nullableCostString(snapshot.LongContextInputMultiplier), nullableCostString(snapshot.LongContextOutputMultiplier),
			optionalCostString(result.StandardAmount), optionalCostString(result.EstimateAmount), nullableCostString(result.Reason)}
		if item.inline {
			result.Basis.Amount = result.EstimateAmount
			raw, err := json.Marshal(result.Basis)
			if err != nil {
				return 0, err
			}
			inline = append(inline, row...)
			inline = append(inline, string(raw))
			inlineCount++
		} else {
			if err := batch.add(item.id, result); err != nil {
				return 0, err
			}
			if item.hasCost {
				existing = append(existing, row...)
			} else {
				missing = append(missing, row...)
			}
		}
		records = append(records, item.id, item.model, price.Version, price.Kind, price.ObservedAt, price.Active.Input, price.Active.Output)
	}
	// At READ COMMITTED a missing cost has no row lock. Never upsert it:
	// a concurrent insert must abort the batch, including its provenance and
	// daily invalidation. The next explicit pass rediscovers eligibility.
	const insert = `INSERT INTO codex_relay_request_costs
   (request_id,currency,price_version,input_price_per_million,output_price_per_million,long_context,long_context_threshold,
    long_context_input_multiplier,long_context_output_multiplier,standard_amount,estimate_amount,estimate_reason,estimate_recorded)
   VALUES `
	const tuple = `(?, 'USD', ?, ?, ?, ?, NULLIF(?,0), ?, ?, ?, ?, ?, 1),`
	const update = ` ON DUPLICATE KEY UPDATE currency=VALUES(currency),price_version=VALUES(price_version),
    input_price_per_million=VALUES(input_price_per_million),output_price_per_million=VALUES(output_price_per_million),
    long_context=VALUES(long_context),long_context_threshold=VALUES(long_context_threshold),
    long_context_input_multiplier=VALUES(long_context_input_multiplier),long_context_output_multiplier=VALUES(long_context_output_multiplier),
    standard_amount=VALUES(standard_amount),estimate_amount=VALUES(estimate_amount),estimate_reason=VALUES(estimate_reason),estimate_recorded=1`
	write := func(costs []any, suffix string) error {
		if len(costs) == 0 {
			return nil
		}
		values := strings.TrimSuffix(strings.Repeat(tuple, len(costs)/strings.Count(tuple, "?")), ",")
		_, err := tx.ExecContext(ctx, insert+values+suffix, costs...)
		return err
	}
	if err := write(missing, ""); err != nil {
		return 0, err
	}
	if err := write(existing, update); err != nil {
		return 0, err
	}
	// The locking read already owns these request rows. Keep the inline
	// prices, calculation basis, provenance and daily invalidation atomic.
	if inlineCount > 0 {
		const row = `SELECT CAST(? AS CHAR CHARACTER SET ascii) COLLATE ascii_bin id, ? version, ? input_price, ? output_price,
            ? long_ctx, ? threshold_tokens, ? input_factor, ? output_factor, ? standard, ? estimate, ? reason, ? basis UNION ALL `
		rows := strings.TrimSuffix(strings.Repeat(row, inlineCount), " UNION ALL ")
		result, err := tx.ExecContext(ctx, `UPDATE codex_relay_requests r JOIN (`+rows+`) fill ON fill.id=r.id
            SET r.currency='USD',r.price_version=fill.version,r.input_price_per_million=fill.input_price,
            r.output_price_per_million=fill.output_price,r.long_context=fill.long_ctx,r.long_context_threshold=NULLIF(fill.threshold_tokens,0),
            r.long_context_input_multiplier=fill.input_factor,r.long_context_output_multiplier=fill.output_factor,
            r.standard_amount=fill.standard,r.estimate_amount=fill.estimate,r.estimate_reason=fill.reason,
            r.basis=fill.basis,r.calculated_at=UTC_TIMESTAMP(6) WHERE r.node_id IS NOT NULL`, inline...)
		if err != nil {
			return 0, err
		}
		if n, err := result.RowsAffected(); err != nil || n != int64(inlineCount) {
			return 0, fmt.Errorf("price backfill affected %d of %d rows: %v", n, inlineCount, err)
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO official_price_backfills(request_id,model,version,kind,at,observed_at,input_price,output_price) VALUES `+strings.TrimSuffix(strings.Repeat("(?,?,?,?,UTC_TIMESTAMP(6),?,?,?),", len(candidates)), ","), records...)
	if err != nil {
		return 0, err
	}
	if err = batch.save(ctx, tx); err != nil {
		return 0, err
	}
	return processed, s.invalidatePriceDays(ctx, tx, days)
}

const dailyStateDDL = `CREATE TABLE IF NOT EXISTS codex_daily_state(
 node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
 start_day DATE NOT NULL, revision BIGINT NOT NULL DEFAULT 0,
 published_revision BIGINT NOT NULL DEFAULT 0, complete BOOLEAN NOT NULL DEFAULT FALSE,
 PRIMARY KEY(node_id,start_day)
) ENGINE=InnoDB`

type priceDay struct{ nodeID, day string }

// Lock days last, in a stable order across workers. Unknown legacy ownership
// has its own empty key and must never be attributed to the current process.
func (s *store) invalidatePriceDays(ctx context.Context, tx *sql.Tx, days []priceDay) error {
	if len(days) == 0 {
		return nil
	}
	slices.SortFunc(days, func(a, b priceDay) int {
		return cmp.Or(cmp.Compare(a.nodeID, b.nodeID), cmp.Compare(a.day, b.day))
	})
	days = slices.Compact(days)
	args := make([]any, 0, 2*len(days))
	for _, d := range days {
		args = append(args, d.nodeID, d.day)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO codex_daily_state(node_id,start_day,revision) VALUES `+
		strings.TrimSuffix(strings.Repeat("(?,?,1),", len(days)), ",")+
		` ON DUPLICATE KEY UPDATE revision=revision+1,complete=FALSE`, args...)
	return err
}
