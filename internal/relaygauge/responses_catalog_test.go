package relaygauge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/mod/semver"
	"relaygauge/internal/responses"
	"relaygauge/internal/responses/catalogtest"
)

func codexCLIVersionNumber(version string) string {
	return strings.TrimPrefix(version, "codex-cli ")
}

func codexFixtureCommand(ctx context.Context, bin, home string, args ...string) *exec.Cmd {
	options := []string{"--disable", "plugins", "--disable", "shell_snapshot"}
	cmd := exec.CommandContext(ctx, bin, append(options, args...)...)
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CODEX_HOME=" + home, "GIT_ALLOW_PROTOCOL="}
	return cmd
}

func TestResponsesCodexHTTPSCatalogAndRouting(t *testing.T) {
	bin := os.Getenv("RELAYGAUGE_TEST_CODEX")
	if bin == "" {
		t.Skip("set RELAYGAUGE_TEST_CODEX to the codex executable")
	}
	if os.Getenv("PELICAN_TEST_MYSQL_SOCKET") == "" {
		t.Fatal("Codex acceptance requires a disposable MySQL socket")
	}
	store, db := openRelayTestStore(t)
	const (
		clientKey   = "fixture-client"
		password    = "fixture-admin"
		movingModel = "gpt-6.3-astra"
		visionModel = "gpt-5.5"
		extraModel  = "gpt-6.2-sol"
	)

	finishA := make(chan struct{})
	newGateway := func(group, key string, models []string, hold <-chan struct{}) (*httptest.Server, *atomic.Int32) {
		calls := new(atomic.Int32)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			var input struct {
				Model  string
				Stream bool
				Input  []struct {
					Content []struct {
						Type string
					}
				}
			}
			if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" || r.Header.Get("Authorization") != "Bearer "+key ||
				json.NewDecoder(r.Body).Decode(&input) != nil || !input.Stream || !slices.Contains(models, input.Model) {
				t.Errorf("unexpected request at gateway %s for model %q", group, input.Model)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if input.Model == visionModel && (len(input.Input) != 1 || len(input.Input[0].Content) != 1 || input.Input[0].Content[0].Type != "input_image") {
				t.Error("vision fixture did not receive the image input")
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", group+":"+input.Model)
			w.(http.Flusher).Flush()
			if hold != nil && input.Model == movingModel {
				select {
				case <-hold:
				case <-r.Context().Done():
					return
				}
			}
			fmt.Fprintf(w, "data: {\"type\":\"response.completed\",\"response\":{\"id\":%q}}\n\n", "completed-"+group)
		}))
		t.Cleanup(server.Close)
		return server, calls
	}
	modelsA, modelsB := []string{movingModel, extraModel}, []string{visionModel, movingModel}
	const keyA, keyB = "fixture-dedicated-a", "fixture-dedicated-b"
	gatewayA, callsA := newGateway("A", keyA, modelsA, finishA)
	gatewayB, callsB := newGateway("B", keyB, modelsB, nil)
	importGroup := func(gateway, group, key string, models []string) int64 {
		conn, err := store.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: gateway, BaseURL: gateway + "/v1", Name: group, AccountID: "42", Session: []byte(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		result, err := store.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: conn.ID, Revision: conn.Revision, RemoteID: group, RemoteKeyID: key, Name: group, Model: models[0], Models: models, APIKey: key, Multiplier: 1, StableID: true})
		if err != nil {
			t.Fatal(err)
		}
		return result.ID
	}
	groupA := importGroup(gatewayA.URL, "A", keyA, modelsA)
	groupB := importGroup(gatewayB.URL, "B", keyB, modelsB)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codex-relay.json"), []byte(`{"client_key":"`+clientKey+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	h := newTestHandler(t, store, password, true)
	if err := store.bootstrapCodexRelay(dir); err != nil {
		t.Fatal(err)
	}
	configClient(t, store)(syncURL, "{}", 200)
	// The real proxy transport rejects loopback upstreams. Use the test transport for the two fixtures.
	h.responses = responses.NewProxy(store.authorizeCodexKey, store.responsesUpstream, http.DefaultTransport)
	h.responses.SetTransportOverride(http.DefaultTransport)
	var codexCatalogRequests atomic.Int32
	proxy, caFile := newCodexFixtureHTTPS(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" && r.URL.Query().Get("client_version") != "" {
			if r.Method != http.MethodGet || r.TLS == nil || r.Header.Get("Authorization") != "Bearer "+clientKey {
				t.Error("Codex did not request the catalog over HTTPS with its client Key")
			}
			codexCatalogRequests.Add(1)
		}
		h.ServeHTTP(w, r)
	}))
	client := proxy.Client()
	client.Timeout = 10 * time.Second
	var cookie *http.Cookie
	request := func(method, path, key, body string) *http.Response {
		req, err := http.NewRequestWithContext(t.Context(), method, proxy.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "/api/") {
			req.Header.Set("Origin", proxy.URL)
			if cookie != nil {
				req.AddCookie(cookie)
			}
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	read := func(res *http.Response, status int) []byte {
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || status != res.StatusCode {
			t.Fatalf("%s: HTTP %d, want %d; read error %v; body %s", res.Request.URL.Path, res.StatusCode, status, err, body)
		}
		return body
	}
	login := request(http.MethodPost, "/api/login", "", `{"password":"`+password+`"}`)
	read(login, http.StatusOK)
	if len(login.Cookies()) != 1 || login.Cookies()[0].Name != sessionCookie {
		t.Fatalf("login returned invalid cookies: %d", len(login.Cookies()))
	}
	cookie = login.Cookies()[0]
	saveRoute := func(model string, group int64) {
		saveCodexRoutePassingWork(t, store, db, group, model)
		read(request(http.MethodPost, "/api/codex/routes", "", fmt.Sprintf(`{"model":%q,"group_id":%d}`, model, group)), http.StatusOK)
	}
	saveRoute(movingModel, groupA)
	saveRoute(visionModel, groupB)
	var settings codexRelaySettings
	if err := json.Unmarshal(read(request(http.MethodGet, "/api/codex/relay-settings", "", ""), http.StatusOK), &settings); err != nil {
		t.Fatal(err)
	}
	if len(settings.Groups) != 2 || settings.Groups[0].StationID <= 0 || settings.Groups[1].StationID <= 0 ||
		settings.Groups[0].StationID == settings.Groups[1].StationID ||
		settings.Routes[movingModel] != groupA || settings.Routes[visionModel] != groupB {
		t.Fatal("workspace settings must expose both stations and their saved routes")
	}
	read(request(http.MethodGet, "/v1/models", "wrong", ""), http.StatusUnauthorized)

	config := fmt.Sprintf(`model_provider = "relaygauge"
