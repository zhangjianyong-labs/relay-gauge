package relaygauge

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

func dailyClient(t *testing.T, s *store) func(string, string, int) string {
	t.Helper()
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	return func(action, body string, want int) string {
		t.Helper()
		path := "/api/daily-stats" + action
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if body != "" {
			req = newWebJSON(path, body)
		}
		res := callWeb(h, req, cookie)
		if res.Code != want {
			t.Fatalf("%s status %d want %d", action, res.Code, want)
		}
		var page struct{ Time string }
		if want == 200 {
			if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
		}
		return page.Time
	}
}

func TestGroupRankingsDailyOpenWakeThreshold(t *testing.T) {
	var d dailyRuntime
	today := beijingDay(time.Now())
	for range dailyOpenRefreshRows - 1 {
		if d.noteOpenTerminal(today) {
			t.Fatal("woke the ranking worker before a full batch")
		}
	}
	if !d.noteOpenTerminal(today) {
		t.Fatal("did not wake the ranking worker at the batch threshold")
	}
	if d.noteOpenTerminal(today) {
		t.Fatal("woke again before the next batch")
	}
	if d.noteOpenTerminal(today.Add(-24 * time.Hour)) {
		t.Fatal("historical completions should use durable invalidation instead")
	}
}

func TestGroupRankingsDailyCatchupAfterDiscoveryMySQL(t *testing.T) {
	s, _, db := testNodePair(t)
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	var scanned bool
	if err := db.QueryRow("SELECT scanned_before=? FROM codex_daily_scan_boundary WHERE id=1", beijingDay(time.Now())).Scan(&scanned); err != nil || !scanned {
		t.Fatalf("historical discovery did not complete: scanned=%t err=%v", scanned, err)
	}
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	if err := s.recordCodexRequest(responses.RequestRecord{
		ID: "after-discovery", StartedAt: day, FinishedAt: day.Add(time.Second), Status: "success", Model: "gpt-5",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	var valid bool
	if err := db.QueryRow(`SELECT complete AND revision=published_revision AND requests=1
 FROM codex_daily_state JOIN codex_daily_stats USING(node_id,start_day)
 WHERE node_id=? AND start_day=?`, s.nodeID, dayName(day)).Scan(&valid); err != nil || !valid {
		t.Fatalf("post-discovery historical invalidation was not rebuilt: valid=%t err=%v", valid, err)
	}
}

func TestGroupRankingsDailyClosedPrefixMySQL(t *testing.T) {
	s, peer, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, s, "closed-prefix", "gpt-5")
	day := beijingDay(time.Now()).Add(-24 * time.Hour)
	insert := func(id, owner string, at time.Time) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,node_id,group_id,group_name,model,protocol,started_at,finished_at,status)
 VALUES(?,?,?,'fixture','gpt-5','responses',?,?,'success')`, id, owner, group, at, at.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	insert("prefix", s.nodeID, day)
	if err := s.computeDailyNodeDay(t.Context(), s.nodeID, day, true, day.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	// Simulate a completed discovery followed by short requests before
	// midnight. Neither a tail write nor a new owner wakes the worker yet.
	if _, err := db.Exec("INSERT INTO codex_daily_scan_boundary(id,scanned_before) VALUES(1,?)", day); err != nil {
		t.Fatal(err)
	}
	insert("tail", s.nodeID, day.Add(2*time.Hour))
	insert("other", peer.nodeID, day.Add(3*time.Hour))
	filter := rankingFilter{codexChannelFilter: codexChannelFilter{
		from: day, to: time.Now().UTC(), inferStationFromGroup: true, page: &HistoryPage{Page: 1, PageSize: 10},
	}}
	want, err := queryRankings(t.Context(), db, filter, false)
	if err != nil || len(want.Groups) != 1 || want.Groups[0].Total != 3 {
		t.Fatal("unexpected detail fixture", err)
	}
	check := func(stage string) {
		t.Helper()
		got, err := queryRankings(t.Context(), db, filter, true)
		if err != nil || !sameRankings(want, got) {
			t.Errorf("%s: incomplete ranking after midnight, err=%v", stage, err)
		}
	}
	check("before catch-up")
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	check("after catch-up")
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Errorf("closed day was not rebuilt: %v", err)
	}
	if _, err := db.Exec("DELETE FROM codex_daily_state WHERE node_id=?", peer.nodeID); err != nil {
		t.Fatal(err)
	}
	check("missing peer state")

	// An incomplete offline restore can also lose every part for the peer.
	// Full invalidation must force discovery even before the old boundary.
	if _, err := db.Exec("DELETE FROM codex_daily_stats WHERE node_id=?", peer.nodeID); err != nil {
		t.Fatal(err)
	}
	const rollback = "../../deploy/ranking-rollback.sql"
	if err := applyRollbackScript(t, db, rollback); err != nil {
		t.Fatal(err)
	}
	check("offline invalidation")
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatalf("peer day not rediscovered after restore: %v", err)
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec("DROP TABLE codex_daily_scan_boundary"); err != nil {
		t.Fatal(err)
	}
	if err := applyRollbackScript(t, db, rollback); err != nil {
		t.Fatalf("legacy rollback without boundary table: %v", err)
	}
}

func TestGroupRankingsDailyPendingPeerMySQL(t *testing.T) {
	s, peer, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, s, "pending-peer", "gpt-5")
	day := beijingDay(time.Now()).Add(-24 * time.Hour)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,node_id,group_id,group_name,model,protocol,started_at,status)
 VALUES('delayed',?,?,'fixture','gpt-5','responses',?,'active')`, peer.nodeID, group, day.Add(24*time.Hour-time.Second)); err != nil {
		t.Fatal(err)
	}
	// A short completion started before midnight and has already decided
	// to skip invalidation. A different node now scans while COMMIT is pending.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE codex_relay_requests SET status='success',finished_at=started_at WHERE id='delayed'"); err != nil {
		t.Fatal(err)
	}
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	filter := rankingFilter{codexChannelFilter: codexChannelFilter{from: day, to: time.Now().UTC(), page: &HistoryPage{Page: 1, PageSize: 10}}}
	got, err := queryRankings(t.Context(), db, filter, true)
	if err != nil || len(got.Groups) != 1 || got.Groups[0].Total != 1 {
		t.Error("lost delayed peer completion", err)
	}
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

