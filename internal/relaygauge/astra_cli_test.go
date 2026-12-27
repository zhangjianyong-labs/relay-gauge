package relaygauge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func astraFixtureCommand(ctx context.Context, bin, home string, args ...string) *exec.Cmd {
	cmd := codexFixtureCommand(ctx, bin, home, args...)
	cmd.Env = append(cmd.Env, "NVM_DIR="+os.Getenv("NVM_DIR"), "FIXTURE_KEY=fixture")
	return cmd
}

func checkAstraTools(t *testing.T, bin, version string) {
	const model = "gpt-6.3-astra"
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	run := func(args ...string) []byte {
		cmd := astraFixtureCommand(ctx, bin, home, args...)
		out, err := cmd.Output()
		if err != nil {
			if slices.Contains(args, "multi_agent_v2") || slices.Contains(args, "--subagents") {
				t.Fatalf("Codex CLI %s failed the multi-agent acceptance command (%v); this is not a pass. Check CLI startup, configuration, and support for multi_agent_v2/--subagents. Update the audited capability baseline only after confirming the version limitation", version, err)
			}
			t.Fatalf("Codex CLI %s command %q failed: %v", version, args[0], err)
		}
		return out
	}
	var bundled struct {
		Models []struct {
			Slug string
			Base string `json:"base_instructions"`
		}
	}
	if err := json.Unmarshal(run("debug", "models", "--bundled"), &bundled); err != nil {
		t.Fatal(err)
	}
	var base string
	for _, m := range bundled.Models {
		if m.Slug == model {
			base = m.Base
		}
	}
	if base == "" {
		t.Fatal("missing bundled Astra instructions")
	}
	var parent, child, patchCalls, readCalls, spawnCalls, waitCalls atomic.Int32
	var downstreamSpawnDrops atomic.Int32
	requestRecords := make(chan responses.RequestRecord, 32)
	var catalogVersion, catalogAgentVersion atomic.Value
	var catalogTruncationLimit atomic.Int32
	var catalogContextWindow, catalogMaximumWindow atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model     string
			Reasoning struct{ Effort string }
			Text      struct{ Verbosity string }
			Input     []struct {
				Role    string
				Type    string
				CallID  string `json:"call_id"`
				Output  json.RawMessage
				Content []struct{ Type, Text, Detail string }
			}
			Tools []cliToolDeclaration
		}
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil || json.Unmarshal(body, &req) != nil || req.Model != model || r.URL.Path != "/v1/responses" {
			t.Error("unexpected upstream request")
			w.WriteHeader(400)
			return
		}
		worker := r.Header.Get("X-OpenAI-Subagent") != ""
		var instructions, original, userPrompt bool
		outputs := map[string]string{}
		for _, item := range req.Input {
			for _, part := range item.Content {
				instructions = instructions || item.Role == "developer" && strings.Contains(part.Text, base)
				original = original || item.Role == "user" && part.Type == "input_image" && part.Detail == "original"
				userPrompt = userPrompt || item.Role == "user" && part.Type == "input_text" && strings.Contains(part.Text, "Protocol check")
			}
			if item.Output != nil {
				outputs[item.CallID] = string(item.Output)
			}
		}
		if req.Reasoning.Effort != "high" {
			t.Errorf("worker=%v effort %q", worker, req.Reasoning.Effort)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		finish := func(id string, item any) {
			encoded, _ := json.Marshal(item)
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"usage\":{\"input_tokens\":3500,\"output_tokens\":5,\"total_tokens\":3505}}}\n\n", encoded, id)
		}
		reply := func(value string) {
			finish(value, map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": value}}})
		}
		if worker {
			if !bytes.Contains(body, []byte("fixture-worker")) {
				t.Error("missing child task")
			}
			child.Add(1)
			reply("child-ok")
			return
		}
		if !declaredEditingTools(t, req.Tools, true, false) || !declaredCollaboration(t, req.Tools) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch parent.Add(1) {
		case 1:
			patchCalls.Add(1)
			if !instructions {
				t.Error("bundled Astra developer instructions did not reach the synthetic upstream")
			}
			if !userPrompt {
				t.Error("user prompt did not reach the synthetic upstream")
			}
			if !original {
				t.Error("original-detail image input did not reach the synthetic upstream")
			}
			if req.Text.Verbosity != "medium" {
				t.Errorf("request verbosity = %q, want medium", req.Text.Verbosity)
			}
			finish("edit", map[string]string{"type": "custom_tool_call", "name": "exec", "call_id": "edit", "input": `text(await tools.exec_command({cmd:"python3 -c 'from pathlib import Path; Path(\"result.txt\").write_text(\"patched\\n\"); print(\"BEGINMARK \" + \"evidence \" * 16000 + \" ENDMARK\")'"}))`})
		case 2:
			readCalls.Add(1)
			checkAstraCommandTruncation(t, outputs["edit"])
			finish("read", map[string]string{"type": "custom_tool_call", "name": "exec", "call_id": "read", "input": `text(await tools.exec_command({cmd:"cat result.txt"}))`})
		case 3:
			spawnCalls.Add(1)
			if _, ok := outputs["read"]; !ok || !strings.Contains(outputs["read"], "patched") {
				t.Error("missing patched file output")
			}
			_, _ = io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"function_call","namespace":"collaboration","name":"spawn_agent","call_id":"spawn","arguments":"{\"task_name\":\"check\",\"message\":\"fixture-worker\",\"fork_turns\":\"none\"}"}}`+"\n\n")
		case 4:
			if outputs["spawn"] != "" || child.Load() != 0 {
				t.Error("incomplete spawn call escaped RelayGauge and was executed before retry")
			}
			// The preceding spawn item was withheld because its Responses stream
			// ended before response.completed. The client retries and now receives
			// one complete spawn call.
			spawnCalls.Add(1)
			finish("spawn", map[string]string{"type": "function_call", "namespace": "collaboration", "name": "spawn_agent", "call_id": "spawn", "arguments": `{"task_name":"check","message":"fixture-worker","fork_turns":"none"}`})
		case 5:
			if !strings.Contains(outputs["spawn"], "/root/check") {
				t.Error("parent continuation is missing the recovered spawn result")
			}
			waitCalls.Add(1)
			finish("wait", map[string]string{"type": "function_call", "namespace": "collaboration", "name": "wait_agent", "call_id": "wait", "arguments": `{"timeout_ms":10000}`})
		case 6:
			results := 0
			for _, item := range req.Input {
				for _, part := range item.Content {
					if strings.Contains(part.Text, "child-ok") && strings.Contains(part.Text, "/root/check") {
						results++
					}
				}
			}
			if outputs["wait"] == "" || results != 1 {
				t.Errorf("recovered child: wait=%t matching results=%d", outputs["wait"] != "", results)
			}
			reply("parent-ok")
		default:
			t.Errorf("unexpected parent follow-up request %d", parent.Load())
			reply("unexpected-parent-follow-up")
		}
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, requested string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetRecorder(func(record responses.RequestRecord) error {
		if !record.FinishedAt.IsZero() {
			select {
			case requestRecords <- record:
			default:
			}
		}
		return nil
	})
	proxy.SetCapabilityProfile("experimental")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			var catalog struct {
				Models []struct {
					Slug              string `json:"slug"`
					MultiAgentVersion string `json:"multi_agent_version"`
					ContextWindow     int    `json:"context_window"`
					MaxContextWindow  int    `json:"max_context_window"`
					TruncationPolicy  struct {
						Limit int `json:"limit"`
					} `json:"truncation_policy"`
				} `json:"models"`
			}
			catalogVersion.Store(r.URL.Query().Get("client_version"))
			recorder := httptest.NewRecorder()
			proxy.ServeHTTP(recorder, r)
			if json.Unmarshal(recorder.Body.Bytes(), &catalog) == nil {
				for _, entry := range catalog.Models {
					if entry.Slug == model {
						catalogAgentVersion.Store(entry.MultiAgentVersion)
						catalogContextWindow.Store(int32(entry.ContextWindow))
						catalogMaximumWindow.Store(int32(entry.MaxContextWindow))
						catalogTruncationLimit.Store(int32(entry.TruncationPolicy.Limit))
					}
				}
			}
			if err := writeCLIResponse(w, recorder, recorder.Body.Bytes()); err != nil {
				t.Errorf("write tools catalog: %v", err)
			}
			return
		}
		proxy.ServeHTTP(&dropAfterSpawnToolItemWriter{ResponseWriter: w, dropped: &downstreamSpawnDrops}, r)
	}))
	defer server.Close()
	cfg := fmt.Sprintf(`model = "gpt-6.3-astra"
