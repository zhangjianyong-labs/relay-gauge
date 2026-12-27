package relaygauge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
	"relaygauge/internal/responses/catalogtest"
)

type cliToolDeclaration struct {
	Name, Type, Description string
	Tools                   []struct{ Name string }
}

func bundledCLITemplates(t *testing.T, bin string) map[string]string {
	t.Helper()
	// The binary's bundled instructions are independent of the service snapshot.
	var bundled struct {
		Models []struct {
			Slug string
			Base string `json:"base_instructions"`
		}
	}
	raw, err := astraFixtureCommand(t.Context(), bin, t.TempDir(), "debug", "models", "--bundled").Output()
	if err != nil || json.Unmarshal(raw, &bundled) != nil {
		t.Fatal("cannot read bundled CLI templates")
	}
	bases := map[string]string{}
	for _, m := range bundled.Models {
		bases[m.Slug] = m.Base
	}
	return bases
}

func checkCLICatalogTools(t *testing.T, bin string) {
	bases := bundledCLITemplates(t, bin)
	models := append([]cliCatalogModel{}, catalogtest.Ultra...)
	for _, tc := range catalogtest.Basic {
		models = append(models, tc.Model)
	}
	for _, model := range models {
		t.Run(model.Slug, func(t *testing.T) {
			if bases[model.Slug] == "" {
				t.Fatal("missing bundled model template")
			}
			for _, profile := range []string{"stable", "experimental", "compatible"} {
				t.Run(profile, func(t *testing.T) { runCLICatalogTools(t, bin, model, bases[model.Slug], profile) })
			}
		})
	}
}

// Never send a hidden call just because the runtime may still execute it.
func declaredCollaboration(t *testing.T, tools []cliToolDeclaration) bool {
	t.Helper()
	var spawn, wait int
	for _, tool := range tools {
		if tool.Name != "collaboration" {
			continue
		}
		for _, nested := range tool.Tools {
			switch nested.Name {
			case "spawn_agent":
				spawn++
			case "wait_agent":
				wait++
			}
		}
	}
	if spawn != 1 || wait != 1 {
		t.Errorf("collaboration declarations: spawn=%d wait=%d", spawn, wait)
		return false
	}
	return true
}

func declaredEditingTools(t *testing.T, tools []cliToolDeclaration, nested, compatible bool) bool {
	t.Helper()
	var exec, wait, command, patch, innerCommand, innerPatch bool
	for _, tool := range tools {
		switch tool.Name {
		case "exec":
			exec = tool.Type == "custom"
			innerCommand = strings.Contains(tool.Description, "exec_command(")
			innerPatch = strings.Contains(tool.Description, "apply_patch(")
		case "wait":
			wait = true
		case "exec_command":
			command = tool.Type == "function"
		case "apply_patch":
			patch = tool.Type == "custom"
		}
	}
	direct := !nested
	if exec != nested || wait != nested || innerCommand != nested || innerPatch != nested || command != direct || patch != (direct && !compatible) {
		t.Errorf("unexpected declarations: exec=%t wait=%t nested command/patch=%t/%t direct command/patch=%t/%t", exec, wait, innerCommand, innerPatch, command, patch)
		return false
	}
	return true
}

type cliEditInput struct {
	Role, Type string
	Content    []struct{ Text string }
	CallID     string `json:"call_id"`
	Output     json.RawMessage
}

// Inspect only the matching result, never the echoed call or earlier results.
func uniqueToolOutput(t *testing.T, input []cliEditInput, id, kind string) json.RawMessage {
	t.Helper()
	var raw json.RawMessage
	count := 0
	for _, item := range input {
		if item.CallID != id || item.Output == nil {
			continue
		}
		count++
		if item.Type == kind {
			raw = item.Output
		}
	}
	if count != 1 || raw == nil {
		t.Errorf("%s: expected one %s, outputs=%d", id, kind, count)
		return nil
	}
	return raw
}

