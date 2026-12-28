package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/logging"
)

func rankingPlaceholders(n int) string {
	return "(" + strings.TrimSuffix(strings.Repeat("?,", n), ",") + ")"
}

func nextDailyRun(now time.Time, at string) time.Time {
	clock, _ := time.Parse("15:04", at)
	next := beijingDay(now).Add(time.Duration(clock.Hour()*60+clock.Minute()) * time.Minute)
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

func (s *store) scheduleRanking() {
	due := true
	for s.ctx.Err() == nil {
		cfg, err := s.currentConfig()
		if err != nil {
			select {
			case <-s.ctx.Done():
				return
			case <-s.rankingWake:
				continue
			}
		}
		next := nextDailyRun(time.Now(), cfg.dailyTime)
		if due {
			if err := s.catchUpDays(s.ctx); err != nil && s.ctx.Err() == nil {
				slog.Warn("ranking.daily_failed", append([]any{"event", "ranking.daily_failed"}, logging.ErrorMetadata(err)...)...)
			}
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-s.ctx.Done():
			timer.Stop()
			return
		case <-s.rankingWake:
			timer.Stop()
			due = !time.Now().Before(next)
		case <-timer.C:
			due = true
		}
	}
}

// Discovery is one bounded-result query at startup or the configured time,
// including empty yesterday and failed manual rebuilds with no requests.
func (s *store) catchUpDays(parent context.Context) error {
	today := beijingDay(time.Now())
	dates, err := pooledRead(dbtraffic.Ranking.Context(parent), s, rankingRead, func(ctx context.Context, conn *sql.Conn) ([]time.Time, error) {
		covered, args := (dailyRange{node: s.nodeID, today: today}).validDays()
		params := []any{dayName(today.Add(-24 * time.Hour)), s.nodeID, dayName(today), s.nodeID, today}
		rows, err := conn.QueryContext(ctx, `SELECT candidates.start_day FROM (
 SELECT CAST(? AS DATE) start_day UNION
 SELECT start_day FROM codex_daily_state WHERE node_id=? AND start_day<?
 UNION SELECT `+dailyDate+` FROM codex_relay_requests r`+dailyOwnerJoin+`
 WHERE `+dailyOwner+`=? AND r.started_at<? AND `+codexTerminalSQL+`
 ) candidates LEFT JOIN (`+covered+`) v ON v.start_day=candidates.start_day
 WHERE v.node_id IS NULL ORDER BY candidates.start_day DESC`, append(params, args...)...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var days []time.Time
		for rows.Next() {
			var day time.Time
			if err := rows.Scan(&day); err != nil {
				return nil, err
			}
			days = append(days, day.UTC().Add(-beijingOffset))
		}
		return days, rows.Err()
	})
	if err != nil {
		return err
	}
	var failed error
	for _, day := range dates {
		if parent.Err() != nil {
			return parent.Err()
		}
		if err := s.rebuildDay(parent, day, false); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}