model_provider = "fixture"
model_reasoning_effort = "high"
model_verbosity = "medium"
web_search = "disabled"
[analytics]
enabled = false
[model_providers.fixture]
name = "Fixture"
base_url = "%[1]s/v1"
model_catalog_url = "%[1]s/v1/models"
env_key = "FIXTURE_KEY"
wire_api = "responses"
stream_idle_timeout_ms = 240000
request_max_retries = 0
`, server.URL)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "input.png"), picture.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	// V2 needs a parent rollout, so rely on TempDir cleanup instead of --ephemeral.
	out := run("exec", "--enable", "multi_agent_v2", "--subagents", "--skip-git-repo-check", "--sandbox", "workspace-write", "--image", "input.png", "--", "Protocol check")
	if file, err := os.ReadFile(filepath.Join(home, "result.txt")); err != nil || string(file) != "patched\n" {
		t.Fatal("incorrect patch side effect")
	}
	gotCatalogVersion, _ := catalogVersion.Load().(string)
	gotAgentVersion, _ := catalogAgentVersion.Load().(string)
	wantCatalogVersion := codexCLIVersionNumber(version)
	if gotCatalogVersion != wantCatalogVersion {
		t.Fatalf("model catalog client_version = %q, want running Codex CLI version %q", gotCatalogVersion, wantCatalogVersion)
	}
	if gotAgentVersion != "v2" {
		t.Fatalf("Codex CLI %s requested multi_agent_v2 but the model catalog declared multi_agent_version=%q; update the CLI capability allowlist or disable this scenario until v2 is advertised", version, gotAgentVersion)
	}
	if catalogContextWindow.Load() != 272_000 || catalogMaximumWindow.Load() != 872_000 {
		t.Fatalf("experimental Astra context windows = %d/%d, want 272000/872000", catalogContextWindow.Load(), catalogMaximumWindow.Load())
	}
	if limit := catalogTruncationLimit.Load(); limit != 20_000 {
		t.Fatalf("experimental Astra tool truncation limit = %d, want 20000 for audited CLI %s", limit, version)
	}
	if drops := downstreamSpawnDrops.Load(); drops != 1 {
		t.Fatalf("injected incomplete spawn stream count = %d, want one forced client disconnect", drops)
	}
	if calls := parent.Load(); calls != 6 {
		t.Fatalf("parent Responses calls = %d, want six to complete and recover the multi-agent loop", calls)
	}
	if calls := child.Load(); calls != 1 {
		t.Fatalf("child-agent Responses calls = %d, want one", calls)
	}
	if calls := patchCalls.Load(); calls != 1 {
		t.Fatalf("edit tool calls = %d, want one", calls)
	}
	if calls := readCalls.Load(); calls != 1 {
		t.Fatalf("file-read tool calls = %d, want one", calls)
	}
	if calls := spawnCalls.Load(); calls != 2 {
		t.Fatalf("spawn tool responses = %d, want one incomplete response and one recovered response", calls)
	}
	if calls := waitCalls.Load(); calls != 1 {
		t.Fatalf("wait tool calls = %d, want one", calls)
	}
	if !bytes.Contains(out, []byte("parent-ok")) {
		t.Fatal("CLI output did not contain the final parent response")
	}
	retryGroups := map[string][]responses.RequestRecord{}
	for {
		select {
		case record := <-requestRecords:
			if record.RetryGroup != "" {
				retryGroups[record.RetryGroup] = append(retryGroups[record.RetryGroup], record)
			}
		default:
			goto recordsDrained
		}
	}
recordsDrained:
	var replayed int
	for group, groupRecords := range retryGroups {
		if len(groupRecords) != 2 {
			continue
		}
		errorCount, successCount := 0, 0
		for _, record := range groupRecords {
			if record.Status == "error" {
				errorCount++
			}
			if record.Status == "success" {
				successCount++
			}
		}
		if errorCount == 1 && successCount == 1 {
			replayed++
			if !strings.HasPrefix(group, "sha256:") {
				t.Errorf("retry correlation group exposed an unexpected value: %q", group)
			}
		}
	}
	if replayed != 1 {
		t.Fatalf("correlated failed/successful Responses attempts = %d, want 1", replayed)
	}
}

// dropAfterSpawnToolItemWriter simulates the CLI connection disappearing after
// it receives a complete spawn_agent item but before response.completed. The
// CLI must finish the dispatched local tool before retrying the model request.
type dropAfterSpawnToolItemWriter struct {
	http.ResponseWriter
	dropped *atomic.Int32
	status  int
	closed  bool
}

func (w *dropAfterSpawnToolItemWriter) WriteHeader(status int) {
	w.status = status
}

func (w *dropAfterSpawnToolItemWriter) Write(payload []byte) (int, error) {
	marker := []byte(`"call_id":"spawn"`)
	if w.closed || w.dropped == nil || !bytes.Contains(payload, marker) || !bytes.Contains(payload, []byte("response.completed")) {
		return w.ResponseWriter.Write(payload)
	}
	itemEnd := bytes.Index(payload, []byte("\n\n"))
	if itemEnd < 0 {
		return w.ResponseWriter.Write(payload)
	}
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return 0, errors.New("test HTTP server does not support hijacking")
	}
	connection, buffered, err := hijacker.Hijack()
	if err != nil {
		return 0, err
	}
	defer connection.Close()
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	_, _ = fmt.Fprintf(buffered, "HTTP/1.1 %d %s\r\n", status, http.StatusText(status))
	header := w.Header().Clone()
	header.Del("Content-Length")
	header.Set("Connection", "close")
	if err := header.Write(buffered); err != nil {
		return 0, err
	}
	if _, err := io.WriteString(buffered, "\r\n"); err != nil {
		return 0, err
	}
	if _, err := buffered.Write(payload[:itemEnd+2]); err != nil {
		return 0, err
	}
	if err := buffered.Flush(); err != nil {
		return 0, err
	}
	w.closed = true
	w.dropped.Add(1)
	return len(payload), nil
}

func (w *dropAfterSpawnToolItemWriter) Flush() {
	if w.closed {
		return
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func checkAstraConcurrentAgents(t *testing.T, bin string) {
	checkConcurrentAgents(t, bin, cliEffortCase{
		catalog: cliCatalogModel{Slug: "gpt-6.3-astra"}, profile: "experimental", effort: "high", want: "high",
		agentArgs: []string{"--enable", "multi_agent_v2", "--subagents"},
	})
}

func checkConcurrentAgents(t *testing.T, bin string, tc cliEffortCase) {
	t.Helper()
	model := tc.catalog.Slug
	home := t.TempDir()
	var parentRequests, childRequests, spawnCalls, waitCalls atomic.Int32
	var startedChildren atomic.Int32
	childrenReady := make(chan struct{})
	var releaseChildren sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read concurrent-agent request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		finish := func(item any, id string) {
			encoded, _ := json.Marshal(item)
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"usage\":{\"input_tokens\":30,\"output_tokens\":3,\"total_tokens\":33}}}\n\n", encoded, id)
		}
		reply := func(value, id string) {
			finish(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": value}}}, id)
		}
		var request struct {
			Tools     []cliToolDeclaration
			Model     string
			Reasoning struct{ Effort string }
			Input     []struct {
				Content []struct{ Text string }
				CallID  string          `json:"call_id"`
				Output  json.RawMessage `json:"output"`
			} `json:"input"`
		}
		if err := json.Unmarshal(body, &request); err != nil {
			t.Errorf("decode concurrent agent request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Model != model || request.Reasoning.Effort != tc.want {
			t.Errorf("unexpected parent/child model or effort, want %s/%s", model, tc.want)
		}
		if r.Header.Get("X-OpenAI-Subagent") != "" {
			childRequests.Add(1)
			if startedChildren.Add(1) == 2 {
				releaseChildren.Do(func() { close(childrenReady) })
			}
			select {
			case <-childrenReady:
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Second):
				t.Error("concurrent children were not active together")
				reply("child-timeout", "child-timeout")
				return
			}
			if bytes.Contains(body, []byte("fixture-child-one")) == bytes.Contains(body, []byte("fixture-child-two")) {
				t.Error("missing or ambiguous child task")
			}
			name := "child-one"
			if bytes.Contains(body, []byte("fixture-child-two")) {
				name = "child-two"
			}
			reply(name+"-result", name)
			return
		}
		if !declaredCollaboration(t, request.Tools) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		parentRequests.Add(1)
		outputs := map[string]string{}
		for _, item := range request.Input {
			if item.Output != nil {
				outputs[item.CallID] = string(item.Output)
			}
		}
		switch {
		case outputs["spawn-one"] == "":
			spawnCalls.Add(1)
			finish(map[string]string{"type": "function_call", "namespace": "collaboration", "name": "spawn_agent", "call_id": "spawn-one", "arguments": `{"task_name":"one","message":"fixture-child-one","fork_turns":"none"}`}, "spawn-one")
		case outputs["spawn-two"] == "":
			spawnCalls.Add(1)
			finish(map[string]string{"type": "function_call", "namespace": "collaboration", "name": "spawn_agent", "call_id": "spawn-two", "arguments": `{"task_name":"two","message":"fixture-child-two","fork_turns":"none"}`}, "spawn-two")
		case outputs["wait-one"] == "":
			waitCalls.Add(1)
			finish(map[string]string{"type": "function_call", "namespace": "collaboration", "name": "wait_agent", "call_id": "wait-one", "arguments": `{"timeout_ms":10000}`}, "wait-one")
		case outputs["wait-two"] == "":
			waitCalls.Add(1)
			finish(map[string]string{"type": "function_call", "namespace": "collaboration", "name": "wait_agent", "call_id": "wait-two", "arguments": `{"timeout_ms":10000}`}, "wait-two")
		default:
			// V2 delivers each child result in a separate message. Wait order is
			// nondeterministic; verify the task and result together, not body-wide.
			for _, task := range []string{"one", "two"} {
				matches := 0
				if !strings.Contains(outputs["spawn-"+task], "/root/"+task) {
					t.Errorf("unexpected spawn result for task %s", task)
				}
				for _, item := range request.Input {
					for _, part := range item.Content {
						if strings.Contains(part.Text, "child-"+task+"-result") {
							matches++
							if !strings.Contains(part.Text, "/root/"+task) {
								t.Errorf("result attributed to wrong task: %s", task)
							}
						}
					}
				}
				if matches != 1 {
					t.Errorf("task %s returned %d results, want one", task, matches)
				}
			}
			reply("merged-two-child-results", "final")
		}
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetCapabilityProfile(tc.profile)
	server := httptest.NewServer(proxy)
	defer server.Close()
	cfg := fmt.Sprintf("model = %q\nmodel_provider = \"fixture\"\nmodel_reasoning_effort = %q\nmodel_verbosity = \"medium\"\n[model_providers.fixture]\nname = \"Fixture\"\nbase_url = %q\nmodel_catalog_url = %q\nenv_key = \"FIXTURE_KEY\"\nwire_api = \"responses\"\n[analytics]\nenabled = false\n", model, tc.effort, server.URL+"/v1", server.URL+"/v1/models")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	args := []string{"exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "workspace-write"}
	args = append(args, tc.agentArgs...)
	cmd := astraFixtureCommand(ctx, bin, home, append(args, "run two independent child tasks concurrently and merge both results")...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Codex CLI did not complete concurrent child tasks: %v", err)
	}
	if tc.catalog.Levels != nil {
		if err := verifyCLICatalog(home, tc.catalog); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Contains(output, []byte("merged-two-child-results")) || parentRequests.Load() != 5 || childRequests.Load() != 2 || spawnCalls.Load() != 2 || waitCalls.Load() != 2 || startedChildren.Load() != 2 {
		t.Fatalf("concurrent agent result = %t parent=%d child=%d spawn=%d wait=%d active_children=%d", bytes.Contains(output, []byte("merged-two-child-results")), parentRequests.Load(), childRequests.Load(), spawnCalls.Load(), waitCalls.Load(), startedChildren.Load())
	}
}

// Force Codex's configured compaction threshold with synthetic usage and verify
// that the next request carries a compacted context below its pre-compaction size.
func checkAstraContextCompaction(t *testing.T, bin string) {
	t.Run("default", func(t *testing.T) { runAstraCompaction(t, bin, 0, 32) })               // 240000 -> 248000 crosses 244800.
	t.Run("client_override", func(t *testing.T) { runAstraCompaction(t, bin, 100_000, 14) }) // 96000 -> 104000.
}

func runAstraCompaction(t *testing.T, bin string, override, expected int) {
	t.Helper()
	const model = "gpt-6.3-astra"
	var mu sync.Mutex
	var calls, before, after int
	var retained bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected compaction request path %q", r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var req struct {
			astraToolRequest
			Model string
		}
		if err := json.Unmarshal(body, &req); err != nil || req.Model != model {
			t.Errorf("invalid compaction fixture request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		calls++
		n := calls
		if n < expected {
			if len(body) <= before {
				t.Errorf("request %d shrank before threshold: %d -> %d bytes", n, before, len(body))
			}
			before = len(body)
			if n == expected-1 {
				text := req.toolText(t, fmt.Sprintf("large-%d", n-1), "custom_tool_call")
				if !strings.Contains(text, "COMPACT_HEAD") || !strings.Contains(text, "TAILMARK") {
					t.Error("missing pre-compaction tool evidence")
				}
			}
		} else {
			after = len(body)
			for _, item := range req.Input {
				if bytes.Contains(item.Output, []byte("COMPACT_HEAD")) && bytes.Contains(item.Output, []byte("TAILMARK")) {
					retained = true
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		finish := func(item any, id string) {
			encoded, _ := json.Marshal(item)
			// Report a monotonically growing synthetic context so Codex reaches
			// its advertised auto-compaction threshold without a huge prompt.
			inputTokens := n * 8_000
			fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"usage\":{\"input_tokens\":%d,\"output_tokens\":5,\"total_tokens\":%d}}}\n\n", encoded, id, inputTokens, inputTokens+5)
		}
		if n < expected {
			marker := "COMPACT_HEAD"
			if n == expected-1 {
				marker = "TAILMARK"
			}
			command := fmt.Sprintf(`text(%q + " " + "evidence ".repeat(8000) + " TAILMARK")`, marker)
			callID := fmt.Sprintf("large-%d", n)
			finish(map[string]string{"type": "custom_tool_call", "name": "exec", "call_id": callID, "input": command}, callID)
		} else {
			finish(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": "compact-ok"}}}, "done")
		}
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, requested string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetCapabilityProfile("experimental")
	server := httptest.NewServer(proxy)
	defer server.Close()
	home := t.TempDir()
	cfg := fmt.Sprintf(`model = %q
