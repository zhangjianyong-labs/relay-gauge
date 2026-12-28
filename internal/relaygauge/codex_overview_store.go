package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

const (
	codexTrendMinutes = 60
	codexMetricJoins  = ` FROM codex_relay_requests r LEFT JOIN codex_relay_request_stations s ON s.request_id=r.id` + codexRequestDetailsJoin
	// A partial restore can leave two different owners. Neither can claim
	// that request, including in the startup recovery UPDATE.
	codexOwnerSQL     = "IF(r.node_id<>owner.node_id,'',COALESCE(r.node_id,owner.node_id,''))"
	codexOwnerJoin    = " LEFT JOIN codex_relay_request_nodes owner ON owner.request_id=r.id "
	codexNodeScopeSQL = "COALESCE((SELECT " + codexOwnerSQL + " FROM codex_relay_request_nodes owner WHERE owner.request_id=r.id),r.node_id)=?"
)

type codexOverview struct {
	AsOf     time.Time               `json:"as_of"`
	Total    int64                   `json:"total"`
	Active   int64                   `json:"active"`
	RPM      int64                   `json:"rpm"`
	TPM      json.Number             `json:"tpm"`
	Trend    []codexOverviewMinute   `json:"trend"`
	Requests []codexRelayRequestView `json:"requests"`
}

type codexOverviewMinute struct {
	Minute time.Time   `json:"minute"`
	RPM    int64       `json:"rpm"`
	TPM    json.Number `json:"tpm"`
}

func (s *store) codexOverview(ctx context.Context, node string, now time.Time) (codexOverview, error) {
	return s.codexOverviewWithRecent(ctx, node, now, 100, false)
}

func (s *store) codexOverviewWithRecent(ctx context.Context, node string, now time.Time, limit int, failuresOnly bool) (codexOverview, error) {
	ctx = dbtraffic.Overview.Context(ctx)
	return pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (codexOverview, error) {
		result, err := queryCodexOverviewWithRecent(ctx, conn, node, now, limit, failuresOnly)
		if node != "" {
			rates := s.rates.snapshot(now)
			result.RPM, result.TPM = rates.RPM, rates.TPM
		}
		return result, err
	})
}

func queryCodexOverviewWithRecent(ctx context.Context, conn *sql.Conn, node string, now time.Time, limit int, failuresOnly bool) (codexOverview, error) {
	// Dashboard reads use a pooled connection so a full history count does not
	// block the worker's connection or risk its named locks on timeout.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return codexOverview{}, err
	}
	defer tx.Rollback()

	asOf := now.UTC().Truncate(time.Microsecond)
	result := codexOverview{AsOf: asOf, TPM: "0"}
	q := dailyRange{today: beijingDay(time.Now()), node: node}
	valid, args := q.validDays()
	where, detailArgs := q.details(true)
	totalSQL := "SELECT (SELECT COALESCE(SUM(p.requests),0) FROM (" + valid + ") covered JOIN codex_daily_stats p USING(node_id,start_day)) + " +
		"(SELECT COUNT(*) FROM codex_relay_requests r" + codexOwnerJoin + where + ")"
	if err := tx.QueryRowContext(ctx, totalSQL, append(args, detailArgs...)...).Scan(&result.Total); err != nil {
		return codexOverview{}, err
	}

	if err := readCodexTrend(ctx, tx, &result, node); err != nil {
		return codexOverview{}, err
	}

	conditions := []string{codexTerminalSQL}
	var recentArgs []any
	if node != "" {
		conditions = append(conditions, codexNodeScopeSQL)
		recentArgs = append(recentArgs, node)
	}
	if failuresOnly {
		conditions = append(conditions, "r.status = 'error'")
	}
	recentSQL := codexRequestOrder + " LIMIT ?"
	if len(conditions) > 0 {
		recentSQL = " WHERE " + strings.Join(conditions, " AND ") + recentSQL
	}
	recentArgs = append(recentArgs, limit)
	result.Requests, err = queryCodexRequests(ctx, tx, recentSQL, recentArgs...)
	if err != nil {
		return codexOverview{}, err
	}
	return result, tx.Commit()
}