[model_providers.relaygauge]
name = "RelayGauge"
base_url = "%s/v1"
env_key = "RELAYGAUGE_API_KEY"
wire_api = "responses"
supports_websockets = false
request_max_retries = 0
stream_max_retries = 0
`, proxy.URL)
	checkCatalog := func(want ...string) {
		var catalog struct {
			Models []struct{ Slug string }
		}
		if err := json.Unmarshal(read(request(http.MethodGet, "/v1/models", clientKey, ""), http.StatusOK), &catalog); err != nil {
			t.Fatal(err)
		}
		var returned []string
		for _, model := range catalog.Models {
			returned = append(returned, model.Slug)
		}
		slices.Sort(returned)
		slices.Sort(want)
		if !slices.Equal(returned, want) {
			t.Fatalf("HTTPS model catalog = %v, want %v", returned, want)
		}
		before := codexCatalogRequests.Load()
		cliModels := codexFixtureModels(t, bin, config, caFile, clientKey)
		if codexCatalogRequests.Load() <= before {
			t.Fatalf("Codex did not refresh the HTTPS catalog: model list %v", cliModels)
		}
		slices.Sort(cliModels)
		if !slices.Equal(cliModels, want) {
			t.Fatalf("Codex model list = %v, want %v", cliModels, want)
		}
	}
	checkCatalog(movingModel, visionModel)
	saveRoute(extraModel, groupA)
	checkCatalog(movingModel, visionModel, extraModel)

	textBody := fmt.Sprintf(`{"model":%q,"stream":true}`, movingModel)
	active := request(http.MethodPost, "/v1/responses", clientKey, textBody)
	defer active.Body.Close()
	firstStream := bufio.NewReader(active.Body)
	line, err := firstStream.ReadString('\n')
	if err != nil || active.StatusCode != http.StatusOK || !strings.Contains(line, "A:"+movingModel) {
		t.Fatalf("first stream: HTTP %d, first event %q, read error %v", active.StatusCode, line, err)
	}
	saveRoute(movingModel, groupB)
	checkResponse := func(body, group, model string) {
		result := string(read(request(http.MethodPost, "/v1/responses", clientKey, body), http.StatusOK))
		if !strings.Contains(result, group+":"+model) || !strings.Contains(result, "completed-"+group) {
			t.Fatalf("response for %s through group %s: %s", model, group, result)
		}
	}
	checkResponse(textBody, "B", movingModel)
	close(finishA)
	remaining, err := io.ReadAll(firstStream)
	if err != nil || !bytes.Contains(remaining, []byte("completed-A")) {
		t.Fatalf("original stream completion: %s, read error %v", remaining, err)
	}
	checkResponse(fmt.Sprintf(`{"model":%q,"stream":true,"input":[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,fixture"}]}]}`, visionModel), "B", visionModel)
	checkResponse(fmt.Sprintf(`{"model":%q,"stream":true}`, extraModel), "A", extraModel)
	if _, err := db.Exec("UPDATE relay_group_bindings SET unavailable=1 WHERE group_id=?", groupB); err != nil {
		t.Fatal(err)
	}
	configClient(t, store)(syncURL, "{}", 200)
	unavailable := read(request(http.MethodPost, "/v1/responses", clientKey, textBody), http.StatusServiceUnavailable)
	var failure struct {
		Error struct{ Code, Message string }
	}
	if err := json.Unmarshal(unavailable, &failure); err != nil || failure.Error.Code != "relay_unavailable" || !strings.Contains(failure.Error.Message, movingModel) {
		t.Fatalf("unavailable route response: %s", unavailable)
	}
	read(request(http.MethodDelete, "/api/codex/routes", "", fmt.Sprintf(`{"model":%q}`, extraModel)), http.StatusOK)
	checkCatalog()
	if callsA.Load() != 2 || callsB.Load() != 2 {
		t.Fatalf("upstream calls: A=%d, B=%d; want 2 each", callsA.Load(), callsB.Load())
	}
}

func newCodexFixtureHTTPS(t *testing.T, handler http.Handler) (*httptest.Server, string) {
	t.Helper()
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "RelayGauge test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caPub, caKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, caPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafPub, leafKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, leafPub, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "test-ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server, caFile
}

func codexFixtureModels(t *testing.T, bin, config, caFile, clientKey string) []string {
	t.Helper()
	// A fresh CLI home forces a remote refresh independently of Codex's catalog cache.
	codexHome := t.TempDir()
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := codexFixtureCommand(ctx, bin, codexHome, "app-server")
	cmd.Env = append(cmd.Env, "NVM_DIR="+os.Getenv("NVM_DIR"), "CODEX_CA_CERTIFICATE="+caFile, "RELAYGAUGE_API_KEY="+clientKey)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	wait := sync.OnceFunc(func() {
		cancel()
		_ = cmd.Wait()
	})
	defer wait()
	send := func(message string) {
		if _, err := fmt.Fprintln(in, message); err != nil {
			wait()
			t.Fatalf("write Codex app-server request: %v\n%s", err, &stderr)
		}
	}
	scanner := bufio.NewScanner(out)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	receive := func(id int) json.RawMessage {
		for scanner.Scan() {
			var message struct {
				ID            int
				Result, Error json.RawMessage
			}
			if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
				t.Fatalf("decode Codex app-server response: %v, %s", err, scanner.Bytes())
			}
			if message.ID == id {
				if len(message.Error) != 0 {
					t.Fatalf("Codex app-server request %d returned %s", id, message.Error)
				}
				return message.Result
			}
		}
		wait()
		t.Fatalf("missing Codex app-server response %d: %v\n%s", id, scanner.Err(), &stderr)
		return nil
	}
	send(`{"method":"initialize","id":1,"params":{"clientInfo":{"name":"relaygauge-test","title":"RelayGauge Test","version":"1.0"}}}`)
	receive(1)
	send(`{"method":"initialized"}`)
	send(`{"method":"model/list","id":2,"params":{"limit":100}}`)
	var result struct {
		Data []struct{ Model string }
	}
	if err := json.Unmarshal(receive(2), &result); err != nil {
		t.Fatal(err)
	}
	var models []string
	for _, model := range result.Data {
		models = append(models, model.Model)
	}
	return models
}

