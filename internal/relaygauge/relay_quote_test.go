package relaygauge

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestSaveRelayQuoteRefreshesTimeAndKeepsZero(t *testing.T) {
	parallelDatabaseTest(t)
	_, db := openRelayTestStore(t)
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO relay_group_quotes(group_id,multiplier) VALUES(900001,0)"); err != nil {
		t.Fatal(err)
	}
	changed, err := saveRelayQuote(context.Background(), tx, 12, 900001, 0, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("equal quote changed")
	}
	var count int
	if err := tx.QueryRow("SELECT COUNT(*) FROM relay_quote_times WHERE group_id=900001").Scan(&count); err != nil || count != 0 {
		t.Fatal("未变报价不应补写时间", err)
	}
	changed, err = saveRelayQuote(context.Background(), tx, 12, 900001, .5, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("changed quote not recorded")
	}
	var value float64
	if err = tx.QueryRow("SELECT q.multiplier FROM relay_group_quotes q JOIN relay_quote_times t USING(group_id,multiplier) WHERE q.group_id=900001").Scan(&value); err != nil {
		t.Fatal(err)
	}
	if value != .5 {
		t.Fatalf("value=%v", value)
	}
}

func TestQuoteCheckTransportsAndPausedSyncMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	store, db := openRelayTestStore(t)
	s := newRelayService(store)
	c := seedQuoteConnection(t, store, db)
	setJob := func(status string) {
		t.Helper()
		s.syncJob = &relaySyncJob{ID: "batch", Status: status, active: []relaySyncStation{{ConnectionID: c.ID}}}
	}
	req := quoteRequest{ConnectionID: c.ID}
	check := func(personal bool) quoteOutcome {
		t.Helper()
		out, err := s.startQuote(t.Context(), req, "workspace", personal)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	setJob("running")
	if check(false).Task != nil {
		t.Fatal("full sync must take priority")
	}
	setJob("paused")
	task := check(false).Task
	if task == nil || task.Reason != "periodic" {
		t.Fatalf("paused sync blocked scheduled check: %+v", task)
	}
	if check(false).Task != nil {
		t.Fatal("duplicate check claimed")
	}
	zero := 0.0
	result := quoteResult{ConnectionID: c.ID, TaskID: task.TaskID, AccountID: c.AccountID, OfficialAccountID: "42",
		Groups: []browserRelayGroup{{ID: "remote-group-7", OfficialID: "remote-group-7", Name: "remote name", Multiplier: &zero}}}
	if _, err := s.finishQuote(t.Context(), result, "other"); err == nil {
		t.Fatal("another workspace completed task")
	}
	out, err := s.finishQuote(t.Context(), result, "workspace")
	if err != nil || out.Verified != 1 || out.Changed != 1 {
		t.Fatalf("browser result %+v err %v", out, err)
	}
	if _, err := s.finishQuote(t.Context(), result, "workspace"); err == nil {
		t.Fatal("replayed completion")
	}
	statuses, err := store.quoteStatuses()
	if err != nil || len(statuses) != 1 {
		t.Fatal("missing quote status", err)
	}
	q := statuses[0]
	if q.Ready || q.Personal || q.Due-q.Checked != quoteInterval || q.Cooldown-q.Checked != quoteCooldown || check(false).Task != nil {
		t.Fatalf("schedule after successful check: %+v", q)
	}
	assertGroup := func(want float64) {
		t.Helper()
		var name string
		var value, quote float64
		if err := db.QueryRow("SELECT g.name,g.multiplier,q.multiplier FROM station_groups g JOIN relay_group_quotes q ON q.group_id=g.id WHERE g.station_id=?", c.StationID).Scan(&name, &value, &quote); err != nil || name != "billing group" || value != want || quote != want {
			t.Fatalf("group %q value %v quote %v err %v", name, value, quote, err)
		}
	}
	assertGroup(0)
	req.StationID = c.StationID
	task = check(false).Task
	if task == nil {
		t.Fatal("manual recheck was blocked")
	}
	result.TaskID = task.TaskID
	result.Groups[0].Multiplier = nil
	if out, err = s.finishQuote(t.Context(), result, "workspace"); err != nil || out.Failure != "missing_quote" {
		t.Fatalf("missing quote %+v err %v", out, err)
	}
	if len(out.Missing) != 1 || out.Missing[0] != "billing group" {
		t.Fatalf("missing group not identified: %+v", out)
	}
	assertGroup(0)
	for _, code := range []string{"site_permission_denied", "device_verification_required", "not_ready", "site_timeout"} {
		task = check(false).Task
		if task == nil {
			t.Fatal("manual retry blocked")
		}
		failed := quoteResult{ConnectionID: c.ID, TaskID: task.TaskID, Failure: code}
		out, err = s.finishQuote(t.Context(), failed, "workspace")
		if err != nil || out.Failure != code {
			t.Fatalf("lost %q: %+v, %v", code, out, err)
		}
		statuses, err = store.quoteStatuses()
		if err != nil || statuses[0].Failure != code || statuses[0].Checked != q.Checked {
			t.Fatalf("bad status: %+v, %v", statuses, err)
		}
	}
	sealed, err := store.sealRelayValue("newapi-access", relaySessionIdentity(c), []byte("nap_fixture"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO relay_newapi_access(connection_id,ciphertext,verified_ms) VALUES(?,?,1)", c.ID, sealed); err != nil {
		t.Fatal(err)
	}
	configClient(t, store)(syncURL, "{}", 200)
	mockPersonal(t, s, func(r *http.Request) (int, string) {
		if r.Method != "GET" {
			t.Errorf("unexpected method %s", r.Method)
		}
		switch r.URL.Path {
		case "/api/user/self":
			return 200, `{"success":true,"data":{"id":42}}`
		case "/api/user/self/groups":
			return 200, `{"success":true,"data":{"remote-group-7":{"ratio":0.035}}}`
		}
		return 0, ""
	})
	if out = check(true); out.Task != nil || out.Verified != 1 || out.Changed != 1 {
		t.Fatalf("server result %+v", out)
	}
	assertGroup(.035)

	// Publishing a revocation after the account lookup must block the next
	// request, not merely reject the result after sending the credential.
	requests := 0
	mockPersonal(t, s, func(r *http.Request) (int, string) {
		requests++
		if r.URL.Path != "/api/user/self" {
			return 0, ""
		}
		if _, err := db.Exec("DELETE FROM relay_newapi_access WHERE connection_id=?", c.ID); err != nil {
			t.Fatal(err)
		}
		configClient(t, store)(syncURL, "{}", 200)
		return 200, `{"success":true,"data":{"id":42}}`
	})
	if _, err := s.startQuote(t.Context(), req, "workspace", true); err == nil || requests != 1 {
		t.Fatal("核价中途撤销访问权限未阻止后续发送")
	}
	assertGroup(.035)
}

func seedQuoteConnection(t *testing.T, store *store, db *sql.DB) relayConnection {
	t.Helper()
	const provider = browserNewAPIProvider
	const panelURL = "https://newapi-billing-fixture.example"
	const baseURL = panelURL + "/v1"
	accountID := browserAccountID("newapi", "42")
	const remoteGroupID = "remote-group-7"
	const remoteKeyID = "remote-key-9"
	const apiKey = "sk-browser-fixture-key"
	identity := relayIdentity(provider, panelURL, accountID)
	stationResult, err := db.Exec(`INSERT INTO stations (name, base_url, model, api_key) VALUES ('billing fixture', ?, 'gpt-5.4', '')`, baseURL)
	if err != nil {
		t.Fatal(err)
	}
	stationID, err := stationResult.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO relay_connections (station_id, identity_hash, name, provider, panel_url, base_url, account_id)
		VALUES (?, ?, 'billing fixture', ?, ?, ?, ?)`, stationID, identity[:], provider, panelURL, baseURL, accountID); err != nil {
		t.Fatal(err)
	}
	var connectionID int64
	if err := db.QueryRow(`SELECT id FROM relay_connections WHERE identity_hash = ?`, identity[:]).Scan(&connectionID); err != nil {
		t.Fatal(err)
	}
	groupResult, err := db.Exec(`INSERT INTO station_groups (station_id, position, name, model, multiplier) VALUES (?, 0, 'billing group', 'gpt-5.4', 1)`, stationID)
	if err != nil {
		t.Fatal(err)
	}
	groupID, err := groupResult.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	remoteHash := relayIdentity(remoteGroupID)
	if _, err := db.Exec(`INSERT INTO relay_group_bindings (group_id, connection_id, remote_id, remote_hash, remote_key_id, stable_id)
		VALUES (?, ?, ?, ?, ?, 1)`, groupID, connectionID, remoteGroupID, remoteHash[:], remoteKeyID); err != nil {
		t.Fatal(err)
	}
	sealed, err := store.encryptGroupKey(groupID, apiKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO station_group_secrets (group_id, ciphertext) VALUES (?, ?)`, groupID, sealed); err != nil {
		t.Fatal(err)
	}
	configClient(t, store)(syncURL, "{}", 200)
	connection := relayConnection{ID: connectionID, StationID: stationID, Provider: provider, PanelURL: panelURL, BaseURL: baseURL, AccountID: accountID}
	return connection
}

func TestQuoteResponseEvidenceMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	store, db := openRelayTestStore(t)
	service := newRelayService(store)
	c := seedQuoteConnection(t, store, db)
	identity := relayIdentity(c.Provider, c.PanelURL, c.AccountID)
	var group int64
	if err := db.QueryRow("SELECT id FROM station_groups WHERE station_id=?", c.StationID).Scan(&group); err != nil {
		t.Fatal(err)
	}
	quote, amount := "1", "99"
	now := time.Now().UTC().Add(-time.Minute)
	clock := now.Add(-time.Hour)
	store.quotes.clock = func() time.Time { return clock }
	start, err := service.startQuote(t.Context(), quoteRequest{ConnectionID: c.ID}, "workspace", false)
	if err != nil || start.Task == nil {
		t.Fatal("首次核价失败", err)
	}
	initial := 1.0
	if out, err := service.finishQuote(t.Context(), quoteResult{ConnectionID: c.ID, TaskID: start.Task.TaskID, AccountID: c.AccountID, OfficialAccountID: "42",
		Groups: []browserRelayGroup{{ID: "remote-group-7", OfficialID: "remote-group-7", Name: "group", Multiplier: &initial}}}, "workspace"); err != nil || out.Verified != 1 {
		t.Fatal("初次核价未成功", err)
	}
	clock = now.Add(time.Minute)
	snap := responses.CostSnapshot{Provider: c.Provider, StationID: c.StationID, ConnectionID: c.ID,
		RemoteGroupID: "remote-group-7", AccountIDHash: hex.EncodeToString(identity[:]), QuoteCapturedAt: now, GroupMultiplier: &quote}
	evidence := responses.QuoteEvidence{Verified: true, StationID: c.StationID, ConnectionID: c.ID, Provider: c.Provider,
		RemoteGroupID: snap.RemoteGroupID, AccountIDHash: snap.AccountIDHash, Basis: responses.AccountGroupRate, Multiplier: "0"}
	check := func() *quoteTask {
		t.Helper()
		out, err := service.startQuote(t.Context(), quoteRequest{ConnectionID: c.ID}, "workspace", false)
		if err != nil {
			t.Fatal(err)
		}
		return out.Task
	}
	count := 0
	send := func(e *responses.QuoteEvidence) {
		t.Helper()
		count++
		if err := store.recordCodexRequest(responses.RequestRecord{ID: fmt.Sprintf("evidence-%d", count), Model: "gpt-5", Protocol: "responses",
			StationID: c.StationID, GroupID: group, StartedAt: now, FinishedAt: now.Add(time.Second), Status: "success",
			CostSnapshot: snap, CostAmount: &amount, CostUnit: "USD", QuoteEvidence: e}); err != nil {
			t.Fatal(err)
		}
	}
	send(nil)
	for _, change := range []func(*responses.QuoteEvidence){
		func(e *responses.QuoteEvidence) { e.Verified = false },
		func(e *responses.QuoteEvidence) { e.StationID++ },
		func(e *responses.QuoteEvidence) { e.ConnectionID++ },
		func(e *responses.QuoteEvidence) { e.Provider = "other" },
		func(e *responses.QuoteEvidence) { e.RemoteGroupID = "other" },
		func(e *responses.QuoteEvidence) { e.AccountIDHash = "other" },
		func(e *responses.QuoteEvidence) { e.Basis = "dynamic" },
		func(e *responses.QuoteEvidence) { e.Basis = "base" },
		func(e *responses.QuoteEvidence) { e.Multiplier = "1.000" },
		func(e *responses.QuoteEvidence) { e.Multiplier = "-1" },
		func(e *responses.QuoteEvidence) { e.Multiplier = "?" },
	} {
		e := evidence
		change(&e)
		send(&e)
	}
	if check() != nil {
		t.Fatal("unrelated or untrusted evidence triggered a check")
	}
	send(&evidence)
	send(&evidence)
	task := check()
	if task == nil || task.Reason != "deviation" || check() != nil {
		t.Fatal("expected one independent check")
	}
	var value float64
	if err := db.QueryRow("SELECT multiplier FROM station_groups WHERE id=?", group).Scan(&value); err != nil || value != 1 {
		t.Fatal("response overwrote quote", err)
	}
	price := 0.5
	out, err := service.finishQuote(t.Context(), quoteResult{ConnectionID: c.ID, TaskID: task.TaskID, AccountID: c.AccountID, OfficialAccountID: "42",
		Groups: []browserRelayGroup{{ID: snap.RemoteGroupID, OfficialID: snap.RemoteGroupID, Name: "group", Multiplier: &price}}}, "workspace")
	if err != nil || out.Changed != 1 {
		t.Fatal("official confirmation failed", err)
	}
	if err := db.QueryRow("SELECT group_multiplier FROM codex_relay_requests WHERE id=?", fmt.Sprintf("evidence-%d", count)).Scan(&value); err != nil || value != 1 {
		t.Fatal("changed history", err)
	}
	states, err := store.quoteStatuses()
	if err != nil || len(states) != 1 || states[0].Deviation || states[0].Ready || states[0].Cooldown-states[0].Checked != quoteCooldown || states[0].Due-states[0].Checked != quoteInterval {
		t.Fatal("invalid check schedule", err)
	}
	snap.QuoteCapturedAt = time.UnixMilli(states[0].Checked + 1)
	quote = "0.5"
	send(&evidence)
	if check() != nil {
		t.Fatal("cooldown bypassed")
	}
	clock = clock.Add(30 * time.Minute)
	if task := check(); task == nil || task.Reason != "deviation" {
		t.Fatal("new hint lost during cooldown")
	}
}

func TestQuoteWorkspaceNodesMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	c := seedQuoteConnection(t, a, db)
	configClient(t, b)(syncURL, "{}", 200)
	clock := time.Now()
	a.quotes.clock = func() time.Time { return clock }
	h := newHandler(a, false)
	post := func(cookie *http.Cookie, path string, payload any, out any) {
		t.Helper()
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		res := callWeb(h, newWebJSON("/api/relay/quotes/"+path, string(data)), cookie)
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), out) != nil {
			t.Fatalf("核价接口 %s 返回 %d", path, res.Code)
		}
	}
	if callWeb(h, newWebJSON("/api/relay/quotes/check", "{}"), nil).Code != 401 {
		t.Fatal("未登录允许核价")
	}
	first := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	second := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	check := func(manual bool, wantChanges int) {
		t.Helper()
		req := quoteRequest{ConnectionID: c.ID}
		if manual {
			req.StationID = c.StationID
		}
		var start, duplicate, out quoteOutcome
		post(first, "browser/claim", req, &start)
		if start.Task == nil {
			t.Fatal("未领取核价")
		}
		wantReason := "periodic"
		if manual {
			wantReason = "manual"
		}
		if start.Task.Reason != wantReason {
			t.Fatalf("领取原因 %q，期望 %q", start.Task.Reason, wantReason)
		}
		post(second, "browser/claim", req, &duplicate)
		if duplicate.Task != nil {
			t.Fatal("多标签重复领取核价")
		}
		value := 0.5
		post(first, "browser/finish", quoteResult{ConnectionID: c.ID, TaskID: start.Task.TaskID, AccountID: c.AccountID, OfficialAccountID: "42",
			Groups: []browserRelayGroup{{ID: "remote-group-7", OfficialID: "remote-group-7", Name: "remote", Multiplier: &value}}}, &out)
		if out.Verified != 1 || out.Changed != wantChanges {
			t.Fatal("核价变更数量异常")
		}
	}
	check(false, 1)
	var statuses []quoteStatus
	post(second, "check", quoteRequest{}, &statuses)
	if len(statuses) != 1 || statuses[0].Ready || statuses[0].Due-statuses[0].Checked != quoteInterval {
		t.Fatal("同节点未共享六小时间隔")
	}
	other, err := b.quoteStatuses()
	if err != nil || len(other) != 1 || !other[0].Ready || other[0].Checked != 0 {
		t.Fatal("其他节点不应共享核价时间", err)
	}
	peer := newRelayService(b)
	claim, err := peer.startQuote(t.Context(), quoteRequest{ConnectionID: c.ID}, "peer", false)
	if err != nil || claim.Task == nil {
		t.Fatal("另一节点无法独立领取核价", err)
	}
	conflict := 0.75
	_, err = peer.finishQuote(t.Context(), quoteResult{ConnectionID: c.ID, TaskID: claim.Task.TaskID, AccountID: c.AccountID, OfficialAccountID: "42",
		Groups: []browserRelayGroup{{ID: "remote-group-7", OfficialID: "remote-group-7", Name: "remote", Multiplier: &conflict}}}, "peer")
	if err != errConfigConflict {
		t.Fatal("旧节点核价未拒绝冲突")
	}
	other, err = b.quoteStatuses()
	if err != nil || len(other) != 1 || other[0].Failure != "config_conflict" {
		t.Fatal("自动核价冲突未提示同步配置", err)
	}
	if configClient(t, a)(configURL, "", 200).Stations[0].Groups[0].Multiplier != 0.5 || configClient(t, b)(configURL, "", 200).Stations[0].Groups[0].Multiplier != 1 {
		t.Fatal("倍率未在正确的服务节点生效")
	}
	timestamp := func() string {
		t.Helper()
		var at string
		if err := db.QueryRow("SELECT CAST(updated_at AS CHAR) FROM relay_quote_times").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	before := timestamp()
	check(true, 0)
	clock = clock.Add(6*time.Hour - time.Millisecond)
	post(second, "check", quoteRequest{}, &statuses)
	if len(statuses) != 1 || statuses[0].Ready {
		t.Fatal("未满六小时再次核价")
	}
	clock = clock.Add(time.Millisecond)
	check(false, 0)
	if timestamp() != before {
		t.Fatal("等值核价刷新了持久时间")
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM relay_quote_checks").Scan(&n); err != nil || n != 0 {
		t.Fatal("核价时间或租约不应写库", err)
	}
}

