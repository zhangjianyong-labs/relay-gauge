package relaygauge

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestCodexActiveRequestsSharedMySQL(t *testing.T) {
	localStore, remoteStore, _ := testNodePair(t)
	a, b := newHandler(localStore, false), newHandler(remoteStore, false)
	start := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Second)
	local := responses.RequestRecord{ID: "local", StartedAt: start, Model: "gpt-5", Protocol: "responses", Status: "running"}
	remote := responses.RequestRecord{ID: "remote", StartedAt: start.Add(-time.Second), Model: "gpt-5", Protocol: "chat_completions", Status: "running", StationID: 3, StationName: "测试站", GroupName: "线路", GroupID: 8, ReasoningCaptured: true, ReasoningEffort: stringPointer("high")}
	if err := a.workspace.recordCodexRequest(local); err != nil {
		t.Fatal(err)
	}
	a.activeRequests.update(local)
	if err := b.workspace.recordCodexRequest(remote); err != nil {
		t.Fatal(err)
	}
	cookie := &http.Cookie{Name: sessionCookie, Value: a.createSession()}
	read := func(scope string) []codexRelayRequestView {
		t.Helper()
		res := callWeb(a, httptest.NewRequest(http.MethodGet, "/api/codex/active-requests"+scope, nil), cookie)
		var result codexActiveRequestList
		if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &result) != nil {
			t.Fatalf("invalid snapshot, status %d", res.Code)
		}
		return result.Requests
	}
	remote.ReceivedBytes = 512
	b.activeRequests.update(remote)
	for _, scope := range []string{"", "?scope=current"} {
		if list := read(scope); len(list) != 1 || list[0].ID != local.ID {
			t.Fatal("snapshot included remote activity")
		}
	}
	res := callWeb(a, httptest.NewRequest(http.MethodGet, "/api/codex/overview", nil), cookie)
	var overview codexOverview
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &overview) != nil || overview.Active != 1 || overview.Total != 0 {
		t.Fatalf("active=%d history=%d", overview.Active, overview.Total)
	}
	// Keep the handler, session and activity hub alive during a failed read.
	localStore.connMu.Lock()
	conn := localStore.conn
	localStore.conn = nil
	localStore.connMu.Unlock()
	defer func() {
		localStore.connMu.Lock()
		localStore.conn = conn
		localStore.connMu.Unlock()
	}()
	if _, err := localStore.listCodexRequests(); err != errStoreUnavailable {
		t.Fatal("history read did not exercise the unavailable database")
	}
	if list := read(""); len(list) != 1 || list[0].ID != local.ID {
		t.Fatal("lost active request during database outage")
	}
	local.ReceivedBytes = 1234
	a.activeRequests.update(local)
	if list := read(""); len(list) != 1 || list[0].ReceivedBytes != 1234 {
		t.Fatal("lost local progress")
	}
}

func TestServiceNodeHistoryMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	now := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Second)
	codexOverviewFixture(t, a, "success-a", now.Add(-time.Hour), now, "success", codexOverviewTokens(42))
	codexOverviewFixture(t, b, "success-b", now.Add(-time.Second), now, "success", codexOverviewTokens(70))
	codexOverviewFixture(t, a, "active-a", now, time.Time{}, "running", nil)
	codexOverviewFixture(t, a, "lost", now, time.Time{}, "interrupted", nil)
	codexOverviewFixture(t, a, "error", now, now, "error", nil)
	codexOverviewFixture(t, a, "cancel", now, now, "disconnected", nil)
	if _, err := db.Exec(`INSERT INTO codex_relay_requests(id,model,group_name,started_at,finished_at,status) VALUES ('old','gpt-5','',?,?,'success')`, now, now); err != nil {
		t.Fatal(err)
	}
	a.node = "renamed"
	h := newHandler(a, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	get := func(path string, out any) {
		t.Helper()
		r := callWeb(h, httptest.NewRequest(http.MethodGet, "/api/codex/"+path, nil), cookie)
		if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), out) != nil {
			t.Fatalf("%s failed: %d", path, r.Code)
		}
	}
	for _, tc := range []struct {
		scope string
		want  int64
	}{{"", 6}, {"current", 4}} {
		var history codexRequestListResult
		if tc.scope == "" {
			get("requests", &history)
		} else {
			get("requests?scope=current", &history)
		}
		if history.Total != tc.want || int64(len(history.Requests)) != tc.want {
			t.Errorf("history %s: %d", tc.scope, history.Total)
		}
		var period codexPeriodResult
		path := "overview/period?period=all"
		if tc.scope != "" {
			path += "&scope=current"
		}
		get(path, &period)
		if period.Requests.Total != tc.want || period.Requests.Interrupted != 1 || period.Requests.Running != 0 {
			t.Errorf("period %s: %+v", tc.scope, period.Requests)
		}
	}
	var live codexOverview
	get("overview", &live)
	if live.Total != 4 || live.RPM != 1 || live.TPM != "42" {
		t.Errorf("local total=%d rpm=%d tpm=%s", live.Total, live.RPM, live.TPM)
	}
	var page codexMinuteRequestPage
	get("overview/minute?metric=rpm&minute="+now.Truncate(time.Minute).Format(time.RFC3339), &page)
	if page.Total != 1 || page.Requests[0].ID != "success-a" {
		t.Errorf("minute: %d", page.Total)
	}
}

func TestCodexPeerTerminalHistoryMySQL(t *testing.T) {
	a, b, _ := testNodePair(t)
	local, peer := historyReader(t, a), historyReader(t, b)
	const path = "/api/codex/requests?scope=all"
	for i, status := range []string{"success", "error", "disconnected"} {
		start := time.Now().UTC().Truncate(time.Microsecond).Add(time.Duration(i-4) * time.Second)
		r := responses.RequestRecord{ID: "case-" + status, StartedAt: start, Status: "running", Model: "gpt-5", Protocol: "responses", StationID: 3, StationName: "station", GroupID: 8, GroupName: "group"}
		if err := a.recordCodexRequest(r); err != nil {
			t.Fatal(err)
		}
		var active codexRequestListResult
		peer(path+"&status=running", true, 200, &active)
		if len(active.Requests) != 1 || active.Requests[0].ID != r.ID || active.Requests[0].InstanceID != a.nodeID || active.Requests[0].StationID != nil {
			t.Fatal("expected only the shared active base")
		}
		r.Status, r.FinishedAt = status, start.Add(100*time.Millisecond)
		if err := a.recordCodexRequest(r); err != nil {
			t.Fatal(err)
		}
		var here, there codexRequestListResult
		local(path, true, 200, &here)
		peer(path, true, 200, &there)
		if len(there.Requests) != i+1 || !reflect.DeepEqual(here.Requests, there.Requests) {
			t.Fatalf("peer terminal history differs after %s", status)
		}
		item := there.Requests[0]
		if item.ID != r.ID || item.Status != status || item.FinishedAt == nil || item.Model != r.Model || item.StationID == nil || *item.StationID != r.StationID || item.GroupID != r.GroupID {
			t.Fatalf("incomplete shared %s terminal", status)
		}
	}
}