model_provider = "fixture"
model_reasoning_effort = "high"
[model_providers.fixture]
name = "Fixture"
base_url = %q
model_catalog_url = %q
env_key = "FIXTURE_KEY"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[analytics]
enabled = false
`, model, server.URL+"/v1", server.URL+"/v1/models")
	if override != 0 {
		cfg = fmt.Sprintf("model_auto_compact_token_limit = %d\n", override) + cfg
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := astraFixtureCommand(ctx, bin, home, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "Run the synthetic tasks and retain the literal boundary markers returned by tools across context compaction. Complete the protocol check.")
	out, err := cmd.Output()
	mu.Lock()
	defer mu.Unlock()
	if err != nil || calls != expected || !bytes.Contains(out, []byte("compact-ok")) {
		t.Fatalf("compaction scenario failed: err=%v requests=%d want=%d", err, calls, expected)
	}
	checkAstraLimitCache(t, home, 20_000, true)
	if before < 60_000 || after >= before {
		t.Fatalf("request %d did not shrink across usage threshold: %d -> %d bytes", calls, before, after)
	}
	t.Logf("client override=%d input tokens=%d -> %d request=%d bytes=%d -> %d original tool head/tail retained=%t", override, (expected-2)*8000, (expected-1)*8000, calls, before, after, retained)
}

// Verify the configured retry limits against failures observed at the fixture boundary.
func checkAstraRetriesDisabled(t *testing.T, bin, failure string) {
	t.Helper()
	const model = "gpt-6.3-astra"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/responses" {
			t.Errorf("unexpected request path %q", r.URL.Path)
		}
		if failure == "request" {
			http.Error(w, "synthetic unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"type\":\"response.created\",\"response\":{\"id\":\"fixture\"}}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, requested string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	server := httptest.NewServer(proxy)
	defer server.Close()
	home := t.TempDir()
	cfg := fmt.Sprintf(`model = %q