func TestGroupRankingsDailyUnreadableSummaryMySQL(t *testing.T) {
	s, _, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, s, "bad-summary", "gpt-5")
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	if err := s.recordCodexRequest(responses.RequestRecord{ID: "bad-summary", GroupID: group, Model: "gpt-5", Protocol: "responses", StartedAt: day, FinishedAt: day.Add(time.Second), Status: "success"}); err != nil {
		t.Fatal(err)
	}
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE codex_daily_stats SET data='{}',data_crc=CRC32('{}') WHERE requests>0"); err != nil {
		t.Fatal(err)
	}
	filter := rankingFilter{codexChannelFilter: codexChannelFilter{from: day, to: time.Now().UTC(), page: &HistoryPage{Page: 1, PageSize: 10}}}
	config := preflightTestTarget(t, db)
	config.meter = new(dbtraffic.Meter)
	pool, err := config.openPool(true, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	got, err := queryRankings(t.Context(), pool, filter, true)
	if err != nil || len(got.Groups) != 1 || got.Groups[0].Total != 1 {
		t.Fatal("unreadable summary lost the historical detail", err)
	}
	for _, row := range config.meter.Drain().Rows {
		if row.Business == string(dbtraffic.SummaryFallback) && row.SQL > 0 {
			return
		}
	}
	t.Fatal("full detail fallback was not metered")
}

func TestGroupRankingsDailyScheduleMySQL(t *testing.T) {
	a, b, _ := testNodePair(t)
	first, second := dailyClient(t, a), dailyClient(t, b)
	if got := first("", "", 200); got != "00:30" {
		t.Fatalf("default %q", got)
	}
	first("/schedule", `{"time":"24:00"}`, 400)
	first("/schedule", `{"time":"3:05"}`, 400)
	first("/schedule", `{"time":"04:15"}`, 200)
	configClient(t, a)(syncURL, "{}", 200)
	if first("", "", 200) != "04:15" || second("", "", 200) != "00:30" {
		t.Fatal("schedule not persisted per node")
	}
}

func TestGroupRankingsDailyInvalidationMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	now := time.Now().UTC()
	start := now.Add(-48 * time.Hour)
	day := start.Add(8 * time.Hour).Format(time.DateOnly)
	for _, s := range []*store{a, b} {
		if _, err := db.Exec("INSERT INTO codex_daily_state(node_id,start_day,complete) VALUES(?,?,1)", s.nodeID, day); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []responses.RequestRecord{
		{ID: "late", StartedAt: start, FinishedAt: now, Status: "success", Protocol: "responses"},
		{ID: "today", StartedAt: now, FinishedAt: now, Status: "success", Protocol: "responses"},
	} {
		for range 2 {
			if err := a.recordCodexRequest(r); err != nil {
				t.Fatal(err)
			}
		}
	}
	var count, invalid int
	if err := db.QueryRow(`SELECT COUNT(*),SUM(node_id=? AND start_day=? AND revision=published_revision+1 AND NOT complete) FROM codex_daily_state`, a.nodeID, day).Scan(&count, &invalid); err != nil || count != 2 || invalid != 1 {
		t.Fatalf("expected one historical invalidation, rows=%d invalid=%d err=%v", count, invalid, err)
	}
}

func TestGroupRankingsDailyRebuildMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	day := time.Now().UTC().Add(8*time.Hour).AddDate(0, 0, -2)
	date := day.Format(time.DateOnly)
	from := day.AddDate(0, 0, -1).Format(time.DateOnly)
	at := day.Truncate(24 * time.Hour).Add(-8 * time.Hour)
	for _, s := range []*store{a, b} {
		if err := s.recordCodexRequest(responses.RequestRecord{ID: s.nodeID, GroupID: 1, Model: "gpt-5", Protocol: "responses", StartedAt: at, FinishedAt: at.Add(time.Second), Status: "success"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,group_id,group_name,model,started_at,status) VALUES
 ('legacy',1,'g','gpt-5',?,'error'),('orphan',1,'g','gpt-5',?,'success')`, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES('legacy',?)", a.nodeID); err != nil {
		t.Fatal(err)
	}
	run := dailyClient(t, a)
	run("/rebuild", `{"from":"2022-02-29","to":"2022-03-01"}`, 400)
	run("/rebuild", `{"from":"2099-01-01","to":"2099-01-01"}`, 400)
	for range 2 {
		run("/rebuild", `{"from":"`+from+`","to":"`+date+`"}`, 200)
		var complete, requests int
		if err := db.QueryRow(`SELECT COUNT(*) FROM codex_daily_state WHERE complete AND published_revision=revision AND node_id=?`, a.nodeID).Scan(&complete); err != nil || complete != 2 {
			t.Fatalf("expected empty day and request day: %d %v", complete, err)
		}
		if err := db.QueryRow(`SELECT SUM(requests) FROM codex_daily_stats WHERE node_id=? AND start_day=?`, a.nodeID, date).Scan(&requests); err != nil || requests != 2 {
			t.Fatalf("node A inline and legacy, got %d %v", requests, err)
		}
		var other int
		if err := db.QueryRow(`SELECT COUNT(*) FROM codex_daily_stats WHERE node_id<>?`, a.nodeID).Scan(&other); err != nil || other != 0 {
			t.Fatal("published another node's data", err)
		}
	}
}

func TestGroupRankingsDailyMixedMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "daily", "gpt-5")
	day := beijingDay(time.Now()).Add(-24 * time.Hour)
	date := dayName(day)
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"first", "second", "unknown", "today"} {
		at := day
		if i == 3 {
			at = day.Add(24 * time.Hour)
		}
		run("INSERT INTO codex_relay_requests(id,group_id,model,group_name,started_at,status) VALUES(?,?,'gpt-5','daily',?,'success')", id, group, at)
		if i != 2 {
			run("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES(?,?)", id, []string{a.nodeID, b.nodeID, "", a.nodeID}[i])
		}
		run("INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,cached_tokens) VALUES (?,'responses','test',1000,100,?)", id, i*100)
		run("INSERT INTO codex_relay_request_costs(request_id,currency,input_price_per_million,output_price_per_million,standard_amount) VALUES (?,'USD',5,30,?)", id, []string{"0.008", "0.008", "9", "0.008"}[i])
		run("INSERT INTO codex_cache_estimates(request_id,basis,calculated_at) VALUES (?,JSON_OBJECT('version',2,'cached_price','0.5'),UTC_TIMESTAMP(6))", id)
	}
	run("INSERT INTO codex_relay_requests(id,group_name,model,started_at,status) VALUES('no-group','','gpt-5',?,'success')", day)
	run("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES ('no-group',?)", a.nodeID)
	run("INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,cached_tokens) VALUES ('no-group','responses','test',1000,100,0)")
	run("INSERT INTO codex_relay_request_costs(request_id,currency,input_price_per_million,output_price_per_million,standard_amount) VALUES ('no-group','USD',5,30,'0.008')")
	get := historyReader(t, a)
	check := func() {
		t.Helper()
		for _, n := range []string{"current", "all"} {
			var page groupRankings
			get("/api/group-rankings?period=all&page_size=10&node="+n, true, 200, &page)
			want, priced := int64(4), int64(3)
			if n == "current" {
				want, priced = 2, 2
			}
			if len(page.Groups) != 1 {
				t.Fatal("expected one group")
			}
			row := page.Groups[0]
			if row.Total != want || row.EstimatedCount != priced {
				t.Fatalf("wrong population %s: total=%d priced=%d", n, row.Total, row.EstimatedCount)
			}
			hits := 400.
			if n == "current" {
				hits = 300
			}
			rate := hits / (1000 * float64(priced))
			if row.Multiplier == nil || math.Abs(*row.Multiplier-(8-4.5*rate)/4.4) > 1e-10 {
				t.Fatal("expected volume weighted effective multiplier")
			}
			q := url.Values{"summary": {"1"}, "page_size": {"10"}, "node": {n}, "snapshot": {row.Snapshot}, "to": {row.To}, "station_id": {strconv.FormatInt(row.StationID, 10)}, "group_id": {strconv.FormatInt(group, 10)}}
			var details channelSummaryPage
			get("/api/group-rankings/requests?"+q.Encode(), true, 200, &details)
			if int64(len(details.Requests)) != want {
				t.Fatal("wrong node in drill-down")
			}
		}
		if err := compareRankingWindows(t.Context(), db, false); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if err := a.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	check()
	var unownedRequests, peerRequests int
	if err := db.QueryRow("SELECT COALESCE(SUM(requests),0) FROM codex_daily_stats WHERE node_id='' AND start_day=?", date).Scan(&unownedRequests); err != nil || unownedRequests != 1 {
		t.Fatalf("unowned historical request was not summarized: requests=%d err=%v", unownedRequests, err)
	}
	if err := db.QueryRow("SELECT COALESCE(SUM(requests),0) FROM codex_daily_stats WHERE node_id=? AND start_day=?", b.nodeID, date).Scan(&peerRequests); err != nil || peerRequests != 1 {
		t.Fatalf("closed history for another node was not summarized under its original owner: requests=%d err=%v", peerRequests, err)
	}
	var assigned int
	if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_request_nodes WHERE request_id='unknown'").Scan(&assigned); err != nil || assigned != 0 {
		t.Fatalf("unowned historical request was reattributed: associations=%d err=%v", assigned, err)
	}
	for _, s := range []*store{a, b} {
		dailyClient(t, s)("/rebuild", `{"from":"`+date+`","to":"`+date+`"}`, 200)
		check()
		if s == a {
			// A deliberately inconsistent fixture distinguishes the published
			// whole day from a live rescan. A partial day must still read live.
			run("UPDATE codex_relay_requests SET group_id=NULL WHERE id='first'")
			var page groupRankings
			get("/api/group-rankings?period=all&page_size=10&node=all", true, 200, &page)
			if len(page.Groups) != 1 || page.Groups[0].Total != 4 {
				t.Fatal("complete node-day not served from published parts")
			}
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			parts, err := readDailyStats(t.Context(), tx, dailyRange{node: a.nodeID, from: day, to: day.Add(time.Hour)})
			tx.Rollback()
			if err != nil || len(parts) != 1 || parts[0].Group != 0 || parts[0].Stats.Total != 2 {
				t.Fatal("partial day used published parts", err)
			}
			run("UPDATE codex_relay_requests SET group_id=? WHERE id='first'", group)
		}
	}
	run("UPDATE codex_daily_state SET revision=revision+1 WHERE node_id=?", b.nodeID)
	run("UPDATE codex_daily_stats SET data='invalid' WHERE node_id=?", b.nodeID)
	check()
	if err := b.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	check()
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec("CREATE TRIGGER fail_parts BEFORE INSERT ON codex_daily_stats FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='publication failed'"); err != nil {
		t.Fatal(err)
	}
	if err := b.rebuildDay(t.Context(), day, true); err == nil {
		t.Fatal("publication unexpectedly succeeded")
	}
	var complete bool
	if err := db.QueryRow("SELECT complete FROM codex_daily_state WHERE node_id=? AND start_day=?", b.nodeID, date).Scan(&complete); err != nil || complete {
		t.Fatal("partial publication visible", err)
	}
	check()
	if _, err := admin.Exec("DROP TRIGGER fail_parts"); err != nil {
		t.Fatal(err)
	}
	if err := b.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestGroupRankingsDailyUnownedCatchupConcurrentMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	for i := range 32 {
		id := fmt.Sprintf("orphan-%02d", i)
		if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,group_name,model,started_at,finished_at,status)
 VALUES(?, 'legacy', 'gpt-5', ?, ?, 'success')`, id, day.Add(time.Duration(i)*time.Second), day.Add(time.Duration(i+1)*time.Second)); err != nil {
			t.Fatal(err)
		}
		if i%2 == 1 {
			if _, err := db.Exec("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES(?,?)", id, "node-b"); err != nil {
				t.Fatal(err)
			}
		}
	}
	runTogether := func() {
		t.Helper()
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, node := range []*store{a, b} {
			wg.Go(func() { errs <- node.catchUpDays(t.Context()) })
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	runTogether()
	var count, requests, nodeBRequests int
	if err := db.QueryRow(`SELECT COUNT(*),SUM(node_id='') FROM codex_daily_state WHERE start_day=? AND complete AND published_revision=revision`, dayName(day)).Scan(&count, &requests); err != nil || count != 2 || requests != 1 {
		t.Fatalf("concurrent nodes did not publish both shared owner/day summaries: states=%d unowned=%d err=%v", count, requests, err)
	}
	if err := db.QueryRow(`SELECT (SELECT COALESCE(SUM(requests),0) FROM codex_daily_stats WHERE node_id='' AND start_day=?),
 (SELECT COALESCE(SUM(requests),0) FROM codex_daily_stats WHERE node_id='node-b' AND start_day=?)`, dayName(day), dayName(day)).Scan(&requests, &nodeBRequests); err != nil || requests != 16 || nodeBRequests != 16 {
		t.Fatalf("concurrent catch-up lost or changed original ownership: unowned=%d node_b=%d err=%v", requests, nodeBRequests, err)
	}
	runTogether()
	var valid bool
	if err := db.QueryRow(`SELECT COUNT(*)=2 AND MIN(revision)=0 AND MAX(revision)=0 AND MIN(published_revision)=0 AND MAX(published_revision)=0 AND MIN(complete) AND MAX(complete)
 FROM codex_daily_state WHERE start_day=?`, dayName(day)).Scan(&valid); err != nil || !valid {
		t.Fatalf("repeat catch-up republished an intact owner/day: valid=%t err=%v", valid, err)
	}
}

func TestGroupRankingsDailyUnownedPriceInvalidationMySQL(t *testing.T) {
	s, _, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, s, "unowned-invalidation", "gpt-5")
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,group_id,group_name,model,started_at,finished_at,status)
 VALUES('orphan-priced',?,'legacy','gpt-5',?,?,'success')`, group, day, day.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_details(request_id,protocol,node,first_byte_at,input_tokens,output_tokens,cached_tokens)
 VALUES('orphan-priced','responses','test',?,1000,100,0)`, day.Add(time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_request_costs(request_id,currency,input_price_per_million,output_price_per_million,standard_amount)
 VALUES('orphan-priced','USD',5,30,'0.008')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_cache_estimates(request_id,basis,calculated_at)
 VALUES('orphan-priced',JSON_OBJECT('version',2,'cached_price','0.4'),UTC_TIMESTAMP(6))`); err != nil {
		t.Fatal(err)
	}
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	filter := rankingFilter{codexChannelFilter: codexChannelFilter{
		from: day, to: day.Add(24 * time.Hour), inferStationFromGroup: true,
	}}
	readBoth := func() (groupRankings, groupRankings) {
		t.Helper()
		direct, err := queryRankings(t.Context(), db, filter, false)
		if err != nil {
			t.Fatal(err)
		}
		summarized, err := queryRankings(t.Context(), db, filter, true)
		if err != nil || !sameRankings(direct, summarized) {
			t.Fatalf("live and daily results differ: err=%v", err)
		}
		return direct, summarized
	}
	before, _ := readBoth()
	if len(before.Groups) != 1 || before.Groups[0].EstimatedCount != 1 {
		t.Fatalf("fixture did not produce a priced unowned ranking sample: %+v", before.Groups)
	}
	current := filter
	current.node, current.currentNode = s.nodeID, true
	currentDirect, err := queryRankings(t.Context(), db, current, false)
	if err != nil {
		t.Fatal(err)
	}
	currentSummary, err := queryRankings(t.Context(), db, current, true)
	if err != nil || !sameRankings(currentDirect, currentSummary) || len(currentDirect.Groups) != 1 || currentDirect.Groups[0].Total != 0 {
		t.Fatalf("empty-owner history leaked into a node-scoped ranking: err=%v groups=%+v", err, currentDirect.Groups)
	}
	if _, err := db.Exec("UPDATE codex_relay_request_costs SET standard_amount='0.016' WHERE request_id='orphan-priced'"); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.invalidatePriceDays(t.Context(), tx, []priceDay{{nodeID: "", day: dayName(day)}}); err != nil {
		tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	afterInvalidation, _ := readBoth()
	if sameRankings(before, afterInvalidation) {
		t.Fatal("invalidated empty-owner daily statistics did not expose the changed historical price")
	}
	var revision, published int
	var complete bool
	if err := db.QueryRow("SELECT revision,published_revision,complete FROM codex_daily_state WHERE node_id='' AND start_day=?", dayName(day)).Scan(&revision, &published, &complete); err != nil || complete || revision != published+1 {
		t.Fatalf("empty-owner daily state was not invalidated: revision=%d published=%d complete=%t err=%v", revision, published, complete, err)
	}
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	afterRebuild, _ := readBoth()
	if !sameRankings(afterInvalidation, afterRebuild) {
		t.Fatal("rebuilt empty-owner summary changed the refreshed ranking")
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal("unowned historical summary coverage failed", err)
	}
}

func TestGroupRankingsDailyOpenOwnerCoverageMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "open-owner-coverage", "gpt-5")
	day := beijingDay(time.Now())
	// Anchor all three owners inside today's published prefix, even in the first hour.
	// The open-day cursor trails wall time by storeTimeout.
	if delay := time.Until(day.Add(storeTimeout + 4*time.Second)); delay > 0 {
		time.Sleep(delay)
	}
	for _, item := range []struct {
		s    *store
		id   string
		when time.Time
	}{{a, "open-owner-a", day}, {b, "open-owner-b", day.Add(time.Second)}} {
		if err := item.s.recordCodexRequest(responses.RequestRecord{
			ID: item.id, GroupID: group, Model: "gpt-5", Protocol: "responses",
			StartedAt: item.when.UTC(), FinishedAt: item.when.Add(time.Second).UTC(), Status: "success",
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,group_id,group_name,model,started_at,finished_at,status)
 VALUES('open-owner-unowned',?,'fixture','gpt-5',?,?, 'success')`, group, day.Add(2*time.Second), day.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := a.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	var coveredOwners int
	if err := db.QueryRow(`SELECT COUNT(*) FROM codex_daily_coverage c JOIN codex_daily_state s USING(node_id,start_day)
 WHERE c.start_day=? AND c.revision=s.published_revision AND s.complete`, dayName(day)).Scan(&coveredOwners); err != nil || coveredOwners != 3 {
		t.Fatalf("open owner/day summaries were not published for all original owners: got=%d err=%v", coveredOwners, err)
	}
	compare := func(stage string) groupRankings {
		t.Helper()
		filter := rankingFilter{codexChannelFilter: codexChannelFilter{from: day, to: time.Now().UTC(), inferStationFromGroup: true}}
		direct, err := queryRankings(t.Context(), db, filter, false)
		if err != nil {
			t.Fatal(err)
		}
		summarized, err := queryRankings(t.Context(), db, filter, true)
		if err != nil || !sameRankings(direct, summarized) {
			t.Fatalf("%s open-day summary differs from live detail calculation: err=%v direct=%+v summarized=%+v", stage, err, direct.Groups, summarized.Groups)
		}
		return summarized
	}
	compare("initial")
	if err := a.recordCodexRequest(responses.RequestRecord{
		ID: "open-owner-after-cursor", GroupID: group, Model: "gpt-5", Protocol: "responses",
		StartedAt: time.Now().UTC(), FinishedAt: time.Now().UTC(), Status: "success",
	}); err != nil {
		t.Fatal(err)
	}
	compare("after cursor")

	var coveredBefore time.Time
	if err := db.QueryRow("SELECT covered_before FROM codex_daily_coverage WHERE node_id=? AND start_day=?", a.nodeID, dayName(day)).Scan(&coveredBefore); err != nil {
		t.Fatal(err)
	}
	lateStart := coveredBefore.Add(-time.Second)
	if err := a.acceptCodexRequest(responses.RequestRecord{ID: "open-owner-late-finish", StartedAt: lateStart.UTC(), Protocol: "responses"}); err != nil {
		t.Fatal(err)
	}
	if err := a.recordCodexRequest(responses.RequestRecord{
		ID: "open-owner-late-finish", GroupID: group, Model: "gpt-5", Protocol: "responses",
		StartedAt: lateStart.UTC(), FinishedAt: time.Now().UTC(), Status: "success",
	}); err != nil {
		t.Fatal(err)
	}
	var complete bool
	if err := db.QueryRow("SELECT complete FROM codex_daily_state WHERE node_id=? AND start_day=?", a.nodeID, dayName(day)).Scan(&complete); err != nil || complete {
		t.Fatalf("late completion did not invalidate the partial owner/day summary: complete=%t err=%v", complete, err)
	}
	compare("after late completion invalidation")
	if err := a.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	compare("after repair")
}

