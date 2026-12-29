package relaygauge

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
)

const (
	codexChannelPageSize         = 100
	codexChannelStationID        = "COALESCE(" + codexRequestStationID + ", 0)"
	codexRequestMetricSamplesSQL = `
		output_tokens >= 0 AND duration_us > 0 AS speed_sample,
		status = 'success' AND input_status = 'valid' AND input_tokens > 0 AND cached_status IN ('valid', 'missing') AS cache_sample`
	codexRequestMetricsSQL = `
		SUM(status = 'success') * 1e0 / NULLIF(SUM(status IN ('success', 'error')), 0),
		AVG(CASE WHEN status = 'success' THEN duration_us / 1000e0 END),
		AVG(first_byte_us / 1000e0),
		SUM(CASE WHEN speed_sample THEN output_tokens END) * 1000000e0 /
			NULLIF(SUM(CASE WHEN speed_sample THEN duration_us END), 0),
		SUM(CASE WHEN cache_sample THEN IF(cached_status = 'valid', cached_tokens, 0) END) * 1e0 /
			NULLIF(SUM(CASE WHEN cache_sample THEN input_tokens END), 0),
		COUNT(CASE WHEN cache_sample THEN 1 END)`
)

type codexChannelView struct {
	Snapshot    string                `json:"snapshot,omitempty"`
	Estimates   []codexPeriodEstimate `json:"estimates,omitempty"`
	Unestimated int64                 `json:"unestimated_requests"`
	StationID   int64                 `json:"station_id"`
	StationName string                `json:"station_name"`
	GroupID     int64                 `json:"group_id"`
	GroupName   string                `json:"group_name"`
	Requests    int64                 `json:"requests"`
	Success     int64                 `json:"success"`
	Failed      int64                 `json:"failed"`
	Canceled    int64                 `json:"canceled"`
	Interrupted int64                 `json:"interrupted"`
	Running     int64                 `json:"running"`
	codexRequestMetrics
}

type codexRequestMetrics struct {
	SuccessRate    *float64 `json:"success_rate"`
	AvgDurationMS  *float64 `json:"avg_duration_ms"`
	AvgFirstByteMS *float64 `json:"avg_first_byte_ms"`
	OutputTPS      *float64 `json:"output_tps"`
	CacheRate      *float64 `json:"cache_rate"`
	CacheSamples   int64    `json:"cache_samples"`
}

type codexChannelStatsResult struct {
	*HistoryPage
	From     string             `json:"from,omitempty"`
	To       string             `json:"to,omitempty"`
	Options  []channelOption    `json:"options,omitempty"`
	Channels []codexChannelView `json:"channels"`
	Models   []string           `json:"models"`
}

type codexChannelRequestsResult struct {
	Requests []codexRelayRequestView `json:"requests"`
	HasMore  bool                    `json:"has_more"`
}

type codexChannelFilter struct {
	currentNode           bool
	model                 string
	protocol              string
	from                  time.Time
	to                    time.Time
	stationID             *int64
	groupID               *int64
	inferStationFromGroup bool
	passedOnly            bool
	excludeFailed         bool
	before                codexChannelCursor
	page                  *HistoryPage
}

type codexChannelCursor struct {
	startedAt time.Time
	id        string
}

