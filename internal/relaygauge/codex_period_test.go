package relaygauge

import (
	"bytes"
	"fmt"
	"reflect"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
)

func TestCodexPeriodAllBoundsMySQL(t *testing.T) {
	a, b, _ := testNodePair(t)
	get := historyReader(t, a)
	read := func(scope string) codexPeriodResult {
		t.Helper()
		var result codexPeriodResult
		get("/api/codex/overview/period?period=all&scope="+scope, true, 200, &result)
		return result
	}
	first := time.Date(2026, 12, 14, 16, 0, 0, 123456000, time.UTC)
	middle, last := first.Add(time.Minute), first.Add(2*time.Minute)
	codexOverviewFixture(t, a, "early", first.Add(-time.Hour), time.Time{}, "running", nil)
	codexOverviewFixture(t, b, "late", last.Add(time.Hour), time.Time{}, "running", nil)
	if v := read("all"); v.From != nil || v.To != nil || v.Requests.Total != 0 || len(v.Trend) != 0 {
		t.Fatal("running requests created a history window")
	}

	codexOverviewFixture(t, b, "first", first, last, "error", nil)
	codexOverviewFixture(t, a, "middle", middle, middle, "success", nil)
	codexOverviewFixture(t, b, "last", last, last, "disconnected", nil)
	all := read("all")
	if all.From == nil || !all.From.Equal(first) || all.To == nil || !all.To.Equal(last.Add(time.Microsecond)) ||
		all.Requests != (codexRequestSummary{Total: 3, Success: 1, Error: 1, Disconnected: 1}) {
		t.Fatal("all-node bounds must include the earliest and latest terminal starts across statuses")
	}
	current := read("current")
	if current.From == nil || !current.From.Equal(middle) || current.To == nil || !current.To.Equal(middle.Add(time.Microsecond)) || current.Requests.Total != 1 {
		t.Fatal("other nodes changed the current node's history window")
	}
}

func TestCodexPeriodCalendarBounds(t *testing.T) {
	now := time.Date(2026, 12, 28, 16, 12, 34, 123456000, time.UTC)
	for _, tc := range []struct{ period, want string }{
		{"7d", "2026-12-22T16:00:00Z"},
		{"30d", "2026-11-29T16:00:00Z"},
		{"24h", "2026-12-27T16:12:34.123456Z"},
	} {
		got, err := codexPeriodBounds(tc.period, now, "", "")
		if err != nil || got.From.Format(time.RFC3339Nano) != tc.want || !got.To.Equal(now) {
			t.Errorf("%s: %v to %v, %v", tc.period, got.From, got.To, err)
		}
	}
}

func TestCodexPeriodDailySourcesMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	ctx := t.Context()
	today := beijingDay(time.Now())
	now := today.Add(time.Hour)
	days := []time.Time{today.AddDate(0, 0, -29), today.AddDate(0, 0, -6), today.AddDate(0, 0, -1)}
	for i, day := range days {
		for j := range 4 {
			start := day.Add(time.Duration(j) * time.Hour)
			codexOverviewFixture(t, a, fmt.Sprintf("a%d%d", i, j), start, start.Add(time.Second), "success", codexOverviewTokens(10))
		}
		codexOverviewFixture(t, b, fmt.Sprintf("b%d", i), day, day.Add(time.Second), "error", nil)
	}
	if _, err := db.Exec("UPDATE codex_relay_requests SET currency='USD',estimate_amount='0.125' WHERE status='success'"); err != nil {
		t.Fatal(err)
	}
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openRuntimePool(defaultTrafficPolicy(t), bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := pool.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	reader := &store{db: pool, ctx: ctx, target: a.target, nodeID: a.nodeID}
	get := historyReader(t, reader)
	config.meter.Drain()
	get("/api/codex/overview/rates?scope=current", false, 200, nil)
	if c := config.meter.Drain().Total; c.SQL != 0 || c.Received != 0 {
		t.Fatal("rate reads accessed the database")
	}
	read := func(source string) (codexPeriodResult, int64) {
		t.Helper()
		config.meter.Drain()
		stats, err := reader.codexPeriod(ctx, "", "30d", "1d", "", "", now)
		if err != nil {
			t.Fatal(err)
		}
		c := config.meter.Drain().Total
		t.Logf("30d %s: sql=%d received=%d", source, c.SQL, c.Received)
		return stats, c.Received
	}
	before, raw := read("6 uncovered node-days")
	if before.Requests.Total != 15 || before.Requests.Error != 3 || before.Total.KnownSum == nil || *before.Total.KnownSum != "120" || before.Total.Missing != 3 || before.Unestimated != 3 || len(before.Estimates) != 1 || before.Estimates[0].Amount != "1.5" || len(before.Trend) != 30 || before.Trend[0].Requests != 5 || before.Trend[28].Requests != 5 {
		t.Fatal("unexpected totals from details")
	}
	for i, s := range []*store{a, b} {
		for _, day := range days {
			if err := s.rebuildDay(ctx, day, true); err != nil {
				t.Fatal(err)
			}
		}
		after, n := read([]string{"3 published + 3 uncovered", "6 published"}[i])
		if !reflect.DeepEqual(before, after) {
			t.Fatal("switching sources changed totals, buckets or drill snapshots")
		}
		if raw == 0 || n == 0 || n >= raw {
			t.Error("covered days should use less wire data than full fallback")
		}
	}
	day := days[2]
	codexOverviewFixture(t, a, "late", day.Add(23*time.Hour), today, "success", codexOverviewTokens(7))
	late, _ := read("5 published + 1 invalidated")
	if late.Requests.Total != 16 || late.Total.KnownSum == nil || *late.Total.KnownSum != "127" || late.Trend[28].Requests != 6 || late.Trend[29].Requests != 0 {
		t.Fatal("late completion not attributed to its start day")
	}
	bucket := late.Trend[28]
	page, err := reader.codexPeriodRequestsPage(ctx, "", "bucket", bucket.From.Format(time.RFC3339Nano), bucket.To.Format(time.RFC3339Nano), "", bucket.Snapshot, 1, 10, 0, now)
	if err != nil || page.Total != 6 || len(page.Requests) != 6 {
		t.Fatalf("drill: %d, %v", page.Total, err)
	}
	if err := a.rebuildDay(ctx, day, true); err != nil {
		t.Fatal(err)
	}
	current, err := reader.codexPeriod(ctx, a.nodeID, "7d", "1h", "", "", now)
	if err != nil || current.Requests.Total != 9 || len(current.Trend) != 145 || current.Trend[143].Requests != 1 || current.Total.KnownSum == nil || *current.Total.KnownSum != "87" {
		t.Fatalf("current-node hourly: %d, %v", current.Requests.Total, err)
	}
}

func TestCodexPeriodPartialMonthMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	end := time.Date(2026, 1, 31, 16, 0, 0, 0, time.UTC)
	for i, at := range []time.Time{end.Add(-time.Minute), end} {
		codexOverviewFixture(t, s, fmt.Sprint(i), at, at, "success", nil)
	}
	got, err := s.codexPeriod(t.Context(), "", "custom", "1mo", "2026-01-31T23:59:00+08:00", "2026-02-01T00:01:00+08:00", end)
	if err != nil || len(got.Trend) != 2 || got.Trend[0].Requests != 1 || got.Trend[1].Requests != 1 {
		t.Fatalf("partial months: %v", err)
	}
}
