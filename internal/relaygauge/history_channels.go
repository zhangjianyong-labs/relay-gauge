package relaygauge

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"sort"
	"strconv"

	"time"

	"relaygauge/internal/dbtraffic"
)

func (f *codexChannelFilter) setHistoryPage(q url.Values, page, size int, drill bool) error {
	token := q.Get("snapshot")
	boundary, err := historyBoundary(token)
	if err != nil {
		return err
	}
	if drill {
		if f.groupID == nil || f.stationID == nil || page != 1 || token == "" || q.Has("minutes") {
			return validationError("下钻需要渠道和历史快照。")
		}
		if !q.Has("page_size") {
			size = codexChannelPageSize
		}
	}
	if f.to.IsZero() {
		f.to = boundary
	}
	if token != "" && !boundary.Equal(f.to) {
		return errHistoryChanged
	}
	if q.Has("period") {
		period := q.Get("period")
		if drill || len(q["period"]) != 1 || q.Has("minutes") || q.Has("from") || q.Has("to") || (period != "7d" && period != "30d" && period != "24h") {
			return validationError("请选择有效的渠道时段。")
		}
		bounds, err := codexPeriodBounds(period, f.to, "", "")
		if err != nil {
			return err
		}
		f.from = *bounds.From
	} else if !drill && (q.Has("minutes") || f.from.IsZero()) {
		minutes := 30
		if q.Has("minutes") {
			minutes, err = strconv.Atoi(q.Get("minutes"))
		}
		if err != nil || minutes != 15 && minutes != 30 && minutes != 60 || !f.from.IsZero() {
			return validationError("请选择有效的渠道时段。")
		}
		f.from = f.to.Add(-time.Duration(minutes) * time.Minute)
	}
	if !f.from.Before(f.to) {
		return validationError("开始时间必须早于结束时间。")
	}
	f.page = &HistoryPage{Page: page, PageSize: size, Snapshot: token, AsOf: boundary.Format(time.RFC3339Nano)}
	return nil
}

type channelOption struct {
	StationID   int64  `json:"station_id"`
	StationName string `json:"station_name"`
	GroupID     int64  `json:"group_id"`
	GroupName   string `json:"group_name"`
}

// The same aggregate is checked before every cursor read, without the cursor
// predicate. A late terminal, recovery or price correction invalidates even
// the first drill-down. Never send the matching request IDs to the client.
// Hash the original estimate and raw backfill together: extracting just the
// final amount is expensive and misses a new basis with an unchanged amount.
// Only disconnected rows need to consult the interruption table.
const channelRowSQL = `UNHEX(SHA2(CONCAT(HEX(r.id),':',HEX(r.model),':',r.started_at,':',r.status,':',
 IF(r.status='disconnected',IF(r.node_id IS NULL,EXISTS(SELECT 1 FROM codex_relay_interruptions i WHERE i.request_id=r.id),r.interrupted),0),':',
 IFNULL(HEX(IF(r.node_id IS NULL,fees.currency,r.currency)),'-'),':',IFNULL(HEX(IF(r.node_id IS NULL,fees.estimate_amount,r.estimate_amount)),'-'),':',IFNULL(HEX(IF(r.node_id IS NULL,fees.estimate_reason,r.estimate_reason)),'-'),':',
 IFNULL(HEX(IF(r.node_id IS NULL,fees.price_version,r.price_version)),'-'),':',IFNULL(IF(r.node_id IS NULL,ce.calculated_at,r.calculated_at),'-'),':',IFNULL(IF(r.node_id IS NULL,ce.basis,r.basis),'')),256))`
const channelStampSQL = `IF(COUNT(*)=0,'',HEX(BIT_XOR(` + channelRowSQL + `)))`

func (f codexChannelFilter) stamp(node string, station, group int64, digest string) string {
	if !f.currentNode {
		node = ""
	}
	return historySnapshot(f.to, "channel", node, f.currentNode, f.inferStationFromGroup, f.passedOnly, f.excludeFailed, f.model, f.protocol, f.from, station, group, digest)
}

type channelTotal struct {
	view    codexChannelView
	stats   rankStats
	amounts estimateTotals
	latest  time.Time
	id      string
}