func TestGroupRankingsDailyOpenSnapshotFallbackMySQL(t *testing.T) {
	day := beijingDay(time.Now())
	compare := func(t *testing.T, db *sql.DB, group int64, to time.Time, stage string) {
		t.Helper()
		if dayName(to) != dayName(day) {
			t.Skip("test window crossed Beijing midnight")
		}
		filter := rankingFilter{codexChannelFilter: codexChannelFilter{
			from: day, to: to, inferStationFromGroup: true,
		}}
		direct, err := queryRankings(t.Context(), db, filter, false)
		if err != nil {
			t.Fatal(err)
		}
		summarized, err := queryRankings(t.Context(), db, filter, true)
		if err != nil || !sameRankings(direct, summarized) {
			t.Fatalf("%s daily snapshot differs from live detail calculation for group %d: err=%v direct=%+v summarized=%+v", stage, group, err, direct.Groups, summarized.Groups)
		}
	}

	t.Run("snapshot before coverage cursor", func(t *testing.T) {
		a, _, db := testNodePair(t)
		group := saveCodexFixtureGroup(t, a, "open-snapshot-cursor", "gpt-5")
		requestAt := time.Now().UTC().Add(-2 * time.Minute)
		if dayName(requestAt) != dayName(day) {
			t.Skip("test window crossed Beijing midnight")
		}
		if err := a.recordCodexRequest(responses.RequestRecord{
			ID: "open-snapshot-cursor", GroupID: group, Model: "gpt-5", Protocol: "responses",
			StartedAt: requestAt, FinishedAt: requestAt.Add(time.Second), Status: "success",
		}); err != nil {
			t.Fatal(err)
		}
		if err := a.catchUpDays(t.Context()); err != nil {
			t.Fatal(err)
		}
		var cursor time.Time
		if err := db.QueryRow("SELECT covered_before FROM codex_daily_coverage WHERE node_id=? AND start_day=?", a.nodeID, dayName(day)).Scan(&cursor); err != nil {
			t.Fatal(err)
		}
		if !cursor.After(requestAt) {
			t.Fatalf("coverage cursor %s did not advance beyond request %s", cursor, requestAt)
		}
		snapshot := requestAt.Add(cursor.Sub(requestAt) / 2)
		compare(t, db, group, snapshot, "snapshot before coverage cursor")
	})

	t.Run("owner missing from completed discovery", func(t *testing.T) {
		a, _, db := testNodePair(t)
		group := saveCodexFixtureGroup(t, a, "open-snapshot-new-owner", "gpt-5")
		now := time.Now().UTC()
		requestAt := now.Add(-5 * time.Minute)
		if dayName(requestAt) != dayName(day) || dayName(now.Add(time.Second)) != dayName(day) {
			t.Skip("test window crossed Beijing midnight")
		}
		if err := a.recordCodexRequest(responses.RequestRecord{
			ID: "open-snapshot-known-owner", GroupID: group, Model: "gpt-5", Protocol: "responses",
			StartedAt: requestAt.Add(2 * time.Minute), FinishedAt: requestAt.Add(2*time.Minute + time.Second), Status: "success",
		}); err != nil {
			t.Fatal(err)
		}
		if err := a.catchUpDays(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,node_id,group_id,group_name,model,protocol,started_at,finished_at,status)
 VALUES('open-snapshot-unseen-owner','new-owner',?,'fixture','gpt-5','responses',?,?,'success')`,
			group, requestAt, requestAt.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		compare(t, db, group, time.Now().UTC().Add(time.Second), "owner missing from completed discovery")
	})
}

func TestGroupRankingsDailyMidnight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var d dailyRuntime
		yesterday := beijingDay(time.Now())
		midnight := yesterday.Add(24 * time.Hour)
		time.Sleep(time.Until(midnight) - time.Second)
		start := time.Now()
		historical, commit := d.register(start)
		if historical {
			t.Fatal("current day should not write a marker")
		}
		time.Sleep(time.Second)
		old, done := d.register(time.Now())
		if old {
			t.Fatal("new day treated as closed")
		}
		defer done()
		calls := 0
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				if err := d.build(t.Context(), "node-a", yesterday, true, func() error { calls++; return nil }); err != nil {
					t.Error(err)
				}
			})
		}
		synctest.Wait()
		if calls != 0 {
			t.Fatal("started reading before previous commit")
		}
		late, release := d.register(start)
		release()
		if !late {
			t.Fatal("late write not marked historical")
		}
		commit()
		wg.Wait()
		if calls != 1 {
			t.Fatalf("expected a single build; got %d", calls)
		}
		if nextDailyRun(midnight, "00:30") != midnight.Add(30*time.Minute) || nextDailyRun(midnight, "00:00") != midnight.Add(24*time.Hour) {
			t.Fatal("wrong Beijing schedule")
		}
	})
}

func TestGroupRankingsDailySkipCompleteMySQL(t *testing.T) {
	s, _, db := testNodePair(t)
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec("CREATE TRIGGER no_repeat BEFORE UPDATE ON codex_daily_state FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='repeated empty day'"); err != nil {
		t.Fatal(err)
	}
	if err := s.catchUpDays(t.Context()); err != nil {
		t.Fatal("empty day was retried", err)
	}
}

func TestGroupRankingsDailyCacheEnrichmentMySQL(t *testing.T) {
	t.Run("published", func(t *testing.T) { dailyCacheEnrichment(t, false) })
	t.Run("publishing", func(t *testing.T) { dailyCacheEnrichment(t, true) })
}

func dailyCacheEnrichment(t *testing.T, during bool) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "seed", "gpt-5")
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	input, zero := int64(1000), int64(0)
	c, err := a.currentConfig()
	if err != nil {
		t.Fatal(err)
	}
	r := responses.RequestRecord{ID: "unenriched", StartedAt: day, FinishedAt: day.Add(time.Second), Status: "success", GroupID: group, Model: "gpt-5", InputTokens: &input, OutputTokens: &zero, CachedTokens: &zero}
	r.CostSnapshot.StationID = 1
	c.captureRequestPrice(&r.CostSnapshot, r.Model, group)
	if err := a.recordCodexRequest(r); err != nil {
		t.Fatal(err)
	}
	check := func(want int64) {
		t.Helper()
		for _, fast := range []bool{false, true} {
			page, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, fast)
			if err != nil || len(page.Groups) != 1 {
				t.Fatal("expected one group", err)
			}
			g := page.Groups[0]
			if g.Total != 1 || g.EstimatedCount != want || want == 1 && (g.Multiplier == nil || math.Abs(*g.Multiplier-25./7) > 1e-10) {
				t.Fatalf("summary=%v total=%d priced=%d want=%d", fast, g.Total, g.EstimatedCount, want)
			}
		}
	}
	if err := a.catchUpDays(t.Context()); err != nil {
		t.Fatal(err)
	}
	check(0)
	rates := seedPrices()
	rate := rates["gpt-5"]
	rate.Cached = "0.125"
	observe := func() {
		t.Helper()
		current, err := b.currentConfig()
		if err != nil {
			t.Fatal(err)
		}
		rates["gpt-5"] = rate
		if err := b.observePrices(current, rates, priceTime(time.Now())); err != nil {
			t.Fatal(err)
		}
	}
	if during {
		if err := duringDailySnapshot(t, db, a, day, observe); err != nil {
			t.Fatal(err)
		}
	} else {
		observe()
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	check(1)
	if err := a.rebuildDay(t.Context(), day, true); err != nil {
		t.Fatal(err)
	}
	check(1)
	rate.Input = "2"
	observe()
	current, err := b.currentConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.changePrice("confirm", "gpt-5", current.prices["gpt-5"].CandidateID); err != nil {
		t.Fatal(err)
	}
	// The old seed history itself had no cache rate.
	check(0)
}

// A completed day can be "today" again if the clock moved back while stopped.
func TestGroupRankingsDailyRestartClockMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	open := func() *store {
		s, err := startTestStoreOnNode(t, db, target, key, "clock")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	now := time.Now().UTC()
	if err := s.computeDay(t.Context(), beijingDay(now), true); err != nil {
		s.close()
		t.Fatal(err)
	}
	s.close()
	s = open()
	defer s.close()
	if err := s.recordCodexRequest(responses.RequestRecord{ID: "after-restart", StartedAt: now, FinishedAt: now, Status: "error"}); err != nil {
		t.Fatal(err)
	}
	var invalid bool
	if err := db.QueryRow("SELECT NOT complete AND revision>published_revision FROM codex_daily_state").Scan(&invalid); err != nil || !invalid {
		t.Fatal("clock rollback reused a completed day", err)
	}
}

func TestGroupRankingsDailyLongModelMySQL(t *testing.T) {
	a, _, db := testNodePair(t)
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	prefix := strings.Repeat("模", 21844)
	for i, model := range []string{strings.Repeat("x", 1025), prefix + "型", prefix + "名"} {
		if err := a.recordCodexRequest(responses.RequestRecord{ID: strconv.Itoa(i), StartedAt: day, FinishedAt: day, GroupID: []int64{0, 1, 1}[i], Model: model, Status: "error"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.rebuildDay(t.Context(), day, true); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	p, err := readDailyStats(t.Context(), tx, dailyRange{node: a.nodeID, model: prefix + "名"})
	if err != nil || len(p) != 1 || p[0].Model != prefix+"名" || p[0].Stats.Failed != 1 {
		t.Fatal("long model not matched exactly", err)
	}
}

func TestGroupRankingsDailyWideTotalsMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "wide", "gpt-5")
	day := beijingDay(time.Now()).Add(-72 * time.Hour)
	for i, n := range []int64{math.MaxInt64, 1, math.MaxInt64, 1} {
		s := []*store{a, a, b, b}[i]
		at := day.AddDate(0, 0, i/2)
		hits := int64(0)
		if i >= 2 {
			hits = n
		}
		r := responses.RequestRecord{ID: strconv.Itoa(i), StartedAt: at, FinishedAt: at.Add(time.Second), GroupID: group, Model: "gpt-5", Status: "success", InputTokens: &n, OutputTokens: &n, CachedTokens: &hits}
		r.CostSnapshot = responses.CostSnapshot{StationID: 1, Currency: "USD", InputPricePerMillion: "1", OutputPricePerMillion: "1", CachedPrice: "0.1"}
		if err := s.recordCodexRequest(r); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []*store{a, b} {
		if err := s.catchUpDays(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, fast := range []bool{true, false} {
		page, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, fast)
		if err != nil || len(page.Groups) != 1 {
			t.Fatal("expected one group", err)
		}
		g := page.Groups[0]
		if g.CacheRate == nil || *g.CacheRate != .5 || g.OutputTPS == nil || *g.OutputTPS != 1<<62 || g.EstimatedCount != 4 || g.RankingCacheRate == nil || *g.RankingCacheRate != .5 {
			t.Fatalf("wrong merged speed or cache rate, summary=%v", fast)
		}
	}
	// MySQL JSON extraction must not round a channel sum beyond uint64.
	if _, err := db.Exec("UPDATE codex_relay_requests SET input_tokens=? WHERE node_id=?", int64(math.MaxInt64), a.nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO codex_relay_requests(id,node_id,group_id,group_name,model,started_at,status,input_tokens,cached_tokens,input_status,cached_status,station_id,protocol,currency) SELECT 'extra',node_id,group_id,group_name,model,started_at,status,3,0,input_status,cached_status,station_id,protocol,currency FROM codex_relay_requests WHERE id='0'"); err != nil {
		t.Fatal(err)
	}
	if err := a.rebuildDay(t.Context(), day, true); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	parts, err := readPublished(t.Context(), tx, dailyRange{today: beijingDay(time.Now()), node: a.nodeID, view: dailyChannel})
	if err != nil || len(parts) != 1 || parts[0].Stats.Input.String() != "18446744073709551617" {
		t.Fatal("wide channel projection lost precision", err)
	}
}

// Varying token counts alone must not cause one pricing result per request.
func TestGroupRankingsDailyPriceCardinalityMySQL(t *testing.T) {
	db := newTestDatabase(t)
	s, meter := meteredRequestStore(t, db)
	group := saveCodexFixtureGroup(t, s, "tier", "gpt-5")
	day := beijingDay(time.Now()).Add(-48 * time.Hour)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,node_id,group_id,group_name,model,started_at,status,input_tokens,output_tokens,cached_tokens,
 currency,standard_amount,input_price_per_million,output_price_per_million,long_context,long_context_threshold,long_context_input_multiplier,long_context_output_multiplier,basis)
 WITH RECURSIVE nums AS (SELECT 1 i UNION ALL SELECT i+1 FROM nums WHERE i<1000)
 SELECT CONCAT('varied-',i),?,?,'g','gpt-5',?,'success',i,i,0,
 'USD',IF(i>499,0,i*IF(i>250,5,3)*0.000001),1,2,TRUE,250,2,1.5,JSON_OBJECT('version',2,'cached_price','0.1','long_cached_price','0.3') FROM nums`, s.nodeID, group, day); err != nil {
		t.Fatal(err)
	}
	// A historical rational amount must follow the exact non-decimal path.
	if _, err := db.Exec("UPDATE codex_relay_requests SET standard_amount='3/1000000' WHERE id='varied-1'"); err != nil {
		t.Fatal(err)
	}
	// A trailing newline must not turn an invalid amount into a valid one.
	if _, err := db.Exec("UPDATE codex_relay_requests SET standard_amount=CONCAT('0.0025',CHAR(10)) WHERE id='varied-500'"); err != nil {
		t.Fatal(err)
	}
	old, err := queryGroupRankings(t.Context(), db, time.Time{}, "", false, false)
	if err != nil || len(old.Groups) != 1 || old.Groups[0].EstimatedCount != 499 {
		t.Fatal("wrong reference", err)
	}
	filter := rankingFilter{codexChannelFilter: codexChannelFilter{from: day, to: time.Now().UTC(), page: &HistoryPage{Page: 1, PageSize: 10}}}
	for _, published := range []bool{false, true} {
		if published {
			if err := s.rebuildDay(t.Context(), day, true); err != nil {
				t.Fatal(err)
			}
		}
		meter.Drain()
		got, err := queryGroupRankings(t.Context(), s.db, time.Time{}, "", false, true)
		if err != nil || !sameRankings(old, got) {
			t.Fatal("tier calculation changed", published, err)
		}
		checkSize := func(paged bool) {
			t.Helper()
			if n := meter.Drain().Total.Received; n > 32000 {
				t.Fatalf("1000 distinct token amounts in two tiers returned %d bytes, published=%v paged=%v", n, published, paged)
			}
		}
		checkSize(false)
		page, err := queryRankings(t.Context(), s.db, filter, true)
		if err != nil || len(page.Groups) != 1 || page.Groups[0].EstimatedCount != 499 {
			t.Fatal("paged tier calculation changed", published, err)
		}
		checkSize(true)
	}
	if err := verifyRankings(t.Context(), db); err != nil {
		t.Fatal(err)
	}
}

func TestGroupRankingsCutoffMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	group := saveCodexFixtureGroup(t, a, "cutoff", "gpt-5")
	now := time.Now().UTC()
	yesterday := now.Add(-24 * time.Hour)
	for _, sample := range []struct {
		id, node string
		at       time.Time
	}{
		{"published", a.nodeID, yesterday},
		{"recent", b.nodeID, now.Add(-time.Hour)},
		{"ahead", b.nodeID, now.Add(time.Hour)},
	} {
		if _, err := db.Exec(`INSERT INTO codex_relay_requests
 (id,node_id,group_id,group_name,model,started_at,status,input_tokens,output_tokens,cached_tokens,
 currency,standard_amount,input_price_per_million,output_price_per_million,long_context,basis)
 VALUES (?,?,?,'cutoff','gpt-5',?,'success',1000,100,0,'USD','0.008',5,30,FALSE,JSON_OBJECT('version',2,'cached_price','0.5'))`,
			sample.id, sample.node, group, sample.at); err != nil {
			t.Fatal(err)
		}
	}
	date := yesterday.Add(8 * time.Hour).Format(time.DateOnly)
	dailyClient(t, a)("/rebuild", `{"from":"`+date+`","to":"`+date+`"}`, 200)
	check := func(t *testing.T) {
		get := historyReader(t, a)
		for _, period := range []string{"7d", "30d", "all"} {
			for _, paging := range []string{"&page=1", ""} {
				var result groupRankings
				get("/api/group-rankings?period="+period+paging, true, 200, &result)
				if len(result.Groups) != 1 {
					t.Fatal("expected one group")
				}
				row := result.Groups[0]
				if row.Total != 2 || row.EstimatedCount != 2 {
					t.Errorf("%s%s: total=%d priced=%d, want two requests before cutoff", period, paging, row.Total, row.EstimatedCount)
				}
			}
		}
	}
	t.Run("daily", check)
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec("RENAME TABLE codex_daily_stats TO offline_stats"); err != nil {
		t.Fatal(err)
	}
	t.Run("fallback", check)
}

