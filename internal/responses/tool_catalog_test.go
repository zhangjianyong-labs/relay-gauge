package responses

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func toolCatalogHTTP(t *testing.T, profile, version string, models []string) []map[string]any {
	t.Helper()
	proxy := NewProxy(func(string) error { return nil }, func(string, string) (Upstream, error) { return Upstream{Models: models}, nil }, nil)
	if profile != "" {
		proxy.SetCapabilityProfile(profile)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/models"+version, nil)
	req.Header.Set("Authorization", "Bearer fixture")
	w := httptest.NewRecorder()
	proxy.ServeHTTP(w, req)
	var catalog struct{ Models []map[string]any }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &catalog) != nil || len(catalog.Models) != len(models) {
		t.Fatalf("catalog status=%d count=%d", w.Code, len(catalog.Models))
	}
	return catalog.Models
}

// Tool approval must neither replace nor gate the separately reviewed Persistent fields.
func checkAstraToolCatalogEfforts(t *testing.T, entry map[string]any) {
	t.Helper()
	levels, _ := entry["supported_reasoning_levels"].([]any)
	messages, _ := entry["model_messages"].(map[string]any)
	if len(levels) != 7 || messages["persistent_instructions"] == nil || messages["persistent_turn_budget"] == nil {
		t.Fatal("expected seven Astra levels with Persistent instructions and budget")
	}
	last, _ := levels[6].(map[string]any)
	if last["effort"] != "persistent" {
		t.Error("expected Persistent as the seventh Astra level")
	}
}

func TestToolCatalogProfilesHTTP(t *testing.T) {
	models := slices.Sorted(maps.Keys(codexModelContexts))
	const current = "?client_version=0.180.0"
	for _, tc := range []struct {
		profile, query string
		enabled        bool
	}{
		{"", current, true}, {"stable", current, true}, {"experimental", current, true}, {"compatible", current, false},
		{"stable", "?client_version=0.179.0", false}, {"experimental", "?client_version=0.179.0", false},
		{"experimental", "", false}, {"experimental", "?client_version=unknown", false},
		{"stable", "?client_version=0.181.0", false}, {"experimental", current + "&client_version=0.180.0", false},
	} {
		t.Run(tc.profile+tc.query, func(t *testing.T) {
			for i, entry := range toolCatalogHTTP(t, tc.profile, tc.query, models) {
				slug := models[i]
				if entry["slug"] != slug {
					t.Fatalf("expected slug %s", slug)
				}
				if slug == "gpt-6.3-astra" && tc.profile == "experimental" && tc.query == "?client_version=0.179.0" {
					continue
				} // Legacy fields checked separately.
				for _, key := range []string{"guardian", "auto_review_model_override", "include_plugin_usage_instructions", "include_skills_usage_instructions", "include_apps_usage_instructions", "supports_audio"} {
					if _, ok := entry[key]; ok {
						t.Errorf("%s: unexpected %s", slug, key)
					}
				}
				if tools, ok := entry["experimental_supported_tools"].([]any); !ok || len(tools) != 0 {
					t.Errorf("%s: expected empty experimental tools", slug)
				}
				messages, _ := entry["model_messages"].(map[string]any)
				if !tc.enabled {
					if entry["base_instructions"] != "" || entry["shell_type"] != "unified_exec" || messages != nil || entry["tool_mode"] != nil || entry["apply_patch_tool_type"] != nil || entry["node_repl_auto_review_required"] != nil {
						t.Errorf("%s: expected minimal tools and no template", slug)
					}
					continue
				}
				if slug == "gpt-6.3-astra" {
					checkAstraToolCatalogEfforts(t, entry)
				}
				for key := range messages {
					if key != "instructions_template" && !(slug == "gpt-6.3-astra" && (key == "persistent_instructions" || key == "persistent_turn_budget")) {
						t.Errorf("%s: unexpected message %s", slug, key)
					}
				}
				template, _ := messages["instructions_template"].(string)
				if slug == "gpt-5.5" && (strings.Contains(template, "multi_tool_use.parallel") || !strings.Contains(template, "You parallelize tool calls") || !strings.Contains(template, "Do not chain shell commands")) {
					t.Error("5.5 must omit only the unavailable parallel tool requirement")
				}
				if template == "" || entry["base_instructions"] != template {
					t.Errorf("%s: missing or inconsistent base instructions", slug)
				}
				for _, key := range []string{"tool_mode", "shell_type", "apply_patch_tool_type", "node_repl_auto_review_required"} {
					got, present := entry[key]
					want, required := codexCatalog.Models[slug][key]
					if present != required || got != want {
						t.Errorf("%s: unexpected %s", slug, key)
					}
				}
			}
		})
	}
}

// Fault-inject a private copy of one snapshot row; observe only the public catalog.
func TestToolCatalogWithholdsIncompleteGroupsHTTP(t *testing.T) {
	for slug, fields := range codexCatalog.Models {
		missing := []string{"instructions_template", "shell_type", "apply_patch_tool_type"}
		if slug != "gpt-5.5" {
			missing = append(missing, "tool_mode")
		}
		if fields["node_repl_auto_review_required"] == true {
			missing = append(missing, "node_repl_auto_review_required")
		}
		for _, key := range missing {
			t.Run(slug+"/"+key, func(t *testing.T) {
				row := maps.Clone(fields)
				if key == "instructions_template" {
					messages := maps.Clone(fields["model_messages"].(map[string]any))
					delete(messages, key)
					row["model_messages"] = messages
				} else {
					delete(row, key)
				}
				codexCatalog.Models[slug] = row
				defer func() { codexCatalog.Models[slug] = fields }()
				for _, profile := range []string{"stable", "experimental"} {
					entry := toolCatalogHTTP(t, profile, "?client_version=0.180.0", []string{slug})[0]
					if slug == "gpt-6.3-astra" {
						checkAstraToolCatalogEfforts(t, entry)
					}
					messages, _ := entry["model_messages"].(map[string]any)
					if entry["base_instructions"] != "" || messages["instructions_template"] != nil || entry["shell_type"] != "unified_exec" || entry["apply_patch_tool_type"] != nil || entry["tool_mode"] != nil || entry["node_repl_auto_review_required"] != nil {
						t.Errorf("%s exposed an incomplete group", profile)
					}
				}
			})
		}
	}
}
