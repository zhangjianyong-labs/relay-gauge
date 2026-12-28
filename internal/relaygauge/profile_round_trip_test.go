package relaygauge

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"relaygauge/internal/responses/catalogtest"
)

func checkCLIProfileRoundTrip(t *testing.T, bin string) {
	client := newCLIEffortClient(t, bin)
	base := strings.TrimSpace(bundledCLITemplates(t, bin)[ultraAstra.Slug])
	if base == "" {
		t.Fatal("missing bundled Astra template")
	}
	var highConfig []byte
	forced := []string{"--no-subagents", "--enable", "multi_agent_v2"}
	// One client, no cache deletion. Hold High constant across profile changes,
	// then distinguish provider rollback from removing each local override.
	for _, step := range []struct {
		profile, effort, want, agents, persistent string
		args                                      []string
	}{
		{"experimental", "high", "high", "explicit", "off", nil},
		{"stable", "high", "high", "explicit", "off", nil},
		{"stable", "ultra", "xhigh", "proactive", "off", nil},
		{"stable", "persistent", "disabled", "explicit", "astra", nil},
		{"compatible", "persistent", "disabled", "v1", "builtin", nil},
		{"compatible", "", "", "v1", "off", nil},
		{"compatible", "ultra", "medium", "v1", "off", nil},
		{"compatible", "ultra", "medium", "proactive", "off", forced},
		{"compatible", "high", "high", "explicit", "off", forced},
		{"compatible", "high", "high", "off", "off", []string{"--no-subagents"}},
		{"compatible", "high", "high", "v1", "off", nil},
		{"stable", "high", "high", "explicit", "off", nil},
		{"stable", "", "low", "explicit", "off", nil},
		{"experimental", "high", "high", "explicit", "off", nil},
		{"experimental", "ultra", "xhigh", "proactive", "off", nil},
		{"experimental", "persistent", "disabled", "explicit", "astra", nil},
	} {
		effort := step.effort
		if effort == "" {
			effort = "unset"
		}
		t.Run(step.profile+"/"+effort+"_"+step.agents, func(t *testing.T) {
			model, limit := ultraAstra, 10000
			compatible := step.profile == "compatible"
			if compatible {
				model = cliCatalogModel{Slug: ultraAstra.Slug}
			} else if step.profile == "experimental" {
				limit = 20000
			}
			client.checkCLIEffortInHome(t, cliEffortCase{
				catalog: model, profile: step.profile, effort: step.effort, want: step.want,
				agents: step.agents, persistent: step.persistent, agentArgs: step.args, astraTemplate: base,
			})
			checkAstraLimitCache(t, client.home, limit, !compatible)
			entry := singleCLICacheEntry(t, client.home)
			catalogtest.CheckPersistent(t, entry, !compatible)
			messages, _ := entry["model_messages"].(map[string]any)
			// The CLI caches the canonical template, not both HTTP fields.
			template, _ := messages["instructions_template"].(string)
			wantTemplate := base
			if compatible {
				wantTemplate = ""
			}
			if strings.TrimSpace(template) != wantTemplate {
				t.Error("unexpected cached Astra template")
			}
			if step.effort == "high" {
				cfg, err := os.ReadFile(filepath.Join(client.home, "config.toml"))
				if err != nil || highConfig != nil && !bytes.Equal(highConfig, cfg) {
					t.Fatal("expected unchanged High configuration including provider and catalog URL")
				}
				highConfig = cfg
			}
		})
	}
}

func checkAstraProfileRequest(t *testing.T, stage string, tc cliEffortCase, tools []cliToolDeclaration, input []cliAgentInput, verbosity *string) {
	t.Helper()
	compatible := tc.profile == "compatible"
	declaredEditingTools(t, tools, !compatible, compatible)
	hit := false
	for _, item := range input {
		if item.Role != "developer" {
			continue
		}
		var parts []struct{ Text string }
		if json.Unmarshal(item.Content, &parts) != nil {
			t.Errorf("%s: invalid developer content", stage)
			continue
		}
		for _, part := range parts {
			hit = hit || strings.Contains(part.Text, tc.astraTemplate)
		}
	}
	if hit == compatible {
		t.Errorf("%s: %s bundled template hit=%t", stage, tc.profile, hit)
	}
	if compatible && verbosity != nil || !compatible && (verbosity == nil || *verbosity != "low") {
		t.Errorf("%s: unexpected %s default verbosity (present=%t)", stage, tc.profile, verbosity != nil)
	}
}
