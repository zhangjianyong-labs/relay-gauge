package relaygauge

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"relaygauge/internal/responses/catalogtest"
)

type failingCatalogWriter struct {
	http.ResponseWriter
	err error
}

func (w failingCatalogWriter) Write(body []byte) (int, error) {
	return len(body) - 1, w.err
}

func TestCLICatalogWrite(t *testing.T) {
	original := httptest.NewRecorder()
	original.Header().Set("Content-Length", "2")
	body := []byte(`{"models":[]}`)
	for _, tc := range []struct{ writeErr, want error }{
		{nil, io.ErrShortWrite}, {io.ErrClosedPipe, io.ErrClosedPipe},
	} {
		w := failingCatalogWriter{httptest.NewRecorder(), tc.writeErr}
		if err := writeCLIResponse(w, original, body); !errors.Is(err, tc.want) {
			t.Errorf("catalog write error = %v, want %v", err, tc.want)
		}
	}
}

func writeCLIResponse(w http.ResponseWriter, recorder *httptest.ResponseRecorder, body []byte) error {
	for key, values := range recorder.Header() {
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(recorder.Code)
	n, err := w.Write(body)
	if err != nil {
		return err
	}
	if n != len(body) {
		return io.ErrShortWrite
	}
	return nil
}

type cliCatalogLevel = catalogtest.Level
type cliCatalogModel = catalogtest.Model

func TestCLICatalogCache(t *testing.T) {
	home := t.TempDir()
	cache := `{"models":[{"slug":"gpt-6.2-sol","supported_reasoning_levels":[{"effort":"low","description":"A"},{"effort":"xhigh","description":"B"}],"default_reasoning_level":"low","multi_agent_reasoning_effort":"xhigh"}]}`
	if err := os.WriteFile(filepath.Join(home, "models_cache.json"), []byte(cache), 0600); err != nil {
		t.Fatal(err)
	}
	want := cliCatalogModel{Slug: "gpt-6.2-sol", Levels: []cliCatalogLevel{{Effort: "low", Description: "A"}, {Effort: "xhigh", Description: "B"}}, Default: "low", Mapping: "xhigh"}
	if err := verifyCLICatalog(home, want); err != nil {
		t.Fatal(err)
	}
	for field, change := range map[string]func(*cliCatalogModel){
		"slug":    func(m *cliCatalogModel) { m.Slug += "-alias" },
		"order":   func(m *cliCatalogModel) { m.Levels = []cliCatalogLevel{m.Levels[1], m.Levels[0]} },
		"default": func(m *cliCatalogModel) { m.Default = "xhigh" },
		"mapping": func(m *cliCatalogModel) { m.Mapping = "" },
	} {
		other := want
		change(&other)
		if verifyCLICatalog(home, other) == nil {
			t.Errorf("accepted different %s", field)
		}
	}
}

// verifyCLICatalog reads the cache left by this CLI invocation, not a second
// model-list request. Use a fresh CODEX_HOME for each independent control.
func verifyCLICatalog(home string, want ...cliCatalogModel) error {
	cache, err := os.ReadFile(filepath.Join(home, "models_cache.json"))
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("CLI model cache: %w", os.ErrNotExist)
	}
	if err != nil {
		return errors.New("CLI model cache unavailable")
	}
	return catalogtest.VerifyJSON(cache, want...)
}