func fixtureCLIVersion(t *testing.T, bin string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	versionOutput, err := codexFixtureCommand(ctx, bin, t.TempDir(), "--version").Output()
	if err != nil {
		t.Fatalf("read Codex CLI version: %v", err)
	}
	return strings.TrimSpace(string(versionOutput))
}

// Exercise an explicit loopback catalog without touching the user's cache or a database.
func TestAstraCLI(t *testing.T) {
	bin := os.Getenv("RELAYGAUGE_TEST_CODEX")
	if bin == "" {
		t.Skip("set RELAYGAUGE_TEST_CODEX to an audited codex executable")
	}
	version := fixtureCLIVersion(t, bin)
	versionNumber := codexCLIVersionNumber(version)
	if !semver.IsValid("v"+versionNumber) || semver.Compare("v"+versionNumber, "v0.179.0") < 0 {
		t.Fatalf("TestAstraCLI requires Codex CLI 0.179.0 or newer, got %q", version)
	}
	if versionNumber == "0.180.0" {
		t.Run("profile_round_trip", func(t *testing.T) { checkCLIProfileRoundTrip(t, bin) })
		t.Run("catalog_tools", func(t *testing.T) { checkCLICatalogTools(t, bin) })
		t.Run("tool_truncation", func(t *testing.T) { checkAstraToolTruncation(t, bin) })
		t.Run("basic_efforts", func(t *testing.T) { checkBasicCLIEfforts(t, bin) })
		t.Run("display_preferences", func(t *testing.T) { checkCLIDisplayPreferences(t, bin) })
		t.Run("persistent_mode", func(t *testing.T) { checkPersistentCLI(t, bin) })
		t.Run("ultra_efforts", func(t *testing.T) { checkUltraCLIEfforts(t, bin) })
		t.Run("ultra_concurrent_agents", func(t *testing.T) { checkUltraConcurrentAgents(t, bin) })
	}
	t.Run("offline_features", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		output, err := codexFixtureCommand(ctx, bin, t.TempDir(), "features", "list").Output()
		if err != nil {
			t.Fatalf("read effective CLI features: %v", err)
		}
		features := make(map[string]string)
		for line := range strings.Lines(string(output)) {
			if fields := strings.Fields(line); len(fields) >= 2 {
				features[fields[0]] = fields[len(fields)-1]
			}
		}
		for _, name := range []string{"plugins", "shell_snapshot"} {
			if features[name] != "false" {
				t.Errorf("CLI fixture must disable %s", name)
			}
		}
	})
	t.Run("tools", func(t *testing.T) { checkAstraTools(t, bin, version) })
	t.Run("concurrent_agents", func(t *testing.T) { checkAstraConcurrentAgents(t, bin) })
	t.Run("context_compaction", func(t *testing.T) { checkAstraContextCompaction(t, bin) })
	t.Run("mcp_reasoning_verbosity", func(t *testing.T) { checkAstraMCPMatrix(t, bin) })
	// Keep the legacy two-choice controls independent of the production profile.
	astra := cliCatalogModel{Slug: "gpt-6.3-astra", Levels: []cliCatalogLevel{{Effort: "medium", Description: "fixture medium"}, {Effort: "high", Description: "fixture high"}}, Default: "high"}
	for _, tc := range []struct{ name, effort, defaultLevel, want string }{
		{"low", "low", "high", "low"},
		{"medium", "medium", "high", "medium"},
		{"high", "high", "high", "high"},
		{"xhigh", "xhigh", "high", "high"},
		{"max", "max", "high", "high"},
		{"ultra", "ultra", "high", "high"},
		{"persistent", "persistent", "medium", "medium"},
		{"unset", "", "medium", "medium"},
		{"unset_high", "", "high", "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			catalog := astra
			catalog.Default = tc.defaultLevel
			checkCLIEffort(t, bin, cliEffortCase{catalog: catalog, synthetic: true, effort: tc.effort, want: tc.want})
		})
	}
	// These synthetic menus test client selection, not production support for advanced modes.
	sol := cliCatalogModel{Slug: "gpt-6.2-sol", Default: "low", Mapping: "xhigh", Levels: []cliCatalogLevel{
		{Effort: "low", Description: "fixture low"}, {Effort: "medium", Description: "fixture medium"}, {Effort: "high", Description: "fixture high"},
		{Effort: "xhigh", Description: "fixture xhigh"}, {Effort: "max", Description: "fixture max"}, {Effort: "ultra", Description: "fixture ultra"},
	}}
	seven := sol
	seven.Slug = astra.Slug
	seven.Levels = append(seven.Levels, cliCatalogLevel{Effort: "persistent", Description: "fixture persistent"})
	for name, tc := range map[string]cliEffortCase{
		"truncated_persistent":    {catalog: seven, synthetic: true, truncate: true, effort: "persistent", want: "disabled"},
		"truncated_unset":         {catalog: astra, synthetic: true, truncate: true},
		"astra_persistent_listed": {catalog: seven, synthetic: true, effort: "persistent", want: "disabled"},
		"sol_persistent_unlisted": {catalog: sol, synthetic: true, effort: "persistent", want: "low"},
		"sol_ultra":               {catalog: sol, synthetic: true, effort: "ultra", want: "xhigh"},
		"sol_empty_max":           {catalog: cliCatalogModel{Slug: sol.Slug}, profile: "compatible", effort: "max", want: "max"},
		"sol_empty_persistent":    {catalog: cliCatalogModel{Slug: sol.Slug}, profile: "compatible", effort: "persistent", want: "disabled"},
	} {
		t.Run(name, func(t *testing.T) { t.Parallel(); checkCLIEffort(t, bin, tc) })
	}

}