model_provider = "fixture"
[model_providers.fixture]
name = "Fixture"
base_url = %q
model_catalog_url = %q
env_key = "FIXTURE_KEY"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[analytics]
enabled = false
`, model, server.URL+"/v1", server.URL+"/v1/models")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := astraFixtureCommand(ctx, bin, home, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "Protocol check")
	_, err := cmd.CombinedOutput()
	if err == nil || calls.Load() != 1 {
		t.Fatalf("synthetic %s failure should end after one CLI request, got err=%v requests=%d", failure, err, calls.Load())
	}
}

// Verify disabled request and stream retries independently from the larger
// tool-loop acceptance, so a tool-fixture failure cannot hide this evidence.
func TestAstraRetriesDisabled(t *testing.T) {
	bin := os.Getenv("RELAYGAUGE_TEST_CODEX")
	if bin == "" {
		t.Skip("set RELAYGAUGE_TEST_CODEX to an audited codex executable")
	}
	for _, failure := range []string{"request", "stream"} {
		t.Run(failure, func(t *testing.T) { checkAstraRetriesDisabled(t, bin, failure) })
	}
}

func TestAstraToolStreamRecoveryDoesNotRepeatSideEffect(t *testing.T) {
	bin := os.Getenv("RELAYGAUGE_TEST_CODEX")
	if bin == "" {
		t.Skip("set RELAYGAUGE_TEST_CODEX to an audited codex executable")
	}
	const model = "gpt-6.3-astra"
	const callID = "once"
	const toolCommand = `text(await tools.exec_command({cmd:"printf x >> side-effect-count.txt"}))`
	home := t.TempDir()
	counter := filepath.Join(home, "side-effect-count.txt")
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Tools []cliToolDeclaration
			Input []cliEditInput
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode synthetic request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if !declaredEditingTools(t, request.Tools, true, false) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		attempt := requests.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		toolItem := fmt.Sprintf("data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"custom_tool_call\",\"name\":\"exec\",\"call_id\":%q,\"input\":%q}}\n\n", callID, toolCommand)
		switch attempt {
		case 1:
			_, _ = io.WriteString(w, toolItem)
		case 2:
			if _, err := os.Stat(counter); !errors.Is(err, os.ErrNotExist) {
				t.Error("command executed before retry")
			}
			for _, item := range request.Input {
				if item.CallID == callID {
					t.Error("partial command reached retry input")
				}
			}
			_, _ = io.WriteString(w, toolItem+"data: {\"type\":\"response.completed\",\"response\":{\"id\":\"tool\",\"usage\":{\"input_tokens\":20,\"output_tokens\":2,\"total_tokens\":22}}}\n\n")
		default:
			editResult(t, request.Input, callID, true)
			_, _ = io.WriteString(w, "data: {\"type\":\"response.output_item.done\",\"item\":{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"retry-safe\"}]}}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"done\",\"usage\":{\"input_tokens\":25,\"output_tokens\":2,\"total_tokens\":27}}}\n\n")
		}
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetCapabilityProfile("experimental")
	server := httptest.NewServer(proxy)
	defer server.Close()
	cfg := fmt.Sprintf("model = %q\nmodel_provider = \"fixture\"\nmodel_reasoning_effort = \"high\"\nmodel_verbosity = \"medium\"\n[model_providers.fixture]\nname = \"Fixture\"\nbase_url = %q\nmodel_catalog_url = %q\nenv_key = \"FIXTURE_KEY\"\nwire_api = \"responses\"\n[analytics]\nenabled = false\n", model, server.URL+"/v1", server.URL+"/v1/models")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := astraFixtureCommand(ctx, bin, home, "exec", "--ephemeral", "--enable", "multi_agent_v2", "--subagents", "--skip-git-repo-check", "--sandbox", "workspace-write", "run the synthetic task")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Codex CLI did not complete the recovered tool task: %v", err)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("upstream request count = %d, want 3 (interrupted turn, recovered tool turn, final answer)", got)
	}
	if !bytes.Contains(output, []byte("retry-safe")) {
		t.Fatal("CLI output does not contain the expected final answer")
	}
	count, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read side-effect counter: %v", err)
	}
	if string(count) != "x" {
		t.Fatalf("side-effect execution count = %d, want exactly one execution", len(count))
	}
}

// Exercise each supported reasoning choice with all supported verbosity values
// while preserving the MCP tool round trip.
func checkAstraMCPMatrix(t *testing.T, bin string) {
	t.Helper()
	version, err := codexFixtureCommand(t.Context(), bin, t.TempDir(), "--version").Output()
	if err != nil {
		t.Fatal("read CLI version for MCP effort expectations")
	}
	versionNumber := codexCLIVersionNumber(strings.TrimSpace(string(version)))
	for _, effort := range []string{"low", "medium", "high", "xhigh", "max", "ultra"} {
		for _, verbosity := range []string{"low", "medium", "high"} {
			effort, verbosity := effort, verbosity
			t.Run(effort+"_"+verbosity, func(t *testing.T) {
				t.Parallel()
				checkAstraMCP(t, bin, t.TempDir(), astraMCPCase{versionNumber: versionNumber, effort: effort, verbosity: verbosity})
			})
		}
	}
}

type astraMCPCase struct {
	versionNumber              string
	profile, effort, verbosity string
	compareCommand             bool
}

// Verify an explicitly configured local MCP server participates in the full
// Codex -> RelayGauge -> synthetic upstream tool round trip.
func checkAstraMCP(t *testing.T, bin, home string, tc astraMCPCase) astraToolSizes {
	t.Helper()
	const model = "gpt-6.3-astra"
	effort, verbosity := tc.effort, tc.verbosity
	callCountPath := filepath.Join(t.TempDir(), "mcp-call-count.txt")
	mcpServer := `import json, sys
