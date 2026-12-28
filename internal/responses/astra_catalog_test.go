package responses

import (
	"maps"
	"reflect"
	"testing"
)

func TestAstraCatalogFieldsAreScopedToAuditedClientVersions(t *testing.T) {
	// Preserve the legacy experiment except messages for an unlisted mode.
	const version = "0.179.0"
	entry, ok := modelCatalogEntry("gpt-6.3-astra", 0, version, profileExperimental)
	if !ok {
		t.Fatalf("modelCatalogEntry(%q) missing", version)
	}
	for key, want := range astra.Fields {
		if key == "truncation_policy" {
			continue // The service profile overrides the pinned CLI catalog value.
		}
		if key == "model_messages" {
			messages := maps.Clone(want.(map[string]any))
			for _, field := range []string{"persistent_instructions", "persistent_turn_budget"} {
				if _, ok := messages[field]; !ok {
					t.Fatalf("legacy snapshot lost %s", field)
				}
				delete(messages, field)
			}
			want = messages
		}
		if got := entry[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("version %s changed audited field %q", version, key)
		}
	}
	if entry["base_instructions"] != astra.Fields["base_instructions"] {
		t.Errorf("version %s did not receive the audited base instructions", version)
	}

	for _, version := range []string{"", "0.178.0", "0.181.0", "unknown"} {
		entry, ok := modelCatalogEntry("gpt-6.3-astra", 0, version, profileExperimental)
		if !ok {
			t.Fatalf("modelCatalogEntry(%q) missing", version)
		}
		if _, exists := entry["tool_mode"]; exists {
			t.Errorf("unaudited version %q received version-specific tool_mode", version)
		}
		if entry["context_window"] != 272000 || entry["max_context_window"] != 872000 {
			t.Errorf("version %q lost the stable context metadata", version)
		}
	}
}

func TestAstraCapabilityProfiles(t *testing.T) {
	stable, _ := modelCatalogEntry("gpt-6.3-astra", 0, "0.180.0", profileStable)
	if stable["default_reasoning_level"] != "low" {
		t.Fatalf("stable default reasoning = %v, want low", stable["default_reasoning_level"])
	}
	if stable["default_verbosity"] != "low" {
		t.Fatalf("stable default verbosity = %v, want low", stable["default_verbosity"])
	}
	if stable["tool_mode"] != "code_mode_only" {
		t.Fatal("stable profile omitted reviewed code mode")
	}
	experimental, _ := modelCatalogEntry("gpt-6.3-astra", 0, "0.180.0", profileExperimental)
	if experimental["tool_mode"] != "code_mode_only" {
		t.Fatal("experimental profile omitted audited tool metadata")
	}
	compatible, _ := modelCatalogEntry("gpt-6.3-astra", 0, "0.180.0", profileCompatible)
	if compatible["support_verbosity"] != false || len(compatible["supported_reasoning_levels"].([]any)) != 0 {
		t.Error("compatibility profile exposed verbosity or reasoning levels")
	}
}

func TestAstraTruncationPolicyFollowsCapabilityProfile(t *testing.T) {
	want := map[capabilityProfile]int{
		profileStable:       10_000,
		profileExperimental: 20_000,
		profileCompatible:   10_000,
	}
	for profile, limit := range want {
		entry, ok := modelCatalogEntry("gpt-6.3-astra", 0, "0.180.0", profile)
		if !ok {
			t.Fatalf("modelCatalogEntry(%q) missing", profile)
		}
		policy, ok := entry["truncation_policy"].(map[string]any)
		if !ok || policy["mode"] != "tokens" || policy["limit"] != limit {
			t.Errorf("profile %q truncation_policy = %#v, want token limit %d", profile, entry["truncation_policy"], limit)
		}
	}
	for _, version := range []string{"", "0.178.0", "0.181.0"} {
		entry, _ := modelCatalogEntry("gpt-6.3-astra", 0, version, profileExperimental)
		policy := entry["truncation_policy"].(map[string]any)
		if policy["limit"] != 10_000 {
			t.Errorf("unaudited version %q truncation limit = %#v, want 10000", version, policy["limit"])
		}
	}
}
