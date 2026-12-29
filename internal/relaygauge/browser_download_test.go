package relaygauge

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

type downloadedManifest struct {
	ManifestVersion         int      `json:"manifest_version"`
	Permissions             []string `json:"permissions"`
	OptionalPermissions     []string `json:"optional_permissions"`
	HostPermissions         []string `json:"host_permissions"`
	OptionalHostPermissions []string `json:"optional_host_permissions"`
	ExternallyConnectable   struct {
		Matches []string `json:"matches"`
	} `json:"externally_connectable"`
	Background struct {
		Worker string `json:"service_worker"`
	} `json:"background"`
}

func readExtensionDownload(t *testing.T, result *httptest.ResponseRecorder) (*zip.Reader, downloadedManifest) {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(result.Body.Bytes()), int64(result.Body.Len()))
	if result.Code != http.StatusOK || err != nil {
		t.Fatalf("extension download returned %d, ZIP error %v", result.Code, err)
	}
	manifest, err := archive.Open("manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	defer manifest.Close()
	var extension downloadedManifest
	if err := json.NewDecoder(manifest).Decode(&extension); err != nil || extension.ManifestVersion != 3 {
		t.Fatalf("invalid Chrome manifest: %v", err)
	}
	return archive, extension
}

func TestExtensionDownloadWithSecureCookies(t *testing.T) {
	handler := newTestHandler(t, nil, "fixture", true)
	for _, tc := range []struct {
		name, backend, origin, config string
		want                          []string
	}{
		{"loopback HTTP", "http://127.0.0.1:8769", "http://127.0.0.1:8769", "", []string{"http://127.0.0.1:8769/*"}},
		{"IPv6 loopback", "http://[::1]:8769", "http://[::1]:8769", "", []string{"http://[::1]:8769/*"}},
		{"loopback TLS", "https://127.0.0.1:8769", "https://127.0.0.1:8769", "", []string{"https://127.0.0.1:8769/*"}},
		{"HTTPS proxy", "http://workbench.example", "https://workbench.example", "", []string{"https://workbench.example/*"}},
		{"non-loopback IP", "http://192.0.2.1:8769", "https://192.0.2.1:8769", "", []string{"https://192.0.2.1:8769/*"}},
		{"explicit origins", "http://127.0.0.1:8769", "http://127.0.0.1:8769", "https://workbench.example,http://127.0.0.1:9000",
			[]string{"https://workbench.example/*", "http://127.0.0.1:9000/*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(extensionOriginsEnv, tc.config)
			login := newWebJSON(tc.backend+"/api/login", `{"password":"fixture"}`)
			login.Header.Set("Origin", tc.origin)
			cookie := webLoginCookie(t, callWeb(handler, login, nil))
			download := httptest.NewRequest(http.MethodGet, tc.backend+"/browser-extension.zip", nil)
			_, extension := readExtensionDownload(t, callWeb(handler, download, cookie))
			if !slices.Equal(extension.ExternallyConnectable.Matches, tc.want) {
				t.Errorf("workspace matches = %v, want %v", extension.ExternallyConnectable.Matches, tc.want)
			}
			if len(extension.HostPermissions) != 3+len(tc.want) || !slices.Equal(extension.HostPermissions[3:], tc.want) {
				t.Errorf("host permissions = %v, want workspace permissions %v", extension.HostPermissions, tc.want)
			}
		})
	}
}

func TestBrowserImportRequiresWorkspaceAndShipsLoadableExtension(t *testing.T) {
	t.Setenv(extensionOriginsEnv, "https://workbench.example,https://secondary.workbench.example")
	h := newTestHandler(t, nil, "fixture", false)
	read := func(cookie *http.Cookie) *httptest.ResponseRecorder {
		return callWeb(h, httptest.NewRequest(http.MethodGet, "/browser-extension.zip", nil), cookie)
	}
	if got := read(nil).Code; got != http.StatusUnauthorized {
		t.Fatalf("anonymous download status = %d", got)
	}
	cookie := webLoginCookie(t, callWeb(h, newWebJSON("/api/login", `{"password":"fixture"}`), nil))
	archive, extension := readExtensionDownload(t, read(cookie))
	for _, host := range []string{"https://www.999555999.com/*", "https://api.shuaiapi.com/*", "https://www.nexotoken.net/*"} {
		if !slices.Contains(extension.HostPermissions, host) {
			t.Errorf("Chrome manifest is missing host permission %s", host)
		}
	}
	if !slices.Equal(extension.OptionalHostPermissions, []string{"https://*/*"}) || len(extension.HostPermissions) != 5 ||
		!slices.Equal(extension.HostPermissions[3:], extension.ExternallyConnectable.Matches) {
		t.Error("extension should request access for arbitrary sites only when needed")
	}
	if !slices.Contains(extension.Permissions, "alarms") || slices.Contains(extension.Permissions, "notifications") ||
		!slices.Contains(extension.OptionalPermissions, "notifications") {
		t.Error("desktop notifications must require separate consent")
	}
	if !slices.Equal(extension.ExternallyConnectable.Matches, []string{"https://workbench.example/*", "https://secondary.workbench.example/*"}) {
		t.Fatalf("unexpected extension workspace match patterns: %v", extension.ExternallyConnectable.Matches)
	}
	for _, path := range []string{extension.Background.Worker, "site.js", "shuai.js", "newapi.js", "nexotoken.js", "request-control.js", "authorize.html", "authorize.js", "debug-log.js", "debug.html", "debug-ui.js"} {
		entry, err := archive.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		entry.Close()
	}
	if _, err := archive.Open("access-points.js"); err == nil {
		t.Error("retired access point reader in extension")
	}
	for _, action := range []string{"prepare", "sync"} {
		req := newWebJSON("/api/relay/browser/"+action, "{}")
		req.Header.Set("Origin", "https://www.999555999.com")
		if status := callWeb(h, req, cookie).Code; status != http.StatusForbidden {
			t.Fatalf("%s accepted a cross-origin submission: %d", action, status)
		}
	}
}

func TestExtensionWorkspaceOrigins(t *testing.T) {
	for _, tc := range []struct {
		name, config, host string
		secure             bool
		want               []string
	}{
		{"local", "", "127.0.0.1:29081", false, []string{"http://127.0.0.1:29081/"}},
		{"proxy", "", "board.example", true, []string{"https://board.example/"}},
		{"configured", "https://board.example, https://BOARD.example/,http://localhost:9000", "ignored.example", true, []string{"https://board.example/", "http://localhost:9000/"}},
		{"wildcard", "https://*.example", "", false, nil},
		{"invalid port", "https://board.example:65536", "", false, nil},
		{"unexpected path", "https://board.example/admin", "", false, nil},
		{"invalid host list", "", "one.example,https://two.example", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(extensionOriginsEnv, tc.config)
			h := &benchmarkHandler{secureCookie: tc.secure}
			got, err := h.workspaceOrigins(&http.Request{Host: tc.host})
			if (err != nil) != (tc.want == nil) || !slices.Equal(got, tc.want) {
				t.Fatalf("origins = %v, err = %v", got, err)
			}
		})
	}
}