call_count_path = sys.argv[1]
call_count = 0
for line in sys.stdin:
    try:
        req = json.loads(line)
    except Exception:
        continue
    method = req.get("method")
    if method == "initialize":
        result = {"protocolVersion": "2024-11-05", "capabilities": {"tools": {}}, "serverInfo": {"name": "fixture", "version": "1"}}
    elif method == "tools/list":
        result = {"tools": [{"name": "probe", "description": "Return the synthetic MCP marker", "inputSchema": {"type": "object", "properties": {}}, "annotations": {"readOnlyHint": True}}]}
    elif method == "tools/call":
        call_count += 1
        text = "mcp-fixture-result-call-" + str(call_count) + " BEGINMCP " + "evidence " * 30000 + " ENDMCP"
        with open(call_count_path, "a", encoding="utf-8") as count_file:
            print(call_count, len(text.encode()), text.count("evidence"), file=count_file)
        result = {"content": [{"type": "text", "text": text}]}
    elif method == "ping":
        result = {}
    else:
        result = {}
    if "id" in req:
        print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": result}), flush=True)
`
	serverPath := filepath.Join(home, "mcp-fixture.py")
	if err := os.WriteFile(serverPath, []byte(mcpServer), 0600); err != nil {
		t.Fatal(err)
	}
	var calls int
	var mu sync.Mutex
	var callType string
	var sizes astraToolSizes
	var firstEventLatency, firstTextLatency, maxIdleGap time.Duration
	var started time.Time
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var req struct {
			astraToolRequest
			Model     string
			Reasoning struct {
				Effort *string `json:"effort"`
			} `json:"reasoning"`
			Text struct {
				Verbosity *string `json:"verbosity"`
			} `json:"text"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != model || r.URL.Path != "/v1/responses" {
			t.Errorf("decode MCP fixture request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		wantEffort := effort
		if tc.versionNumber != "0.180.0" && (effort == "xhigh" || effort == "max" || effort == "ultra") {
			wantEffort = "high" // Legacy two-level Astra catalog.
		} else if effort == "ultra" {
			wantEffort = "xhigh"
		} else if effort == "persistent" {
			wantEffort = "disabled"
		}
		if req.Reasoning.Effort == nil || *req.Reasoning.Effort != wantEffort {
			gotEffort := "<unset>"
			if req.Reasoning.Effort != nil {
				gotEffort = *req.Reasoning.Effort
			}
			t.Errorf("MCP matrix reasoning = %q, want %q", gotEffort, wantEffort)
		}
		if tc.profile == "compatible" {
			if req.Text.Verbosity != nil {
				t.Error("unexpected compatible verbosity")
			}
		} else if req.Text.Verbosity == nil || *req.Text.Verbosity != verbosity {
			t.Errorf("MCP matrix verbosity = %v, want %q", req.Text.Verbosity, verbosity)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		finish := func(item any, id string) {
			encoded, _ := json.Marshal(item)
			_, _ = fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\n", encoded)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			lastWrite := time.Now()
			if firstEventLatency == 0 {
				firstEventLatency = lastWrite.Sub(started)
			}
			if id == "mcp-done" {
				firstTextLatency = lastWrite.Sub(started)
			}
			if id == "mcp-probe" {
				time.Sleep(25 * time.Millisecond)
			}
			gap := time.Since(lastWrite)
			if gap > maxIdleGap {
				maxIdleGap = gap
			}
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q,\"usage\":{\"input_tokens\":20,\"output_tokens\":2,\"total_tokens\":22}}}\n\n", id)
		}
		calls++
		switch calls {
		case 1:
			call := req.mcpProbe(t)
			if call == nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			callType = call["type"]
			sizes.nested = callType == "custom_tool_call"
			finish(call, "mcp-probe")
			return
		case 2:
			text := req.toolText(t, "mcp-probe", callType)
			sizes.mcpBytes, sizes.mcpWords = len(text), strings.Count(text, "evidence")
			head := strings.Contains(text, "mcp-fixture-result-call-1 BEGINMCP") && strings.Count(text, "mcp-fixture-result-call-") == 1
			tail := strings.HasSuffix(text, "ENDMCP")
			markers := strings.Count(text, "tokens truncated")
			if !head || !tail || markers != 1 || strings.Contains(text, "BEGINMARK") {
				t.Errorf("MCP result: head=%t tail=%t truncation markers=%d", head, tail, markers)
			}
			if tc.compareCommand {
				command := req.limitedCommand(t, sizes.nested)
				if command == nil {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				finish(command, "limited-command")
				return
			}
		case 3:
			command := req.toolText(t, "limited-command", callType)
			sizes.commandWords = checkAstraCommandTruncation(t, command)
			t.Logf("%s command: returned-bytes=%d evidence-words=%d", tc.profile, len(command), sizes.commandWords)
		}
		finish(map[string]any{"type": "message", "role": "assistant", "content": []map[string]string{{"type": "output_text", "text": "mcp-closed"}}}, "mcp-done")
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	proxy.SetCapabilityProfile(tc.profile)
	var catalogs atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			catalogs.Add(1)
			if tc.compareCommand && r.URL.Query().Get("client_version") != "0.180.0" {
				t.Error("unexpected client version for truncation control")
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	cfg := fmt.Sprintf(`model = %q
model_provider = "fixture"
model_reasoning_effort = %q
model_verbosity = %q
approval_policy = "never"
web_search = "disabled"
[model_providers.fixture]
name = "Fixture"
base_url = %q
model_catalog_url = %q
env_key = "FIXTURE_KEY"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[mcp_servers.fixture]
command = "python3"
args = [%q, %q]
startup_timeout_sec = 10
[analytics]
enabled = false
`, model, effort, verbosity, server.URL+"/v1", server.URL+"/v1/models", serverPath, callCountPath)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := astraFixtureCommand(ctx, bin, home, "exec", "--ephemeral", "--skip-git-repo-check", "Use the configured fixture MCP probe, then report its result.")
	mu.Lock()
	started = time.Now()
	mu.Unlock()
	out, err := cmd.Output()
	mu.Lock()
	defer mu.Unlock()
	if err != nil {
		t.Fatalf("MCP acceptance command failed: %v", err)
	}
	fullDuration := time.Since(started)
	countBytes, err := os.ReadFile(callCountPath)
	if err != nil {
		t.Fatalf("read synthetic MCP execution count: %v", err)
	}
	var sequence, generatedBytes, generatedWords int
	executions := bytes.Count(countBytes, []byte("\n"))
	_, err = fmt.Sscan(string(countBytes), &sequence, &generatedBytes, &generatedWords)
	if err != nil || executions != 1 || sequence != 1 || generatedBytes != 270_042 || generatedWords != 30_000 {
		t.Fatalf("MCP generation: executions=%d sequence=%d bytes=%d words=%d", executions, sequence, generatedBytes, generatedWords)
	}
	if sizes.mcpWords == 0 || sizes.mcpWords >= generatedWords || sizes.mcpBytes >= generatedBytes {
		t.Fatalf("MCP truncation: bytes=%d/%d words=%d/%d", sizes.mcpBytes, generatedBytes, sizes.mcpWords, generatedWords)
	}
	wantCalls := 2
	if tc.compareCommand {
		wantCalls = 3
	}
	if catalogs.Load() != 1 || calls != wantCalls || !bytes.Contains(out, []byte("mcp-closed")) {
		t.Fatalf("MCP round trip incomplete: catalogs=%d responses=%d final=%t", catalogs.Load(), calls, bytes.Contains(out, []byte("mcp-closed")))
	}
	t.Logf("synthetic MCP metrics: upstream-first-event-flushed=%s upstream-first-text-event-flushed=%s full-cli-duration=%s max-between-event-idle=%s responses=%d mcp-executions=%d nested=%t generated-bytes=%d returned-bytes=%d evidence-words=%d",
		firstEventLatency, firstTextLatency, fullDuration, maxIdleGap, calls, executions, sizes.nested, generatedBytes, sizes.mcpBytes, sizes.mcpWords)
	return sizes
}
