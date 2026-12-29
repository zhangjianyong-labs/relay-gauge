package responses

import (
	"encoding/json"
	"os"
	"testing"
)

func TestCodexCatalogSnapshot(t *testing.T) {
	raw, err := os.ReadFile("catalog/models.json")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Notice  string `json:"modified_notice"`
		Version string
		Source  string `json:"source_sha256"`
		Models  map[string]struct {
			Levels     []struct{ Effort, Description string } `json:"supported_reasoning_levels"`
			Default    string                                 `json:"default_reasoning_level"`
			Mapping    string                                 `json:"multi_agent_reasoning_effort"`
			Agent      string                                 `json:"multi_agent_version"`
			Original   bool                                   `json:"supports_image_detail_original"`
			Verbosity  bool                                   `json:"support_verbosity"`
			Detail     string                                 `json:"default_verbosity"`
			Truncation struct {
				Mode  string
				Limit int
			} `json:"truncation_policy"`
			Shell    string                     `json:"shell_type"`
			Patch    string                     `json:"apply_patch_tool_type"`
			Mode     string                     `json:"tool_mode"`
			Review   *bool                      `json:"node_repl_auto_review_required"`
			Messages map[string]json.RawMessage `json:"model_messages"`
		}
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Notice != "Modified by RelayGauge: selected and adapted from the OpenAI Codex model catalog." {
		t.Error("missing modification notice")
	}
	if snapshot.Version != "0.180.0" || snapshot.Source != "46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb" || len(snapshot.Models) != len(codexModelContexts) {
		t.Fatal("review pinned version, source hash and model registry")
	}
	defaults, agents := map[string]int{}, map[string]int{}
	mapped := 0
	for slug := range codexModelContexts {
		m, ok := snapshot.Models[slug]
		if !ok {
			t.Fatalf("missing registered slug %s", slug)
		}
		defaults[m.Default]++
		agents[m.Agent]++
		if m.Mapping != "" {
			mapped++
			if m.Mapping != "xhigh" {
				t.Errorf("%s: unexpected Ultra mapping", slug)
			}
		}
		detail := "low"
		if slug == "gpt-daybreak-red-latest" {
			detail = "high"
		}
		if !m.Original || !m.Verbosity || m.Detail != detail || m.Truncation.Mode != "tokens" || m.Truncation.Limit != 10000 {
			t.Errorf("%s: unexpected image, verbosity or truncation metadata", slug)
		}
		var template string
		if json.Unmarshal(m.Messages["instructions_template"], &template) != nil || template == "" || m.Shell != "shell_command" || m.Patch != "freeform" {
			t.Errorf("%s: incomplete instruction and tool group", slug)
		}
		mode := "code_mode_only"
		if slug == "gpt-5.5" {
			mode = ""
		}
		if m.Mode != mode {
			t.Errorf("%s: unexpected tool mode", slug)
		}
		review := false
		switch slug {
		case "gpt-6.3-astra", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6-astra", "gpt-6.1-sol", "gpt-6.1-terra", "gpt-6-sol":
			review = true
		}
		if (m.Review != nil) != review || m.Review != nil && !*m.Review {
			t.Errorf("%s: unexpected Node REPL review protection", slug)
		}
		n := 1
		if slug == "gpt-6.3-astra" {
			n += 2
		}
		if len(m.Messages) != n {
			t.Errorf("%s: unexpected message fields", slug)
		}
		for _, key := range []string{"persistent_instructions", "persistent_turn_budget"} {
			if _, exists := m.Messages[key]; exists != (slug == "gpt-6.3-astra") {
				t.Errorf("%s: unexpected presence of %s", slug, key)
			}
		}
		for _, level := range m.Levels {
			if level.Description == "" {
				t.Errorf("%s: missing description for %s", slug, level.Effort)
			}
		}
	}
	if defaults["low"] != 8 || defaults["medium"] != 6 || agents["v2"] != 12 || agents["v1"] != 1 || agents[""] != 1 || mapped != 6 {
		t.Errorf("defaults=%v agent versions=%v mappings=%d", defaults, agents, mapped)
	}
}
