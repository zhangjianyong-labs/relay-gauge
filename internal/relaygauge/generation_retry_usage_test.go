package relaygauge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"relaygauge/internal/openai"
)

type retryUsageDetail struct {
	Attempts []struct {
		openai.TokenUsage
		Amount *string `json:"estimate_amount"`
	} `json:"attempts"`
	Metrics   openai.Metrics `json:"metrics"`
	RequestID string         `json:"upstream_request_id"`
	Amount    string         `json:"estimate_amount"`
	Input     string         `json:"input_amount"`
	Output    string         `json:"output_amount"`
	Cache     string         `json:"cache_amount"`
	Note      string         `json:"estimate_note"`
}

func retryUsageHistory(t *testing.T, status string, reports ...string) retryUsageDetail {
	t.Helper()
	entry, peer, _ := testNodePair(t)
	autoSettingsAPI(t, entry, fmt.Sprintf(`,"auto_pelican_enabled":true,"auto_pelican_retry_count":%d`, len(reports)-1))
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(calls.Add(1))
		if n > len(reports) {
			t.Error("unexpected extra request")
			return
		}
		body := "not an animation"
		if n == len(reports) && status == "success" {
			body = "<html><svg></svg></html>"
		}
		w.Header().Set("X-Request-Id", fmt.Sprintf("attempt-%d", n))
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", body)
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"usage\":%s}}\n\n", reports[n-1])
	}))
	t.Cleanup(server.Close)
	t.Cleanup(entry.close)
	const model = "gpt-5.4"
	f := requestRetryFixture{entry: entry, url: server.URL}
	f.record(t, f.station(t, "retry"), model)
	run := waitRequestRetryResults(t, peer, map[string]string{model: status})[0]
	handler := newTestHandler(t, peer, "retry-detail", false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	resp := callWeb(handler, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/runs/%d/details", run.ID), nil), cookie)
	var detail retryUsageDetail
	if resp.Code != http.StatusOK || json.Unmarshal(resp.Body.Bytes(), &detail) != nil || int(calls.Load()) != len(reports) || detail.RequestID != fmt.Sprintf("attempt-%d", len(reports)) {
		t.Fatalf("history status=%d calls=%d request=%q", resp.Code, calls.Load(), detail.RequestID)
	}
	return detail
}

func TestGenerationRetryUsageMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	// Both calls are below the long-context threshold even though their sum isn't.
	d := retryUsageHistory(t, "success",
		`{"input_tokens":150000,"input_tokens_details":{"cached_tokens":0},"output_tokens":10,"total_tokens":150010}`,
		`{"input_tokens":150000,"input_tokens_details":{"cached_tokens":0},"output_tokens":20,"total_tokens":150020}`)
	m := d.Metrics
	if m.InputTokens == nil || *m.InputTokens != 300000 || m.CachedTokens == nil || *m.CachedTokens != 0 ||
		m.OutputTokens == nil || *m.OutputTokens != 30 || m.TotalTokens == nil || *m.TotalTokens != 300030 ||
		d.Input != "0.75" || d.Cache != "0" || d.Output != "0.00045" || d.Amount != "0.75045" {
		t.Fatalf("two short requests: input=%q cache=%q output=%q total=%q", d.Input, d.Cache, d.Output, d.Amount)
	}
}

func TestGenerationRetryPartialUsageMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	const known = `{"input_tokens":80,"input_tokens_details":{"cached_tokens":0},"output_tokens":10,"total_tokens":90}`
	for i, usage := range [][2]string{{known, "null"}, {"null", known}} {
		t.Run(fmt.Sprintf("known-attempt-%d", i+1), func(t *testing.T) {
			parallelDatabaseTest(t)
			d := retryUsageHistory(t, "success", usage[0], usage[1])
			if len(d.Attempts) != 2 {
				t.Fatal("missing per-attempt usage")
			}
			a, b := d.Attempts[i], d.Attempts[1-i]
			if a.InputTokens == nil || *a.InputTokens != 80 || a.OutputTokens == nil || *a.OutputTokens != 10 ||
				a.TotalTokens == nil || *a.TotalTokens != 90 || a.CachedTokens == nil || *a.CachedTokens != 0 ||
				a.Amount == nil || *a.Amount != "0.00035" || b.Amount != nil || b.TotalTokens != nil {
				t.Fatal("known attempt lost or unknown attempt priced")
			}
			m := d.Metrics
			if m.InputTokens != nil || m.CachedTokens != nil || m.OutputTokens != nil || m.TotalTokens != nil ||
				d.Amount != "" || d.Input != "" || d.Output != "" || d.Cache != "" ||
				!strings.Contains(d.Note, "总额未知") || !strings.Contains(d.Note, "0.00035 USD") {
				t.Fatalf("partial usage must not imply a total: %q (%s)", d.Amount, d.Note)
			}
		})
	}
	t.Run("exhausted with partial reports", func(t *testing.T) {
		parallelDatabaseTest(t)
		d := retryUsageHistory(t, "error", `{"output_tokens":7}`, `{"input_tokens":0,"input_tokens_details":{"cached_tokens":0},"output_tokens":0,"total_tokens":0}`, `{"output_tokens":3}`)
		if len(d.Attempts) != 3 || d.Attempts[1].Amount == nil || *d.Attempts[1].Amount != "0" ||
			d.Amount != "" || d.Metrics.OutputTokens == nil || *d.Metrics.OutputTokens != 10 || d.Metrics.InputTokens != nil ||
			!strings.Contains(d.Note, "总额未知") || !strings.Contains(d.Note, "输出 7") {
			t.Fatalf("partial reports after exhaustion: %q (%s)", d.Amount, d.Note)
		}
	})
}
