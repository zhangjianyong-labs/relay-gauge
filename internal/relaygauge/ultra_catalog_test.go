package relaygauge

import (
	"bytes"
	"encoding/json"
	"testing"

	"relaygauge/internal/responses/catalogtest"
)

var ultraAstra = catalogtest.Astra
var ultraSol = catalogtest.Sol

func checkUltraCLIEfforts(t *testing.T, bin string) {
	for name, tc := range map[string]cliEffortCase{
		"disabled_high":  {catalog: ultraAstra, effort: "high", want: "high", agentArgs: []string{"--no-subagents"}, agents: "off"},
		"disabled_ultra": {catalog: ultraAstra, effort: "ultra", want: "xhigh", agentArgs: []string{"--no-subagents"}, agents: "off"},
		"forced":         {catalog: ultraAstra, effort: "ultra", want: "xhigh", agentArgs: []string{"--no-subagents", "--enable", "multi_agent_v2"}, agents: "proactive"},
		"compatible":     {catalog: cliCatalogModel{Slug: ultraAstra.Slug}, profile: "compatible", effort: "high", want: "high", agents: "v1"},
	} {
		t.Run(name, func(t *testing.T) { checkCLIEffort(t, bin, tc) })
	}
	for _, model := range catalogtest.Ultra {
		t.Run(model.Slug, func(t *testing.T) {
			t.Parallel()
			t.Run("unset", func(t *testing.T) {
				checkCLIEffort(t, bin, cliEffortCase{catalog: model, want: model.Default, agents: "explicit"})
			})
			for _, level := range catalogtest.Levels {
				t.Run(level.Effort, func(t *testing.T) {
					want := level.Effort
					agents := "explicit"
					switch level.Effort {
					case "ultra":
						agents = "proactive"
						want = model.Mapping
						if want == "" {
							want = "max"
						}
					case "persistent":
						want = model.Default
						if model.Slug == ultraAstra.Slug {
							want = "disabled"
						}
					}
					checkCLIEffort(t, bin, cliEffortCase{catalog: model, effort: level.Effort, want: want, agents: agents})
				})
			}
		})
	}
}

type cliAgentInput struct {
	Role    string
	Content json.RawMessage
}

func checkCLIAgents(t *testing.T, stage, want string, tools []cliToolDeclaration, input []cliAgentInput) {
	t.Helper()
	var v1, spawn, wait bool
	for _, tool := range tools {
		switch tool.Name {
		case "multi_agent_v1", "spawn_agent":
			v1 = true
		case "collaboration":
			for _, nested := range tool.Tools {
				switch nested.Name {
				case "spawn_agent":
					spawn = true
				case "wait_agent":
					wait = true
				}
			}
		}
	}
	var explicit, proactive bool
	for _, item := range input {
		if item.Role == "developer" {
			explicit = explicit || (bytes.Contains(item.Content, []byte("Do not spawn sub-agents unless")) &&
				bytes.Contains(item.Content, []byte("explicitly ask for sub-agents")))
			proactive = proactive || bytes.Contains(item.Content, []byte("Proactive multi-agent delegation is active"))
		}
	}
	v2 := want == "explicit" || want == "proactive"
	if spawn != v2 || wait != v2 || v1 != (want == "v1") || explicit != (want == "explicit") || proactive != (want == "proactive") {
		t.Errorf("%s: want %s; v1=%t spawn=%t wait=%t explicit=%t proactive=%t", stage, want, v1, spawn, wait, explicit, proactive)
	}
}

func checkUltraConcurrentAgents(t *testing.T, bin string) {
	for _, model := range []cliCatalogModel{ultraAstra, ultraSol} {
		for _, effort := range []string{"high", "ultra"} {
			t.Run(model.Slug+"/"+effort, func(t *testing.T) {
				want := "high"
				if effort == "ultra" {
					want = "xhigh"
				}
				checkConcurrentAgents(t, bin, cliEffortCase{catalog: model, effort: effort, want: want})
			})
		}
	}
}
