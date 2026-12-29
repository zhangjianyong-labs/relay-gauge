package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relaygauge/internal/responses"
)

func saveCodexRouteTestWork(t *testing.T, db *sql.DB, groupID int64, model, createdAt string) int64 {
	t.Helper()
	result, err := db.ExecContext(t.Context(), `INSERT INTO runs (station_id, station_name, base_url, model, created_at, status, html)
		SELECT s.id, s.name, s.base_url, ?, ?, 'success', '<svg/>'
		FROM station_groups g JOIN stations s ON s.id = g.station_id WHERE g.id = ?`, model, createdAt, groupID)
	if err != nil {
		t.Fatal(err)
	}
	runID, err := result.LastInsertId()
	if err != nil || runID <= 0 {
		t.Fatalf("failed to insert a successful detection run for group %d: %d, %v", groupID, runID, err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO run_groups (run_id, group_id, group_name)
		SELECT ?, id, name FROM station_groups WHERE id = ?`, runID, groupID); err != nil {
		t.Fatal(err)
	}
	return runID
}

func saveCodexRoutePassingWork(t *testing.T, s *store, db *sql.DB, groupID int64, model string) {
	t.Helper()
	runID := saveCodexRouteTestWork(t, db, groupID, model, "2026-12-07T00:00:00Z")
	if err := s.saveDetectionJudgment(runID, "pass"); err != nil {
		t.Fatal(err)
	}
}

func TestCodexRouteReviewAndAvailabilityMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	s, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	const otherModel = "gpt-5.5"
	first := saveCodexFixtureGroup(t, s, "route-first", model, otherModel)
	second := saveCodexFixtureGroup(t, s, "route-second", model)
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}

	call := func(req *http.Request, status int, message string) []byte {
		t.Helper()
		res := callWeb(h, req, cookie)
		if res.Code != status || !strings.Contains(res.Body.String(), message) {
			t.Fatalf("%s %s = %d %s, want %d containing %q", req.Method, req.URL, res.Code, res.Body, status, message)
		}
		return res.Body.Bytes()
	}
	save := func(path, model string, groupID int64, status int, message string) {
		t.Helper()
		call(newWebJSON(path, fmt.Sprintf(`{"model":%q,"group_id":%d}`, model, groupID)), status, message)
	}
	judge := func(runID int64, verdict string) {
		t.Helper()
		call(newWebJSON(fmt.Sprintf("/api/runs/%d/judgment", runID), fmt.Sprintf(`{"judgment":%q}`, verdict)), http.StatusOK, "")
	}
	requireSaved := func(groupID int64) {
		t.Helper()
		body := call(httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), http.StatusOK, "")
		var result struct {
			Routes []responsesRoute `json:"routes"`
		}
		if err := json.Unmarshal(body, &result); err != nil {
			t.Fatal(err)
		}
		if groupID == 0 {
			if result.Routes == nil || len(result.Routes) != 0 {
				t.Fatalf("empty routes = %s", body)
			}
		} else if len(result.Routes) != 1 || result.Routes[0].Model != model || result.Routes[0].GroupID != groupID {
			t.Fatalf("saved routes = %s, want %s at group %d", body, model, groupID)
		}
	}

	// Reviews are not required for either route editor.
	saveCodexRoutePassingWork(t, s, db, first, otherModel)
	saveCodexRoutePassingWork(t, s, db, second, model)
	save("/api/codex/routes", model, first, http.StatusOK, "")
	save("/api/codex/relay-group", model, first, http.StatusOK, "")
	// The legacy group-wide endpoint still validates every model.
	call(newWebJSON("/api/codex/relay-group", fmt.Sprintf(`{"group_id":%d}`, first)), http.StatusOK, "")
	requireCodexRoutes(t, s, map[string]int64{model: first, otherModel: first})
	if err := s.deleteResponsesRoute(otherModel); err != nil {
		t.Fatal(err)
	}
	requireSaved(first)

	older := saveCodexRouteTestWork(t, db, first, model, "2026-12-07T02:00:00+02:00")
	judge(older, "pass")
	newer := saveCodexRouteTestWork(t, db, first, model, "2026-12-07T00:00:01Z")
	save("/api/codex/routes", model, first, http.StatusOK, "")
	requireSaved(first)
	judge(newer, "fail")
	call(httptest.NewRequest(http.MethodGet, "/api/codex/relay-settings", nil), http.StatusOK, fmt.Sprintf(`"%s":"fail"`, model))
	call(newWebJSON("/api/codex/routes", fmt.Sprintf(`{"model":%q,"channels":[%d,%d],"preview":true}`, model, first, second)), http.StatusOK, fmt.Sprintf(`"avoiding":[%d]`, first))
	judge(older, "pass")
	save("/api/codex/routes", model, first, http.StatusOK, "")

	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.responsesUpstream(key, model); !errors.Is(err, responses.ErrQualityUnavailable) {
		t.Fatalf("routing after a failed review returned %v", err)
	}
	catalog, err := s.responsesUpstream(key, "")
	if err != nil || len(catalog.Models) != 0 {
		t.Fatalf("catalog after a failed review = %v, error %v", catalog.Models, err)
	}

	unsupported := saveCodexRouteTestWork(t, db, second, otherModel, "2026-12-07T00:00:02Z")
	judge(unsupported, "pass")
	save("/api/codex/routes", otherModel, second, http.StatusBadRequest, "不支持该模型")
	save("/api/codex/routes", model, second, http.StatusOK, "")
	requireSaved(second)

	if _, err := db.ExecContext(t.Context(), "UPDATE station_group_secrets SET ciphertext = '' WHERE group_id = ?", second); err != nil {
		t.Fatal(err)
	}
	save("/api/codex/routes", model, second, http.StatusBadRequest, "专用 Key 不可用")
	settings := requireCodexRoutes(t, s, map[string]int64{model: second})
	if len(settings.Groups) != 2 {
		t.Fatal("数据库损坏时不能部分替换本节点目录")
	}
	configClient(t, s)(syncURL, "{}", 503)
	upstream, err := s.responsesUpstream(key, model)
	if err != nil || upstream.GroupID != second || upstream.APIKey != "route-second-secret" || upstream.BeforeSend(t.Context()) != nil {
		t.Fatal("同步失败后应保留之前完整有效的凭据和路线")
	}
	requireSaved(second)

	del := newWebJSON("/api/codex/routes", fmt.Sprintf(`{"model":%q}`, model))
	del.Method = http.MethodDelete
	call(del, http.StatusOK, "")
	requireSaved(0)
	if err := s.authorizeCodexKey(key); err != nil {
		t.Fatal("route changes invalidated the client key", err)
	}
}

// Clearing the last migrated route must also survive a restart with the old group still configured.
func TestResponsesLegacyGroupAfterRouteRemoval(t *testing.T) {
	s, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	group := saveCodexFixtureGroup(t, s, "original", model)
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE codex_relay_settings SET group_id = ? WHERE id = 1", group); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := s.bootstrapCodexRelay(dir); err != nil {
		t.Fatal(err)
	}
	configClient(t, s)(syncURL, "{}", 200)
	if _, err := s.responsesUpstream(key, model); err != nil {
		t.Fatal(err)
	}
	if err := s.saveCodexModelRoute("gpt-5-not-in-group", group); err == nil || !strings.Contains(err.Error(), "Codex CLI 目录元数据") {
		t.Fatal("accepted model missing from group")
	}
	if err := s.deleteResponsesRoute(model); err != nil {
		t.Fatal(err)
	}
	if err := s.bootstrapCodexRelay(dir); err != nil {
		t.Fatal(err)
	}
	items, err := s.listResponsesRoutes()
	if err != nil || len(items) != 0 {
		t.Fatalf("routes after removal = %v, %v", items, err)
	}
	if _, err := s.responsesUpstream(key, model); !errors.Is(err, responses.ErrUnconfigured) {
		t.Fatalf("reactivated legacy group after removal: %v", err)
	}
}

func TestCodexRouteCredentials(t *testing.T) {
	h := newTestHandler(t, nil, "admin", false)
	h.responses = &responses.Proxy{}
	cookie := webLoginCookie(t, callWeb(h, newWebJSON("/api/login", `{"password":"admin"}`), nil))
	if res := callWeb(h, httptest.NewRequest(http.MethodGet, "/v1/models", nil), cookie); res.Code != http.StatusUnauthorized {
		t.Fatalf("workbench session read catalog: %d", res.Code)
	}
	req := newWebJSON("/api/codex/routes", `{"model":"gpt-5","group_id":1}`)
	req.Header.Set("Authorization", "Bearer client")
	if res := callWeb(h, req, nil); res.Code != http.StatusUnauthorized {
		t.Fatalf("client key wrote a route: %d", res.Code)
	}
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		req := newWebJSON("/api/codex/routes", `{"model":"gpt-5","group_id":1}`)
		req.Method = method
		req.Header.Set("Origin", "https://other.example")
		if res := callWeb(h, req, cookie); res.Code != http.StatusForbidden {
			t.Fatalf("cross-origin %s: %d", method, res.Code)
		}
	}
}

func TestCodexOrderedChannelsSkipFrozenPrimary(t *testing.T) {
	parallelDatabaseTest(t)
	db := newTestDatabase(t)
	s, meter := meteredRequestStore(t, db)
	const model = "gpt-6.3-astra"
	first := saveCodexFixtureGroup(t, s, "ordered-first", model)
	second := saveCodexFixtureGroup(t, s, "ordered-second", model)
	// Passing a review must not move a later channel ahead of the unreviewed first one.
	saveCodexRoutePassingWork(t, s, db, second, model)
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	resp := callWeb(h, newWebJSON("/api/codex/routes", fmt.Sprintf(`{"model":%q,"channels":[%d,%d]}`, model, first, second)), cookie)
	if resp.Code != http.StatusOK {
		t.Fatalf("save ordered channels = %d %s", resp.Code, resp.Body)
	}
	meter.Drain()
	resp = callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/routes", nil), cookie)
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), `"channels"`) {
		t.Fatalf("ordered route response = %d %s", resp.Code, resp.Body)
	}
	upstream, err := s.responsesUpstream(key, model)
	if err != nil || upstream.GroupID != first || upstream.Health == nil {
		t.Fatalf("primary selection before health failures = group %d, callback %v, error %v", upstream.GroupID, upstream.Health != nil, err)
	}
	if upstream.BeforeSend(t.Context()) != nil {
		t.Fatal("unreviewed primary was not authorized")
	}
	for range 3 {
		upstream.Health(responses.HealthResult{Outcome: "error", Kind: "connect"})
	}
	// A successful request clears the rolling counter but cannot shorten an active cooldown.
	upstream.Health(responses.HealthResult{Outcome: "success"})
	if until, reason := s.codexRouteFreeze(model, first); until.IsZero() || reason != "connect" {
		t.Fatal("late success cleared the primary cooldown")
	}
	if upstream.BeforeSend == nil || !errors.Is(upstream.BeforeSend(t.Context()), responses.ErrUnavailable) {
		t.Fatal("a channel frozen after selection must be rejected before sending")
	}
	backupAttempt, err := upstream.Backup()
	if err != nil || backupAttempt.GroupID != second || backupAttempt.BeforeSend(t.Context()) != nil {
		t.Fatal("available backup was not authorized")
	}
	if got := meter.Drain().Total; got.SQL != 0 || got.Received != 0 || got.Sent != 0 {
		t.Fatalf("selection, health or recheck used MySQL: SQL=%d received=%d sent=%d", got.SQL, got.Received, got.Sent)
	}
	backup, err := s.responsesUpstream(key, model)
	if err != nil || backup.GroupID != second || backup.RoutePosition != 2 || !backup.RouteSwitched {
		t.Fatalf("ordered selection = group %d position %d switched %t error %v", backup.GroupID, backup.RoutePosition, backup.RouteSwitched, err)
	}
	if err := s.saveCodexModelChannels(model, []int64{second, first}); err != nil {
		t.Fatal(err)
	}
	if until, _ := s.codexRouteFreeze(model, first); until.IsZero() {
		t.Fatal("reordering cleared the primary cooldown")
	}
	if err := s.saveCodexModelChannels(model, []int64{second}); err != nil {
		t.Fatal(err)
	}
	if err := s.saveCodexModelChannels(model, []int64{first, second}); err != nil {
		t.Fatal(err)
	}
	if current, err := s.responsesUpstream(key, model); err != nil || current.GroupID != first || current.Health == nil {
		t.Fatalf("re-added channel should start healthy: group=%d error=%v", current.GroupID, err)
	}
	for range 3 {
		upstream.Health(responses.HealthResult{Outcome: "error", Kind: "connect"})
	}
	if current, err := s.responsesUpstream(key, model); err != nil || current.GroupID != first {
		t.Fatalf("late failures affected a re-added channel: group=%d error=%v", current.GroupID, err)
	}
	// Only an actual failed destination, not merely requesting a backup,
	// can disqualify an otherwise healthy primary for the outage alert.
	activateTestEndpoints(t, s)
	s.endpointCheck = func(context.Context, string) error { return context.DeadlineExceeded }
	primary, err := s.responsesUpstream(key, model)
	if err != nil || primary.Backup == nil || !errors.Is(primary.Prepare(t.Context()), responses.ErrUnavailable) {
		t.Fatal("expected a failed primary and one backup opportunity")
	}
	fallback, err := primary.Backup()
	if err != nil || fallback.GroupID != second {
		t.Fatal("backup must exclude the rejected primary")
	}
	meter.Drain()
	freezeCodexRouteForTest(t, s, model, second)
	if !errors.Is(fallback.BeforeSend(t.Context()), responses.ErrUnavailable) || fallback.NotifyUnavailable == nil {
		t.Fatal("frozen backup must be rejected at send time")
	}
	if got := meter.Drain().Total; got.SQL != 0 || got.Received != 0 || got.Sent != 0 {
		t.Fatal("backup rejection accessed MySQL")
	}
	if err := fallback.NotifyUnavailable(); err != nil {
		t.Fatal(err)
	}
	if feed, err := s.notificationFeed(0, 0, "exceptions"); err != nil || len(feed.Items) != 1 || feed.Items[0].Event != "route_unavailable" {
		t.Fatal("a rejected primary cannot suppress the final backup outage alert")
	}
	freezeCodexRouteForTest(t, s, model, first)
	meter.Drain()
	if none, err := s.responsesUpstream(key, model); !errors.Is(err, responses.ErrUnavailable) || none.NotifyUnavailable == nil {
		t.Fatal("all frozen channels must reject without forwarding")
	}
	if got := meter.Drain().Total; got.SQL != 0 || got.Received != 0 || got.Sent != 0 {
		t.Fatal("unavailable route selection accessed MySQL")
	}
}
