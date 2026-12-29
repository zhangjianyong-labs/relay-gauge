package relaygauge

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"reflect"
	"time"
)

func verifyRankings(ctx context.Context, db *sql.DB) error {
	return compareRankingWindows(ctx, db, true)
}

// Migration acceptance needs evidence that a published sample was actually
// decoded, not just that both readers could return the same live rows.
func verifyDailyCoverage(ctx context.Context, tx *sql.Tx, today time.Time) error {
	parts, err := readPublished(ctx, tx, dailyRange{today: today})
	if err != nil {
		return err
	}
	counts := map[priceDay]int64{}
	for i := range parts {
		p := &parts[i]
		counts[priceDay{p.Node, p.Day}] += p.Stats.Total
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+dailyOwner+` AS owner_id,DATE_FORMAT(`+dailyDate+`,'%Y-%m-%d') AS start_day,COUNT(*)
 FROM codex_relay_requests r`+dailyOwnerJoin+` WHERE r.started_at<? AND `+codexTerminalSQL+` GROUP BY owner_id,start_day`, today)
	if err != nil {
		return err
	}
	defer rows.Close()
	var unknown, covered, missing int64
	for rows.Next() {
		var k priceDay
		var n int64
		if err := rows.Scan(&k.nodeID, &k.day, &n); err != nil {
			return err
		}
		if k.nodeID == "" {
			unknown += n
			continue
		}
		if counts[k] != n {
			missing++
		} else {
			covered++
		}
		delete(counts, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	slog.Info("ranking.coverage", "event", "ranking.coverage", "covered_days", covered, "mismatched_days", missing+int64(len(counts)), "unowned_requests", unknown)
	if covered == 0 || missing > 0 || len(counts) > 0 {
		return errors.New("缺少已归属的历史日样本或日汇总覆盖不完整")
	}
	return nil
}

func compareRankingWindows(ctx context.Context, db *sql.DB, requireCoverage bool) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var model string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT model FROM codex_relay_requests WHERE group_id IS NOT NULL AND model<>'' GROUP BY BINARY model,model ORDER BY COUNT(*) DESC LIMIT 1),'')").Scan(&model); err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	if requireCoverage {
		if err := verifyDailyCoverage(ctx, tx, beijingDay(now)); err != nil {
			return err
		}
	}
	for _, scope := range []struct {
		name   string
		since  time.Time
		model  string
		passed bool
	}{
		{"7d", beijingDay(now).AddDate(0, 0, -6), "", false}, {"30d", beijingDay(now).AddDate(0, 0, -29), "", false}, {"all", time.Time{}, "", false}, {"route", time.Time{}, model, true},
	} {
		filter := rankingFilter{codexChannelFilter: codexChannelFilter{from: scope.since, model: scope.model, passedOnly: scope.passed}}
		start := time.Now()
		old, err := readRankingTx(ctx, tx, filter, false)
		if err != nil {
			return err
		}
		mid := time.Now()
		fresh, err := readRankingTx(ctx, tx, filter, true)
		if err != nil {
			return err
		}
		equal := sameRankings(old, fresh)
		slog.Info("ranking.compare", "event", "ranking.compare", "scope", scope.name, "groups", len(fresh.Groups), "equal", equal, "legacy_ms", mid.Sub(start).Milliseconds(), "summary_ms", time.Since(mid).Milliseconds())
		if !equal {
			return errors.New("排名汇总与明细不一致")
		}
	}
	return tx.Commit()
}

func sameRankings(old, fresh groupRankings) bool {
	if len(old.Groups) != len(fresh.Groups) || !reflect.DeepEqual(old.Models, fresh.Models) || old.From != fresh.From {
		return false
	}
	for i, a := range old.Groups {
		b := fresh.Groups[i]
		// MySQL averages floating-point milliseconds in a different order.
		close := func(x, y *float64) bool { return x != nil && y != nil && math.Abs(*x-*y) < 1e-8 }
		if close(a.AvgDurationMS, b.AvgDurationMS) {
			b.AvgDurationMS = a.AvgDurationMS
		}
		if close(a.AvgFirstByteMS, b.AvgFirstByteMS) {
			b.AvgFirstByteMS = a.AvgFirstByteMS
		}
		if !reflect.DeepEqual(a, b) {
			return false
		}
	}
	return true
}
