package relaygauge

import (
	"database/sql"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func rankingMigration(t *testing.T, db *sql.DB, script string) {
	t.Helper()
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	path := "../../deploy/ranking-" + script + ".sql"
	if script == "legacy" {
		path = "testdata/ranking-legacy.sql"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range strings.Split(string(data), ";") {
		if strings.TrimSpace(q) == "" {
			continue
		}
		if _, err := admin.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
}

func compareRanking(t *testing.T, db *sql.DB, since time.Time, model string, passed bool) {
	t.Helper()
	compareRankingFiltered(t, db, since, model, passed, false)
}

func compareRankingFiltered(t *testing.T, db *sql.DB, since time.Time, model string, passed, excludeFailed bool) {
	t.Helper()
	begin := time.Now()
	orig, err := queryGroupRankingsFiltered(t.Context(), db, since, model, passed, excludeFailed, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("legacy since=%v passed=%v duration=%v", since, passed, time.Since(begin))
	got, err := queryGroupRankingsFiltered(t.Context(), db, since, model, passed, excludeFailed, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(orig.Groups) != len(got.Groups) {
		t.Fatalf("group count %d != %d", len(orig.Groups), len(got.Groups))
	}
	for i := range got.Groups {
		a, b := &orig.Groups[i], &got.Groups[i]
		for _, pair := range [][2]*float64{{a.AvgDurationMS, b.AvgDurationMS}, {a.AvgFirstByteMS, b.AvgFirstByteMS}} {
			if pair[0] != nil && pair[1] != nil && math.Abs(*pair[0]-*pair[1]) < 1e-8 {
				*pair[1] = *pair[0]
			}
		}
	}
	if !reflect.DeepEqual(orig, got) {
		a, _ := json.Marshal(orig)
		b, _ := json.Marshal(got)
		t.Fatalf("legacy %s\nsummary %s", a, b)
	}
}

func TestGroupRankingsLongContextRounding(t *testing.T) {
	// 2e-30 USD at unit quote. Each sample rounds to 1e-30 at 0.35.
	// Multiplying the sum by 0.35 and rounding once would give 1e-30 for both.
	input, output, cached := int64(2), int64(0), int64(0)
	standard := "0.000000000000000000000000000002"
	snap := codexRequestCostSnapshot{Currency: "USD", CachedTokens: &cached, InputPricePerMillion: "0.000000000001", OutputPricePerMillion: "1", LongContext: true, LongContextThreshold: 1, LongContextInputMultiplier: "0.000000000001", LongContextOutputMultiplier: "1"}
	var fact, sum rankStats
	fact.Pricing.record(snap, &input, &output, &standard, nil, priceRate{})
	sum.merge(&fact, 1)
	sum.merge(&fact, 1)
	quote, multiplier := "0.35", 0.35
	g := groupRanking{quote: &quote, DeclaredMultiplier: &multiplier}
	if err := sum.apply(&g); err != nil || g.EstimatedCount != 0 || g.Multiplier != nil {
		t.Fatalf("missing cache price should not rank: %+v, %v", g, err)
	}
}

func TestRankingPricingUsesEightyPercentCacheBaseline(t *testing.T) {
	input, output := int64(100), int64(0)
	quote := "0.035"
	makeMultiplier := func(hit int64) float64 {
		p := rankingPricing{}
		snap := codexRequestCostSnapshot{Currency: "USD", InputPricePerMillion: "1", OutputPricePerMillion: "1", CachedTokens: &hit}
		standard := "0.0001"
		p.record(snap, &input, &output, &standard, nil, priceRate{Input: "1", Output: "1", Cached: "0.1"})
		g := groupRanking{quote: &quote, DeclaredMultiplier: ptrFloat(.035)}
		p.apply(&g)
		if g.Multiplier == nil {
			t.Fatal("missing multiplier")
		}
		return *g.Multiplier
	}
	if got := makeMultiplier(80); math.Abs(got-.035) > 1e-12 {
		t.Fatalf("80%% baseline = %v", got)
	}
	if got := makeMultiplier(70); math.Abs(got-.04625) > 1e-12 {
		t.Fatalf("70%% = %v", got)
	}
	if got := makeMultiplier(90); math.Abs(got-.02375) > 1e-12 {
		t.Fatalf("90%% = %v", got)
	}
}

func ptrFloat(v float64) *float64 { return &v }

func TestGroupRankingsIncrementalMySQL(t *testing.T) {
	if os.Getenv("RELAYGAUGE_TEST_PARALLEL_DB") != "1" {
		t.Skip("requires disposable MySQL")
	}
	s, _, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, s, "upgrade", "gpt-5")
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("INSERT INTO codex_relay_requests(id,group_id,group_name,model,started_at,status) VALUES('legacy',?,'fixture','gpt-5',?,'success')", group, day)
	run("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES ('legacy',?)", s.nodeID)
	run("DROP TABLE codex_daily_stats,codex_daily_state,codex_daily_schedules")
	rankingMigration(t, db, "legacy")
	before, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, false)
	if err != nil || len(before.Groups) != 1 || before.Groups[0].Total != 1 {
		t.Fatal("expected one historical sample", err)
	}
	run("CREATE TABLE saved_meta LIKE group_ranking_meta")
	run("INSERT INTO saved_meta SELECT * FROM group_ranking_meta")
	if err := s.initialize(t.Context()); err == nil {
		t.Fatal("old trigger installation accepted")
	}
	rankingMigration(t, db, "retire")
	rankingMigration(t, db, "install")
	if err := s.initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	var clean bool
	if err := admin.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND LEFT(trigger_name,8)='ranking_')").Scan(&clean); err != nil || !clean {
		t.Fatal("legacy trigger left installed", err)
	}
	check := func() {
		t.Helper()
		got, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, true)
		if err != nil || !sameRankings(before, got) {
			t.Fatal("migration changed result", err)
		}
	}
	check()
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	check()
	for _, table := range []string{"codex_daily_stats", "codex_daily_state"} {
		run("CREATE TABLE saved_" + table + " LIKE " + table)
		run("INSERT INTO saved_" + table + " SELECT * FROM " + table)
	}
	run("DELETE FROM codex_daily_stats")
	check()
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*)=2 AND SUM(requests)=1 FROM codex_daily_stats").Scan(&clean); err != nil || !clean {
		t.Fatal("did not repair missing parts", err)
	}
	check()
	rankingMigration(t, db, "rollback")
	if err := db.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM codex_daily_state WHERE complete)").Scan(&clean); err != nil || !clean {
		t.Fatal("rollback still serving summaries", err)
	}
	check()
	for _, table := range []string{"codex_daily_stats", "codex_daily_state"} {
		run("DELETE FROM " + table)
		run("INSERT INTO " + table + " SELECT * FROM saved_" + table)
	}
	check()
	if err := admin.QueryRow("SELECT (SELECT COUNT(*) FROM codex_relay_requests)=1 AND (SELECT COUNT(*) FROM saved_meta)=1 AND (SELECT SUM(requests) FROM codex_daily_stats)=1").Scan(&clean); err != nil || !clean {
		t.Fatal("backup or historical records missing", err)
	}
}

