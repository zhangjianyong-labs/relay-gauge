package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"
	"time"

	"relaygauge/internal/dbtraffic"
)

type dailyRange struct {
	today                   time.Time
	node, model, protocol   string
	from, to, liveFrom      time.Time
	pricing, includeRunning bool
	rankingOnly             bool // Live leaderboard reads never publish daily rows.
	unowned                 bool
	view                    dailyView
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

func (p *dailyRow) setAmount(special, amount sql.NullString) {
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
}

const dailyOwner = codexOwnerSQL
const dailyDate = "DATE(r.started_at + INTERVAL 8 HOUR)"
const dailyProtocol = "COALESCE(NULLIF(IF(r.node_id IS NULL,d.protocol,r.protocol),''),'responses')"
const dailyOwnerJoin = codexOwnerJoin
const dailyDimensions = "start_day,owner_id,station,grp,model_key,protocol_key,unit"

func (q dailyRange) details(mixed bool) (string, []any) {
	where := " WHERE TRUE"
	if !q.includeRunning {
		where += " AND " + codexTerminalSQL
	}
	var args []any
	add := func(test string, value any) { where += " AND " + test; args = append(args, value) }
	from := q.from
	if q.liveFrom.After(from) {
		from = q.liveFrom
	}
	if !from.IsZero() {
		add("r.started_at>=?", from)
	}
	if !q.to.IsZero() {
		add("r.started_at<?", q.to)
	}
	if q.node != "" {
		add(dailyOwner+"=?", q.node)
	}
	if q.unowned {
		where += " AND " + dailyOwner + "=''"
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
		where += "NOT EXISTS (SELECT 1 FROM (" + valid + ") covered WHERE covered.node_id=" + dailyOwner + " AND covered.start_day=" + dailyDate + " AND r.started_at<covered.covered_before))"
		args = append(args, params...)
	}
	return where, args
}

// Both rebuilds and uncovered dates use the same terminal population.
// Aggregate the independent denominators, never daily averages. Exceptional
// historical amounts stay separate, as in aggregateCodexPeriod.
func aggregateDaily(ctx context.Context, tx *sql.Tx, q dailyRange, mixed bool) ([]dailyRow, error) {
	where, args := q.details(mixed)
	// Both projections share the rank denominators, digest and pricing. Only
	// published rows and non-ranking views need the latest row per key,
	// period digests, token totals and exceptional amount partitions.
	var extraFacts, extraStats, partition string
	samples := "SELECT facts.*, " + codexRequestMetricSamplesSQL + " FROM facts"
	if !q.rankingOnly {
		extraFacts = `,r.started_at,r.id,` + codexRequestStationName + ` station_name,r.group_name,
 IF(r.node_id IS NULL,d.total_tokens,r.total_tokens) total_tokens,
 ` + historyAmountSQL + ` amount,` + periodRowSQL + ` period_stamp`
		extraStats = `,MAX(started_at),MAX(IF(newest=1,id,NULL)),COALESCE(MAX(IF(newest=1,station_name,NULL)),''),COALESCE(MAX(IF(newest=1,group_name,NULL)),''),
 BIT_XOR(period_stamp),SUM(status='disconnected'),SUM(status='interrupted'),
 exceptional,COUNT(amount),SUM(IF(exceptional IS NULL,CAST(amount AS DECIMAL(65,30)),NULL)),
 SUM(IF(input_tokens>=0,input_tokens,0)),COUNT(IF(input_tokens>=0,1,NULL)),
 SUM(IF(output_tokens>=0,output_tokens,0)),COUNT(IF(output_tokens>=0,1,NULL)),
 SUM(IF(total_tokens>=0,total_tokens,0)),COUNT(IF(total_tokens>=0,1,NULL))`
		for _, r := range periodReasons {
			extraFacts += ", (" + r.predicate + ") AS " + r.code
			extraStats += ", COUNT(IF(" + r.code + ",1,NULL))"
		}
		partition = ",exceptional"
		samples = `SELECT priced.*,ROW_NUMBER() OVER(PARTITION BY ` + dailyDimensions + partition + ` ORDER BY started_at DESC,id DESC) newest
 FROM (SELECT facts.*,IF(amount REGEXP '^[0-9]{1,15}([.][0-9]{1,30})?$',NULL,BINARY amount) exceptional,
 ` + codexRequestMetricSamplesSQL + ` FROM facts) priced`
	}
	query := `WITH facts AS (
 SELECT ` + dailyDate + ` start_day,` + dailyOwner + ` owner_id,` + codexChannelStationID + ` station,` + codexRequestGroupID + ` grp,
 BINARY r.model model_key,BINARY ` + dailyProtocol + ` protocol_key,BINARY COALESCE(IF(r.node_id IS NULL,fees.currency,r.currency),'') unit,
 ` + codexRequestStatus + ` status,` + codexRequestDuration + ` duration_us,` + codexRequestFirstByte + ` first_byte_us,
 IF(r.node_id IS NULL,d.input_tokens,r.input_tokens) input_tokens,IF(r.node_id IS NULL,d.output_tokens,r.output_tokens) output_tokens,
 IF(r.node_id IS NULL,d.cached_tokens,r.cached_tokens) cached_tokens,
 ` + codexCacheInputStatus + ` input_status,` + codexCacheCachedStatus + ` cached_status,
 ` + channelRowSQL + ` channel_stamp` + extraFacts +
		historyJoins + dailyOwnerJoin + historyCostsSQL + codexInterruptionJoin + codexCacheUsageJoin + where + `
 ), samples AS (` + samples + `)
 SELECT DATE_FORMAT(start_day,'%Y-%m-%d'),owner_id,station,grp,model_key,protocol_key,unit,
 BIT_XOR(channel_stamp),COUNT(*),SUM(status='success'),SUM(status='error'),
 COALESCE(SUM(IF(status='success',duration_us,NULL)),0),COUNT(IF(status='success',duration_us,NULL)),
 COALESCE(SUM(first_byte_us),0),COUNT(first_byte_us),
 SUM(IF(speed_sample,output_tokens,0)),SUM(IF(speed_sample,duration_us,0)),
 COALESCE(SUM(IF(cache_sample AND cached_status='valid',cached_tokens,0)),0),SUM(IF(cache_sample,input_tokens,0)),COUNT(IF(cache_sample,1,NULL))` + extraStats + `
 FROM samples GROUP BY ` + dailyDimensions + partition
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
			&a.Stamp, &a.Total, &a.Success, &a.Failed,
			&a.Duration, &a.Durations, &a.First, &a.Firsts, &a.Output, &a.Elapsed, &a.Hits, &a.Input, &a.Samples}
		if !q.rankingOnly {
			dest = append(dest, &p.Latest, &p.LatestID, &p.StationName, &p.GroupName, &p.PeriodStamp,
				&p.Disconnected, &p.Interrupted, &special, &p.Estimated, &amount)
			for i := range p.Tokens {
				dest = append(dest, &p.Tokens[i], &p.Known[i])
			}
			p.Reasons = make([]int64, len(periodReasons))
			for i := range p.Reasons {
				dest = append(dest, &p.Reasons[i])
			}
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if !q.rankingOnly {
			p.setAmount(special, amount)
		}
		parts = append(parts, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if q.pricing && len(parts) > 0 {
		// Exceptional amount strings may split one key. Add its pricing once.
		costs := make(map[dailyKey]*rankingPricing)
		for i := range parts {
			p := &parts[i]
			if p.Group != 0 && p.Currency == "USD" && p.Stats.Success > 0 {
				costs[p.dailyKey] = &p.Stats.Pricing
			}
		}
		if len(costs) == 0 {
			return parts, nil
		}
		joins := historyJoins + dailyOwnerJoin + " LEFT JOIN codex_cache_estimates cache ON cache.request_id=r.id LEFT JOIN codex_relay_request_costs fees ON fees.request_id=r.id" + codexCacheUsageJoin
		err = readPricing(ctx, tx, joins, where, args, true, func(k dailyKey) *rankingPricing { return costs[k] })
	}
	return parts, err
}

// Empty days also have one part. Check integrity before applying dimension
// filters, so a partial restore cannot hide a node-day's missing requests.
const intactDay = "MIN(p.parts)=COUNT(*) AND MAX(p.parts)=COUNT(*) AND MIN(p.part)=0 AND MAX(p.part)=COUNT(*)-1 AND MIN(p.data_crc=CRC32(p.data))=1"

// Pin the same day boundary for both queries, even across midnight.
func (q dailyRange) wholeDays() (first, end time.Time) {
	end = q.today
	if !q.to.IsZero() && q.to.Before(end) {
		end = beijingDay(q.to)
	}
	if !q.from.IsZero() {
		first = beijingDay(q.from)
		if first.Before(q.from) {
			first = first.Add(24 * time.Hour)
		}
	}
	return first, end
}

func (q dailyRange) hasWholeDays() bool {
	first, end := q.wholeDays()
	return first.Before(end) || q.canUseOpenDay()
}

func (q dailyRange) canUseOpenDay() bool {
	if q.to.IsZero() || q.today.IsZero() || dayName(q.to) != dayName(q.today) {
		return false
	}
	return q.from.IsZero() || !q.from.After(q.today)
}

func (q dailyRange) validDays() (string, []any) {
	first, end := q.wholeDays()
	full := "v.start_day<? AND c.node_id IS NULL"
	args := []any{dayName(end)}
	if !first.IsZero() {
		full += " AND v.start_day>=?"
		args = append(args, dayName(first))
	}
	valid := "v.complete AND v.published_revision=v.revision AND (" + full
	if q.canUseOpenDay() {
		valid += " OR (v.start_day=? AND c.revision=v.published_revision AND c.covered_before<=?)"
		args = append(args, dayName(q.today), q.to)
	}
	valid += ")"
	if q.unowned {
		valid += " AND v.node_id=''"
	} else if q.node != "" {
		valid += " AND v.node_id=?"
		args = append(args, q.node)
	}
	return "SELECT v.node_id,v.start_day,MAX(COALESCE(c.covered_before,TIMESTAMPADD(HOUR,16,CAST(v.start_day AS DATETIME)))) covered_before FROM codex_daily_state v JOIN codex_daily_stats p USING(node_id,start_day) LEFT JOIN codex_daily_coverage c USING(node_id,start_day) WHERE " + valid + " GROUP BY v.node_id,v.start_day HAVING " + intactDay, args
}

// Published rows contain independent ranking, channel and period inputs.
// Project only the selected card's fields; never round-trip pricing evidence
// or route labels for a period total. Keep the full format for rankings.
type dailyView int

const (
	dailyFull dailyView = iota
	dailyPeriod
	dailyChannel
)

func (v dailyView) selectSQL() string {
	if v == dailyFull {
		return "p.data"
	}
	fields := `'$.Stats.Total','$.Stats.Success','$.Stats.Failed','$.Disconnected','$.Interrupted','$.Amount','$.Estimated'`
	if v == dailyPeriod {
		fields += `,'$.Latest','$.PeriodStamp','$.Tokens','$.Known','$.Reasons'`
	} else {
		fields += `,'$.Station','$.Group','$.Model','$.Protocol','$.Latest','$.LatestID','$.StationName','$.GroupName',
		'$.Stats.s1','$.Stats.Duration','$.Stats.Durations','$.Stats.First','$.Stats.Firsts','$.Stats.Output','$.Stats.Elapsed','$.Stats.Hits','$.Stats.Input','$.Stats.Samples'`
	}
	data := "IF(JSON_VALID(CONVERT(p.data USING utf8mb4)),JSON_EXTRACT(CONVERT(p.data USING utf8mb4)," + fields + "),NULL)"
	if v == dailyPeriod {
		// The numeric arrays, decimal amounts and UTC timestamps contain no
		// free text. Strip MySQL's extra separators only in this projection.
		data = "REPLACE(" + data + ",', ',',')"
	}
	return "p.currency," + data + " AS data"
}

func (v dailyView) decode(raw []byte, p *dailyRow) bool {
	a := &p.Stats
	if v == dailyFull {
		return json.Unmarshal(raw, p) == nil && a.Total > 0 && len(p.Reasons) == len(periodReasons) && len(a.Stamp) == len(p.PeriodStamp)
	}
	fields := []any{&a.Total, &a.Success, &a.Failed, &p.Disconnected, &p.Interrupted, &p.Amount, &p.Estimated}
	if v == dailyPeriod {
		fields = append(fields, &p.Latest, &p.PeriodStamp, &p.Tokens, &p.Known, &p.Reasons)
	} else {
		fields = append(fields, &p.Station, &p.Group, &p.Model, &p.Protocol, &p.Latest, &p.LatestID, &p.StationName, &p.GroupName,
			&a.Stamp, &a.Duration, &a.Durations, &a.First, &a.Firsts, &a.Output, &a.Elapsed, &a.Hits, &a.Input, &a.Samples)
	}
	n := len(fields)
	if json.Unmarshal(raw, &fields) != nil || len(fields) != n || a.Total <= 0 {
		return false
	}
	if v == dailyPeriod {
		return !p.Latest.IsZero() && len(p.Reasons) == len(periodReasons)
	}
	return len(a.Stamp) == len(p.PeriodStamp)
}

// The caller owns a single repeatable-read snapshot. Data and completion
// markers are published together; invalid or missing days use details only.
func readDailyStats(ctx context.Context, tx *sql.Tx, q dailyRange) ([]dailyRow, error) {
	parts, err := dailySources(ctx, tx, q)
	if err != nil || !q.pricing {
		return parts, err
	}
	var models []string
	for i := range parts {
		if len(parts[i].Stats.Pricing.Deferred) > 0 {
			models = append(models, priceModel(parts[i].Model))
		}
	}
	if len(models) == 0 {
		return parts, nil
	}
	if len(models) > 4096 {
		models = nil
	}
	prices, err := estimatePrices(ctx, tx, models...)
	if err != nil {
		return nil, err
	}
	for i := range parts {
		p := &parts[i].Stats.Pricing
		for j := range p.Deferred {
			t := &p.Deferred[j]
			rate := prices[[2]string{priceModel(parts[i].Model), t.Version}]
			if !samePrice(&t.BaseInput, rate.Input) || !samePrice(&t.BaseOutput, rate.Output) {
				continue
			}
			price := rate.Cached
			if t.Long {
				price = rate.LongCached
			}
			v, ok := new(big.Rat).SetString(price)
			if !ok || v.Sign() < 0 {
				continue
			}
			p.Count += t.Count
			p.Input.Add(&p.Input, &t.Input)
			p.Hits.Add(&p.Hits, &t.Hits)
			p.FullInput.Add(&p.FullInput, &t.FullInput)
			p.Output.Add(&p.Output, &t.Output)
			p.CachedInput.Add(&p.CachedInput, v.Mul(v, new(big.Rat).SetInt(&t.Input)))
		}
		p.Deferred = nil
	}
	return parts, nil
}

func dailySources(ctx context.Context, tx *sql.Tx, q dailyRange) ([]dailyRow, error) {
	if q.today.IsZero() {
		q.today = beijingDay(time.Now())
	}
	if !q.hasWholeDays() {
		return aggregateDaily(ctx, tx, q, false)
	}
	floor, ready, err := dailyDetailFloor(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	if ready {
		q.liveFrom = floor
	}
	saved, err := readPublished(ctx, tx, q)
	if err == errRankingPending {
		q.liveFrom = time.Time{}
		return aggregateDaily(dbtraffic.SummaryFallback.Context(ctx), tx, q, false)
	}
	if err != nil {
		return nil, err
	}
	hasDetails, err := hasDailyDetails(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	if !hasDetails {
		return saved, nil
	}
	live, err := aggregateDaily(ctx, tx, q, true)
	return append(saved, live...), err
}

// A cursor always denotes a partial day, even after Beijing midnight.
const invalidClosedDay = `(NOT v.complete OR v.published_revision<>v.revision
 OR EXISTS(SELECT 1 FROM codex_daily_coverage c WHERE c.node_id=v.node_id AND c.start_day=v.start_day)
 OR NOT EXISTS(
  SELECT 1 FROM codex_daily_stats p WHERE p.node_id=v.node_id AND p.start_day=v.start_day
  GROUP BY p.node_id,p.start_day HAVING ` + intactDay + `))`

const pendingClosedDays = `SELECT v.node_id,v.start_day FROM codex_daily_state v WHERE v.start_day<?
 AND ` + invalidClosedDay + `
 UNION SELECT p.node_id,p.start_day FROM codex_daily_stats p WHERE p.start_day<?
 AND NOT EXISTS(SELECT 1 FROM codex_daily_state v WHERE v.node_id=p.node_id AND v.start_day=p.start_day)`

const readScanBoundary = "SELECT scanned_before FROM codex_daily_scan_boundary WHERE id=1"

// Short same-day writes may not create state. Bound the detail scan only
// for days already discovered, retaining any invalid or partial dates.
func dailyDetailFloor(ctx context.Context, tx *sql.Tx, q dailyRange) (time.Time, bool, error) {
	if q.includeRunning {
		return time.Time{}, false, nil
	}
	var scannedBefore time.Time
	err := tx.QueryRowContext(ctx, readScanBoundary).Scan(&scannedBefore)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	first, end := q.wholeDays()
	var floor sql.NullTime
	query := `SELECT MIN(TIMESTAMPADD(HOUR,-8,CAST(v.start_day AS DATETIME)))
 FROM (` + pendingClosedDays + `) v WHERE v.start_day>=?`
	args := []any{dayName(end), dayName(end), dayName(first)}
	if q.node != "" {
		query += " AND v.node_id=?"
		args = append(args, q.node)
	} else if q.unowned {
		query += " AND v.node_id=''"
	}
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&floor); err != nil {
		return time.Time{}, false, err
	}
	if scannedBefore.Before(end) && (!floor.Valid || scannedBefore.Before(floor.Time)) {
		floor = sql.NullTime{Time: scannedBefore, Valid: true}
	}
	if floor.Valid && floor.Time.Before(q.from) {
		floor.Time = q.from
	}
	if !q.from.IsZero() && !q.from.Equal(beijingDay(q.from)) && (!floor.Valid || q.from.Before(floor.Time)) {
		floor = sql.NullTime{Time: q.from, Valid: true}
	}
	if !q.to.IsZero() && !q.to.Equal(beijingDay(q.to)) && !q.canUseOpenDay() {
		edge := beijingDay(q.to)
		if !floor.Valid || edge.Before(floor.Time) {
			floor = sql.NullTime{Time: edge, Valid: true}
		}
	}
	if q.canUseOpenDay() {
		var current sql.NullTime
		ownersWhere, ownersArgs := q.details(false)
		ownersWhere += " AND r.started_at>=?"
		ownersArgs = append(ownersArgs, q.today)
		owners := "SELECT DISTINCT " + dailyOwner + " node_id FROM codex_relay_requests r" + dailyOwnerJoin + ownersWhere
		// The DATE key uses Beijing time while request timestamps are UTC.
		// Cast explicitly so MySQL keeps the CASE result typed as DATETIME
		// for database/sql, then convert local midnight to its UTC boundary.
		dayStart := "TIMESTAMPADD(HOUR,-8,CAST(? AS DATETIME))"
		query := `SELECT MIN(CASE WHEN v.node_id IS NULL OR c.node_id IS NULL OR NOT v.complete
			OR v.published_revision<>v.revision OR c.revision<>v.published_revision OR c.covered_before>?
			OR NOT EXISTS(SELECT 1 FROM codex_daily_stats p WHERE p.node_id=owners.node_id AND p.start_day=v.start_day
				GROUP BY p.node_id,p.start_day HAVING ` + intactDay + `)
			THEN ` + dayStart + ` ELSE c.covered_before END)
		 FROM (` + owners + `) owners
		 LEFT JOIN codex_daily_state v ON v.node_id=owners.node_id AND v.start_day=?
		 LEFT JOIN codex_daily_coverage c ON c.node_id=owners.node_id AND c.start_day=v.start_day`
		args := []any{q.to, dayName(q.today)}
		args = append(args, ownersArgs...)
		args = append(args, dayName(q.today))
		if err := tx.QueryRowContext(ctx, query, args...).Scan(&current); err != nil {
			return time.Time{}, false, err
		}
		if current.Valid && (!floor.Valid || current.Time.Before(floor.Time)) {
			floor = current
		}
	}
	if floor.Valid {
		return floor.Time, true, nil
	}
	return q.to, true, nil
}

// Do not rebuild the expensive facts/pricing CTE when the indexed terminal
// range has no uncovered rows (the common fully-caught-up case).
func hasDailyDetails(ctx context.Context, tx *sql.Tx, q dailyRange) (bool, error) {
	where, args := q.details(true)
	var found bool
	err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM codex_relay_requests r"+dailyOwnerJoin+where+" LIMIT 1)", args...).Scan(&found)
	return found, err
}

func readPublished(ctx context.Context, tx *sql.Tx, q dailyRange) ([]dailyRow, error) {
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
	rows, err := tx.QueryContext(ctx, "SELECT "+q.view.selectSQL()+" FROM ("+valid+") covered JOIN codex_daily_stats p USING(node_id,start_day) WHERE "+want, append(args, filters...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var saved []dailyRow
	for rows.Next() {
		var raw []byte
		var p dailyRow
		dest := []any{&raw}
		if q.view != dailyFull {
			dest = []any{&p.Currency, &raw}
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		if !q.view.decode(raw, &p) {
			if err := rows.Close(); err != nil {
				return nil, err
			}
			return nil, errRankingPending
		}
		saved = append(saved, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return saved, nil
}

// Validate each ordinary decimal amount at its own tier before summing.
// With these bounds, the products fit DECIMAL(65,30) after the 1e-6
// conversion (12+8+6 fractional digits). Exclude verified mismatches here;
// NULL keeps exceptional representations for the original exact Go check.
// ICU $ also matches before a final newline. Require a final ASCII digit.
// MAX tokens only select the shared unit prices, never the batch tier.
// Materialize checked once so the WHERE and grouping keys do not each
// repeat per-request decimal validation and tier computation.
const dailyPricingSQL = `, tiers AS (
 SELECT prices.*,long_context AND input_tokens>threshold_tokens AS extended
 FROM prices WHERE input_tokens>=0 AND output_tokens>=0 AND cached_tokens BETWEEN 0 AND input_tokens
 AND input_price_per_million>=0 AND output_price_per_million>=0
 AND (NOT long_context OR threshold_tokens>0)
), checked AS (
 SELECT tiers.*,CASE WHEN input_price_per_million<1e12 AND output_price_per_million<1e12
 AND (NOT extended OR (long_input<>'' AND long_output<>'' AND long_input+0 BETWEEN 0 AND 1000000 AND long_output+0 BETWEEN 0 AND 1000000))
 AND ASCII(RIGHT(standard_cost,1)) BETWEEN 48 AND 57
 AND CONVERT(standard_cost USING utf8mb4) REGEXP '^[0-9]{1,34}([.][0-9]{1,30})?$'
 THEN CAST(standard_cost AS DECIMAL(65,30))>0 AND CAST(standard_cost AS DECIMAL(65,30))=
 (input_tokens*input_price_per_million*IF(extended,CAST(long_input AS DECIMAL(18,8)),1)
 +output_tokens*output_price_per_million*IF(extended,CAST(long_output AS DECIMAL(18,8)),1))*0.000001
 ELSE NULL END AS verified
 FROM tiers
)
 SELECT /*+ NO_MERGE(checked) */ start_day,owner_id,station,protocol_key,verified IS TRUE,SUM(input_tokens),SUM(output_tokens),SUM(cached_tokens),
 group_id,MAX(standard_cost),MAX(input_tokens),MAX(output_tokens),MAX(cached_tokens),model_key,version_key,
 input_price_per_million,output_price_per_million,long_context,threshold_tokens,long_input,long_output,cache_prices,COUNT(*)
 FROM checked WHERE verified IS NOT FALSE GROUP BY start_day,owner_id,station,protocol_key,group_id,model_key,version_key,
 input_price_per_million,output_price_per_million,long_context,threshold_tokens,long_input,long_output,cache_prices,
 extended,input_tokens=0,verified,IF(verified,NULL,id)`