func (result *codexChannelStatsResult) mergeChannels(f codexChannelFilter, node string, parts []dailyRow) error {
	models := map[string]bool{}
	byID := map[[2]int64]*channelTotal{}
	var ordered []*channelTotal
	for i := range parts {
		p := &parts[i]
		if p.Model != "" && !models[p.Model] {
			models[p.Model] = true
			result.Models = append(result.Models, p.Model)
		}
		if f.model != "" && p.Model != f.model || f.protocol != "" && p.Protocol != f.protocol {
			continue
		}
		key := [2]int64{p.Station, p.Group}
		c := byID[key]
		if c == nil {
			c = &channelTotal{amounts: estimateTotals{}}
			c.view.StationID, c.view.GroupID = p.Station, p.Group
			byID[key] = c
			ordered = append(ordered, c)
		}
		if p.Latest.After(c.latest) || p.Latest.Equal(c.latest) && p.LatestID > c.id {
			c.latest, c.id = p.Latest, p.LatestID
			c.view.StationName, c.view.GroupName = p.StationName, p.GroupName
		}
		c.stats.merge(&p.Stats, 1)
		c.view.Canceled += p.Disconnected
		c.view.Interrupted += p.Interrupted
		c.amounts.add(p)
	}
	sort.Strings(result.Models)
	// Unassigned stations and groups sort last.
	less := func(a, b int64) bool { return a != 0 && (b == 0 || a < b) }
	sort.Slice(ordered, func(i, j int) bool {
		a, b := ordered[i].view, ordered[j].view
		if a.StationID != b.StationID {
			return less(a.StationID, b.StationID)
		}
		return less(a.GroupID, b.GroupID)
	})
	var stamps []string
	for _, c := range ordered {
		v := &c.view
		if f.page != nil {
			result.Options = append(result.Options, channelOption{v.StationID, v.StationName, v.GroupID, v.GroupName})
		}
		if f.stationID != nil && *f.stationID != v.StationID || f.groupID != nil && *f.groupID != v.GroupID {
			continue
		}
		if f.page != nil {
			v.Snapshot = f.stamp(node, v.StationID, v.GroupID, fmt.Sprintf("%X", c.stats.Stamp))
			stamps = append(stamps, v.Snapshot)
			if len(stamps) <= (f.page.Page-1)*f.page.PageSize || len(stamps) > f.page.Page*f.page.PageSize {
				continue
			}
		}
		var metrics groupRanking
		if err := c.stats.apply(&metrics); err != nil {
			return err
		}
		v.codexRequestMetrics = metrics.codexRequestMetrics
		v.Requests, v.Success, v.Failed = c.stats.Total, c.stats.Success, c.stats.Failed
		estimates, n := c.amounts.estimates()
		v.Estimates, v.Unestimated = estimates, v.Requests-n
		result.Channels = append(result.Channels, *v)
	}
	if f.page == nil {
		return nil
	}
	result.From = f.from.Format(time.RFC3339Nano)
	result.To = f.to.Format(time.RFC3339Nano)
	page := *f.page // keep the caller’s snapshot unchanged across retries
	result.HistoryPage = &page
	result.Total = int64(len(stamps))
	token := historySnapshot(f.to, "channels", f.stationID, f.groupID, f.currentNode, f.from, f.model, f.protocol, stamps)
	if f.page.Snapshot != "" && f.page.Snapshot != token {
		return errHistoryChanged
	}
	result.Snapshot = token
	return nil
}

type channelSummaryPage struct {
	Requests []requestSummary `json:"requests"`
	HasMore  bool             `json:"has_more"`
	Snapshot string           `json:"snapshot"`
}

func (s *store) channelSummaries(parent context.Context, f codexChannelFilter) (channelSummaryPage, error) {
	result := channelSummaryPage{}
	err := s.withCodexChannelRead(dbtraffic.Channels.Context(parent), func(ctx context.Context, tx *sql.Tx) error {
		f := f
		result = channelSummaryPage{}
		cursor := f.before
		f.before = codexChannelCursor{}
		where, args := f.conditions(s.nodeID)
		where, args, err := f.judged(ctx, tx, where, args)
		if err != nil {
			return err
		}
		var digest string
		if err := tx.QueryRowContext(ctx, "SELECT "+channelStampSQL+historyJoins+historyCostsSQL+where, args...).Scan(&digest); err != nil {
			return err
		}
		result.Snapshot = f.stamp(s.nodeID, *f.stationID, *f.groupID, digest)
		if result.Snapshot != f.page.Snapshot {
			return errHistoryChanged
		}
		if cursor.id != "" {
			where += " AND (r.started_at < ? OR (r.started_at = ? AND r.id < ?))"
			args = append(args, cursor.startedAt, cursor.startedAt, cursor.id)
		}
		size := f.page.PageSize
		result.Requests, err = queryRequestSummaries(ctx, tx, "SELECT r.id"+historyJoins+where+codexRequestOrder+" LIMIT ?", append(args, size+1)...)
		if len(result.Requests) > size {
			result.HasMore = true
			result.Requests = result.Requests[:size]
		}
		return err
	})
	return result, err
}
