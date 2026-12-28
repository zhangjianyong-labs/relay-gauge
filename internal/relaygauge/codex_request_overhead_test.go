package relaygauge

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/responses"
)

// Compare whole proxy calls on a warm pool. Only the fixture and independent
// persistence checks use db; restart ends before the workbench history read.
func TestCodexRequestOverheadMySQL(t *testing.T) {
	db := newTestDatabase(t)
	s, meter := meteredRequestStore(t, db)
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	// Finish configuration setup on the work session and warm the request session.
	if err := s.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}

	var record responses.RequestRecord
	var calls int
	p := responses.NewProxy(s.authorizeCodexKey, func(_, model string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: "https://fixture.example/v1", Models: []string{model}, EgressMode: "direct"}, nil
	}, relayTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		var active bool
		if err := db.QueryRow(`SELECT status='active' AND finished_at IS NULL AND started_at=?
			FROM codex_relay_requests WHERE id=? AND node_id=?`, record.StartedAt, record.ID, s.nodeID).Scan(&active); err != nil || !active {
			t.Fatalf("missing accepted row before forwarding: %v", err)
		}
		const reply = `{"status":"completed","output":[],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}`
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Request: r,
			Body: io.NopCloser(strings.NewReader(reply))}, nil
	}))

	drain := func(name string) dbtraffic.Counts {
		t.Helper()
		sample := meter.Drain()
		c := sample.Total
		for _, row := range sample.Rows {
			if name != "restart" && (row.Business == "request_attempts" || row.Business == "routing" && row.Kind == "write") {
				t.Logf("%s %s/%s SQL=%d sent=%d received=%d", name, row.Business, row.Kind, row.SQL, row.Sent, row.Received)
			}
		}
		t.Logf("%s SQL=%d sent=%d received=%d both=%d connects=%d failed=%d",
			name, c.SQL, c.Sent, c.Received, c.Sent+c.Received, c.Connect, c.Failed)
		if c.SQL == 0 || c.Failed != 0 || c.Sent == 0 || c.Received == 0 {
			t.Fatalf("%s: incomplete measurement or failed SQL", name)
		}
		return c
	}

	yesterday := time.Now().UTC().Add(-24 * time.Hour)
	day := yesterday.Add(8 * time.Hour).Format(time.DateOnly)
	if _, err := db.Exec("INSERT INTO codex_daily_state(node_id,start_day,complete) VALUES(?,?,1)", s.nodeID, day); err != nil {
		t.Fatal(err)
	}
	var ordinary dbtraffic.Counts
	var group string
	expected := make(map[string]int)
	meter.Drain()
	for i, tc := range []struct {
		name       string
		retry      int
		historical bool
		extra      int64
	}{
		{"today", 0, false, 0},
		{"retry-1", 1, false, 2},
		{"retry-2", 2, false, 2},
		{"historical", 0, true, 1},
	} {
		p.SetRecorder(func(r responses.RequestRecord) error {
			// Move only the start across midnight; keep the proxy admission identity.
			if tc.historical {
				r.StartedAt = yesterday
			}
			record = r
			if err := s.recordCodexRequest(r); err != nil {
				t.Fatalf("%s: recorder failed: %v", tc.name, err)
			}
			return nil
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"gpt-5","input":[]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		if tc.retry != 0 {
			req.Header.Set("Idempotency-Key", "same-submit")
		}
		res := callWeb(p, req, nil)
		c := drain(tc.name)
		if res.Code != 200 || calls != i+1 || !record.Accepted() || record.Status != "success" ||
			record.RetryAttempt != 1 || (record.RetryGroup != "") != (tc.retry != 0) {
			t.Fatalf("%s: incorrect forwarding or terminal metadata", tc.name)
		}
		if c.Connect != 0 {
			t.Fatalf("%s: unexpected cold connection", tc.name)
		}
		if i == 0 {
			ordinary = c
		} else if c.SQL != ordinary.SQL+tc.extra || c.Sent <= ordinary.Sent || c.Received <= ordinary.Received {
			t.Fatalf("%s: expected %d extra SQL and additional traffic in both directions", tc.name, tc.extra)
		}
		if tc.retry == 1 {
			group = record.RetryGroup
			if err := s.recordCodexRequest(record); err != nil {
				t.Fatal(err)
			}
			drain("duplicate")
		}
		if tc.retry != 0 {
			var n int
			err := db.QueryRow("SELECT attempt_count FROM codex_relay_request_attempt_groups WHERE retry_group=?", group).Scan(&n)
			if err != nil || n != tc.retry || group != record.RetryGroup {
				t.Fatalf("%s: group count=%d: %v", tc.name, n, err)
			}
		}
		expected[record.ID] = tc.retry
		var ok bool
		if err := db.QueryRow(`SELECT status='success' AND finished_at IS NOT NULL AND total_tokens=12
			AND retry_attempt=? AND retry_group <=> NULLIF(?,'') FROM codex_relay_requests WHERE id=? AND node_id=?`,
			max(1, tc.retry), record.RetryGroup, record.ID, s.nodeID).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s: incorrect persisted result: %v", tc.name, err)
		}
		if err := db.QueryRow(`SELECT COUNT(*)=1 AND SUM(node_id=? AND start_day=? AND complete=? AND revision=published_revision+?)=1
			FROM codex_daily_state`, s.nodeID, day, !tc.historical, tc.historical).Scan(&ok); err != nil || !ok {
			t.Fatalf("%s: incorrect daily state: %v", tc.name, err)
		}
	}

	// Reopen the same target, not a newly enrolled database.
	s.close()
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	config := preflightTestTarget(t, db)
	config.Target, config.meter = s.target, meter
	meter.Drain()
	pool, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	restarted, err := startTestStoreOnNode(t, pool, config.Target, bytes.Repeat([]byte{73}, 32), s.nodeID)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.close()
	if drain("restart").Connect == 0 || restarted.authorizeCodexKey(key) != nil {
		t.Fatal("missing fresh connection or restored configuration")
	}
	rates := restarted.rates.snapshot(time.Now())
	if rates.RPM != 4 || rates.TPM != "48" {
		t.Fatalf("restart must restore four unique successful completions: RPM=%d TPM=%s", rates.RPM, rates.TPM)
	}
	var page codexRequestListResult
	historyReader(t, restarted)("/api/codex/requests?scope=current", true, 200, &page)
	if page.Total != 4 || len(page.Requests) != 4 {
		t.Fatal("expected four unique terminals")
	}
	for _, item := range page.Requests {
		n, ok := expected[item.ID]
		sameGroup := item.RetryGroup == nil && n == 0 || item.RetryGroup != nil && n != 0 && *item.RetryGroup == group
		if !ok || !sameGroup || item.RetryAttempt != max(1, n) || item.Status != "success" || item.TotalTokens == nil || *item.TotalTokens != 12 {
			t.Fatal("restart changed history or retry audit")
		}
		delete(expected, item.ID)
	}
}