func (f codexChannelFilter) conditions(node string) (string, []any) {
	var conditions []string
	if !f.inferStationFromGroup || f.page != nil {
		conditions = append(conditions, codexTerminalSQL)
	}
	var args []any
	add := func(condition string, arg any) {
		conditions = append(conditions, condition)
		args = append(args, arg)
	}
	if f.currentNode {
		add(codexNodeScopeSQL, node)
	}
	if f.model != "" {
		add("CAST(r.model AS BINARY) = CAST(? AS BINARY)", f.model)
	}
	if f.protocol != "" {
		add("COALESCE(NULLIF(IF(r.node_id IS NULL,d.protocol,r.protocol), ''), 'responses') = ?", f.protocol)
	}
	if !f.from.IsZero() {
		add("r.started_at >= ?", f.from)
	}
	if !f.to.IsZero() {
		add("r.started_at < ?", f.to)
	}
	if f.stationID != nil {
		stationID := codexChannelStationID
		if f.inferStationFromGroup {
			// Ranking includes legacy requests whose only route snapshot is the group ID.
			stationID = "COALESCE(" + codexRequestStationID + ", (SELECT station_id FROM station_groups WHERE id = r.group_id))"
		}
		add(stationID+" = ?", *f.stationID)
	}
	if f.groupID != nil {
		add(codexRequestGroupID+" = ?", *f.groupID)
	}
	if f.before.id != "" {
		conditions = append(conditions, "(r.started_at < ? OR (r.started_at = ? AND r.id < ?))")
		args = append(args, f.before.startedAt, f.before.startedAt, f.before.id)
	}
	if len(conditions) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(conditions, " AND "), args
}

func (s *store) withCodexChannelRead(parent context.Context, action func(context.Context, *sql.Tx) error) error {
	if s.ctx == nil || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(parent, storeTimeout)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()

	_, err := pooledRead(ctx, s, bulkRead, func(ctx context.Context, conn *sql.Conn) (struct{}, error) {
		return struct{}{}, s.channelSnapshot(ctx, conn, action)
	})
	return err
}

func (s *store) channelSnapshot(ctx context.Context, conn *sql.Conn, action func(context.Context, *sql.Tx) error) error {
	if err := s.checkWorkbenchSession(ctx, conn, nil); err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return action(ctx, tx)
}

func (s *store) listCodexChannelRequests(parent context.Context, filter codexChannelFilter) (codexChannelRequestsResult, error) {
	where, args := filter.conditions(s.nodeID)
	var result codexChannelRequestsResult
	err := s.withCodexChannelRead(parent, func(ctx context.Context, tx *sql.Tx) error {
		where, args, err := filter.judged(ctx, tx, where, args)
		if err != nil {
			return err
		}
		items, err := queryCodexRequests(ctx, tx, where+codexRequestOrder+" LIMIT ?", append(args, codexChannelPageSize+1)...)
		result.Requests = items
		return err
	})
	result.HasMore = len(result.Requests) > codexChannelPageSize
	if result.HasMore {
		result.Requests = result.Requests[:codexChannelPageSize]
	}
	return result, err
}

func (s *store) listCodexChannelStats(parent context.Context, filter codexChannelFilter) (codexChannelStatsResult, error) {
	parent = dbtraffic.Channels.Context(parent)
	var result codexChannelStatsResult
	err := s.withCodexChannelRead(parent, func(ctx context.Context, tx *sql.Tx) error {
		q := dailyRange{from: filter.from, to: filter.to, view: dailyChannel}
		if filter.currentNode {
			q.node = s.nodeID
		}
		// Model options deliberately ignore all filters except node and time.
		parts, err := readDailyStats(ctx, tx, q)
		if err != nil {
			return err
		}
		result = codexChannelStatsResult{Channels: []codexChannelView{}, Models: []string{}}
		return result.mergeChannels(filter, s.nodeID, parts)
	})
	return result, err
}

func (filter codexChannelFilter) judged(ctx context.Context, tx *sql.Tx, where string, args []any) (string, []any, error) {
	if filter.passedOnly || filter.excludeFailed {
		loadTargets := loadPassedDetectionTargets
		filterSQL := passedDetectionRequestSQL
		if filter.excludeFailed {
			loadTargets = loadFailedDetectionTargets
			filterSQL = failedDetectionRequestSQL
		}
		targets, err := loadTargets(ctx, tx, detectionTarget{
			StationID: *filter.stationID, GroupID: *filter.groupID, Model: filter.model,
		})
		if err != nil {
			return "", nil, err
		}
		if filter.passedOnly && len(targets) == 0 {
			return where + " AND FALSE", args, nil
		}
		data, err := encodeDetectionTargets(targets)
		if err != nil {
			return "", nil, err
		}
		where += " AND " + filterSQL
		args = append(args, data)
	}
	return where, args, nil
}