// A fixed snapshot lets both readers see requests exactly one microsecond
// either side of Beijing midnight, independent of the server's local clock.
func TestGroupRankingsBeijingCutoffMySQL(t *testing.T) {
	for _, zone := range []string{"+00:00", "+08:00"} {
		t.Run(zone, func(t *testing.T) {
			db := newTestDatabaseInZone(t, zone)
			key := bytes.Repeat([]byte{73}, 32)
			s, err := startTestStoreOnNode(t, db, enrollTestDatabase(t, db, key), key, "clock")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.close)
			group := saveCodexFixtureGroup(t, s, "midnight", "gpt-5")
			// DATETIME(6) stores UTC even when the session is in Beijing.
			if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,node_id,group_id,group_name,model,started_at,status) VALUES
 ('early','clock',?,'g','gpt-5','2024-02-23 15:59:59.999999','success'),
 ('week','clock',?,'g','gpt-5','2024-02-23 16:00:00','success'),
 ('last','clock',?,'g','gpt-5','2024-02-29 15:59:59.999999','success'),
 ('end','clock',?,'g','gpt-5','2024-02-29 16:00:00','success'),
 ('later','clock',?,'g','gpt-5','2024-02-29 16:00:00.000001','success'),
 ('pending',NULL,?,'g','gpt-5','2024-02-29 15:59:59.999999','running'),
 ('future',NULL,?,'g','gpt-5','2024-02-29 16:00:00','running')`, group, group, group, group, group, group, group); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec("INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES ('pending','clock'),('future','clock')"); err != nil {
				t.Fatal(err)
			}
			dailyClient(t, s)("/rebuild", `{"from":"2024-02-29","to":"2024-03-01"}`, 200)
			get := historyReader(t, s)
			to := time.Date(2024, 2, 29, 16, 0, 0, 0, time.UTC)
			for _, tc := range []struct {
				period string
				from   time.Time
				want   int64
			}{
				{"7d", time.Date(2024, 2, 23, 16, 0, 0, 0, time.UTC), 2},
				{"30d", time.Date(2024, 1, 31, 16, 0, 0, 0, time.UTC), 3},
			} {
				for _, summary := range []bool{true, false} {
					filter := rankingFilter{codexChannelFilter: codexChannelFilter{from: tc.from, to: to, inferStationFromGroup: true}}
					legacy, err := queryRankings(t.Context(), db, filter, summary)
					if err != nil || len(legacy.Groups) != 1 || legacy.Groups[0].Total != tc.want+1 {
						t.Fatalf("%s summary=%v: expected only the in-range grouped running row in addition to terminal rows: %v", tc.period, summary, err)
					}
					filter.page = &HistoryPage{Page: 1, PageSize: 10}
					page, err := queryRankings(t.Context(), db, filter, summary)
					if err != nil || len(page.Groups) != 1 || page.Groups[0].Total != tc.want {
						t.Fatalf("%s summary=%v: expected %d terminal rows: %v", tc.period, summary, tc.want, err)
					}
					get("/api/group-rankings?period="+tc.period+"&page=1&snapshot="+page.Snapshot, true, 200, nil)
				}
			}
		})
	}
}