func TestQuoteAndSubscriptionIdleMySQL(t *testing.T) {
	s, meter := meteredScheduler(t)
	seedQuoteConnection(t, s, s.db)
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	s.proxySubscriptionFetcher = func(context.Context, string) ([]byte, error) {
		return []byte("http://a.example:8080#A"), nil
	}
	for _, hours := range []int{0, 6} {
		if _, err := s.createProxySubscription(t.Context(), proxySubscriptionInput{
			Name: fmt.Sprintf("fixture-%d", hours), URL: "https://subscription.example/list", AutoRefreshHours: hours,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Let the startup and configuration writes settle before measuring idle wakes.
	time.Sleep(500 * time.Millisecond)
	if meter.Drain().Total.SQL == 0 {
		t.Fatal("未计量到夹具 SQL")
	}
	for range 3 {
		signalBackground(s.proxyWake)
		for _, req := range []*http.Request{
			newWebJSON("/api/relay/quotes/check", "{}"),
			httptest.NewRequest(http.MethodGet, "/api/relay/quotes/status", nil),
		} {
			res := callWeb(h, req, cookie)
			var statuses []quoteStatus
			if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &statuses) != nil || len(statuses) != 1 {
				t.Fatal("未返回本节点核价状态")
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if got := meter.Drain().Total; got.SQL != 0 {
		t.Fatalf("工作台核价状态与未到期订阅执行了 %d 条 SQL", got.SQL)
	}
}
