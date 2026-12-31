package relaygauge

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

func mustRankingBoundary(t *testing.T, snapshot string) time.Time {
	t.Helper()
	to, err := historyBoundary(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return to
}

// Opt in to large fixtures only on the disposable instance used by scripts/test.sh.
func TestGroupRankingsScaleMySQL(t *testing.T) {
	size, _ := strconv.Atoi(os.Getenv("RELAYGAUGE_RANKING_ROWS"))
	if os.Getenv("RELAYGAUGE_RANKING_ROWS") == "" {
		t.Skip("set RELAYGAUGE_RANKING_ROWS for scale benchmark")
	}
	if size < 1000 || size > 1000000 || os.Getenv("RELAYGAUGE_TEST_PARALLEL_DB") != "1" {
		t.Fatal("requires temporary MySQL and 1000..1000000 rows")
	}
	s, _, db := testNodePair(t)
	var first int64
	for i := 0; i < 61; i++ {
		name := fmt.Sprintf("bench%d", i)
		url := "https://" + name + ".fixture.example"
		c, err := s.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: url, BaseURL: url + "/v1", Name: name, AccountID: "42", Session: []byte("{}")})
		if err != nil {
			t.Fatal(err)
		}
		g, err := s.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: name, RemoteKeyID: name, Name: name, Model: "gpt-5", Models: []string{"gpt-5"}, APIKey: "test", Multiplier: float64(35+i) / 100, StableID: true})
		if err != nil {
			t.Fatal(err)
		}
		if i < 12 {
			result, err := db.Exec("INSERT INTO runs(station_id,station_name,base_url,model,created_at,status,html) SELECT station_id,'test',?,'gpt-5','2026-01-01T00:00:00Z','success','<svg/>' FROM station_groups WHERE id=?", url, g.ID)
			if err != nil {
				t.Fatal(err)
			}
			id, err := result.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("INSERT INTO run_groups(run_id,group_id,group_name) VALUES(?,?,'test')", id, g.ID); err != nil {
				t.Fatal(err)
			}
			judgment := "pass"
			if i == 11 {
				judgment = "fail"
			}
			if err = s.saveDetectionJudgment(id, judgment); err != nil {
				t.Fatal(err)
			}
		}
		if i == 0 {
			first = g.ID
		}
		if g.ID != first+int64(i) {
			t.Fatal("non-contiguous fixture IDs")
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the large population on completed days. A small, explicit batch
	// below represents today's requests and exercises the open-day boundary.
	start := beijingDay(time.Now()).AddDate(0, 0, -6)
	historySeconds := int64(6*24*60*60 - 60)
	for i := 0; i < size; i += 1000 {
		exec(`INSERT INTO codex_relay_requests(id,model,group_id,group_name,started_at,finished_at,status)
 WITH RECURSIVE nums AS (SELECT ? AS n UNION ALL SELECT n+1 FROM nums WHERE n<?)
 SELECT CONCAT('bench-',LPAD(n,8,'0')),'gpt-5',?+FLOOR(n*11/?),'test',
			TIMESTAMPADD(SECOND,FLOOR(n*?/?),?),TIMESTAMPADD(SECOND,1+FLOOR(n*?/?),?),'success' FROM nums`,
			i, min(size, i+1000)-1, first, size, historySeconds, size, start, historySeconds, size, start)
	}
	// Keep half of the historical population unowned and another quarter
	// owned by a node whose daily summaries are deliberately not published.
	// The remaining quarter belongs to the active node and can be summarized.
	exec(`INSERT INTO codex_relay_request_nodes(request_id,node_id)
 SELECT id,? FROM codex_relay_requests WHERE CAST(RIGHT(id,8) AS UNSIGNED)%4=0`, s.nodeID)
	exec(`INSERT INTO codex_relay_request_nodes(request_id,node_id)
 SELECT id,? FROM codex_relay_requests WHERE CAST(RIGHT(id,8) AS UNSIGNED)%4=1`, "node-b")
	exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,first_byte_at,input_tokens,output_tokens,cached_tokens)
 SELECT id,'responses','legacy',started_at,100000,10000,50000 FROM codex_relay_requests`)
	exec(`INSERT INTO codex_relay_request_costs(request_id,currency,input_price_per_million,output_price_per_million,standard_amount)
 SELECT id,'USD',8,40,'1.2' FROM codex_relay_requests`)
	exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at)
 SELECT id,'{"version":2,"cached_price":"0.4"}',UTC_TIMESTAMP(6) FROM codex_relay_requests`)
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var variable, compressed string
	if err := pool.QueryRow("SHOW SESSION STATUS LIKE 'Compression'").Scan(&variable, &compressed); err != nil || compressed != "ON" {
		t.Fatalf("compression %v %v", compressed, err)
	}
	const dailyWrites = 320
	write := func(label string) {
		var d []time.Duration
		for i := 0; i < dailyWrites; i++ {
			now := time.Now()
			group := first
			if i == 0 {
				group = first + 11 // One failed combination must be filtered out.
			}
			if err := s.recordCodexRequest(responses.RequestRecord{ID: fmt.Sprintf("write-%s-%d", label, i), GroupID: group, Protocol: "responses", StartedAt: now.UTC(), FinishedAt: now.UTC(), Status: "success", Model: "gpt-5"}); err != nil {
				t.Fatal(err)
			}
			if i < 20 {
				continue
			}
			d = append(d, time.Since(now))
		}
		slices.Sort(d)
		t.Logf("%s write p50=%v p95=%v", label, d[149], d[284])
	}
	write("daily")
	if !beijingDay(time.Now()).Equal(start.AddDate(0, 0, 6)) {
		t.Fatal("fixture crossed Beijing midnight, rerun with a stable seven-day window")
	}
	s.rankingDB = pool
	s.rankingSummary = true
	h := newHandler(s, false)
	token := h.createSession()
	const query = "period=7d&exclude_failed=true&page_size=10"
	request := func(snapshot string, page int) (groupRankings, time.Duration, int64) {
		t.Helper()
		q := query + "&page=" + strconv.Itoa(page)
		if snapshot != "" {
			q += "&snapshot=" + snapshot
		}
		req := httptest.NewRequest("GET", "/api/group-rankings?"+q, nil)
		req.Header.Set("Cache-Control", "no-cache")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
		w := httptest.NewRecorder()
		config.meter.Drain()
		t0 := time.Now()
		h.ServeHTTP(w, req)
		elapsed := time.Since(t0)
		if w.Code != http.StatusOK {
			t.Fatalf("ranking status=%d elapsed=%v", w.Code, elapsed)
		}
		var got groupRankings
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got.HistoryPage == nil || got.HistoryPage.Snapshot == "" {
			t.Fatalf("ranking response has no usable page snapshot: %v", err)
		}
		sample := config.meter.Drain()
		if sample.Total.SQL == 0 || sample.Total.Failed != 0 {
			t.Fatalf("ranking SQL calls=%d failures=%d", sample.Total.SQL, sample.Total.Failed)
		}
		for _, row := range sample.Rows {
			if row.Business == string(dbtraffic.SummaryFallback) || row.Business == string(dbtraffic.PoolSummaryFallback) {
				t.Fatal("unexpected full detail fallback")
			}
		}
		return got, elapsed, sample.Total.SQL
	}
	liveRows := func(to time.Time) int64 {
		t.Helper()
		from := beijingDay(to).AddDate(0, 0, -6)
		where, args := (dailyRange{today: beijingDay(time.Now()), from: from, to: to}).details(true)
		var count int64
		if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM codex_relay_requests r"+dailyOwnerJoin+where, args...).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	liveUnownedRows := func(to time.Time) int64 {
		t.Helper()
		from := beijingDay(to).AddDate(0, 0, -6)
		where, args := (dailyRange{today: beijingDay(time.Now()), from: from, to: to, unowned: true}).details(true)
		var count int64
		if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM codex_relay_requests r"+dailyOwnerJoin+where, args...).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	// Reproduce partial coverage before the first page load. Only the
	// current node's oldest day is published, leaving all peer days live.
	if err := s.rebuildDay(t.Context(), start, false); err != nil {
		t.Fatal(err)
	}
	// Fresh page boundaries change row cursors, but no data changes during
	// the measurement. Compare all user-visible ranking values in order.
	samePage := func(a, b groupRankings) bool {
		normalize := func(page groupRankings) groupRankings {
			page.Groups = slices.Clone(page.Groups)
			for i := range page.Groups {
				page.Groups[i].Snapshot, page.Groups[i].To = "", ""
			}
			return page
		}
		return a.HistoryPage.Total == b.HistoryPage.Total && sameRankings(normalize(a), normalize(b))
	}
	measure := func(label string) (groupRankings, []time.Duration) {
		t.Helper()
		first, elapsed, calls := request("", 1)
		t.Logf("ranking_perf stage=%s sample=%d elapsed=%v", label, 0, elapsed)
		previous := mustRankingBoundary(t, first.HistoryPage.Snapshot)
		durations := []time.Duration{elapsed}
		for i := range 5 {
			refreshed, elapsed, count := request("", 1)
			t.Logf("ranking_perf stage=%s sample=%d elapsed=%v", label, i+1, elapsed)
			if count != calls {
				t.Fatalf("%s refresh %d SQL calls=%d, first=%d", label, i+1, count, calls)
			}
			next := mustRankingBoundary(t, refreshed.HistoryPage.Snapshot)
			if !samePage(first, refreshed) || !next.After(previous) {
				t.Fatalf("%s refresh %d returned stale snapshot or changed ranking", label, i+1)
			}
			previous = next
			durations = append(durations, elapsed)
		}
		if !beijingDay(previous).Equal(start.AddDate(0, 0, 6)) {
			t.Fatal("measurement crossed Beijing midnight, rerun with a stable seven-day window")
		}
		refreshes := slices.Clone(durations[1:])
		slices.Sort(refreshes)
		t.Logf("ranking_perf stage=%s live_details=%d first=%v refresh_p50=%v refresh_p95=%v refresh_max=%v sql_per_request=%d", label,
			liveRows(mustRankingBoundary(t, first.HistoryPage.Snapshot)), durations[0], refreshes[2], refreshes[4], refreshes[4], calls)
		return first, durations
	}
	baseline, cold := measure("before daily catch-up")
	if size == 100000 && slices.Max(cold) >= 10*time.Second {
		t.Errorf("partially covered ranking must stay below 10s: first=%v refresh_max=%v", cold[0], slices.Max(cold[1:]))
	}
	baselineSnapshot := baseline.HistoryPage.Snapshot
	baselineBoundary := mustRankingBoundary(t, baselineSnapshot)
	baselineLive := liveRows(baselineBoundary)
	baselineUnowned := liveUnownedRows(baselineBoundary)
	var covered int64
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_relay_requests r
 JOIN codex_relay_request_nodes n ON n.request_id=r.id
 WHERE n.node_id=? AND r.started_at<?`, s.nodeID, start.AddDate(0, 0, 1)).Scan(&covered); err != nil {
		t.Fatal(err)
	}
	if covered == 0 || baselineLive != int64(size)+dailyWrites-covered || baselineUnowned != int64(size/4*2+max(0, size%4-2)) {
		t.Fatalf("unexpected mixed baseline: details=%d unowned=%d expected_covered=%d", baselineLive, baselineUnowned, covered)
	}
	// This snapshot must predate the open-day publication boundary,
	// independently of the speed of the six requests above.
	if size == 100000 {
		if wait := time.Until(baselineBoundary.Add(storeTimeout + time.Millisecond)); wait > 0 {
			time.Sleep(wait)
		}
	}
	backfillStart := time.Now()
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Logf("ranking_perf daily catch-up rows=%d elapsed=%v", size, time.Since(backfillStart))
	fresh, durations := measure("after daily catch-up")
	// Manual refreshes above request a new snapshot. Replay the original
	// boundary separately for exact comparisons and pagination.
	result, replay, replaySQL := request(baselineSnapshot, 1)
	if !samePage(fresh, result) || !sameRankings(baseline, result) {
		t.Fatal("fixed snapshot changed after catch-up or fresh ranking differs")
	}
	t.Logf("ranking_perf fixed_snapshot_replay=%v sql_per_request=%d", replay, replaySQL)
	resultBoundary := mustRankingBoundary(t, result.HistoryPage.Snapshot)
	if !resultBoundary.Equal(baselineBoundary) {
		t.Fatalf("before/after measurements used different ranking snapshots: before=%s after=%s", baselineBoundary, resultBoundary)
	}
	currentLive := liveRows(resultBoundary)
	currentUnowned := liveUnownedRows(resultBoundary)
	profileRankingRead := func() {
		t.Helper()
		tx, err := pool.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		models := map[string]struct{}{}
		started := time.Now()
		catalog, err := loadGroupRankingCatalog(t.Context(), tx, models)
		catalogTime := time.Since(started)
		if err != nil {
			t.Fatal(err)
		}
		started = time.Now()
		if _, err := loadFailedDetectionTargets(t.Context(), tx, detectionTarget{}); err != nil {
			t.Fatal(err)
		}
		judgmentTime := time.Since(started)
		started = time.Now()
		if err := rankingModels(t.Context(), tx, models, ""); err != nil {
			t.Fatal(err)
		}
		modelsTime := time.Since(started)
		to := mustRankingBoundary(t, result.HistoryPage.Snapshot)
		started = time.Now()
		q := dailyRange{
			today: beijingDay(time.Now()), from: beijingDay(to).AddDate(0, 0, -6), to: to, pricing: true, rankingOnly: true,
		}
		floor, ready, err := dailyDetailFloor(t.Context(), tx, q)
		if err != nil {
			t.Fatal(err)
		}
		if ready {
			q.liveFrom = floor
		}
		started = time.Now()
		hasDetails, err := hasDailyDetails(t.Context(), tx, q)
		probeTime := time.Since(started)
		if err != nil {
			t.Fatal(err)
		}
		closedDays := q
		closedDays.to = closedDays.today
		closedDays.liveFrom = time.Time{}
		floor, ready, err = dailyDetailFloor(t.Context(), tx, closedDays)
		if err != nil {
			t.Fatal(err)
		}
		if ready {
			closedDays.liveFrom = floor
		}
		uncoveredClosedDays, err := hasDailyDetails(t.Context(), tx, closedDays)
		if err != nil || uncoveredClosedDays {
			t.Fatalf("published coverage left historical detail rows: found=%t err=%v", uncoveredClosedDays, err)
		}
		where, whereArgs := q.details(true)
		planRows, err := tx.QueryContext(t.Context(), "EXPLAIN SELECT 1 FROM codex_relay_requests r"+dailyOwnerJoin+where+" LIMIT 1", whereArgs...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for planRows.Next() {
			var id, selectType, table, partition, access, possible, key, keyLen, ref, estimate, filtered, extra sql.NullString
			if err := planRows.Scan(&id, &selectType, &table, &partition, &access, &possible, &key, &keyLen, &ref, &estimate, &filtered, &extra); err != nil {
				planRows.Close()
				t.Fatal(err)
			}
			plan = append(plan, fmt.Sprintf("%s:%s:%s:%s:%s:%s", table.String, access.String, possible.String, key.String, estimate.String, extra.String))
		}
		if err := planRows.Err(); err != nil {
			planRows.Close()
			t.Fatal(err)
		}
		planRows.Close()
		started = time.Now()
		if _, err := readDailyStats(t.Context(), tx, q); err != nil {
			t.Fatal(err)
		}
		dailyTime := time.Since(started)
		started = time.Now()
		if _, err := readPublished(t.Context(), tx, q); err != nil {
			t.Fatal(err)
		}
		summaryTime := time.Since(started)
		q.pricing = false
		started = time.Now()
		parts, err := aggregateDaily(t.Context(), tx, q, true)
		if err != nil {
			t.Fatal(err)
		}
		factsTime := time.Since(started)
		costs := map[dailyKey]*rankingPricing{}
		for i := range parts {
			p := &parts[i]
			if p.Group != 0 && p.Currency == "USD" && p.Stats.Success > 0 {
				costs[p.dailyKey] = &p.Stats.Pricing
			}
		}
		where, args := q.details(true)
		joins := historyJoins + dailyOwnerJoin + " LEFT JOIN codex_cache_estimates cache ON cache.request_id=r.id LEFT JOIN codex_relay_request_costs fees ON fees.request_id=r.id" + codexCacheUsageJoin
		started = time.Now()
		if err := readPricing(t.Context(), tx, joins, where, args, true, func(k dailyKey) *rankingPricing { return costs[k] }); err != nil {
			t.Fatal(err)
		}
		pricingTime := time.Since(started)
		t.Logf("ranking_perf profile groups=%d models=%d catalog=%v judgments=%v model_lookup=%v daily_total=%v daily_detail_probe=%v daily_snapshot_has_live_details=%t daily_historical_details_uncovered=%t daily_live_from=%s daily_to=%s daily_probe_plan=%q daily_summary=%v daily_live_facts=%v daily_live_pricing=%v",
			len(catalog), len(models), catalogTime, judgmentTime, modelsTime, dailyTime, probeTime, hasDetails, uncoveredClosedDays, q.liveFrom, q.to, plan, summaryTime, factsTime, pricingTime)
	}
	profileRankingRead()
	if baseline.HistoryPage.Total != result.HistoryPage.Total {
		t.Fatalf("published day summaries changed group count: before=%d after=%d", baseline.HistoryPage.Total, result.HistoryPage.Total)
	}
	t.Logf("ranking_perf fixed_snapshot_live_details_before=%d_after=%d unowned_before=%d_after=%d",
		baselineLive, currentLive, baselineUnowned, currentUnowned)
	if currentUnowned != 0 || currentLive > int64(dailyWrites) {
		t.Fatalf("historical owner/day coverage or today's detail fallback is wrong: live_before=%d live_after=%d unowned_before=%d unowned_after=%d today_rows=%d total_rows=%d",
			baselineLive, currentLive, baselineUnowned, currentUnowned, dailyWrites, size)
	}
	if slices.Max(durations) >= 350*time.Millisecond || replay >= 350*time.Millisecond {
		t.Fatalf("ranking must stay below 350ms: first=%v refresh_max=%v replay=%v", durations[0], slices.Max(durations[1:]), replay)
	}
	if size == 100000 {
		if live := liveRows(mustRankingBoundary(t, fresh.HistoryPage.Snapshot)); live != 0 || currentLive != dailyWrites {
			t.Fatalf("unexpected open-day coverage: fresh=%d replay=%d", live, currentLive)
		}
	}
	to := mustRankingBoundary(t, result.HistoryPage.Snapshot)
	filter := rankingFilter{codexChannelFilter: codexChannelFilter{
		from: beijingDay(to).AddDate(0, 0, -6), to: to, excludeFailed: true, inferStationFromGroup: true,
		page: &HistoryPage{Page: 1, PageSize: 100},
	}}
	direct, err := queryRankings(t.Context(), pool, filter, false)
	if err != nil {
		t.Fatal(err)
	}
	summarized, err := queryRankings(t.Context(), pool, filter, true)
	if err != nil || len(direct.Groups) != 60 || direct.HistoryPage.Snapshot != result.HistoryPage.Snapshot || !sameRankings(direct, summarized) {
		t.Fatalf("full fixed-snapshot ranking differs from detail calculation: direct_groups=%d summary_groups=%d err=%v",
			len(direct.Groups), len(summarized.Groups), err)
	}
	var ranked int64
	for i, want := range direct.Groups {
		if want.GroupID == first+11 {
			t.Fatal("failed group was not filtered out")
		}
		ranked += want.Total
		if i%10 == 0 {
			page, _, _ := request(result.HistoryPage.Snapshot, i/10+1)
			if page.HistoryPage.Total != int64(len(direct.Groups)) || len(page.Groups) != min(10, len(direct.Groups)-i) {
				t.Fatalf("incomplete ranking page at offset %d", i)
			}
			// Compare the HTTP representation, excluding private catalog fields.
			expected, err := json.Marshal(direct.Groups[i : i+len(page.Groups)])
			if err != nil {
				t.Fatal(err)
			}
			actual, err := json.Marshal(page.Groups)
			if err != nil || string(expected) != string(actual) {
				t.Fatalf("ranking page differs from detail calculation at offset %d", i)
			}
		}
	}
	if ranked != int64(size)+dailyWrites-1 {
		t.Fatalf("expected all history and today's passing requests, got %d", ranked)
	}
	verifyDrilldown := func(row groupRanking) {
		t.Helper()
		q := url.Values{
			"summary": {"1"}, "page_size": {"200"}, "node": {"all"}, "exclude_failed": {"true"},
			"snapshot": {row.Snapshot}, "from": {result.From}, "to": {row.To},
			"station_id": {strconv.FormatInt(row.StationID, 10)}, "group_id": {strconv.FormatInt(row.GroupID, 10)},
		}
		ids := make(map[string]struct{}, row.Total)
		maxPages := int((row.Total+199)/200) + 1
		for page := 0; page < maxPages; page++ {
			var details channelSummaryPage
			req := httptest.NewRequest(http.MethodGet, "/api/group-rankings/requests?"+q.Encode(), nil)
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: token})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &details) != nil || details.Snapshot == "" {
				t.Fatalf("group %d drilldown page %d failed (status=%d)", row.GroupID, page+1, w.Code)
			}
			for _, item := range details.Requests {
				if _, ok := ids[item.ID]; ok {
					t.Fatalf("duplicate request across drilldown pages: %s", item.ID)
				}
				ids[item.ID] = struct{}{}
			}
			if !details.HasMore {
				if int64(len(ids)) != row.Total {
					t.Fatalf("group %d drilldown=%d ranked=%d", row.GroupID, len(ids), row.Total)
				}
				return
			}
			if len(details.Requests) == 0 {
				t.Fatal("empty drilldown page claims more requests")
			}
			last := details.Requests[len(details.Requests)-1]
			q.Set("before_time", last.StartedAt)
			q.Set("before_id", last.ID)
		}
		t.Fatalf("group %d drilldown exceeded %d pages", row.GroupID, maxPages)
	}
	verifyDrilldown(result.Groups[0])
	allResult, err := queryGroupRankings(t.Context(), pool, start, "", false, true)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, g := range allResult.Groups {
		n += g.EstimatedCount
	}
	if n != int64(size) || len(allResult.Groups) != 61 {
		t.Fatalf("count=%d groups=%d", n, len(allResult.Groups))
	}
	if size <= 20000 {
		for _, period := range []struct {
			since  time.Time
			model  string
			passed bool
		}{{start, "", false}, {start.AddDate(0, 0, -23), "", false}, {time.Time{}, "", false}, {time.Time{}, "gpt-5", true}} {
			compareRanking(t, pool, period.since, period.model, period.passed)
		}
		routes, err := queryGroupRankings(t.Context(), pool, time.Time{}, "gpt-5", true, true)
		if err != nil || len(routes.Groups) != 11 {
			t.Fatalf("routes %d, %v", len(routes.Groups), err)
		}
	}
}
