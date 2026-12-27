package relaygauge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
	"relaygauge/internal/responses/catalogtest"
)

type displayCase struct {
	scenario, effort, verbosity             string
	detail, defaultVerbosity, wantVerbosity string
}

func checkCLIDisplayPreferences(t *testing.T, bin string) {
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	for _, want := range catalogtest.Display {
		model, def := want.Slug, want.Verbosity
		t.Run(model, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, "input.png"), picture.Bytes(), 0600); err != nil {
				t.Fatal(err)
			}
			// Keep the same image and client home across new sessions and the rollback.
			cases := []displayCase{
				{"stable", "medium", "", "original", def, def},
				{"stable", "high", "medium", "original", def, "medium"},
				{"compatible", "high", "medium", "high", "", ""},
			}
			if model == "gpt-6.2-sol" {
				cases = append(cases,
					displayCase{"image_only", "high", "medium", "original", "", ""},
					displayCase{"verbosity_only", "high", "medium", "high", "low", "medium"},
					displayCase{"unknown_catalog", "high", "medium", "high", "", ""},
				)
			}
			for _, tc := range cases {
				t.Run(tc.scenario+"_"+tc.effort, func(t *testing.T) { checkDisplayRequest(t, bin, home, model, tc) })
			}
		})
	}
}

func (tc displayCase) check(t *testing.T, model, stage string, input io.Reader) {
	var req struct {
		Model     string
		Reasoning struct{ Effort string }
		Text      struct{ Verbosity json.RawMessage }
		Input     []struct {
			Role    string
			Content []struct{ Type, Detail string }
		}
	}
	if json.NewDecoder(input).Decode(&req) != nil || req.Model != model {
		t.Errorf("%s: invalid request or wrong model", stage)
		return
	}
	if req.Reasoning.Effort != tc.effort {
		t.Errorf("%s: effort = %q, want %q", stage, req.Reasoning.Effort, tc.effort)
	}
	var verbosity string
	if tc.wantVerbosity == "" {
		if req.Text.Verbosity != nil {
			t.Errorf("%s: unsupported verbosity should be omitted", stage)
		}
	} else if json.Unmarshal(req.Text.Verbosity, &verbosity) != nil || verbosity != tc.wantVerbosity {
		t.Errorf("%s: verbosity = %q, want %q", stage, verbosity, tc.wantVerbosity)
	}
	images := 0
	for _, item := range req.Input {
		for _, part := range item.Content {
			if item.Role == "user" && part.Type == "input_image" {
				images++
				if part.Detail != tc.detail {
					t.Errorf("%s: image detail = %q, want %q", stage, part.Detail, tc.detail)
				}
			}
		}
	}
	if images != 1 {
		t.Errorf("%s: user images = %d, want 1", stage, images)
	}
}

func checkDisplayRequest(t *testing.T, bin, home, model string, tc displayCase) {
	var catalogs, inbound, calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		tc.check(t, model, "upstream", r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture-ok"}]}}

data: {"type":"response.completed","response":{"id":"resp_test"}}

`)
	}))
	defer upstream.Close()
	proxy := responses.NewProxy(func(string) error { return nil }, func(string, string) (responses.Upstream, error) {
		return responses.Upstream{BaseURL: upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, upstream.Client().Transport)
	if tc.scenario == "compatible" {
		proxy.SetCapabilityProfile("compatible")
	}
	var control *httptest.ResponseRecorder
	var body []byte
	switch tc.scenario {
	case "image_only", "verbosity_only", "unknown_catalog":
		control, body = displayControl(t, proxy, tc.scenario)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			catalogs.Add(1)
			if r.URL.Query().Get("client_version") != "0.180.0" {
				t.Error("unexpected CLI version")
			}
			if control != nil {
				if err := writeCLIResponse(w, control, body); err != nil {
					t.Errorf("write control catalog: %v", err)
				}
				return
			}
		case "/v1/responses":
			inbound.Add(1)
			var buf bytes.Buffer
			tc.check(t, model, "inbound", io.TeeReader(r.Body, &buf))
			r.Body = io.NopCloser(io.MultiReader(&buf, r.Body))
		}
		proxy.ServeHTTP(w, r)
	}))
	defer server.Close()
	cfg := fmt.Sprintf("model = %q\nmodel_reasoning_effort = %q\n", model, tc.effort)
	if tc.verbosity != "" {
		cfg += fmt.Sprintf("model_verbosity = %q\n", tc.verbosity)
	}
	cfg += fmt.Sprintf(`model_provider = "fixture"
[model_providers.fixture]
name = "Fixture"
base_url = "%[1]s/v1"
model_catalog_url = "%[1]s/v1/models"
env_key = "FIXTURE_KEY"
wire_api = "responses"
request_max_retries = 0
stream_max_retries = 0
[analytics]
enabled = false
`, server.URL)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	cmd := astraFixtureCommand(ctx, bin, home, "exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only", "--image", "input.png", "--", "Protocol check")
	output, err := cmd.Output()
	if err != nil || inbound.Load() != 1 || calls.Load() != 1 || catalogs.Load() == 0 || !bytes.Contains(output, []byte("fixture-ok")) {
		t.Fatalf("CLI %v, inbound %d, upstream %d, catalogs %d", err, inbound.Load(), calls.Load(), catalogs.Load())
	}
	cache, err := os.ReadFile(filepath.Join(home, "models_cache.json"))
	var catalog struct {
		Models []struct {
			Slug      string
			Original  bool   `json:"supports_image_detail_original"`
			Verbosity bool   `json:"support_verbosity"`
			Default   string `json:"default_verbosity"`
		}
	}
	if err != nil || json.Unmarshal(cache, &catalog) != nil || len(catalog.Models) != 1 || catalog.Models[0].Slug != model {
		t.Fatal("CLI cache: missing catalog or wrong model")
	}
	got := catalog.Models[0]
	if got.Original != (tc.detail == "original") || got.Verbosity != (tc.defaultVerbosity != "") || got.Default != tc.defaultVerbosity {
		t.Errorf("CLI cache: original=%t verbosity=%t default=%q", got.Original, got.Verbosity, got.Default)
	}
}

// Synthetic controls replay a separate unknown-version HTTP catalog, with
// at most one preference enabled. Never change the running CLI's version.
func displayControl(t *testing.T, proxy http.Handler, scenario string) (*httptest.ResponseRecorder, []byte) {
	req := httptest.NewRequest(http.MethodGet, "/v1/models?client_version=unknown", nil)
	req.Header.Set("Authorization", "Bearer fixture")
	control := httptest.NewRecorder()
	proxy.ServeHTTP(control, req)
	var catalog struct {
		Models []map[string]any `json:"models"`
	}
	if control.Code != http.StatusOK || json.Unmarshal(control.Body.Bytes(), &catalog) != nil || len(catalog.Models) != 1 {
		t.Fatal("invalid control catalog")
	}
	entry := catalog.Models[0]
	switch scenario {
	case "image_only":
		entry["supports_image_detail_original"] = true
	case "verbosity_only":
		entry["support_verbosity"], entry["default_verbosity"] = true, "low"
	}
	body, err := json.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	return control, body
}