func TestGroupRankingsDailyUpgradeMySQL(t *testing.T) {
	s, _, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, s, "upgrade", "gpt-5")
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := admin.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("INSERT INTO codex_relay_requests(id,group_id,group_name,model,started_at,status) VALUES('legacy',?,'fixture','gpt-5',?,'success')", group, day)
	run("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES ('legacy',?)", s.nodeID)
	run("DROP TABLE codex_daily_stats,codex_daily_state,codex_daily_schedules")
	rankingMigration(t, db, "legacy")
	before, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, false)
	if err != nil || len(before.Groups) != 1 || before.Groups[0].Total != 1 {
		t.Fatal("expected one historical sample", err)
	}
	restoreRankingFixture(t, db, group, day, before)
	rankingMigration(t, db, "retire")
	rankingMigration(t, db, "install")
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	// A pre-upgrade daily installation cannot decode deferred prices or
	// preserve a full model. Do not silently reuse its completed parts.
	run("ALTER TABLE codex_daily_stats MODIFY model VARBINARY(1024) NOT NULL, DROP COLUMN data_crc")
	if err := s.initialize(t.Context()); err == nil {
		t.Fatal("obsolete daily installation accepted")
	}
	rankingMigration(t, db, "daily-upgrade")
	if err := s.initialize(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := verifyRankings(t.Context(), db); err == nil {
		t.Fatal("pre-upgrade days were reused")
	}
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	var clean bool
	// A writer from before daily invalidation adds a historical record.
	// Keep the increment, never restore old completed days over it.
	rankingMigration(t, db, "rollback")
	run("INSERT INTO codex_relay_requests(id,group_id,group_name,model,started_at,status) VALUES('increment',?,'fixture','gpt-5',?,'error')", group, day)
	run("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES ('increment',?)", s.nodeID)
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT SUM(requests)=2 FROM codex_daily_stats").Scan(&clean); err != nil || !clean {
		t.Fatal("increment lost on re-upgrade", err)
	}
}