func toolResultParts(t *testing.T, id string, raw json.RawMessage, requireCompleted bool) string {
	t.Helper()
	var parts []struct{ Type, Text string }
	if json.Unmarshal(raw, &parts) != nil || len(parts) != 2 || parts[0].Type != "input_text" || parts[1].Type != "input_text" ||
		(requireCompleted && !strings.Contains(parts[0].Text, "completed")) {
		t.Errorf("%s: invalid tool result; segments=%d require completed=%t", id, len(parts), requireCompleted)
		return ""
	}
	return parts[1].Text
}

func editResult(t *testing.T, input []cliEditInput, id string, nested bool) string {
	t.Helper()
	kind := "custom_tool_call_output"
	if id == "command" && !nested {
		kind = "function_call_output"
	}
	raw := uniqueToolOutput(t, input, id, kind)
	if raw == nil {
		return ""
	}
	if nested {
		return toolResultParts(t, id, raw, true)
	}
	var text string
	if raw[0] != '"' || json.Unmarshal(raw, &text) != nil {
		t.Errorf("%s: expected direct output text", id)
	}
	return text
}

func sendEditTool(w http.ResponseWriter, id string, nested, interrupt bool) {
	// An insertion, not an overwrite: a duplicate execution leaves two lines.
	const patch = "*** Begin Patch\n*** Update File: ledger.txt\n@@\n+patched\n anchor\n*** End Patch\n"
	const args = `{"cmd":"printf 'once\\n' >> count.txt && cat ledger.txt count.txt"}`
	call := map[string]string{"type": "custom_tool_call", "call_id": id}
	switch {
	case nested && id == "patch":
		literal, _ := json.Marshal(patch)
		call["name"], call["input"] = "exec", astraWideExec+`text(await tools.apply_patch(`+string(literal)+`))`
	case nested:
		call["name"], call["input"] = "exec", astraWideExec+`text((await tools.exec_command(`+args+`)).output)`
	case id == "patch":
		call["name"], call["input"] = "apply_patch", patch
	default:
		call["type"], call["name"], call["arguments"] = "function_call", "exec_command", args
	}
	encoded, _ := json.Marshal(call)
	fmt.Fprintf(w, "data: {\"type\":\"response.output_item.done\",\"item\":%s}\n\n", encoded)
	if !interrupt {
		fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q}}\n\n", id)
	}
}

