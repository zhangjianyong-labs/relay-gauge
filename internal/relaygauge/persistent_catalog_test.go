package relaygauge

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses/catalogtest"
)

// Compare the developer instruction itself, not a mention of the selected
// effort elsewhere in the request. The builtin digest comes from 0.180.0's
// empty-menu control. The dedicated message replaces it rather than adding to it.
func checkCLIPersistent(t *testing.T, stage, want string, tools []cliToolDeclaration, input []cliAgentInput) {
	t.Helper()
	const builtinDigest = "1f8bc7e2f28276a7558807eb9152ac7509faf02c516aa1e0d7cedb8aee70558c"
	var clock, builtin, dedicated, budget, deadline bool
	for _, tool := range tools {
		if tool.Name == "clock" && len(tool.Tools) > 0 {
			clock = true
		}
	}
	for _, item := range input {
		if item.Role != "developer" {
			continue
		}
		var parts []struct{ Text string }
		if json.Unmarshal(item.Content, &parts) != nil {
			t.Errorf("%s: invalid developer content", stage)
			return
		}
		for _, part := range parts {
			if _, body, found := strings.Cut(part.Text, "<persistent_mode>"); found {
				text, _, closed := strings.Cut(body, "</persistent_mode>")
				if !closed {
					t.Errorf("%s: unterminated Persistent instruction", stage)
				}
				switch catalogtest.Digest(strings.TrimSpace(text)) {
				case builtinDigest:
					builtin = true
				case catalogtest.PersistentDigest:
					dedicated = true
				default:
					t.Errorf("%s: unrecognized Persistent instruction", stage)
				}
			}
			if _, body, found := strings.Cut(part.Text, "<developer_instructions>"); found {
				hint, _, _ := strings.Cut(body, "</developer_instructions>")
				budget = budget || catalogtest.Digest(strings.TrimSpace(hint)) == catalogtest.BudgetDigest
			}
			if _, after, found := strings.Cut(part.Text, "The task deadline is "); found && len(after) >= len(time.DateOnly) {
				_, err := time.Parse(time.DateOnly, after[:len(time.DateOnly)])
				deadline = err == nil
			}
		}
	}
	astra := want == "astra"
	if clock != (want != "off") || builtin != (want == "builtin") || dedicated != astra || budget != astra || deadline != astra {
		t.Errorf("%s: want Persistent %s; clock=%t builtin=%t dedicated=%t budget=%t deadline=%t", stage, want, clock, builtin, dedicated, budget, deadline)
	}
}

// Project the real response down to direct tools and the two reviewed
// messages. Do not rely on a full template, code mode or a V2 declaration.
func minimalPersistentCatalog(t *testing.T, body []byte) []byte {
	t.Helper()
	var catalog struct {
		Models []map[string]any `json:"models"`
	}
	if json.Unmarshal(body, &catalog) != nil || len(catalog.Models) != 1 {
		t.Error("missing Astra control catalog")
		return nil
	}
	entry := catalog.Models[0]
	catalogtest.CheckPersistent(t, entry, true)
	messages, _ := entry["model_messages"].(map[string]any)
	entry["model_messages"] = map[string]any{
		"persistent_instructions": messages["persistent_instructions"],
		"persistent_turn_budget":  messages["persistent_turn_budget"],
	}
	entry["base_instructions"] = ""
	entry["shell_type"] = "unified_exec"
	for _, key := range []string{"tool_mode", "apply_patch_tool_type", "multi_agent_version", "node_repl_auto_review_required"} {
		delete(entry, key)
	}
	result, err := json.Marshal(catalog)
	if err != nil {
		t.Error("encode Astra control catalog")
	}
	return result
}

func checkPersistentDirectTools(t *testing.T, stage string, tools []cliToolDeclaration) {
	t.Helper()
	var direct, nested bool
	for _, tool := range tools {
		direct = direct || tool.Name == "exec_command"
		nested = nested || tool.Name == "exec"
	}
	if !direct || nested {
		t.Errorf("%s: minimal Persistent control: direct command=%t code mode=%t", stage, direct, nested)
	}
}

func checkPersistentCLI(t *testing.T, bin string) {
	// Reuse the isolated client across fresh exec sessions. Each must fetch
	// its own catalog, preserve the supplied config and make just one request.
	client := newCLIEffortClient(t, bin)
	home := client.home
	astraEmpty := cliCatalogModel{Slug: ultraAstra.Slug}
	for _, tc := range []struct {
		name string
		cliEffortCase
	}{
		{"high", cliEffortCase{catalog: ultraAstra, effort: "high", want: "high", persistent: "off", agents: "explicit"}},
		{"ultra", cliEffortCase{catalog: ultraAstra, effort: "ultra", want: "xhigh", persistent: "off", agents: "proactive"}},
		{"minimal", cliEffortCase{catalog: ultraAstra, effort: "persistent", want: "disabled", persistent: "astra", persistentOnly: true, agents: "v1"}},
		{"stable", cliEffortCase{catalog: ultraAstra, profile: "stable", effort: "persistent", want: "disabled", persistent: "astra", agents: "explicit"}},
		{"experimental", cliEffortCase{catalog: ultraAstra, profile: "experimental", effort: "persistent", want: "disabled", persistent: "astra", agents: "explicit"}},
		{"rollback", cliEffortCase{catalog: astraEmpty, profile: "compatible", effort: "persistent", want: "disabled", persistent: "builtin", agents: "v1"}},
		{"exit_high", cliEffortCase{catalog: astraEmpty, profile: "compatible", effort: "high", want: "high", persistent: "off", agents: "v1"}},
		{"exit_forced_v2", cliEffortCase{catalog: astraEmpty, profile: "compatible", effort: "high", want: "high", persistent: "off", agents: "explicit", agentArgs: []string{"--no-subagents", "--enable", "multi_agent_v2"}}},
		{"exit_no_subagents", cliEffortCase{catalog: astraEmpty, profile: "compatible", effort: "high", want: "high", persistent: "off", agents: "off", agentArgs: []string{"--no-subagents"}}},
		{"sol_empty", cliEffortCase{catalog: cliCatalogModel{Slug: ultraSol.Slug}, profile: "compatible", effort: "persistent", want: "disabled", persistent: "builtin"}},
		{"sol_six", cliEffortCase{catalog: ultraSol, effort: "persistent", want: "low", persistent: "off"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client.checkCLIEffortInHome(t, tc.cliEffortCase)
			entry := singleCLICacheEntry(t, home)
			catalogtest.CheckPersistent(t, entry, tc.catalog.Slug == ultraAstra.Slug && tc.profile != "compatible")
			if tc.persistentOnly {
				messages, _ := entry["model_messages"].(map[string]any)
				base, _ := entry["base_instructions"].(string)
				template, _ := messages["instructions_template"].(string)
				if entry["tool_mode"] == "code_mode_only" || base != "" || template != "" {
					t.Error("minimal control retained code mode or a base template")
				}
			}
		})
	}
}

func singleCLICacheEntry(t *testing.T, home string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, "models_cache.json"))
	var cache struct{ Models []map[string]any }
	if err != nil || json.Unmarshal(raw, &cache) != nil || len(cache.Models) != 1 {
		t.Fatal("missing CLI cache")
	}
	return cache.Models[0]
}