// Restore synthetic legacy facts, hourly data, state and request provenance
// into a second disposable schema before retiring the source installation.
func restoreRankingFixture(t *testing.T, src *sql.DB, group int64, day time.Time, before groupRankings) {
	key := struct {
		Group, Station int64
		HasStation     bool
		Model          string
	}{Group: group, Model: "gpt-5"}
	raw, err := json.Marshal(key)
	if err != nil {
		t.Fatal(err)
	}
	// Use the pre-daily JSON shape (integer totals, no deferred prices).
	stats := map[string]int64{"Total": 1, "Success": 1}
	fact, err := json.Marshal(map[string]any{"Key": key, "Start": day, "Stats": stats})
	if err != nil {
		t.Fatal(err)
	}
	hour, err := json.Marshal(map[string]any{string(raw): stats})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec("INSERT INTO group_ranking_facts VALUES('legacy',?,?)", day, fact); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec("INSERT INTO group_ranking_hourly VALUES(?,?)", day, hour); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Exec("UPDATE group_ranking_meta SET enabled=1,ready=1,serving=1"); err != nil {
		t.Fatal(err)
	}
	dest, _, db := testNodePair(t)
	if saveCodexFixtureGroup(t, dest, "upgrade", "gpt-5") != group {
		t.Fatal("mismatched fixture catalog")
	}
	rankingMigration(t, db, "legacy")
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	var schema string
	if err := src.QueryRow("SELECT DATABASE()").Scan(&schema); err != nil || !strings.HasPrefix(schema, "pelican_test_") || strings.Contains(schema, "`") {
		t.Fatal("expected disposable source")
	}
	for _, table := range []string{"codex_relay_requests", "codex_relay_request_nodes", "relay_quote_times", "group_ranking_meta", "group_ranking_facts", "group_ranking_hourly"} {
		if _, err := admin.Exec("REPLACE INTO " + table + " SELECT * FROM `" + schema + "`." + table); err != nil {
			t.Fatal(err)
		}
	}
	var ok bool
	if err := db.QueryRow("SELECT ready AND serving AND f.data=? AND h.data=? AND f.request_id=n.request_id FROM group_ranking_meta,group_ranking_facts f,group_ranking_hourly h,codex_relay_request_nodes n", fact, hour).Scan(&ok); err != nil || !ok {
		t.Fatal("legacy backup mismatch", err)
	}
	got, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, false)
	if err != nil || !sameRankings(before, got) {
		t.Fatal("restored ranking changed", err)
	}
}

func TestGroupRankingsDailyCoverageMySQL(t *testing.T) {
	s, _, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, s, "coverage", "gpt-5")
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	run("INSERT INTO codex_relay_requests(id,node_id,group_id,group_name,model,started_at,status) VALUES('owned',?,?,'g','gpt-5',?,'success'),('orphan',NULL,?,'g','gpt-5',?,'success')", s.nodeID, group, day, group, day)
	for _, damage := range []string{"DELETE FROM codex_daily_state", "DELETE FROM codex_daily_stats", "UPDATE codex_daily_stats SET data='invalid' WHERE requests>0"} {
		run(damage)
		if err := verifyRankings(t.Context(), db); err == nil {
			t.Fatal("detail fallback accepted as coverage", damage)
		}
		if err := s.catchUpDays(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := verifyRankings(t.Context(), db); err != nil {
			t.Fatal("automatic repair missed", damage, err)
		}
	}
}
