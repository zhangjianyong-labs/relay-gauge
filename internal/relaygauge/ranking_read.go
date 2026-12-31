package relaygauge

import (
	"context"
	"database/sql"
	"fmt"
)

// Keep historical models selectable without transferring their requests.
func rankingModels(ctx context.Context, tx *sql.Tx, models map[string]struct{}, node string) error {
	// Reject already selectable models before looking up route snapshots.
	// Bound the parameter list; a large catalog can use the unfiltered query.
	query := "SELECT DISTINCT BINARY r.model " + groupRankingRequestBase + groupRankingMembership
	var args []any
	budget := 4096
	for model := range models {
		budget -= len(model) + 3 // quotes and separator
		if budget < 0 {
			args = nil
			break
		}
		args = append(args, model)
	}
	if len(args) > 0 {
		query += " AND BINARY r.model NOT IN " + rankingPlaceholders(len(args))
	}
	if node != "" {
		query += " AND " + codexNodeScopeSQL
		args = append(args, node)
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name != "" {
			models[name] = struct{}{}
		}
	}
	return rows.Err()
}

func loadDailyRankings(ctx context.Context, tx *sql.Tx, groups, catalog []groupRanking, models map[string]struct{}, filter rankingFilter, judged []detectionTarget) error {
	if err := rankingModels(ctx, tx, models, filter.node); err != nil {
		return err
	}
	parts, err := readDailyStats(ctx, tx, dailyRange{
		node: filter.node, from: filter.from, to: filter.to, model: filter.model,
		pricing: true, rankingOnly: true, includeRunning: filter.page == nil,
	})
	if err != nil {
		return err
	}
	allowed := map[detectionTarget]bool{}
	for _, p := range judged {
		allowed[detectionTarget{GroupID: p.GroupID, Model: p.Model}] = true
	}
	totals := map[int64]*rankStats{}
	stations := map[int64]int64{}
	for _, g := range catalog {
		totals[g.GroupID] = new(rankStats)
		stations[g.GroupID] = g.StationID
	}
	for i := range parts {
		p := &parts[i]
		if totals[p.Group] == nil || p.Station != 0 && p.Station != stations[p.Group] {
			continue
		}
		match := allowed[detectionTarget{GroupID: p.Group, Model: p.Model}]
		if filter.passedOnly && !match || filter.excludeFailed && match {
			continue
		}
		totals[p.Group].merge(&p.Stats, 1)
	}
	for i := range groups {
		a := totals[groups[i].GroupID]
		if err := a.apply(&groups[i]); err != nil {
			return err
		}
		if filter.page != nil && a.Total > 0 {
			groups[i].Snapshot = fmt.Sprintf("%X", a.Stamp)
		}
	}
	return nil
}
