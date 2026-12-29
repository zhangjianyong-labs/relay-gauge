// Package catalogtest shares independent expectations between the public
// catalog HTTP tests and the CLI cache and request tests.
package catalogtest

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
)

type Level struct {
	Effort      string `json:"effort"`
	Description string `json:"description"`
}

type Model struct {
	Slug    string  `json:"slug"`
	Levels  []Level `json:"supported_reasoning_levels"`
	Default string  `json:"default_reasoning_level"`
	Mapping string  `json:"multi_agent_reasoning_effort"`
}

// Independent expectations for the candidates in both HTTP and the CLI cache.
var Levels = []Level{
	{"low", "Fast responses with lighter reasoning"},
	{"medium", "Balances speed and reasoning depth for everyday tasks"},
	{"high", "Greater reasoning depth for complex problems"},
	{"xhigh", "Extra high reasoning depth for complex problems"},
	{"max", "Maximum reasoning depth for the hardest problems"},
	{"ultra", "Maximum reasoning with automatic task delegation"},
	{"persistent", "Keep working on long-running tasks"},
}

var Basic = []struct {
	Model     Model
	Agent     string
	MaxWindow float64
}{
	{Model{Slug: "gpt-5.5", Levels: Levels[:4], Default: "medium"}, "", 272000},
	{Model{Slug: "gpt-6-luna", Levels: Levels[:5], Default: "medium"}, "v2", 872000},
	{Model{Slug: "gpt-5.6-luna", Levels: Levels[:5], Default: "medium"}, "v1", 872000},
}

var Astra = Model{Slug: "gpt-6.3-astra", Levels: Levels, Default: "low", Mapping: "xhigh"}
var Sol = Model{Slug: "gpt-6.2-sol", Levels: Levels[:6], Default: "low", Mapping: "xhigh"}

var Ultra = []Model{
	Astra, Sol,
	{Slug: "gpt-6.2-astra", Levels: Levels[:6], Default: "low", Mapping: "xhigh"},
	{Slug: "gpt-6-astra", Levels: Levels[:6], Default: "low", Mapping: "xhigh"},
	{Slug: "gpt-6.1-sol", Levels: Levels[:6], Default: "low", Mapping: "xhigh"},
	{Slug: "gpt-6.1-terra", Levels: Levels[:6], Default: "low", Mapping: "xhigh"},
	{Slug: "gpt-5.6-sol", Levels: Levels[:6], Default: "low"},
	{Slug: "gpt-daybreak-blue-latest", Levels: Levels[:6], Default: "low"},
	{Slug: "gpt-6-sol", Levels: Levels[:6], Default: "medium"},
	{Slug: "gpt-5.6-terra", Levels: Levels[:6], Default: "medium"},
	{Slug: "gpt-daybreak-red-latest", Levels: Levels[:6], Default: "medium"},
}

var Display = []struct {
	Slug, Verbosity string
	Window, Maximum float64
}{
	{"gpt-6.3-astra", "low", 272000, 872000},
	{"gpt-6.2-sol", "low", 500000, 872000},
	{"gpt-6.2-astra", "low", 272000, 872000},
	{"gpt-6-astra", "low", 272000, 872000},
	{"gpt-6.1-sol", "low", 500000, 872000},
	{"gpt-6.1-terra", "low", 500000, 872000},
	{"gpt-6-sol", "low", 272000, 872000},
	{"gpt-6-luna", "low", 272000, 872000},
	{"gpt-5.6-sol", "low", 272000, 872000},
	{"gpt-5.6-terra", "low", 272000, 872000},
	{"gpt-5.6-luna", "low", 272000, 872000},
	{"gpt-daybreak-blue-latest", "low", 272000, 872000},
	{"gpt-daybreak-red-latest", "high", 372000, 372000},
	{"gpt-5.5", "low", 272000, 272000},
}

func VerifyJSON(body []byte, want ...Model) error {
	var catalog struct{ Models []Model }
	if json.Unmarshal(body, &catalog) != nil || catalog.Models == nil {
		return errors.New("invalid model catalog")
	}
	if len(catalog.Models) != len(want) {
		return fmt.Errorf("model count = %d, want %d", len(catalog.Models), len(want))
	}
	for i, got := range catalog.Models {
		if got.Slug != want[i].Slug {
			return fmt.Errorf("model %d: expected exact slug %s", i, want[i].Slug)
		}
		if got.Levels == nil || !slices.Equal(got.Levels, want[i].Levels) {
			return fmt.Errorf("%s: reasoning candidates, order or descriptions differ", got.Slug)
		}
		if got.Default != want[i].Default || got.Mapping != want[i].Mapping {
			return fmt.Errorf("%s: default/mapping = %q/%q, want %q/%q", got.Slug, got.Default, got.Mapping, want[i].Default, want[i].Mapping)
		}
	}
	return nil
}

// Digests of the two reviewed 0.180.0 Astra messages, not copies of prompt text.
const (
	PersistentDigest = "f13237bcc5af66c6bd936b34c06238ff5e984139a71b9fc16f19a104a93af829"
	BudgetDigest     = "b784e84405095b662695b69719ac64dbeaaa0233c7eeb7ab2a3f2d4682d5b33c"
)

func Digest(text string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(text))) }

func CheckPersistent(t *testing.T, entry map[string]any, want bool) {
	t.Helper()
	messages, _ := entry["model_messages"].(map[string]any)
	_, instructions := messages["persistent_instructions"]
	_, budget := messages["persistent_turn_budget"]
	if instructions != want || budget != want {
		t.Errorf("%s: persistent instructions=%t budget=%t, want both %t", entry["slug"], instructions, budget, want)
		return
	}
	if !want {
		return
	}
	text, _ := messages["persistent_instructions"].(string)
	turn, _ := messages["persistent_turn_budget"].(map[string]any)
	hint, _ := turn["instructions"].(string)
	if Digest(text) != PersistentDigest || Digest(hint) != BudgetDigest ||
		turn["deadline_template"] != "The task deadline is {{ deadline }}." || len(turn) != 4 ||
		turn["budget_seconds"] != 86400.0 || turn["refresh_interval_seconds"] != 43200.0 {
		t.Error("Astra Persistent instructions or 86400s/43200s turn budget differ from the reviewed catalog")
	}
}