func readCodexTrend(ctx context.Context, tx codexRequestQueryer, result *codexOverview, node string) error {
	now := result.AsOf
	result.Trend = make([]codexOverviewMinute, codexTrendMinutes)
	start := now.Truncate(time.Minute).Add(-(codexTrendMinutes - 1) * time.Minute)
	for i := range result.Trend {
		result.Trend[i] = codexOverviewMinute{Minute: start.Add(time.Duration(i) * time.Minute), TPM: "0"}
	}

	query := `SELECT TIMESTAMPDIFF(MINUTE, ?, r.finished_at) AS bucket,
		COUNT(*), COALESCE(SUM(IF(r.node_id IS NULL,d.total_tokens,r.total_tokens)), 0)`
	args := []any{start}
	group := " GROUP BY bucket"
	// Only the internal cross-node report has no in-memory window.
	if node == "" {
		query += `,COUNT(CASE WHEN r.finished_at >= ? THEN 1 END),
		COALESCE(SUM(CASE WHEN r.finished_at >= ? THEN IF(r.node_id IS NULL,d.total_tokens,r.total_tokens) END), 0)`
		recent := now.Add(-time.Minute)
		args = append(args, recent, recent)
		group += " WITH ROLLUP"
	}
	query += ` FROM codex_relay_requests r` + codexRequestDetailsJoin + `
		WHERE r.status = 'success' AND r.finished_at >= ? AND r.finished_at <= ?`
	args = append(args, start, now)
	if node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	rows, err := tx.QueryContext(ctx, query+group, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var bucket sql.NullInt64
		var rpm, recentRPM int64
		var tpm, recentTPM json.Number
		dest := []any{&bucket, &rpm, &tpm}
		if node == "" {
			dest = append(dest, &recentRPM, &recentTPM)
		}
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		if bucket.Valid {
			result.Trend[bucket.Int64].RPM, result.Trend[bucket.Int64].TPM = rpm, tpm
		} else {
			result.RPM, result.TPM = recentRPM, recentTPM
		}
	}
	return rows.Err()
}

type codexMinuteRequestPage struct {
	Snapshot string                  `json:"snapshot"`
	Requests []codexRelayRequestView `json:"requests"`
	Total    int64                   `json:"total"`
	Page     int                     `json:"page"`
	PageSize int                     `json:"page_size"`
}

type codexMinutePageQuery struct {
	node                   string
	minute, asOf           time.Time
	sortByTokens           bool
	page, pageSize, offset int
	snapshot               string
}

func (s *store) codexMinuteRequestsPage(ctx context.Context, q codexMinutePageQuery) (codexMinuteRequestPage, error) {
	return pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (codexMinuteRequestPage, error) {
		return queryCodexMinuteRequestsPage(ctx, conn, q)
	})
}

func queryCodexMinuteRequestsPage(ctx context.Context, conn *sql.Conn, q codexMinutePageQuery) (codexMinuteRequestPage, error) {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return codexMinuteRequestPage{}, err
	}
	defer tx.Rollback()
	query := " WHERE r.status = 'success' AND r.finished_at >= ? AND r.finished_at < ?"
	args := []any{q.minute, q.minute.Add(time.Minute)}
	if !q.asOf.IsZero() {
		query += " AND r.finished_at <= ?"
		args = append(args, q.asOf.UTC().Truncate(time.Microsecond))
	}
	if q.node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, q.node)
	}
	result := codexMinuteRequestPage{Requests: []codexRelayRequestView{}, Page: q.page, PageSize: q.pageSize}
	// A late commit can precede asOf. Check membership and both sort keys
	// in the existing count query, within the same snapshot as the page.
	countQuery := `SELECT COUNT(*), HEX(BIT_XOR(UNHEX(SHA2(CONCAT(HEX(r.id), ':', r.finished_at, ':', IFNULL(IF(r.node_id IS NULL,d.total_tokens,r.total_tokens), '-')), 256))))
		FROM codex_relay_requests r` + codexRequestDetailsJoin + query
	var stamp string
	if err := tx.QueryRowContext(ctx, countQuery, args...).Scan(&result.Total, &stamp); err != nil {
		return result, err
	}
	result.Snapshot = historySnapshot(q.minute, "minute", q.node, q.asOf.UTC().Truncate(time.Microsecond), q.sortByTokens, result.Total, stamp)
	if q.snapshot != "" && result.Snapshot != q.snapshot {
		return result, errHistoryChanged
	}
	query += " ORDER BY "
	if q.sortByTokens {
		query += "IF(r.node_id IS NULL,d.total_tokens,r.total_tokens) DESC, "
	}
	items, err := queryCodexRequests(ctx, tx, query+"r.finished_at DESC, r.id DESC LIMIT ? OFFSET ?", append(args, q.pageSize, q.offset)...)
	result.Requests = items
	if err != nil {
		return result, err
	}
	return result, tx.Commit()
}

func (s *store) codexMinuteRequests(ctx context.Context, node string, minute, asOf time.Time, sortByTokens bool) ([]codexRelayRequestView, error) {
	return pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) ([]codexRelayRequestView, error) {
		return queryCodexMinuteRequests(ctx, conn, node, minute, asOf, sortByTokens)
	})
}

