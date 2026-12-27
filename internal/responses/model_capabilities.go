package responses

import (
	_ "embed"
	"encoding/json"
	"maps"
	"slices"
)

// Generated from OpenAI Codex, Apache-2.0. See catalog/NOTICE and catalog/LICENSE.
//
//go:embed catalog/astra.json
var astraJSON []byte

var astra struct {
	Versions []string
	Fields   map[string]any
}

//go:embed catalog/models.json
var codexCatalogJSON []byte

var codexCatalog struct {
	Version string
	Models  map[string]map[string]any
}

func init() {
	if err := json.Unmarshal(codexCatalogJSON, &codexCatalog); err != nil {
		panic(err)
	}
	if err := json.Unmarshal(astraJSON, &astra); err != nil {
		panic(err)
	}
	// Both audited CLIs derive the same base text from this literal template.
	astra.Fields["base_instructions"] = astra.Fields["model_messages"].(map[string]any)["instructions_template"].(string)
}

type capabilityProfile string

const (
	profileStable       capabilityProfile = "stable"
	profileExperimental capabilityProfile = "experimental"
	profileCompatible   capabilityProfile = "compatible"
)

// codexModelContext records the context limits advertised by the Codex CLI
// 0.179.0 bundled model catalog. Keep slugs exact so gateway aliases cannot
// silently inherit a window they may not support.
type codexModelContext struct {
	contextWindow    int
	maxContextWindow int
}

type contextCapabilityDiagnostic struct {
	workingWindowTokens          int
	maximumWindowTokens          int
	autoCompactDefaultTokens     int
	autoCompactDefaultPercent    int
	autoCompactValueIsClientSide bool
}

func contextCapabilityFor(model string) (contextCapabilityDiagnostic, bool) {
	context, ok := codexModelContexts[model]
	if !ok {
		return contextCapabilityDiagnostic{}, false
	}
	return contextCapabilityDiagnostic{
		workingWindowTokens:          context.contextWindow,
		maximumWindowTokens:          context.maxContextWindow,
		autoCompactDefaultTokens:     context.contextWindow * 90 / 100,
		autoCompactDefaultPercent:    90,
		autoCompactValueIsClientSide: true,
	}, true
}

func toolOutputTruncationLimit(model, version string, profile capabilityProfile) int {
	// All pinned models use 10000 tokens, also the compatibility default.
	// Adding an Astra client to the metadata snapshot does not by itself
	// approve the larger experimental output budget.
	if profile == profileExperimental && model == "gpt-6.3-astra" && slices.Contains(astra.Versions, version) {
		switch version {
		case "0.179.0", "0.180.0":
			return 20_000
		}
	}
	return 10_000
}

var codexModelContexts = map[string]codexModelContext{
	"gpt-6.3-astra":            {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-6.2-sol":              {contextWindow: 500_000, maxContextWindow: 872_000},
	"gpt-6.2-astra":            {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-6-astra":              {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-6.1-sol":              {contextWindow: 500_000, maxContextWindow: 872_000},
	"gpt-6.1-terra":            {contextWindow: 500_000, maxContextWindow: 872_000},
	"gpt-6-sol":                {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-6-luna":               {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-5.6-sol":              {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-5.6-terra":            {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-5.6-luna":             {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-daybreak-blue-latest": {contextWindow: 272_000, maxContextWindow: 872_000},
	"gpt-daybreak-red-latest":  {contextWindow: 372_000, maxContextWindow: 372_000},
	"gpt-5.5":                  {contextWindow: 272_000, maxContextWindow: 272_000},
}

// HasCodexModelMetadata reports whether the exact model slug has context
// metadata in the Codex CLI model catalog used by this service.
func HasCodexModelMetadata(model string) bool {
	_, ok := codexModelContexts[model]
	return ok
}

func modelCatalogEntry(model string, priority int, version string, profile capabilityProfile) (map[string]any, bool) {
	context, ok := codexModelContexts[model]
	if !ok {
		return nil, false
	}
	entry := map[string]any{
		"slug": model, "display_name": model, "visibility": "list",
		"supported_in_api": true, "priority": priority,
		"shell_type": "unified_exec", "supported_reasoning_levels": []any{},
		"base_instructions": "",
		"support_verbosity": false, "supports_reasoning_summary_parameter": false,
		"context_window": context.contextWindow, "max_context_window": context.maxContextWindow,
		"experimental_supported_tools": []string{},
	}
	// Advertise only profile-approved request options for the exact model slug.
	if model == "gpt-6.3-astra" && profile != profileCompatible {
		entry["supported_reasoning_levels"] = []map[string]string{
			{"effort": "medium", "description": "Balances speed and reasoning depth for everyday tasks"},
			{"effort": "high", "description": "Greater reasoning depth for complex problems"},
		}
		entry["support_verbosity"] = true
		entry["default_verbosity"] = "medium"
		entry["default_reasoning_level"] = "high"
		// Keep the legacy experiment, except messages for the unlisted Persistent mode.
		if profile == profileExperimental && version == "0.179.0" && slices.Contains(astra.Versions, version) {
			maps.Copy(entry, astra.Fields)
			messages := maps.Clone(astra.Fields["model_messages"].(map[string]any))
			delete(messages, "persistent_instructions")
			delete(messages, "persistent_turn_budget")
			entry["model_messages"] = messages
		}
	}
	// Updating the source tag alone does not approve a new client runtime.
	if version == "0.180.0" && version == codexCatalog.Version && profile != profileCompatible {
		applyCatalogCapabilities(entry, codexCatalog.Models[model], model)
	}
	entry["truncation_policy"] = map[string]any{"mode": "tokens", "limit": toolOutputTruncationLimit(model, version, profile)}
	return entry, true
}

// Snapshot fields are read-only. Review each group independently before publishing it.
func applyCatalogCapabilities(entry, fields map[string]any, model string) {
	displayReviews[model].apply(entry, fields)
	copyCatalogFields(entry, fields, "supported_reasoning_levels", "default_reasoning_level",
		"multi_agent_version", "multi_agent_reasoning_effort")
	applyToolCapabilities(entry, fields, model)
	applyPersistentCapabilities(entry, fields, model)
}

func applyPersistentCapabilities(entry, fields map[string]any, model string) {
	if model != "gpt-6.3-astra" {
		return
	}
	copyCatalogMessages(entry, fields, "persistent_instructions", "persistent_turn_budget")
}

// Merge only reviewed message keys, without mutating shared snapshots or other groups.
func copyCatalogMessages(entry, fields map[string]any, keys ...string) {
	existing, _ := entry["model_messages"].(map[string]any)
	messages := maps.Clone(existing)
	if messages == nil {
		messages = make(map[string]any)
	}
	reviewed, _ := fields["model_messages"].(map[string]any)
	copyCatalogFields(messages, reviewed, keys...)
	entry["model_messages"] = messages
}

func copyCatalogFields(entry, fields map[string]any, keys ...string) {
	for _, key := range keys {
		if value, ok := fields[key]; ok {
			entry[key] = value
		}
	}
}
