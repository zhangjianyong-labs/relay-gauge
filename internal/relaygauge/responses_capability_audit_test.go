package relaygauge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"relaygauge/internal/responses"
)

// Read the public history after each scenario. Do not depend on the ordering
// of concurrent parent and child records, or on the opaque request IDs.
func newResponsesAuditReader(t *testing.T, s *store) func(*testing.T, int32) []codexRelayRequestView {
	history := historyReader(t, s)
	seen := map[string]bool{}
	return func(t *testing.T, count int32) []codexRelayRequestView {
		t.Helper()
		var page codexRequestListResult
		history("/api/codex/requests?scope=all&page_size=50", true, http.StatusOK, &page)
		if len(page.Requests) != len(seen)+int(count) || page.Total != int64(len(page.Requests)) {
			t.Fatalf("terminal records=%d, previously seen=%d, expected new=%d", page.Total, len(seen), count)
		}
		var fresh []codexRelayRequestView
		for _, row := range page.Requests {
			if seen[row.ID] {
				continue
			}
			if row.ID == "" || row.FinishedAt == nil {
				t.Fatal("incomplete terminal record")
			}
			seen[row.ID] = true
			fresh = append(fresh, row)
		}
		if len(fresh) != int(count) {
			t.Fatalf("distinct new records=%d, want %d", len(fresh), count)
		}
		return fresh
	}
}

