package responses_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"relaygauge/internal/responses"
)

func TestToolTruncationCatalogHTTP(t *testing.T) {
	// Test every pinned route, including the other Astra models. Only the
	// reviewed experimental slug/version pairs may exceed the official limit.
	raw, err := os.ReadFile("catalog/models.json")
	var snapshot struct{ Models map[string]json.RawMessage }
	if err != nil || json.Unmarshal(raw, &snapshot) != nil || len(snapshot.Models) != 14 {
		t.Fatal("missing pinned model set")
	}
	models := slices.Sorted(maps.Keys(snapshot.Models))
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{Models: models}, nil
	}, nil)
	const current = "?client_version=0.180.0"
	for _, tc := range []struct {
		profile, query string
		astraLimit     int
	}{
		{"", current, 10000}, {"stable", current, 10000}, {"unknown", current, 10000}, {"compatible", current, 10000},
		{"experimental", current, 20000}, {"experimental", "?client_version=0.179.0", 20000},
		{"experimental", "", 10000}, {"experimental", "?client_version=unknown", 10000},
		{"experimental", "?client_version=0.178.0", 10000}, {"experimental", "?client_version=0.181.0", 10000},
		{"experimental", current + "&client_version=0.180.0", 10000}, {"experimental", current + "-rc.1", 10000},
		{"stable", current, 10000},
	} {
		t.Run(tc.profile+tc.query, func(t *testing.T) {
			if tc.profile != "" {
				proxy.SetCapabilityProfile(tc.profile)
			}
			req := httptest.NewRequest(http.MethodGet, "/v1/models"+tc.query, nil)
			req.Header.Set("Authorization", "Bearer fixture")
			w := httptest.NewRecorder()
			proxy.ServeHTTP(w, req)
			var catalog struct {
				Models []struct {
					Slug   string
					Policy struct {
						Mode  string
						Limit int
					} `json:"truncation_policy"`
					AutoCompact json.RawMessage `json:"auto_compact_token_limit"`
				}
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &catalog) != nil || len(catalog.Models) != len(models) {
				t.Fatalf("catalog status=%d models=%d", w.Code, len(catalog.Models))
			}
			for i, m := range catalog.Models {
				want := 10000
				if models[i] == "gpt-6.3-astra" {
					want = tc.astraLimit
				}
				if m.Slug != models[i] || m.Policy.Mode != "tokens" || m.Policy.Limit != want || m.AutoCompact != nil {
					t.Errorf("%s: limit=%d want=%d tokens, explicit auto-compaction=%t", models[i], m.Policy.Limit, want, m.AutoCompact != nil)
				}
			}
		})
	}
}