type cliEffortCase struct {
	catalog             cliCatalogModel
	synthetic, truncate bool
	profile             string
	effort, want        string
	agents              string
	agentArgs           []string
	persistent          string
	persistentOnly      bool
	astraTemplate       string
}

func checkCLIEffort(t *testing.T, bin string, tc cliEffortCase) {
	t.Helper()
	newCLIEffortClient(t, bin).checkCLIEffortInHome(t, tc)
}

// Keep both URLs fixed across sequential exec sessions, but publish fresh
// expectations and counters together before starting each new CLI process.
type cliEffortHandlers struct {
	relay, upstream http.HandlerFunc
}

type cliEffortClient struct {
	bin, home       string
	relay, upstream *httptest.Server
	current         atomic.Pointer[cliEffortHandlers]
}

func newCLIEffortClient(t *testing.T, bin string) *cliEffortClient {
	c := &cliEffortClient{bin: bin, home: t.TempDir()}
	c.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.current.Load().upstream(w, r)
	}))
	t.Cleanup(c.upstream.Close)
	c.relay = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.current.Load().relay(w, r)
	}))
	t.Cleanup(c.relay.Close)
	return c
}

func (c *cliEffortClient) checkCLIEffortInHome(t *testing.T, tc cliEffortCase) {
	t.Helper()
	bin, home := c.bin, c.home
	model, effort, want := tc.catalog.Slug, tc.effort, tc.want
	var inbound, calls, catalogs atomic.Int32
	checkRequest := func(stage string, input io.Reader) {
		var body struct {
			Model     string
			Reasoning struct{ Effort *string }
			Tools     []cliToolDeclaration
			Text      struct{ Verbosity *string }
			Input     []cliAgentInput
		}
		if json.NewDecoder(input).Decode(&body) != nil || body.Model != model {
			t.Errorf("%s: invalid request or wrong model", stage)
			return
		}
		if tc.astraTemplate != "" {
			checkAstraProfileRequest(t, stage, tc, body.Tools, body.Input, body.Text.Verbosity)
		}
		if tc.agents != "" {
			checkCLIAgents(t, stage, tc.agents, body.Tools, body.Input)
		}
		if tc.persistent != "" {
			checkCLIPersistent(t, stage, tc.persistent, body.Tools, body.Input)
		}
		if tc.persistentOnly {
			checkPersistentDirectTools(t, stage, body.Tools)
		}
		got := body.Reasoning.Effort
		if want == "" && got == nil {
			t.Logf("%s: %s effort omitted", stage, model)
			return
		}
		if got == nil || *got != want {
			actual := "<unset>"
			if got != nil {
				actual = *got
			}
			t.Errorf("%s: CLI effort for %q, want %q, got %q", stage, effort, want, actual)
			return
		}
		t.Logf("%s: %s effort=%s", stage, model, *got)
	}
	upstream := func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		checkRequest("upstream", r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"type":"response.output_item.done","item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture-ok"}]}}