func queryCodexMinuteRequests(ctx context.Context, conn *sql.Conn, node string, minute, asOf time.Time, sortByTokens bool) ([]codexRelayRequestView, error) {
	query := " WHERE r.status = 'success' AND r.finished_at >= ? AND r.finished_at < ?"
	args := []any{minute, minute.Add(time.Minute)}
	if !asOf.IsZero() {
		query += " AND r.finished_at <= ?"
		args = append(args, asOf.UTC().Truncate(time.Microsecond))
	}
	if node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	query += " ORDER BY "
	if sortByTokens {
		query += "IF(r.node_id IS NULL,d.total_tokens,r.total_tokens) DESC, "
	}
	return queryCodexRequests(ctx, conn, query+"r.finished_at DESC, r.id DESC", args...)
}

type codexLiveTrend struct {
	AsOf  time.Time             `json:"as_of"`
	Trend []codexOverviewMinute `json:"trend"`
}

func (s *store) codexLiveTrend(ctx context.Context, now time.Time) (codexLiveTrend, error) {
	return pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (codexLiveTrend, error) {
		return queryCodexLiveTrend(ctx, conn, now, s.nodeID)
	})
}

func queryCodexLiveTrend(ctx context.Context, conn *sql.Conn, now time.Time, node string) (codexLiveTrend, error) {
	result := codexOverview{AsOf: now}
	err := readCodexTrend(ctx, conn, &result, node)
	return codexLiveTrend{AsOf: now, Trend: result.Trend}, err
}

type codexLiveSummary struct {
	RequestRevision uint64 `json:"request_revision"`
	codexRates
	CacheRate *float64 `json:"cache_rate"`
	Output    struct {
		Samples int64    `json:"samples"`
		Average *float64 `json:"average_tps"`
	} `json:"output_tps"`
	Duration struct {
		Samples int64    `json:"samples"`
		Average *float64 `json:"average_ms"`
	} `json:"duration"`
}

// Only historical latency, output and cache samples need a bounded scan.
// Speed includes non-successful completions with usable output and duration.
func (s *store) codexLiveSummary(ctx context.Context, minutes int, now time.Time) (codexLiveSummary, error) {
	ctx = dbtraffic.Overview.Context(ctx)
	return pooledRead(ctx, s, smallRead, func(ctx context.Context, conn *sql.Conn) (codexLiveSummary, error) {
		result, err := queryCodexLiveSummary(ctx, conn, minutes, now, s.nodeID)
		result.codexRates = s.rates.snapshot(now)
		return result, err
	})
}

func queryCodexLiveSummary(ctx context.Context, conn *sql.Conn, minutes int, now time.Time, node string) (codexLiveSummary, error) {
	const query = `WITH recent AS (
		SELECT r.finished_at, r.status='success' AS ok, ` + codexRequestDuration + ` AS elapsed,
			IF(r.node_id IS NULL,d.output_tokens,r.output_tokens) AS output_tokens,IF(r.node_id IS NULL,d.input_tokens,r.input_tokens) AS input_tokens,IF(r.node_id IS NULL,d.cached_tokens,r.cached_tokens) AS cached_tokens,
			` + codexCacheInputStatus + ` AS input_status, ` + codexCacheCachedStatus + ` AS cached_status
		FROM codex_relay_requests r` + codexRequestDetailsJoin + codexCacheUsageJoin + `
		WHERE ` + codexTerminalSQL + ` AND r.finished_at BETWEEN ? AND ? AND ` + codexNodeScopeSQL + `
	), samples AS (
		SELECT recent.*,
			ok AND finished_at>=? AND ` + codexCacheSample + ` AS hit_sample,
			finished_at>=? AND output_tokens>=0 AND elapsed>0 AS speed_sample,
			ok AND finished_at>=? AND elapsed IS NOT NULL AS duration_sample
		FROM recent
	) SELECT
		COALESCE(SUM(IF(hit_sample AND cached_status='valid',cached_tokens,0)),0),
		COALESCE(SUM(IF(hit_sample,input_tokens,0)),0),
		COUNT(IF(speed_sample,1,NULL)), SUM(IF(speed_sample,output_tokens,NULL))*1000000e0 / NULLIF(SUM(IF(speed_sample,elapsed,NULL)),0),
		COUNT(IF(duration_sample,1,NULL)), AVG(IF(duration_sample,elapsed,NULL))/1000e0 FROM samples`
	var result codexLiveSummary
	cacheStart := now.Add(-15 * time.Minute)
	start := now.Add(-time.Duration(minutes) * time.Minute)
	var hits, input json.Number
	err := conn.QueryRowContext(ctx, query, now.Add(-time.Duration(max(minutes, 15))*time.Minute), now, node,
		cacheStart, start, start).Scan(&hits, &input,
		&result.Output.Samples, &result.Output.Average, &result.Duration.Samples, &result.Duration.Average)
	result.CacheRate = cacheRate(hits, input)
	return result, err
}
