package relaygauge

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestCodexRouteHealthRollingWindow(t *testing.T) {
	var health channelHealth
	begin := time.Unix(0, 0)
	for _, second := range []int{0, 50, 61, 62} {
		frozen := health.observe(begin.Add(time.Duration(second)*time.Second), responses.HealthResult{Outcome: "error", Kind: "timeout"})
		if frozen != (second == 62) {
			t.Fatalf("第 %d 秒新触发冻结 = %t，应仅在第 62 秒触发", second, frozen)
		}
	}
	end := begin.Add(362 * time.Second)
	health.observe(end.Add(-time.Second), responses.HealthResult{Outcome: "success"})
	health.observe(end.Add(-time.Second), responses.HealthResult{Outcome: "error", Kind: "connect"})
	if until, reason := health.freeze(end.Add(-time.Nanosecond)); !until.Equal(end) || reason != "timeout" {
		t.Fatal("迟到的结果改变了冻结期限或原因")
	}
	if until, reason := health.freeze(end); !until.IsZero() || reason != "" {
		t.Fatal("到期后仍显示冻结")
	}
}

func TestCodexRouteHealthClassification(t *testing.T) {
	now := time.Unix(0, 0)
	for _, tc := range []struct {
		kind   string
		status int
		count  bool
	}{
		{"connect", 0, true}, {"timeout", 0, true}, {"upstream_idle_timeout", 0, true},
		{"upstream_timeout", 0, true}, {"format", 0, true}, {"stream", 0, true},
		{"http", 408, true}, {"http", 429, true}, {"http", 500, true}, {"http", 503, true},
		{"http", 400, false}, {"http", 401, false}, {"http", 403, false}, {"http", 404, false},
		{"business", 0, false}, {"proxy", 0, false},
	} {
		var h channelHealth
		failure := responses.HealthResult{Outcome: "error", Kind: tc.kind, HTTPStatus: tc.status}
		for i := 1; i <= 3; i++ {
			if got := h.observe(now, failure); got != (tc.count && i == 3) {
				t.Fatalf("%s/%d，第 %d 次失败触发冻结 = %t", tc.kind, tc.status, i, got)
			}
		}
	}
}

func TestCodexRouteHealthSuccessAndWindowEdge(t *testing.T) {
	var h channelHealth
	now := time.Unix(0, 0)
	failure := responses.HealthResult{Outcome: "error", Kind: "connect"}
	h.observe(now, failure)
	h.observe(now, failure)
	h.observe(now, responses.HealthResult{Outcome: "success"})
	if h.observe(now, failure) || h.observe(now, failure) {
		t.Fatal("成功后需重新累计三次失败")
	}
	now = now.Add(time.Minute)
	if h.observe(now, failure) || h.observe(now, responses.HealthResult{Outcome: "disconnected", Kind: "stream"}) ||
		h.observe(now, failure) || !h.observe(now, failure) {
		t.Fatal("恰满 60 秒的失败和客户端断连不应计入最近三次")
	}
}

func TestCodexRouteHealthNodeMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	const model = "gpt-5.5"
	group := saveCodexFixtureGroup(t, a, "local-health", model)
	saveCodexRoutePassingWork(t, a, db, group, model)
	if err := a.saveCodexModelRoute(model, group); err != nil {
		t.Fatal(err)
	}
	key, _, err := a.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	configClient(t, b)(syncURL, "{}", 200)
	preview := func(s *store) responsesRoute {
		t.Helper()
		h := newHandler(s, false)
		cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
		res := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), cookie)
		var page struct {
			Routes []responsesRoute `json:"routes"`
		}
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &page) != nil || len(page.Routes) != 1 || len(page.Routes[0].Channels) != 1 {
			t.Fatal("工作台缺少当前渠道")
		}
		return page.Routes[0]
	}
	var wg sync.WaitGroup
	for range 3 {
		up, err := a.responsesUpstream(key, model)
		if err != nil || up.Health == nil {
			t.Fatalf("主渠道不可用: %v", err)
		}
		wg.Go(func() { up.Health(responses.HealthResult{Outcome: "error", Kind: "connect"}) })
	}
	wg.Wait()
	configClient(t, a)(syncURL, "{}", 200)
	if r := preview(a); r.SelectedGroupID != 0 || r.Channels[0].Status != "frozen" || r.Channels[0].FreezeReason != "connect" || r.Channels[0].FrozenUntil == "" {
		t.Fatal("同步后未保留本节点冻结")
	}
	if r := preview(b); r.SelectedGroupID != group || r.Channels[0].FrozenUntil != "" {
		t.Fatal("另一节点被技术冻结影响")
	}
	run := saveCodexRouteTestWork(t, db, group, model, "2026-12-08T00:00:00Z")
	if err := a.saveDetectionJudgment(run, "fail"); err != nil {
		t.Fatal(err)
	}
	if r := preview(a); r.Channels[0].Status != "frozen" || r.Channels[0].Judgment != "fail" {
		t.Fatal("人工结论与技术冻结应同时存在")
	}
	a.close()
	restarted, err := startTestStoreOnNode(t, db, a.target, bytes.Repeat([]byte{73}, 32), a.nodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.close)
	if r := preview(restarted); r.Channels[0].Status == "frozen" || r.Channels[0].Judgment != "fail" || r.SelectedGroupID != 0 {
		t.Fatal("重启应仅清除技术冻结，不能绕过人工限制")
	}
}

