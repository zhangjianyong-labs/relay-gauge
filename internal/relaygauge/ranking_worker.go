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
			due = true
		case <-timer.C:
			due = true
		}
	}
}

// Startup performs one historical discovery. Later passes use durable day
// invalidations and today's bounded candidate set, so wake-ups never rescan
// the completed request history. Live runtime state remains node-local.
func (s *store) catchUpDays(parent context.Context) error {
	today := beijingDay(time.Now())
	var scanned bool
	_, err := pooledRead(dbtraffic.Ranking.Context(parent), s, rankingRead, func(ctx context.Context, conn *sql.Conn) (struct{}, error) {
		err := conn.QueryRowContext(ctx, "SELECT complete FROM codex_daily_scan_state WHERE id=1").Scan(&scanned)
		if errors.Is(err, sql.ErrNoRows) {
			return struct{}{}, nil
		}
		return struct{}{}, err
	})
	if err != nil {
		return err
	}
	type ownerDay struct {
		node string
		day  time.Time
	}
	days, err := pooledRead(dbtraffic.Ranking.Context(parent), s, rankingRead, func(ctx context.Context, conn *sql.Conn) ([]ownerDay, error) {
		covered, args := (dailyRange{today: today, to: time.Now().UTC()}).validDays()
		var candidates string
		var params []any
		if scanned {
			candidates = `SELECT v.node_id,v.start_day FROM codex_daily_state v WHERE v.start_day<?
 AND (NOT v.complete OR v.published_revision<>v.revision OR NOT EXISTS(
  SELECT 1 FROM codex_daily_stats p WHERE p.node_id=v.node_id AND p.start_day=v.start_day
  GROUP BY p.node_id,p.start_day HAVING ` + intactDay + `))
 UNION SELECT p.node_id,p.start_day FROM codex_daily_stats p WHERE p.start_day<?
 AND NOT EXISTS(SELECT 1 FROM codex_daily_state v WHERE v.node_id=p.node_id AND v.start_day=p.start_day)
			 UNION SELECT node_id,start_day FROM codex_daily_state WHERE start_day=?
 UNION SELECT CAST(` + dailyOwner + ` AS CHAR CHARACTER SET ascii) COLLATE ascii_bin,` + dailyDate + ` FROM codex_relay_requests r` + dailyOwnerJoin + `
 WHERE r.started_at>=? AND r.started_at<? AND ` + codexTerminalSQL
			params = []any{dayName(today), dayName(today), dayName(today), today, today.Add(24 * time.Hour)}
		} else {
			candidates = `SELECT node_id,start_day FROM codex_daily_state WHERE start_day<=?`
			params = []any{dayName(today)}
			candidates += ` UNION SELECT CAST(` + dailyOwner + ` AS CHAR CHARACTER SET ascii) COLLATE ascii_bin,` + dailyDate + ` FROM codex_relay_requests r` + dailyOwnerJoin + `
 WHERE r.started_at<? AND ` + codexTerminalSQL
			params = append(params, today.Add(24*time.Hour))
		}
		if s.nodeID != "" {
			candidates += ` UNION SELECT CAST(? AS CHAR CHARACTER SET ascii) COLLATE ascii_bin,CAST(? AS DATE) WHERE ?<>''`
			params = append(params, s.nodeID, dayName(today.Add(-24*time.Hour)), s.nodeID)
		}
		rows, err := conn.QueryContext(ctx, `SELECT candidates.node_id,candidates.start_day FROM (`+candidates+`
 ) candidates LEFT JOIN (`+covered+`) v ON v.node_id=candidates.node_id AND v.start_day=candidates.start_day
		 WHERE v.node_id IS NULL OR candidates.start_day=? ORDER BY candidates.start_day DESC,candidates.node_id`, append(append(params, args...), dayName(today))...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var days []ownerDay
		for rows.Next() {
			var item ownerDay
			if err := rows.Scan(&item.node, &item.day); err != nil {
				return nil, err
			}
			item.day = item.day.UTC().Add(-beijingOffset)
			days = append(days, item)
		}
		return days, rows.Err()
	})
	if err != nil {
		return err
	}
	var failed error
	for _, item := range days {
		if parent.Err() != nil {
			return parent.Err()
		}
		var err error
		if item.day.Equal(today) {
			err = s.rebuildOpenNodeDay(parent, item.node, item.day)
		} else {
			err = s.rebuildNodeDay(parent, item.node, item.day, false)
		}
		if err != nil {
			failed = errors.Join(failed, err)
		}
	}
	if failed == nil && !scanned {
		if _, err := s.db.ExecContext(dbtraffic.Ranking.Context(parent), `INSERT INTO codex_daily_scan_state(id,complete) VALUES(1,TRUE)
 ON DUPLICATE KEY UPDATE complete=TRUE`); err != nil {
			return err
		}
	}
	return failed
}
