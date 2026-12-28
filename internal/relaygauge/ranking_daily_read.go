package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/big"
	"time"
)

type dailyRange struct {
	today                   time.Time
	node, model, protocol   string
	from, to                time.Time
	pricing, includeRunning bool
}

type dailyKey struct {
	Day, Node                 string
	Station, Group            int64
	Model, Protocol, Currency string
}

type dailyRow struct {
	dailyKey
	Stats                            rankStats
	Disconnected, Interrupted        int64
	Latest                           time.Time
	LatestID, StationName, GroupName string
	PeriodStamp                      periodDigest
	Tokens                           [3]string
	Known                            [3]int64
	Reasons                          []int64
	Amount                           string
	Estimated                        int64
}

const dailyOwner = "COALESCE(r.node_id,owner.node_id,'')"
const dailyDate = "DATE(r.started_at + INTERVAL 8 HOUR)"
const dailyProtocol = "COALESCE(NULLIF(IF(r.node_id IS NULL,d.protocol,r.protocol),''),'responses')"
const dailyOwnerJoin = " LEFT JOIN codex_relay_request_nodes owner ON r.node_id IS NULL AND owner.request_id=r.id "
const dailyDimensions = "start_day,owner_id,station,grp,model_key,protocol_key,unit"

func (q dailyRange) details(mixed bool) (string, []any) {
	where := " WHERE TRUE"
	if !q.includeRunning {
		where += " AND " + codexTerminalSQL
	}
	var args []any
	add := func(test string, value any) { where += " AND " + test; args = append(args, value) }
	if !q.from.IsZero() {
		add("r.started_at>=?", q.from)
	}
	if !q.to.IsZero() {
		add("r.started_at<?", q.to)
	}
	if q.node != "" {
		add(dailyOwner+"=?", q.node)
	}
	if q.model != "" {
		add("BINARY r.model=?", q.model)
	}
	if q.protocol != "" {
		add(dailyProtocol+"=?", q.protocol)
	}
	if mixed {
		valid, params := q.validDays()
		where += " AND ("
		if q.includeRunning {
			where += "r.status IN ('running','active') OR "
		}
		where += "NOT EXISTS (SELECT 1 FROM (" + valid + ") covered WHERE covered.node_id=" + dailyOwner + " AND covered.start_day=" + dailyDate + "))"
		args = append(args, params...)
	}
	return where, args
}