func freezeCodexRouteForTest(t *testing.T, s *store, model string, groupID int64) {
	t.Helper()
	c, err := s.currentConfig()
	if err != nil {
		t.Fatal(err)
	}
	observe := s.codexRouteHealthObserver(c, model, groupID)
	if observe == nil {
		t.Fatal("待冻结的渠道未在本节点配置")
	}
	for range 3 {
		observe(responses.HealthResult{Outcome: "error", Kind: "http", HTTPStatus: 429})
	}
}

func resetCodexRouteHealth(t *testing.T, s *store, model string, groupIDs ...int64) {
	t.Helper()
	s.health.mu.Lock()
	defer s.health.mu.Unlock()
	for _, group := range groupIDs {
		delete(s.health.channels, channelKey{model, group})
	}
}

func TestCodexRouteAlertReorderMySQL(t *testing.T) {
	db := newTestDatabase(t)
	s, meter := meteredRequestStore(t, db)
	a := saveCodexFixtureGroup(t, s, "first", qualityModel)
	b := saveCodexFixtureGroup(t, s, "second", qualityModel)
	if err := s.saveCodexModelChannels(qualityModel, []int64{a, b}); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	peer, err := startTestStoreOnNode(t, db, s.target, bytes.Repeat([]byte{73}, 32), "peer")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.close()
	for _, node := range []*store{s, peer} {
		for _, group := range []int64{a, b} {
			freezeCodexRouteForTest(t, node, qualityModel, group)
		}
	}
	reject := func(node *store) {
		t.Helper()
		up, err := node.responsesUpstream(key, qualityModel)
		if err != responses.ErrUnavailable || up.NotifyUnavailable == nil {
			t.Fatalf("expected terminal outage: %v", err)
		}
		if err := up.NotifyUnavailable(); err != nil {
			t.Fatal(err)
		}
	}
	reject(s)
	if err := s.saveCodexModelChannels(qualityModel, []int64{b, a}); err != nil {
		t.Fatal(err)
	}
	meter.Drain()
	reject(s)
	if n := meter.Drain().Total.SQL; n != 0 {
		t.Fatalf("reorder during the same outage issued %d SQL statements", n)
	}
	reject(peer)
	if err := peer.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	reject(peer)
	page, err := s.notificationFeed(0, 0, "exceptions")
	if err != nil || len(page.Items) != 2 || page.Items[0].Event != "route_unavailable" || page.Items[1].Event != "route_unavailable" {
		t.Fatalf("expected one technical outage per node after reorder and sync: %d, %v", len(page.Items), err)
	}
}

func TestCodexRouteAlertRecoveryMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	group := saveCodexFixtureGroup(t, s, "first", qualityModel)
	if err := s.saveCodexModelRoute(qualityModel, group); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	h := newHandler(s, false)
	status, calls := 500, 0
	h.responses.SetTransportOverride(relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(bytes.NewBufferString(`{"error":{"message":"fixture"}}`)), Request: r}, nil
	}))
	post := func() int {
		req := newWebJSON("/v1/chat/completions", `{"model":"gpt-5.5","messages":[{"role":"user","content":"fixture"}]}`)
		req.Header.Set("Authorization", "Bearer "+key)
		return callWeb(h, req, nil).Code
	}
	for episode := 1; episode <= 2; episode++ {
		status = 500
		for range 3 {
			post()
		}
		if post() != 503 || post() != 503 || calls != episode*4-1 {
			t.Fatal("expected local rejection after three upstream failures")
		}
		page, err := s.notificationFeed(0, 0, "exceptions")
		if err != nil || len(page.Items) != episode {
			t.Fatalf("expected one technical alert per freeze: episode %d, got %d, %v", episode, len(page.Items), err)
		}
		resetCodexRouteHealth(t, s, qualityModel, group)
		status = 400
		post()
		if calls != episode*4 {
			t.Fatal("unfrozen request did not reach upstream")
		}
	}
}