func runCLICatalogTools(t *testing.T, bin string, model cliCatalogModel, base, profile string) {
	home := t.TempDir()
	// 0.180.0 omits the task-list bullet when rendering the 5.5 template.
	// Match the entire remaining text, not a shared introductory sentence.
	if model.Slug == "gpt-5.5" {
		for line := range strings.Lines(base) {
			if strings.HasPrefix(line, "- If you create") && strings.Contains(line, "task") && strings.Contains(line, "list") {
				base = strings.Replace(base, line, "", 1)
			}
		}
	}
	base = strings.TrimSpace(base)
	compatible := profile == "compatible"
	if model.Slug == "gpt-5.5" {
		const unavailable = " You use `multi_tool_use.parallel` for that parallelism, and only that."
		if strings.Count(base, unavailable) != 1 {
			t.Fatal("review bundled parallel tool instruction")
		}
		base = strings.Replace(base, unavailable, "", 1)
	}
	nested := !compatible && model.Slug != "gpt-5.5"
	if compatible {
		model = cliCatalogModel{Slug: model.Slug}
	}
	editPath := filepath.Join(home, "ledger.txt")
	countPath := filepath.Join(home, "count.txt")
	if err := os.WriteFile(editPath, []byte("anchor\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wantCalls := int32(3)
	if compatible {
		wantCalls = 1
	} else if profile == "stable" {
		wantCalls++
	}
	var calls, catalogs, inbound atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string
			Tools []cliToolDeclaration
			Input []cliEditInput
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Model != model.Slug || r.Header.Get("X-OpenAI-Subagent") != "" {
			t.Error("unexpected tool request")
			w.WriteHeader(400)
			return
		}
		step := calls.Add(1)
		if model.Slug == "gpt-5.5" {
			for _, tool := range req.Tools {
				if tool.Name == "multi_tool_use.parallel" {
					t.Error("review newly declared parallel tool")
				}
				for _, method := range tool.Tools {
					if tool.Name == "multi_tool_use" && method.Name == "parallel" {
						t.Error("review newly declared parallel namespace method")
					}
				}
			}
		}
		hit := false
		for _, item := range req.Input {
			for _, part := range item.Content {
				if model.Slug == "gpt-5.5" && item.Role == "developer" && strings.Contains(part.Text, "multi_tool_use.parallel") {
					t.Error("developer message references undeclared parallel tool")
				}
				hit = hit || item.Role == "developer" && strings.Contains(part.Text, base)
			}
		}
		if hit == compatible {
			t.Errorf("bundled developer template hit=%t", hit)
		}
		if !declaredEditingTools(t, req.Tools, nested, compatible) {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !compatible {
			// Drop the first stable patch after output_item.done, before completed.
			if profile == "stable" {
				step--
			}
			switch step {
			case 0, 1:
				if data, err := os.ReadFile(editPath); err != nil || string(data) != "anchor\n" {
					t.Error("incomplete patch had a side effect")
				}
				for _, item := range req.Input {
					if item.CallID != "" {
						t.Error("partial call reached retry input")
					}
				}
				sendEditTool(w, "patch", nested, step == 0)
				return
			case 2:
				text := editResult(t, req.Input, "patch", nested)
				if (nested && text != "{}") || (!nested && !strings.Contains(text, "ledger.txt")) {
					t.Errorf("unexpected patch result bytes=%d", len(text))
				}
				if data, err := os.ReadFile(editPath); err != nil || string(data) != "patched\nanchor\n" {
					t.Error("missing independent patch before command")
				}
				sendEditTool(w, "command", nested, false)
				return
			case 3:
				if text := editResult(t, req.Input, "command", nested); !strings.Contains(text, "patched\nanchor\nonce\n") {
					t.Errorf("missing command readback bytes=%d", len(text))
				}
			}
		}
		fmt.Fprint(w, `data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"tools-ok"}]}}

data: {"type":"response.completed","response":{"id":"done"}}

`)
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model.Slug}}, nil
	}, upstream.Client().Transport)
	proxy.SetCapabilityProfile(profile)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			catalogs.Add(1)
			if r.URL.Query().Get("client_version") != "0.180.0" {
				t.Error("unexpected catalog version")
			}
		case "/v1/responses":
			inbound.Add(1)
		default:
			t.Error("unexpected CLI path")
		}
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	cfg := fmt.Sprintf(`model = %q
model_provider = "fixture"
model_reasoning_effort = "high"
web_search = "disabled"
[analytics]
enabled = false
[model_providers.fixture]
name = "Fixture"
base_url = "%[2]s/v1"
model_catalog_url = "%[2]s/v1/models"
env_key = "FIXTURE_KEY"
wire_api = "responses"
request_max_retries = 0
`, model.Slug, server.URL)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := astraFixtureCommand(ctx, bin, home, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "workspace-write", "Protocol check")
	out, err := cmd.Output()
	if err != nil || !bytes.Contains(out, []byte("tools-ok")) || catalogs.Load() != 1 || calls.Load() != wantCalls || inbound.Load() != calls.Load() {
		t.Fatalf("CLI %v catalogs=%d inbound=%d upstream=%d", err, catalogs.Load(), inbound.Load(), calls.Load())
	}
	if !compatible {
		if data, err := os.ReadFile(editPath); err != nil || string(data) != "patched\nanchor\n" {
			t.Error("expected exactly one independent edit")
		}
		if data, err := os.ReadFile(countPath); err != nil || string(data) != "once\n" {
			t.Error("expected exactly one command write")
		}
	}
	if err := verifyCLICatalog(home, model); err != nil {
		t.Fatal(err)
	}
}
