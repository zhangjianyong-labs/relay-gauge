package relaygauge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type pricePage struct {
	Schedule struct {
		Enabled bool   `json:"enabled"`
		Time    string `json:"time"`
	} `json:"schedule"`
	Next        string `json:"next_at"`
	Running     bool   `json:"running"`
	Backfilling bool   `json:"backfilling"`
	FillError   string `json:"backfill_error"`
	Last        string `json:"last_success"`
	Error       string `json:"error"`

	Prices []modelPrice `json:"prices"`
}

func priceClient(t *testing.T, s *store) func(string, string, int) pricePage {
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	return func(action, body string, status int) pricePage {
		t.Helper()
		path := "/api/official-prices" + action
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if body != "" {
			req = newWebJSON(path, body)
		}
		res := callWeb(h, req, cookie)
		if res.Code != status {
			t.Fatalf("%s: status=%d want %d", path, res.Code, status)
		}
		var page pricePage
		if status == 200 {
			if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
		}
		return page
	}
}

func TestOfficialPriceNodeMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	first, second := priceClient(t, a), priceClient(t, b)
	const model = "gpt-fixture"
	raw := `{"model":"gpt-fixture","active":{"input":"8","output":"40"},"version":"first","status":"pending","candidate":{"input":"10","output":"40"},"candidate_id":"second"}`
	if _, err := db.Exec("INSERT INTO official_model_prices(model,data) VALUES(?,?)", model, raw); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*store{a, b} {
		configClient(t, s)(syncURL, "{}", 200)
	}
	first("/confirm", `{"model":"gpt-fixture","candidate_id":"second"}`, 200)
	check := func(page pricePage, want string) {
		t.Helper()
		for _, p := range page.Prices {
			if p.Model == model && p.Version == want {
				return
			}
		}
		t.Fatalf("node price version: want %q", want)
	}
	check(first("", "", 200), "second")
	check(second("", "", 200), "first")
	second("/reject", `{"model":"gpt-fixture","candidate_id":"second"}`, http.StatusConflict)
	check(second("", "", 200), "first")
	configClient(t, b)(syncURL, "{}", 200)
	check(second("", "", 200), "second")
}

func TestOfficialPriceEventsMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	raw := `{"active":{"input":"8","output":"40"},"version":"first","status":"pending","candidate":{"input":"10","output":"40"},"candidate_id":"second"}`
	if _, err := s.db.Exec("INSERT INTO official_model_prices(model,data) VALUES('gpt-fixture',?)", raw); err != nil {
		t.Fatal(err)
	}
	configClient(t, s)(syncURL, "{}", 200)
	write := priceClient(t, s)
	read := historyReader(t, s)
	revision := func() uint64 {
		t.Helper()
		var changes struct{ Prices uint64 }
		read("/api/workbench/changes", false, 200, &changes)
		return changes.Prices
	}
	check := func(action, body string, status int, delta uint64) {
		t.Helper()
		before := revision()
		write(action, body, status)
		if got := revision(); got != before+delta {
			t.Errorf("%s: price revision %d, want %d", action, got, before+delta)
		}
	}
	check("/reject", `{"model":"gpt-fixture","candidate_id":"second"}`, 200, 1)
	check("/reject", `{"model":"gpt-fixture","candidate_id":"second"}`, 400, 0)
	check("/schedule", `{"enabled":false,"time":"03:00"}`, 200, 1)
	check("/schedule", `{"enabled":false,"time":"03:00"}`, 200, 0)
	before := revision()
	view, err := s.createProxyEndpoint(proxyEndpointInput{Name: "fixture", URL: "http://127.0.0.1:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if revision() != before {
		t.Error("unbound proxy changed price revision")
	}
	binding := `{"proxy_node_id":"` + view.Nodes[0].ID + `","sync":false}`
	check("/proxy", binding, 200, 1)
	check("/proxy", binding, 200, 0)
	meter.Drain()
	var page struct {
		Schedule priceSchedule
		Proxy    priceProxyView
		Prices   []modelPrice
	}
	revision()
	read("/api/official-prices", false, 200, &page)
	if got := meter.Drain().Total.SQL; got != 0 {
		t.Fatalf("price event and list: %d SQL", got)
	}
	if page.Schedule.Enabled || page.Proxy.ID != view.Nodes[0].ID {
		t.Fatal("other window did not see the published schedule and binding")
	}
	for _, p := range page.Prices {
		if p.Model == "gpt-fixture" && p.Status == "rejected" && p.Version == "first" {
			return
		}
	}
	t.Fatal("other window did not see preserved price")
}

func TestOfficialPriceInFlightMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	db := s.db
	const model = "gpt-6.2-astra"
	id := saveCodexFixtureGroup(t, s, "price", model)
	saveCodexRoutePassingWork(t, s, db, id, model)
	if err := s.saveCodexModelRoute(model, id); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	sync := configClient(t, s)
	sync(syncURL, "{}", 200)
	if _, err := db.Exec("UPDATE relay_group_quotes SET multiplier=2 WHERE group_id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE official_model_prices SET data=JSON_SET(data,'$.active.input','10','$.version','v2') WHERE model=?`, model); err != nil {
		t.Fatal(err)
	}
	h := newHandler(s, false)
	h.responses.SetTransportOverride(relayTestTransport(func(r *http.Request) (*http.Response, error) {
		for _, row := range meter.Drain().Rows {
			if row.Business == "prices" && row.SQL != 0 {
				t.Errorf("route read price table: %d", row.SQL)
			}
		}
		sync(syncURL, "{}", 200)
		meter.Drain()
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"status":"completed","output":[],"usage":{"input_tokens":100000,"output_tokens":10000,"total_tokens":110000}}`)), Request: r}, nil
	}))
	for i, want := range []string{"1.2", "2.8"} {
		req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader(`{"model":"gpt-6.2-astra","stream":false}`))
		req.Header.Set("Authorization", "Bearer "+key)
		res := httptest.NewRecorder()
		meter.Drain()
		h.ServeHTTP(res, req)
		for _, row := range meter.Drain().Rows {
			if row.Business == "prices" && row.SQL != 0 {
				t.Fatalf("completion read price table: %d", row.SQL)
			}
		}
		if res.Code != 200 {
			t.Fatalf("relay status %d", res.Code)
		}
		items, err := s.listCodexRequests()
		if err != nil || len(items) == 0 || items[0].Estimate == nil || items[0].Estimate.Amount == nil || *items[0].Estimate.Amount != want {
			t.Fatalf("expected captured estimate %s", want)
		}
		basis := items[0].EstimateBasis
		if basis == nil || basis.PriceVersion != []string{officialPriceVersion, "v2"}[i] || basis.Quote == nil || !samePrice(basis.Quote, []string{"1", "2"}[i]) {
			t.Fatal("missing captured price version or multiplier")
		}
	}
}

func TestOfficialPriceScheduleMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	first, second := priceClient(t, a), priceClient(t, b)
	first("/schedule", `{"enabled":true,"time":"24:00"}`, 400)
	first("/schedule", `{"enabled":true,"time":"8:15"}`, 400)
	first("/schedule", `{"enabled":false,"time":"08:15"}`, 200)
	configClient(t, a)(syncURL, "{}", 200)
	page := first("", "", 200)
	if page.Schedule.Enabled || page.Schedule.Time != "08:15" || page.Next != "" {
		t.Fatal("disabled schedule not retained")
	}
	first("/sync", "{}", 400)
	other := second("", "", 200)
	if !other.Schedule.Enabled || other.Schedule.Time != "03:00" {
		t.Fatal("other node default schedule changed")
	}
	if _, err := db.Exec("UPDATE official_price_schedules SET check_time='09:15' WHERE node_id=?", a.nodeID); err != nil {
		t.Fatal(err)
	}
	first("/schedule", `{"enabled":true,"time":"10:15"}`, http.StatusConflict)
	if page := first("", "", 200); page.Schedule.Enabled || page.Schedule.Time != "08:15" {
		t.Fatal("conflict replaced the local schedule")
	}
}

func TestOfficialPriceChangesMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	db := s.db
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusProxyAuthRequired)
	}))
	defer proxy.Close()
	view, err := s.createProxyEndpoint(proxyEndpointInput{Name: "fixture", URL: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	call := priceClient(t, s)
	id := view.Nodes[0].ID
	call("/proxy", `{"proxy_node_id":"`+id+`","sync":false}`, 200)
	docs := make(chan string, 1)
	_, err = stationProxyTransports.getOrCreate("node:"+id, func() (http.RoundTripper, error) {
		return relayTestTransport(func(r *http.Request) (*http.Response, error) {
			select {
			case doc := <-docs:
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(doc)), Request: r}, nil
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(doc string) modelPrice {
		t.Helper()
		docs <- doc
		call("/sync", "{}", 200)
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			page := call("", "", 200)
			if !page.Running && !page.Backfilling {
				if page.Error != "" || page.FillError != "" || page.Last == "" || page.Next == "" {
					t.Fatal("missing successful local check")
				}
				for _, p := range page.Prices {
					if p.Model == "gpt-4.9" {
						return p
					}
				}
				t.Fatal("missing new price")
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("price check timeout")
		return modelPrice{}
	}
	doc := strings.ReplaceAll(parserFixture, "gpt-4.1", "gpt-4.9")
	first := check(doc)
	if first.Active == nil || first.Active.Input != "2" {
		t.Fatal("initial rate")
	}
	var stamp []byte
	if err = db.QueryRow("SELECT stamp FROM config_commit WHERE id=1").Scan(&stamp); err != nil {
		t.Fatal(err)
	}
	meter.Drain()
	repeated := check(doc)
	for _, row := range meter.Drain().Rows {
		switch row.Business {
		case "prices", "requests", "cost", "routing":
			if row.SQL != 0 {
				t.Fatalf("unchanged check/list: unexpected %s SQL: %d", row.Business, row.SQL)
			}
		}
	}
	var unchanged bool
	if err = db.QueryRow("SELECT stamp=? FROM config_commit WHERE id=1", stamp).Scan(&unchanged); err != nil || !unchanged || repeated.CheckedAt == first.CheckedAt {
		t.Fatal("unchanged check rewrote config or lost check time")
	}
	changed := strings.Replace(doc, "$2.00", "$3.00", 1)
	pending := check(changed)
	if pending.Version != first.Version || pending.CandidateID == "" || pending.Active.Input != "2" || check(changed).CandidateID != pending.CandidateID {
		t.Fatal("unconfirmed price changed")
	}
	call("/reject", `{"model":"gpt-4.9","candidate_id":"`+pending.CandidateID+`"}`, 200)
	if check(changed).Status != "rejected" {
		t.Fatal("repeated rejected candidate")
	}
}

func TestOfficialPriceDaysMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	for _, query := range []string{
		`INSERT INTO codex_relay_requests(id,node_id,model,group_name,started_at,finished_at,status,input_tokens,output_tokens,group_multiplier) VALUES
 ('inline','node-b','gpt-6.2-astra','fixture','2026-10-10 15:59:59','2026-10-10 16:01:00','success',100000,10000,1),
 ('unknown-quote','node-b','gpt-6.2-astra','fixture','2026-10-10 15:59:59','2026-10-10 16:02:00','success',100000,10000,NULL),
 ('unpriced','node-b','gpt-no-price','fixture','2026-10-10 16:00:00','2026-10-10 16:02:00','success',100000,10000,NULL),
 ('legacy',NULL,'gpt-6.2-astra','fixture','2026-10-10 16:00:00','2026-10-10 16:02:00','success',NULL,NULL,NULL),
 ('cache',NULL,'gpt-6.2-astra','fixture','2026-10-11 16:00:00','2026-10-11 16:02:00','success',NULL,NULL,NULL)`,
		`INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens,cached_tokens) VALUES ('legacy','responses','fixture',100000,10000,0),('cache','responses','fixture',100000,10000,0)`,
		`INSERT INTO codex_relay_request_nodes(request_id,node_id) VALUES ('legacy','node-a')`,
		`INSERT INTO codex_relay_request_costs(request_id,estimate_amount) VALUES ('cache','1.2')`,
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	callers := []func(string, string, int) pricePage{priceClient(t, a), priceClient(t, b)}
	for range 2 {
		for _, call := range callers {
			call("/backfill", "{}", 200)
		}
		for _, call := range callers {
			deadline := time.Now().Add(5 * time.Second)
			for {
				page := call("", "", 200)
				if !page.Backfilling {
					if page.FillError != "" {
						t.Fatal("concurrent backfill failed")
					}
					var missing bool
					for _, p := range page.Prices {
						if p.Model == "gpt-no-price" && p.Missing == 1 {
							missing = true
						}
					}
					if !missing {
						t.Fatal("missing price count")
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("backfill timeout")
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		var got string
		if err := db.QueryRow("SELECT GROUP_CONCAT(CONCAT(node_id,'/',start_day,'/',revision) ORDER BY start_day) FROM codex_daily_state").Scan(&got); err != nil || got != "node-b/2026-10-10/1,node-a/2026-10-11/1,/2026-10-12/1" {
			t.Fatalf("unexpected days %s: %v", got, err)
		}
	}
	var ok bool
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM official_price_backfills)=3
 AND (SELECT COUNT(*) FROM codex_cache_estimates)=2
 AND (SELECT basis IS NOT NULL AND estimate_amount='1.2' FROM codex_relay_requests WHERE id='inline')
 AND (SELECT standard_amount='1.2' AND estimate_amount IS NULL FROM codex_relay_requests WHERE id='unknown-quote')`).Scan(&ok); err != nil || !ok {
		t.Fatal("unexpected backfill amounts")
	}
}

func TestOfficialPriceBackfillVersionMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	for _, q := range []string{
		`INSERT INTO codex_relay_requests(id,model,group_name,started_at,finished_at,status)
 VALUES ('waiting','gpt-6.2-astra','fixture',UTC_TIMESTAMP(6),UTC_TIMESTAMP(6),'success')`,
		`INSERT INTO codex_relay_request_details(request_id,protocol,node,input_tokens,output_tokens)
 VALUES ('waiting','responses','fixture',100000,10000)`,
		`INSERT INTO codex_relay_request_costs(request_id,group_multiplier) VALUES ('waiting',1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE codex_relay_request_costs SET group_multiplier=2 WHERE request_id='waiting'"); err != nil {
		t.Fatal(err)
	}
	call := priceClient(t, s)
	call("/backfill", "{}", 200)
	waitRankingBlocked(t, admin, "codex_relay_request_costs")
	// While waiting for the original request, the batch must not lock a
	// model. After acquiring the request it must use the newly committed rate.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := db.ExecContext(ctx, `UPDATE official_model_prices SET data=JSON_SET(data,'$.active.input','10','$.version','v2')
 WHERE model='gpt-6.2-astra'`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for call("", "", 200).Backfilling && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	var ok bool
	if err := db.QueryRow(`SELECT price_version='v2' AND estimate_amount='2.8' FROM codex_relay_request_costs WHERE request_id='waiting'`).Scan(&ok); err != nil || !ok {
		t.Fatal("did not recheck the original multiplier and latest price")
	}
}
