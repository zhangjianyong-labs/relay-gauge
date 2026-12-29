package relaygauge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
	"relaygauge/internal/responses/catalogtest"
)

func TestResponsesCodexCLI(t *testing.T) {
	bin := os.Getenv("RELAYGAUGE_TEST_CODEX")
	if bin == "" {
		t.Skip("set RELAYGAUGE_TEST_CODEX to the codex executable")
	}
	if os.Getenv("PELICAN_TEST_MYSQL_SOCKET") == "" {
		t.Fatal("Codex acceptance requires a disposable MySQL socket")
	}
	version := codexCLIVersionNumber(fixtureCLIVersion(t, bin))
	store, db := openRelayTestStore(t)
	const model = "gpt-6.3-astra"
	const catalogFixtureModel = "gpt-5.5"
	const groupKey = "fixture-dedicated"
	const gateway = "https://fixture.example/v1"
	conn, err := store.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: "https://fixture.example", BaseURL: gateway, Name: "fixture", AccountID: "42", Session: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	group, err := store.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: conn.ID, Revision: conn.Revision, RemoteID: "remote", RemoteKeyID: "dedicated", Name: "selected", Model: model, Models: []string{model, catalogFixtureModel}, APIKey: groupKey, Multiplier: 1, StableID: true})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	h := newHandler(store, false)
	if err := store.bootstrapCodexRelay(dir); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{"group_id":%d,"client_key":"fixture-client"}`, group.ID)
	if err := os.WriteFile(filepath.Join(dir, "codex-relay.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.bootstrapCodexRelay(dir); err != nil {
		t.Fatal(err)
	}
	configClient(t, store)(syncURL, "{}", 200)
	readAudit := newResponsesAuditReader(t, store)
	for _, tc := range []struct {
		name    string
		calls   int32
		success bool
		reject  int
	}{
		{"text", 1, true, 0}, {"tool", 2, true, 0}, {"badkey", 0, false, 0},
		{"failed", 1, false, 0}, {"incomplete", 1, false, 0}, {"cut", 1, false, 0},
		{"reject_400", 1, false, http.StatusBadRequest},
		{"reject_422", 1, false, http.StatusUnprocessableEntity},
		{"agent_recovery", 5, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agentRecovery := tc.name == "agent_recovery"
			var calls, inbound, parents atomic.Int32
			// A unique marker per HTTP arrival distinguishes a CLI reconnect from
			// proxy replay even when both payloads are byte-for-byte identical.
			var pending sync.Map
			var rejectedEffort atomic.Value
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				want, found := pending.LoadAndDelete(r.Header.Get("X-Fixture-Inbound"))
				body, readErr := io.ReadAll(r.Body)
				if !found || readErr != nil || want != sha256.Sum256(body) {
					t.Error("unmatched, replayed or modified inbound request")
				}
				var req struct {
					Model  string `json:"model"`
					Stream bool   `json:"stream"`
					Store  *bool  `json:"store"`
					Input  []struct {
						Type    string `json:"type"`
						Role    string `json:"role"`
						Content []struct {
							Type string `json:"type"`
							Text string `json:"text"`
						} `json:"content"`
						CallID string          `json:"call_id"`
						Output json.RawMessage `json:"output"`
					} `json:"input"`
					Tools             json.RawMessage `json:"tools"`
					ToolChoice        *string         `json:"tool_choice"`
					ParallelToolCalls *bool           `json:"parallel_tool_calls"`
					Reasoning         struct {
						Summary *string `json:"summary"`
						Effort  string  `json:"effort"`
					} `json:"reasoning"`
				}
				decodeErr := json.Unmarshal(body, &req)
				hasUserText := false
				for _, item := range req.Input {
					if item.Type != "message" || item.Role != "user" {
						continue
					}
					for _, part := range item.Content {
						if part.Type == "input_text" && part.Text != "" {
							hasUserText = true
						}
					}
				}
				validTools := len(req.Tools) == 0 || string(req.Tools) == "null"
				if len(req.Tools) > 0 {
					var tools []json.RawMessage
					validTools = json.Unmarshal(req.Tools, &tools) == nil
				}
				if r.Header.Get("Authorization") != "Bearer "+groupKey || r.URL.Path != "/v1/responses" || decodeErr != nil ||
					req.Model != model || !req.Stream || req.Store != nil && *req.Store || !hasUserText || !validTools ||
					req.ToolChoice != nil && *req.ToolChoice != "auto" || req.ParallelToolCalls != nil && !*req.ParallelToolCalls ||
					req.Reasoning.Summary != nil && *req.Reasoning.Summary != "auto" {
					t.Error("Codex upstream request did not match the Responses base shape")
					w.WriteHeader(400)
					return
				}
				if tc.reject != 0 {
					rejectedEffort.Store(req.Reasoning.Effort)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.reject)
					io.WriteString(w, `{"error":{"code":"unsupported_value","param":"reasoning.effort"}}`)
					return
				}
				if agentRecovery {
					serveAgentAudit(t, w, r, body, &parents)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				event := func(data string) {
					fmt.Fprintf(w, "data: %s\n\n", data)
					w.(http.Flusher).Flush()
				}
				event(`{"type":"response.created","response":{"id":"resp_fixture"}}`)
				switch tc.name {
				case "cut":
					return
				case "failed":
					event(`{"type":"response.failed","response":{"id":"resp_fixture","error":{"code":"invalid_prompt","message":"fixture rejected prompt"}}}`)
					return
				case "incomplete":
					event(`{"type":"response.incomplete","response":{"id":"resp_fixture","incomplete_details":{"reason":"content_filter"}}}`)
					return
				case "tool":
					if n == 1 {
						offered := false
						var tools []struct {
							Name string `json:"name"`
						}
						if err := json.Unmarshal(req.Tools, &tools); err != nil {
							t.Errorf("decode tools: %v", err)
						}
						for _, tool := range tools {
							if tool.Name == "exec_command" {
								offered = true
							}
						}
						if !offered {
							t.Error("CLI did not offer exec_command")
						}
						event(`{"type":"response.output_item.done","item":{"type":"function_call","name":"exec_command","call_id":"fixture-call","arguments":"{\"cmd\":\"printf relaygauge-tool-ok\"}"}}`)
						event(`{"type":"response.completed","response":{"id":"resp_tool"}}`)
						return
					}
					found := false
					for _, item := range req.Input {
						if item.Type == "function_call_output" && item.CallID == "fixture-call" && strings.Contains(string(item.Output), "relaygauge-tool-ok") {
							found = true
						}
					}
					if !found {
						t.Error("CLI did not return the matching tool output")
					}
				}
				event(`{"type":"response.output_item.added","item":{"type":"message","role":"assistant","id":"msg_1","content":[]}}`)
				event(`{"type":"response.output_text.delta","delta":"relaygauge-"}`)
				event(`{"type":"response.output_text.delta","delta":"ok"}`)
				event(`{"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"relaygauge-ok"}]}}`)
				event(`{"type":"response.completed","response":{"id":"resp_fixture","usage":{"input_tokens":3,"input_tokens_details":{"cached_tokens":0},"output_tokens":2,"total_tokens":5,"cost":0.001,"currency":"USD"}}}`)
			}))
			defer up.Close()
			// Dial the local fixture only after confirming the actual selected gateway.
			transport := relayTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != gateway+"/responses" {
					return nil, errors.New("wrong selected gateway")
				}
				out := r.Clone(r.Context())
				out.URL.Scheme = "http"
				out.URL.Host = strings.TrimPrefix(up.URL, "http://")
				return up.Client().Transport.RoundTrip(out)
			})
			h.responses = responses.NewProxy(store.authorizeCodexKey, store.responsesUpstream, transport)
			// Keep exercising the original exec_command protocol on the fallback catalog.
			if tc.name == "tool" {
				h.responses.SetCapabilityProfile("compatible")
			}
			h.responses.SetTransportOverride(transport)
			h.responses.SetRecorder(store.recordCodexRequest)
			streamRetries := 0
			if agentRecovery {
				streamRetries = 1
				h.responses.SetCapabilityProfile("experimental")
				// Synthetic rate for the otherwise unpriced model in this disposable database.
				const price = `{"active":{"input":"2","cached":"1","output":"5"},"version":"audit-fixture","kind":"confirmed","observed_at":"2026-12-17T12:00:00Z"}`
				if _, err := db.Exec(`INSERT INTO official_model_prices(model,data) VALUES (?,?)`, model, price); err != nil {
					t.Fatal(err)
				}
				configClient(t, store)(syncURL, "{}", 200)
			}
			var catalogs atomic.Int32
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
					catalogs.Add(1)
					if tc.reject != 0 && r.URL.Query().Get("client_version") != version {
						t.Error("rejection fixture catalog version differs from CLI")
					}
				}
				if r.Method == http.MethodPost && r.URL.Path == "/v1/responses" {
					id := fmt.Sprint(inbound.Add(1))
					body, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error("cannot read CLI input")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					pending.Store(id, sha256.Sum256(body))
					r.Header.Set("X-Fixture-Inbound", id)
					r.Body = io.NopCloser(bytes.NewReader(body))
					if tc.reject != 0 {
						result := httptest.NewRecorder()
						h.ServeHTTP(result, r)
						var terminal struct{ Error struct{ Code string } }
						if result.Code != tc.reject || json.Unmarshal(result.Body.Bytes(), &terminal) != nil || terminal.Error.Code != "upstream_capability_rejected" {
							t.Errorf("CLI did not receive expected capability rejection (HTTP %d)", result.Code)
						}
						if err := writeCLIResponse(w, result, result.Body.Bytes()); err != nil {
							t.Error("cannot deliver CLI rejection")
						}
						return
					}
				}
				h.ServeHTTP(w, r)
			}))
			defer proxy.Close()
			home := t.TempDir()
			config := fmt.Sprintf(`model = "%s"
model_provider = "relaygauge"
[model_providers.relaygauge]
name = "RelayGauge"
base_url = "%s/v1"
model_catalog_url = "%s/v1/models"
env_key = "RELAYGAUGE_API_KEY"
wire_api = "responses"
supports_websockets = false
request_max_retries = 0
stream_max_retries = %d
[analytics]
enabled = false
`, model, proxy.URL, proxy.URL, streamRetries)
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
				t.Fatal(err)
			}
			key := "fixture-client"
			if tc.name == "badkey" {
				key = "wrong"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			if tc.name == "text" {
				catalog := codexFixtureCommand(ctx, bin, home, "debug", "models")
				catalog.Env = append(catalog.Env, "RELAYGAUGE_API_KEY="+key)
				output, err := catalog.Output()
				var data struct {
					Models []struct {
						Slug             string
						ContextWindow    int `json:"context_window"`
						MaxContextWindow int `json:"max_context_window"`
					}
				}
				if err != nil || json.Unmarshal(output, &data) != nil {
					t.Fatalf("CLI model catalog failed: %v", err)
				}
				foundFixture, foundAstraMetadata := false, false
				for _, item := range data.Models {
					foundFixture = foundFixture || item.Slug == catalogFixtureModel
					if item.Slug == model && item.ContextWindow == 272_000 && item.MaxContextWindow == 872_000 {
						foundAstraMetadata = true
					}
				}
				if !foundFixture || !foundAstraMetadata {
					t.Fatalf("CLI did not load the RelayGauge model catalog after %d directory requests", catalogs.Load())
				}
			}
			args := []string{"exec", "--json", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only"}
			if agentRecovery {
				args = append(args, "--enable", "multi_agent_v2", "--subagents", "-c", `model_reasoning_effort="high"`)
			}
			if tc.reject != 0 {
				args = append(args, "-c", `model_reasoning_effort="max"`)
			}
			cmd := codexFixtureCommand(ctx, bin, home, append(args, "Protocol check")...)
			cmd.Env = append(cmd.Env, "RELAYGAUGE_API_KEY="+key)
			output, err := cmd.CombinedOutput()
			// Wait for the relay handler to finish recording after its last flush.
			proxy.Close()
			final := bytes.Contains(output, []byte("relaygauge-ok"))
			if ctx.Err() != nil || (err == nil) != tc.success || calls.Load() != tc.calls ||
				inbound.Load() != max(tc.calls, 1) || tc.success && !final {
				t.Fatalf("CLI exit %v, inbound=%d upstream=%d, final marker=%t", err, inbound.Load(), calls.Load(), final)
			}
			if tc.reject != 0 {
				fixture, astra, want := catalogtest.Basic[0].Model, ultraAstra, "max"
				if version != "0.180.0" {
					fixture = cliCatalogModel{Slug: catalogFixtureModel}
					astra = cliCatalogModel{Slug: model, Levels: catalogtest.Levels[1:3], Default: "high"}
					want = "high" // Legacy two-level control, not baseline acceptance.
				}
				if err := verifyCLICatalog(home, fixture, astra); err != nil {
					t.Fatal(err)
				}
				if catalogs.Load() == 0 || rejectedEffort.Load() != want || final {
					t.Fatalf("rejected CLI request: catalogs=%d, expected effort=%s, success marker=%t", catalogs.Load(), want, final)
				}
			}
			rows := readAudit(t, tc.calls)
			withUsage := 0
			for _, row := range rows {
				if row.Protocol == nil || *row.Protocol != "responses" || row.Node == nil || *row.Node == "" ||
					row.GroupID != group.ID || row.StationID == nil || *row.StationID <= 0 || row.Model != model || row.FirstByteAt == nil {
					t.Fatalf("unexpected %s request record", tc.name)
				}
				if agentRecovery {
					continue
				}
				wantStatus := "error"
				if tc.success {
					wantStatus = "success"
				}
				if row.Status != wantStatus || row.RetryAttempt != 1 {
					t.Error("unexpected request status or attempt number")
				}
				if tc.reject != 0 {
					if row.FailureKind != "upstream_http" || row.UpstreamRequest == nil || row.UpstreamRequest.HTTPStatus != tc.reject ||
						!row.ReasoningEffortRecorded || row.ReasoningEffort == nil || *row.ReasoningEffort == "" || *row.ReasoningEffort != rejectedEffort.Load() {
						t.Fatal("missing CLI capability rejection audit")
					}
					checkMissingUsage(t, row)
					t.Logf("HTTP %d: CLI capability rejection, payload preserved, attempts=%d", tc.reject, calls.Load())
				}
				if row.OutputTokens != nil {
					withUsage++
					if *row.OutputTokens != 2 || row.CachedTokens == nil || *row.CachedTokens != 0 ||
						row.CostAmount == nil || *row.CostAmount != "0.001" || row.CostUnit == nil || *row.CostUnit != "USD" {
						t.Fatal("unexpected upstream usage")
					}
				}
			}
			if agentRecovery {
				checkAgentAudit(t, rows)
			} else if tc.success && withUsage != 1 {
				t.Fatalf("%d records have usage, want the single response that reported it", withUsage)
			}
		})
	}
	if _, err := db.Exec("UPDATE relay_group_bindings SET unavailable=1 WHERE group_id=?", group.ID); err != nil {
		t.Fatal(err)
	}
	configClient(t, store)(syncURL, "{}", 200)
	if _, err := store.responsesUpstream("fixture-client", model); !errors.Is(err, responses.ErrUnavailable) {
		t.Fatal("unavailable group selected")
	}
}