data: {"type":"response.completed","response":{"id":"resp_test"}}

`)
	}
	proxy := responses.NewProxy(func(string) error { return nil }, func(_, requested string) (responses.Upstream, error) {
		if requested == "" {
			catalogs.Add(1)
		}
		return responses.Upstream{BaseURL: c.upstream.URL + "/v1", APIKey: "fixture", Models: []string{model}}, nil
	}, c.upstream.Client().Transport)
	if tc.synthetic {
		proxy.SetCapabilityProfile("compatible")
	} else {
		proxy.SetCapabilityProfile(tc.profile)
	}
	relay := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/responses" {
			inbound.Add(1)
			payload, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				t.Error("read CLI request")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			checkRequest("inbound", bytes.NewReader(payload))
			r.Body = io.NopCloser(bytes.NewReader(payload))
		}
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			proxy.ServeHTTP(w, r)
			return
		}
		recorder := httptest.NewRecorder()
		proxy.ServeHTTP(recorder, r)
		if recorder.Code != http.StatusOK {
			t.Errorf("model catalog status = %d", recorder.Code)
			w.WriteHeader(recorder.Code)
			return
		}
		body := recorder.Body.Bytes()
		if tc.persistentOnly {
			body = minimalPersistentCatalog(t, body)
		}
		if tc.synthetic {
			var catalog struct {
				Models []map[string]any `json:"models"`
			}
			if json.Unmarshal(body, &catalog) != nil || len(catalog.Models) != 1 || catalog.Models[0]["slug"] != model {
				t.Error("missing synthetic catalog target")
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			entry := catalog.Models[0]
			entry["supported_reasoning_levels"] = tc.catalog.Levels
			entry["default_reasoning_level"] = tc.catalog.Default
			if tc.catalog.Mapping != "" {
				entry["multi_agent_reasoning_effort"] = tc.catalog.Mapping
			}
			var err error
			body, err = json.Marshal(catalog)
			if err != nil {
				t.Errorf("encode synthetic model catalog: %v", err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if err := catalogtest.VerifyJSON(body, tc.catalog); err != nil {
			t.Errorf("HTTP catalog: %v", err)
		}
		if tc.truncate {
			// Fault injection only: deliver incomplete JSON without a writer failure.
			body = body[:len(body)-1]
		}
		if err := writeCLIResponse(w, recorder, body); err != nil {
			t.Errorf("write CLI catalog: %v", err)
		}
	}
	c.current.Store(&cliEffortHandlers{relay: relay, upstream: upstream})
	cfg := fmt.Sprintf("model = %q\n", model)
	if effort != "" {
		cfg += fmt.Sprintf("model_reasoning_effort = %q\n", effort)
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
`, c.relay.URL)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	args := []string{"exec", "--ephemeral", "--skip-git-repo-check", "--sandbox", "read-only"}
	args = append(args, tc.agentArgs...)
	cmd := astraFixtureCommand(ctx, bin, home, append(args, "Protocol check")...)
	output, err := cmd.CombinedOutput()
	if err != nil || inbound.Load() != 1 || calls.Load() != 1 || catalogs.Load() == 0 || !bytes.Contains(output, []byte("fixture-ok")) {
		t.Fatalf("CLI %v, inbound %d, upstream %d, catalogs %d", err, inbound.Load(), calls.Load(), catalogs.Load())
	}
	if after, err := os.ReadFile(filepath.Join(home, "config.toml")); err != nil || string(after) != cfg {
		t.Fatal("CLI configuration changed during the request")
	}
	cacheErr := verifyCLICatalog(home, tc.catalog)
	if tc.truncate {
		if !errors.Is(cacheErr, os.ErrNotExist) {
			t.Fatalf("successful conversation with truncated catalog should leave no cache, got %v", cacheErr)
		}
		t.Log("truncated HTTP catalog rejected: no CLI cache despite successful conversation")
		return
	}
	if cacheErr != nil {
		t.Fatalf("CLI cache after successful conversation: %v", cacheErr)
	}
	t.Logf("HTTP and CLI cache match: %s levels=%d default=%q mapping=%q configured=%q", model, len(tc.catalog.Levels), tc.catalog.Default, tc.catalog.Mapping, effort)
}
