package responses

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Simulate partial review without changing the official fields. Keep this test
// serial: the approval fixture is shared by the catalog HTTP handler.
func TestDisplayPartialReviewHTTP(t *testing.T) {
	const slug = "gpt-6.2-sol"
	previous := displayReviews[slug]
	t.Cleanup(func() { displayReviews[slug] = previous })
	proxy := NewProxy(func(string) error { return nil }, func(string, string) (Upstream, error) {
		return Upstream{Models: []string{slug}}, nil
	}, nil)
	for _, review := range []displayReview{{original: true}, {verbosity: true}, {}} {
		displayReviews[slug] = review
		req := httptest.NewRequest(http.MethodGet, "/v1/models?client_version=0.180.0", nil)
		req.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		proxy.ServeHTTP(w, req)
		var catalog struct{ Models []map[string]any }
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &catalog) != nil || len(catalog.Models) != 1 {
			t.Fatalf("catalog status=%d count=%d", w.Code, len(catalog.Models))
		}
		entry := catalog.Models[0]
		if (entry["supports_image_detail_original"] == true) != review.original || entry["support_verbosity"] != review.verbosity || (entry["default_verbosity"] != nil) != review.verbosity {
			t.Errorf("independent review %+v: original=%v verbosity=%v default=%v", review, entry["supports_image_detail_original"], entry["support_verbosity"], entry["default_verbosity"])
		}
	}
}
