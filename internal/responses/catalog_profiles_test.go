package responses_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"relaygauge/internal/responses"
	"relaygauge/internal/responses/catalogtest"
)

const (
	currentCatalog = "?client_version=0.180.0"
	legacyCatalog  = "?client_version=0.179.0"
)

type profileCase struct {
	profile, query string
	enabled        bool
}

// Change profiles on one proxy. The image route must never become visible.
func checkCatalogProfiles(t *testing.T, slugs []string, check func(*testing.T, profileCase, []map[string]any, []byte)) {
	t.Helper()
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{Models: append([]string{"gpt-image-1"}, slugs...)}, nil
	}, nil)
	for _, tc := range []profileCase{
		{"", currentCatalog, true}, {"stable", currentCatalog, true}, {"unknown", currentCatalog, true}, {"experimental", currentCatalog, true}, {"compatible", currentCatalog, false},
		{"stable", legacyCatalog, false}, {"experimental", legacyCatalog, false}, {"compatible", legacyCatalog, false},
		{"stable", "", false}, {"experimental", "", false}, {"experimental", "?client_version=unknown", false},
		{"stable", "?client_version=0.181.0", false}, {"experimental", "?client_version=0.181.0", false},
		{"stable", currentCatalog + "&client_version=0.180.0", false}, {"experimental", currentCatalog + "&client_version=0.180.0", false},
	} {
		t.Run(tc.profile+tc.query, func(t *testing.T) {
			if tc.profile != "" {
				proxy.SetCapabilityProfile(tc.profile)
			}
			req := httptest.NewRequest(http.MethodGet, "/v1/models"+tc.query, nil)
			req.Header.Set("Authorization", "Bearer fixture")
			w := httptest.NewRecorder()
			proxy.ServeHTTP(w, req)
			var catalog struct{ Models []map[string]any }
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &catalog) != nil || len(catalog.Models) != len(slugs) {
				t.Fatalf("catalog status=%d count=%d", w.Code, len(catalog.Models))
			}
			check(t, tc, catalog.Models, w.Body.Bytes())
		})
	}
}

func TestBasicCatalogProfilesHTTP(t *testing.T) {
	slugs := []string{"gpt-5.5", "gpt-6-luna", "gpt-5.6-luna"}
	checkCatalogProfiles(t, slugs, func(t *testing.T, tc profileCase, entries []map[string]any, body []byte) {
		var want []catalogtest.Model
		for i, expected := range catalogtest.Basic {
			entry := entries[i]
			catalogtest.CheckPersistent(t, entry, false)
			model, agent := expected.Model, expected.Agent
			slug := model.Slug
			if entry["priority"] != float64(i) || entry["context_window"] != 272000.0 || entry["max_context_window"] != expected.MaxWindow {
				t.Errorf("%s: unexpected priority or context windows", slug)
			}
			if !tc.enabled {
				model, agent = catalogtest.Model{Slug: slug}, ""
				for _, key := range []string{"default_reasoning_level", "tool_mode", "model_messages", "supports_image_detail_original", "default_verbosity"} {
					if _, exists := entry[key]; exists {
						t.Errorf("%s: unexpected %s", slug, key)
					}
				}
			}
			if got, exists := entry["multi_agent_version"]; exists != (agent != "") || exists && got != agent {
				t.Errorf("%s: want agent version %q", slug, agent)
			}
			if _, exists := entry["multi_agent_reasoning_effort"]; exists {
				t.Errorf("%s: unexpected Ultra mapping", slug)
			}
			want = append(want, model)
		}
		if err := catalogtest.VerifyJSON(body, want...); err != nil {
			t.Error(err)
		}
	})
}

func TestUltraCatalogProfilesHTTP(t *testing.T) {
	var slugs []string
	for _, m := range catalogtest.Ultra {
		slugs = append(slugs, m.Slug)
	}
	checkCatalogProfiles(t, slugs, func(t *testing.T, tc profileCase, entries []map[string]any, body []byte) {
		// The legacy experiment keeps V2, but does not list Persistent.
		legacy := tc.profile == "experimental" && tc.query == legacyCatalog
		var want []catalogtest.Model
		for i, model := range catalogtest.Ultra {
			agent := "v2"
			if !tc.enabled {
				model, agent = catalogtest.Model{Slug: model.Slug}, ""
				if model.Slug == "gpt-6.3-astra" && tc.profile != "compatible" {
					model.Levels, model.Default = catalogtest.Levels[1:3], "high"
					if legacy {
						agent = "v2"
					}
				}
			}
			catalogtest.CheckPersistent(t, entries[i], model.Slug == catalogtest.Astra.Slug && tc.enabled)
			for key, expected := range map[string]string{
				"multi_agent_version": agent, "multi_agent_reasoning_effort": model.Mapping, "default_reasoning_level": model.Default,
			} {
				if got, exists := entries[i][key]; exists != (expected != "") || exists && got != expected {
					t.Errorf("%s: unexpected %s, want %q (empty means omitted)", model.Slug, key, expected)
				}
			}
			want = append(want, model)
		}
		if err := catalogtest.VerifyJSON(body, want...); err != nil {
			t.Error(err)
		}
	})
}

func TestDisplayCatalogProfilesHTTP(t *testing.T) {
	var slugs []string
	for _, m := range catalogtest.Display {
		slugs = append(slugs, m.Slug)
	}
	checkCatalogProfiles(t, slugs, func(t *testing.T, tc profileCase, entries []map[string]any, body []byte) {
		for i, want := range catalogtest.Display {
			entry, model := entries[i], want.Slug
			if entry["slug"] != model || entry["priority"] != float64(i) || entry["context_window"] != want.Window || entry["max_context_window"] != want.Maximum {
				t.Errorf("%s: unexpected visible model, priority or context windows", model)
			}
			var original, verbosity any // absent in the minimal catalog
			if tc.profile != "compatible" {
				switch {
				case tc.query == currentCatalog:
					original, verbosity = true, want.Verbosity
				case model == "gpt-6.3-astra":
					verbosity = "medium"
					if tc.profile == "experimental" && tc.query == legacyCatalog {
						original = true
					}
				}
			}
			if entry["supports_image_detail_original"] != original || entry["support_verbosity"] != (verbosity != nil) || entry["default_verbosity"] != verbosity {
				t.Errorf("%s: original=%v verbosity=%v default=%v", model, entry["supports_image_detail_original"], entry["support_verbosity"], entry["default_verbosity"])
			}
		}
	})
}