func TestResponsesCapabilityAuditMySQL(t *testing.T) {
	s, db := openRelayTestStore(t)
	const model = "gpt-6.2-astra"
	primary := saveCodexFixtureGroup(t, s, "capability-primary", model)
	backup := saveCodexFixtureGroup(t, s, "capability-backup", model)
	for _, group := range []int64{primary, backup} {
		saveCodexRoutePassingWork(t, s, db, group, model)
	}
	if err := s.saveCodexModelChannels(model, []int64{primary, backup}); err != nil {
		t.Fatal(err)
	}
	key, _, err := s.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	h := newHandler(s, false)
	readAudit := newResponsesAuditReader(t, s)
	for _, tc := range []struct {
		name, fields, effort string
		status               int
	}{
		{"unset", "", "", http.StatusOK},
		{"summary_only", `,"reasoning":{"summary":"auto"}`, "", http.StatusOK},
		{"explicit", `,"reasoning":{"effort":"max"}`, "max", http.StatusOK},
		{"capabilities", `,"reasoning":{"effort":"disabled"},"text":{"verbosity":"high"},"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`, "disabled", http.StatusOK},
		{"reject_effort", `,"reasoning":{"effort":"xhigh"},"stream":true`, "xhigh", http.StatusBadRequest},
		{"reject_verbosity", `,"text":{"verbosity":"high"}`, "", http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"gpt-6.2-astra","input":"synthetic"` + tc.fields + `}`
			calls := 0
			h.responses.SetTransportOverride(relayTestTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				got, err := io.ReadAll(r.Body)
				if err != nil || string(got) != body {
					t.Error("upstream payload differs from inbound request")
				}
				if r.Method != http.MethodPost || r.URL.String() != "https://capability-primary.fixture.example/v1/responses" {
					t.Error("unexpected channel or endpoint")
				}
				reply := `{"status":"completed","output":[],"usage":{"input_tokens":100000,"input_tokens_details":{"cached_tokens":0},"output_tokens":10000,"total_tokens":110000}}`
				if tc.status == http.StatusBadRequest {
					reply = `{"error":{"code":"unsupported_value","param":"reasoning.effort"}}`
				} else if tc.status == http.StatusUnprocessableEntity {
					reply = `{"error":{"code":"unsupported_parameter","param":"text.verbosity"}}`
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
			}))
			req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			result := callWeb(h, req, nil)
			var response struct {
				Status string
				Error  struct{ Code string }
			}
			if result.Code != tc.status || json.Unmarshal(result.Body.Bytes(), &response) != nil || calls != 1 {
				t.Fatalf("HTTP %d, upstream attempts=%d", result.Code, calls)
			}
			row := readAudit(t, 1)[0]
			if row.Model != model || row.GroupID != primary || row.RetryAttempt != 1 ||
				row.UpstreamRequest == nil || row.UpstreamRequest.HTTPStatus != tc.status {
				t.Fatal("missing terminal record for selected route and upstream attempt")
			}
			if !row.ReasoningEffortRecorded || (row.ReasoningEffort == nil) != (tc.effort == "") ||
				row.ReasoningEffort != nil && *row.ReasoningEffort != tc.effort {
				t.Error("recorded effort differs from inbound request")
			}
			if tc.status != http.StatusOK {
				if response.Error.Code != "upstream_capability_rejected" || row.Status != "error" || row.FailureKind != "upstream_http" {
					t.Error("capability rejection lost client code or HTTP failure classification")
				}
				checkMissingUsage(t, row)
				return
			}
			if response.Status != "completed" || row.Status != "success" || row.FailureKind != "success" ||
				row.TotalTokens == nil || *row.TotalTokens != 110000 ||
				row.Estimate == nil || row.Estimate.Amount == nil || *row.Estimate.Amount != "1.2" {
				t.Error("incorrect success classification, usage or estimate")
			}
		})
	}
}

func checkMissingUsage(t *testing.T, row codexRelayRequestView) {
	t.Helper()
	if row.InputTokens != nil || row.OutputTokens != nil || row.TotalTokens != nil || row.CachedTokens != nil ||
		row.Estimate == nil || row.Estimate.Amount != nil || row.Estimate.Reason == nil || *row.Estimate.Reason != "usage_missing" {
		t.Error("request without usage should have no estimate")
	}
}

// Exercise the incomplete spawn -> reconnect -> spawn -> wait flow from
// checkAstraTools, with a distinct synthetic usage and upstream ID per step.
func serveAgentAudit(t *testing.T, w http.ResponseWriter, r *http.Request, body []byte, parents *atomic.Int32) {
	w.Header().Set("Content-Type", "text/event-stream")
	finish := func(id, item string, input int) {
		w.Header().Set(responses.NewAPIRequestIDHeader, id)
		fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\n", item)
		if input != 0 {
			fmt.Fprintf(w, `data: {"type":"response.completed","response":{"id":%q,"usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":100},"output_tokens":30,"total_tokens":%d}}}`+"\n\n", id, input, input+30)
		}
	}
	if r.Header.Get("X-OpenAI-Subagent") != "" {
		finish("child", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"child-ok"}]}`, 4000)
		return
	}
	const spawn = `{"type":"function_call","namespace":"collaboration","name":"spawn_agent","call_id":"spawn","arguments":"{\"task_name\":\"check\",\"message\":\"fixture-worker\",\"fork_turns\":\"none\"}"}`
	switch parents.Add(1) {
	case 1:
		finish("cut", spawn, 0)
	case 2:
		finish("spawn", spawn, 1000)
	case 3:
		finish("wait", `{"type":"function_call","namespace":"collaboration","name":"wait_agent","call_id":"wait","arguments":"{\"timeout_ms\":10000}"}`, 2000)
	case 4:
		if !bytes.Contains(body, []byte("child-ok")) {
			t.Error("parent missing recovered child result")
		}
		finish("final", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"relaygauge-ok"}]}`, 3000)
	default:
		t.Error("unexpected parent request")
		w.WriteHeader(http.StatusBadRequest)
	}
}

func checkAgentAudit(t *testing.T, rows []codexRelayRequestView) {
	t.Helper()
	// Example: (900 uncached × 2 + 100 cached × 1 + 30 output × 5) / 1M = 0.00205 USD.
	want := map[string]struct {
		input    int64
		estimate string
	}{
		"cut":   {0, ""},
		"spawn": {1000, "0.00205"},
		"wait":  {2000, "0.00405"},
		"final": {3000, "0.00605"},
		"child": {4000, "0.00805"},
	}
	groups := map[string]string{}
	for _, row := range rows {
		if row.UpstreamRequest == nil || row.UpstreamRequest.HTTPStatus != http.StatusOK ||
			row.RetryGroup == nil || *row.RetryGroup == "" || row.Estimate == nil {
			t.Fatal("missing agent request audit metadata")
		}
		id := row.UpstreamRequest.ID
		step, ok := want[id]
		if !ok {
			t.Fatal("unexpected or duplicate agent audit step")
		}
		delete(want, id)
		groups[id] = *row.RetryGroup
		attempt := 1
		if id == "spawn" {
			attempt = 2
		}
		if row.RetryAttempt != attempt {
			t.Errorf("%s: correlated CLI attempt=%d, want %d", id, row.RetryAttempt, attempt)
		}
		if id == "cut" {
			if row.Status != "error" || row.FailureKind != "stream_interrupted" {
				t.Error("incorrect interrupted request classification")
			}
			checkMissingUsage(t, row)
			continue
		}
		if row.Status != "success" || row.FailureKind != "success" ||
			row.InputTokens == nil || *row.InputTokens != step.input || row.CachedTokens == nil || *row.CachedTokens != 100 ||
			row.OutputTokens == nil || *row.OutputTokens != 30 || row.TotalTokens == nil || *row.TotalTokens != step.input+30 ||
			row.Estimate.Amount == nil || *row.Estimate.Amount != step.estimate {
			t.Errorf("%s: incorrect terminal usage or estimate", id)
		}
	}
	if len(want) != 0 || groups["cut"] != groups["spawn"] {
		t.Fatal("missing steps or lost reconnect correlation")
	}
}