// Both rebuilds and uncovered dates use the same terminal population.
// Aggregate the independent denominators, never daily averages. Exceptional
// historical amounts stay separate, as in aggregateCodexPeriod.
func aggregateDaily(ctx context.Context, tx *sql.Tx, q dailyRange, mixed bool) ([]dailyRow, error) {
	where, args := q.details(mixed)
	var flags, counts string
	for _, r := range periodReasons {
		flags += ", (" + r.predicate + ") AS " + r.code
		counts += ", COUNT(IF(" + r.code + ",1,NULL))"
	}
	query := `WITH facts AS (
 SELECT ` + dailyDate + ` start_day,` + dailyOwner + ` owner_id,` + codexChannelStationID + ` station,` + codexRequestGroupID + ` grp,
 BINARY r.model model_key,BINARY ` + dailyProtocol + ` protocol_key,BINARY COALESCE(IF(r.node_id IS NULL,fees.currency,r.currency),'') unit,
 r.started_at,r.id,` + codexRequestStationName + ` station_name,r.group_name,` + codexRequestStatus + ` status,
 ` + codexRequestDuration + ` duration_us,` + codexRequestFirstByte + ` first_byte_us,
 IF(r.node_id IS NULL,d.input_tokens,r.input_tokens) input_tokens,IF(r.node_id IS NULL,d.output_tokens,r.output_tokens) output_tokens,
 IF(r.node_id IS NULL,d.total_tokens,r.total_tokens) total_tokens,IF(r.node_id IS NULL,d.cached_tokens,r.cached_tokens) cached_tokens,
 ` + codexCacheInputStatus + ` input_status,` + codexCacheCachedStatus + ` cached_status,
 ` + historyAmountSQL + ` amount,` + channelRowSQL + ` channel_stamp,` + periodRowSQL + ` period_stamp` + flags +
		historyJoins + dailyOwnerJoin + historyCostsSQL + codexInterruptionJoin + codexCacheUsageJoin + where + `
 ), priced AS (
 SELECT facts.*,IF(amount REGEXP '^[0-9]{1,15}([.][0-9]{1,30})?$',NULL,BINARY amount) exceptional,
 ` + codexRequestMetricSamplesSQL + `
 FROM facts
 ), samples AS (
 SELECT priced.*,ROW_NUMBER() OVER(PARTITION BY ` + dailyDimensions + `,exceptional ORDER BY started_at DESC,id DESC) newest
 FROM priced
 )
 SELECT DATE_FORMAT(start_day,'%Y-%m-%d'),owner_id,station,grp,model_key,protocol_key,unit,
 MAX(started_at),MAX(IF(newest=1,id,NULL)),COALESCE(MAX(IF(newest=1,station_name,NULL)),''),COALESCE(MAX(IF(newest=1,group_name,NULL)),''),
 BIT_XOR(channel_stamp),BIT_XOR(period_stamp),COUNT(*),SUM(status='success'),SUM(status='error'),SUM(status='disconnected'),SUM(status='interrupted'),
 COALESCE(SUM(IF(status='success',duration_us,NULL)),0),COUNT(IF(status='success',duration_us,NULL)),
 COALESCE(SUM(first_byte_us),0),COUNT(first_byte_us),
 SUM(IF(speed_sample,output_tokens,0)),SUM(IF(speed_sample,duration_us,0)),
 COALESCE(SUM(IF(cache_sample AND cached_status='valid',cached_tokens,0)),0),SUM(IF(cache_sample,input_tokens,0)),COUNT(IF(cache_sample,1,NULL)),
 exceptional,COUNT(amount),SUM(IF(exceptional IS NULL,CAST(amount AS DECIMAL(65,30)),NULL)),
 SUM(IF(input_tokens>=0,input_tokens,0)),COUNT(IF(input_tokens>=0,1,NULL)),
 SUM(IF(output_tokens>=0,output_tokens,0)),COUNT(IF(output_tokens>=0,1,NULL)),
 SUM(IF(total_tokens>=0,total_tokens,0)),COUNT(IF(total_tokens>=0,1,NULL))` + counts + `
 FROM samples GROUP BY ` + dailyDimensions + `,exceptional`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var parts []dailyRow
	for rows.Next() {
		var p dailyRow
		a := &p.Stats
		var special, amount sql.NullString
		dest := []any{&p.Day, &p.Node, &p.Station, &p.Group, &p.Model, &p.Protocol, &p.Currency,
			&p.Latest, &p.LatestID, &p.StationName, &p.GroupName, &a.Stamp, &p.PeriodStamp, &a.Total, &a.Success, &a.Failed, &p.Disconnected, &p.Interrupted,
			&a.Duration, &a.Durations, &a.First, &a.Firsts, &a.Output, &a.Elapsed, &a.Hits, &a.Input, &a.Samples, &special, &p.Estimated, &amount}
		for i := range p.Tokens {
			dest = append(dest, &p.Tokens[i], &p.Known[i])
		}
		p.Reasons = make([]int64, len(periodReasons))
		for i := range p.Reasons {
			dest = append(dest, &p.Reasons[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if special.Valid {
			amount = special
		}
		value, ok := new(big.Rat).SetString(amount.String)
		if ok && value.Sign() >= 0 && p.Currency != "" && p.Estimated > 0 {
			if special.Valid {
				value.Mul(value, big.NewRat(p.Estimated, 1))
				p.Amount = value.RatString()
			} else {
				p.Amount = formatRequestCost(value)
			}
		} else {
			p.Estimated = 0
		}
		parts = append(parts, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if q.pricing && len(parts) > 0 {
		// Exceptional amount strings may split one key. Add its pricing once.
		costs := make(map[dailyKey]*rankingPricing)
		var models []string
		for i := range parts {
			p := &parts[i]
			if p.Group != 0 && p.Currency == "USD" && p.Stats.Success > 0 {
				costs[p.dailyKey] = &p.Stats.Pricing
				models = append(models, priceModel(p.Model))
			}
		}
		if len(models) == 0 {
			return parts, nil
		}
		joins := historyJoins + dailyOwnerJoin + " LEFT JOIN codex_cache_estimates cache ON cache.request_id=r.id LEFT JOIN codex_relay_request_costs fees ON fees.request_id=r.id" + codexCacheUsageJoin
		err = readPricing(ctx, tx, joins, where, args, models, func(k dailyKey) *rankingPricing { return costs[k] })
	}
	return parts, err
}

// Empty days also have one part. Check integrity before applying dimension
// filters, so a partial restore cannot hide a node-day's missing requests.
const intactDay = "MIN(p.parts)=COUNT(*) AND MAX(p.parts)=COUNT(*) AND MIN(p.part)=0 AND MAX(p.part)=COUNT(*)-1"

// Pin the same day boundary for both queries, even across midnight.
func (q dailyRange) validDays() (string, []any) {
	end := q.today
	if !q.to.IsZero() && q.to.Before(end) {
		end = beijingDay(q.to)
	}
	valid := "v.complete AND v.published_revision=v.revision AND v.node_id<>'' AND v.start_day<?"
	args := []any{dayName(end)}
	if !q.from.IsZero() {
		first := beijingDay(q.from)
		if first.Before(q.from) {
			first = first.Add(24 * time.Hour)
		}
		valid += " AND v.start_day>=?"
		args = append(args, dayName(first))
	}
	if q.node != "" {
		valid += " AND v.node_id=?"
		args = append(args, q.node)
	}
	return "SELECT v.node_id,v.start_day FROM codex_daily_state v JOIN codex_daily_stats p USING(node_id,start_day) WHERE " + valid + " GROUP BY v.node_id,v.start_day HAVING " + intactDay, args
}

// The caller owns a single repeatable-read snapshot. Data and completion
// markers are published together; invalid or missing days use details only.
func readDailyStats(ctx context.Context, tx *sql.Tx, q dailyRange) ([]dailyRow, error) {
	q.today = beijingDay(time.Now())
	if !q.from.IsZero() && !q.from.Before(q.today) {
		return aggregateDaily(ctx, tx, q, false)
	}
	valid, args := q.validDays()
	want := "p.requests>0"
	var filters []any
	if q.model != "" {
		want += " AND p.model=?"
		filters = append(filters, q.model)
	}
	if q.protocol != "" {
		want += " AND p.protocol=?"
		filters = append(filters, q.protocol)
	}
	rows, err := tx.QueryContext(ctx, "SELECT p.data FROM ("+valid+") covered JOIN codex_daily_stats p USING(node_id,start_day) WHERE "+want, append(args, filters...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var saved []dailyRow
	for rows.Next() {
		var raw []byte
		var p dailyRow
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if json.Unmarshal(raw, &p) != nil || p.Stats.Total <= 0 || len(p.Reasons) != len(periodReasons) || len(p.Stats.Stamp) != len(p.PeriodStamp) {
			if err := rows.Close(); err != nil {
				return nil, err
			}
			return aggregateDaily(ctx, tx, q, false)
		}
		saved = append(saved, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	live, err := aggregateDaily(ctx, tx, q, true)
	return append(saved, live...), err
}
