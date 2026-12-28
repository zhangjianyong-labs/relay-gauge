package relaygauge

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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
		if err := verifyRankings(t.Context(), db); err != nil {
			t.Fatal(err)
		}
	}
	check()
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
				if err := d.build(t.Context(), yesterday, func() error { calls++; return nil }); err != nil {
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
