package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	randv2 "math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The ordinary database suite exercises fixture creation and cleanup without
// requiring a browser. Only the runner requests browser or interactive mode.
func TestLocalWorkspaceMySQL(t *testing.T) {
	mode := os.Getenv("RELAYGAUGE_TEST_SESSION")
	scenarios := strings.Split(os.Getenv("RELAYGAUGE_TEST_BROWSER_SCENARIOS"), ",")
	selected := func(name string) bool {
		return mode == "accept" && slices.Contains(scenarios, name)
	}
	if mode != "accept" {
		checkLocalWorkspace(t, mode, selected, os.Stdout)
		return
	}

	// Install the process-wide transport once, before any parallel work.
	// The in-process handlers use disjoint fixture destinations.
	received := make(chan string, 8)
	quality := qualityBrowserUpstream(t, received)
	fingerprint, checkFlow := fingerprintBrowserUpstream(t)
	mockRecoveryGeneration(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case selected("fingerprint") && r.URL.String() == fingerprintBrowserEndpoint+"/v1/responses":
			fingerprint(w, r)
		case selected("quality-override") && (r.URL.String() == robotURL || r.URL.Host == "primary.fixture.example"):
			quality(w, r)
		default:
			t.Error("unexpected browser fixture request")
			w.WriteHeader(http.StatusBadGateway)
		}
	})

	// Balance three groups without running more than three browsers at once.
	// Only the first group uses the seed fixture beside the MySQL socket.
	var primary, route, evidence, nodeOutput strings.Builder
	t.Run("Workbenches", func(t *testing.T) {
		group := func(name string, output io.Writer, members ...string) {
			if !slices.ContainsFunc(members, selected) {
				return
			}
			t.Run(name, func(t *testing.T) {
				parallelDatabaseTest(t)
				checkLocalWorkspace(t, mode, func(scenario string) bool {
					return slices.Contains(members, scenario) && selected(scenario)
				}, output)
			})
		}
		group("Primary", &primary, "workspace", "review", "desktop")
		group("Fingerprint", &evidence, "fingerprint")
		if selected("route") || selected("quality-override") || selected("service-nodes") {
			t.Run("Routing", func(t *testing.T) {
				parallelDatabaseTest(t)
				if selected("route") {
					t.Run("Route", func(t *testing.T) {
						checkLocalWorkspace(t, mode, func(name string) bool { return name == "route" }, &route)
					})
				}
				if selected("quality-override") {
					t.Run("QualityOverride", func(t *testing.T) {
						checkQualityOverrideBrowser(t, received, &nodeOutput)
					})
				}
				if selected("service-nodes") {
					t.Run("ServiceNodes", func(t *testing.T) { checkServiceNodeBrowser(t, &nodeOutput) })
				}
			})
		}
	})
	if selected("fingerprint") {
		checkFlow()
	}
	// The runner verifies browser markers in manifest order.
	fmt.Print(primary.String(), route.String(), evidence.String(), nodeOutput.String())
}

func checkLocalWorkspace(t *testing.T, mode string, selected func(string) bool, output io.Writer) {
	db := newTestDatabase(t)
	key := make([]byte, 32)
	rand.Read(key)
	cfg := preflightTestTarget(t, db)
	cfg.Target = enrollTestDatabase(t, db, key)
	dir := t.TempDir()
	var proxy []string
	if mode != "" {
		upstream, err := url.Parse(os.Getenv("RELAYGAUGE_TEST_UPSTREAM"))
		if err != nil || upstream.Scheme != "http" || upstream.Hostname() != "127.0.0.1" || upstream.Port() == "" {
			t.Fatal("需要本次启动的本地模拟上游")
		}
		proxy = []string{"HTTP_PROXY=" + upstream.String(), "HTTPS_PROXY=" + upstream.String(), "NO_PROXY="}
		if !selected("fingerprint") && !selected("route") {
			dir = filepath.Join(filepath.Dir(cfg.Socket), "workspace")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
	}
	password := rand.Text()
	writeWorkspaceConfig(t, dir, cfg, hex.EncodeToString(key), password)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	bench := sharedWorkbench{testWorkbench: launchTestWorkbench(t, currentWorkbench(t), dir, proxy), client: client}
	defer bench.stop()
	login, err := client.Post(bench.baseURL+"/api/login", "application/json", strings.NewReader(`{"password":"`+password+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	login.Body.Close()
	if login.StatusCode != http.StatusOK || len(login.Cookies()) != 1 {
		t.Fatal("独立工作台登录失败")
	}
	nodeID, err := readNodeID(filepath.Join(dir, nodeIDFileName))
	if err != nil {
		t.Fatal(err)
	}
	baseline := workspaceCounts(t, db)
	if mode == "serve" {
		fmt.Printf("临时工作台 %s/ 配置目录 %s 密码文件 %s\n", bench.baseURL, dir, filepath.Join(dir, "access-password"))
		for {
			select {
			case <-bench.done:
				t.Fatal("工作台异常退出")
			case <-time.After(200 * time.Millisecond):
				if _, err := os.Stat(filepath.Join(dir, "stop")); err == nil {
					return
				}
			}
		}
	}
	run := func(script string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Getenv("RELAYGAUGE_TEST_PYTHON"), append([]string{"scripts/" + script}, args...)...)
		cmd.Dir = "../.."
		cmd.Env = append(workbenchEnvironment(), "RELAYGAUGE_TEST_WORKSPACE="+dir,
			"RELAYGAUGE_TEST_PORT="+strings.TrimPrefix(bench.baseURL, "http://127.0.0.1:"))
		cmd.Stdout = output
		runBrowserCommand(t, cmd, script)
	}
	if selected("workspace") {
		const seed = "seed-codex-overview-fixture.py"
		run(seed, "seed")
		run("accept-browser.py", fmt.Sprintf("stations=%d", baseline[0]))
		run(seed, "clean")
		var remaining int
		if err := db.QueryRow("SELECT COUNT(*) FROM codex_relay_requests").Scan(&remaining); err != nil || remaining != 0 {
			t.Fatal("首页夹具未清理")
		}
	}
	if selected("review") {
		checkLocalReview(t, db, key, cfg.Target, bench, run)
	}
	if selected("desktop") {
		run("accept-desktop.py")
	}
	if mode != "accept" || selected("route") {
		path := filepath.Join(dir, "route.json")
		func() {
			createLocalRouteFixture(t, db, nodeID, key, path)
			defer func() {
				cleanupLocalRouteFixture(t, db, nodeID, path)
				syncLocalRoutes(t, bench, 0)
			}()
			syncLocalRoutes(t, bench, 2)
			if selected("route") {
				run("accept-route.py", path)
			}
		}()
	}
	if workspaceCounts(t, db) != baseline {
		t.Fatal("工作台验收后站点、分组、连接数量与基线不符")
	}
	if selected("fingerprint") {
		checkLocalFingerprintBatch(t, db, key, cfg.Target, bench, run)
	}
}

// A parallel child's stderr could otherwise be attributed to a passing
// sibling and lost. Only surface script line numbers, never browser state.
func runBrowserCommand(t *testing.T, cmd *exec.Cmd, script string) {
	t.Helper()
	var diagnostics strings.Builder
	cmd.Stderr = &diagnostics
	if err := cmd.Run(); err != nil {
		frames := regexp.MustCompile(`/` + regexp.QuoteMeta(script) + `", line ([0-9]+)`)
		var lines []string
		for _, match := range frames.FindAllStringSubmatch(diagnostics.String(), -1) {
			lines = append(lines, match[1])
		}
		t.Fatalf("%s: %v, lines %v", script, err, lines)
	}
}

// Review navigation needs real group membership. Fingerprint previews also
// resolve the group's sampling route from the workbench configuration.
func checkLocalReview(t *testing.T, db *sql.DB, key []byte, target databaseTarget, bench sharedWorkbench, run func(string, ...string)) {
	t.Helper()
	peer, err := startTestStoreOnNode(t, db, target, key, "review-browser")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.close()
	defer syncLocalWorkspace(t, bench)
	var ids []string
	for n := 1; n <= 2; n++ {
		input := sharedStationInput(1)
		input.Name = fmt.Sprintf("评审站%d", n)
		input.BaseURL = os.Getenv("RELAYGAUGE_TEST_UPSTREAM")
		input.Groups[0].Name = fmt.Sprintf("组%d", n)
		input.Groups[0].Model = "gpt-5"
		saved, err := peer.saveStation(input)
		if err != nil {
			t.Fatal(err)
		}
		station := saved.(stationView)
		defer func() {
			if err := peer.transaction(func(ctx context.Context, tx *sql.Tx) error {
				groupID := station.Groups[0].ID
				for _, deletion := range []struct {
					query string
					id    int64
				}{
					{"DELETE FROM station_group_generation_settings WHERE group_id=?", groupID},
					{"DELETE FROM station_group_models WHERE group_id=?", groupID},
					{"DELETE FROM station_group_secrets WHERE group_id=?", groupID},
					{"DELETE FROM station_groups WHERE id=?", groupID},
					{"DELETE FROM station_generation_settings WHERE station_id=?", station.ID},
					{"DELETE FROM station_secrets WHERE station_id=?", station.ID},
					{"DELETE FROM stations WHERE id=?", station.ID},
				} {
					if _, err := tx.ExecContext(ctx, deletion.query, deletion.id); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Error(err)
			}
		}()
		saveLocalCompatibilityEndpoint(t, peer, station)
		ids = append(ids, fmt.Sprintf("%d:%d", station.ID, station.Groups[0].ID))
	}
	syncLocalWorkspace(t, bench)
	run("accept-review.py", ids...)
}

func syncLocalWorkspace(t *testing.T, bench sharedWorkbench) {
	t.Helper()
	if _, err := bench.request(t.Context(), http.MethodPost, syncURL, struct{}{}, http.StatusOK); err != nil {
		t.Fatal("工作台同步离线夹具失败")
	}
}

func workspaceCounts(t *testing.T, db *sql.DB) [3]int {
	t.Helper()
	var counts [3]int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM stations), (SELECT COUNT(*) FROM station_groups),
		(SELECT COUNT(*) FROM relay_connections)`).Scan(&counts[0], &counts[1], &counts[2]); err != nil {
		t.Fatal(err)
	}
	return counts
}

func checkLocalModelCatalog(t *testing.T, s *store, bench sharedWorkbench) {
	t.Helper()
	input := sharedStationInput(1)
	input.BaseURL = os.Getenv("RELAYGAUGE_TEST_UPSTREAM")
	input.Groups[0].APIKey = "fixture-upstream-key"
	saved, err := s.saveStation(input)
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	saveLocalCompatibilityEndpoint(t, s, station)
	syncLocalWorkspace(t, bench)
	inputModels := map[string]any{"station_id": station.ID, "group_id": station.Groups[0].ID, "base_url": station.BaseURL}
	body, err := bench.request(t.Context(), http.MethodPost, "/api/models", inputModels, http.StatusOK)
	var out struct {
		Models []string `json:"models"`
	}
	if err != nil || json.Unmarshal(body, &out) != nil || len(out.Models) == 0 {
		t.Fatal("工作台未读取模拟上游模型目录")
	}
}

func saveLocalCompatibilityEndpoint(t *testing.T, s *store, station stationView) {
	t.Helper()
	// Exercise the same local-only compatibility endpoint as an upgraded
	// manual station, using the loopback upstream checked by the test harness.
	endpoint := s.planEndpoint(t.Context(), legacyStation{ID: station.ID, Base: station.BaseURL}, station.BaseURL, false, false)
	if endpoint.Status != "local" || !endpoint.Compatibility {
		t.Fatal("指纹和模型目录夹具只能使用本地模拟上游")
	}
	if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return s.saveStationEndpoint(ctx, tx, &endpoint)
	}); err != nil {
		t.Fatal(err)
	}
}

// Exercise the actual workspace API and scorer, not a page.route replacement.
func checkLocalFingerprintBatch(t *testing.T, db *sql.DB, key []byte, target databaseTarget, bench sharedWorkbench, run func(string, ...string)) {
	t.Helper()
	singleFingerprintSlot(t, db)
	upstream := &fingerprintUpstream{steps: make(chan fingerprintReply, 7)}
	server := httptest.NewServer(upstream.serve(t))
	defer server.Close()
	// The second node prepares the stations and drives the relay flow with a test-only transport.
	peer, err := startTestStoreOnNode(t, db, target, key, "fingerprint-browser")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.close()
	// Like the first node, run verification and scoring with the workbench
	// executable, not the potentially race-instrumented test binary.
	verifyBuiltinFixture(t, peer, builtinFingerprintFixture(t))
	checkLocalModelCatalog(t, peer, bench)
	saved, err := peer.saveStation(StationInput{Name: "独立指纹验收", BaseURL: server.URL, Groups: []GroupInput{
		{Name: "目录组", Model: "gpt-5-mini", Models: []string{"gpt-5-mini"}, APIKey: "fixture-key"},
		{Name: "手填组", Model: "gpt-5-mini", APIKey: "fixture-key"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	saveLocalCompatibilityEndpoint(t, peer, saved.(stationView))
	// First target fails at question one. The second succeeds, as does the explicit retry.
	upstream.steps <- fingerprintReply{question: 1, scenario: "http"}
	for range 2 {
		for i, count := range []int{296, 311, 327} {
			upstream.steps <- fingerprintReply{question: i + 1, count: count, model: "gpt-5-mini"}
		}
	}
	localFingerprintFlow(t, db, peer)
	syncLocalWorkspace(t, bench)
	browser := httptest.NewServer(newHandler(peer, false))
	defer browser.Close()
	run("accept-fingerprint.py", strings.TrimPrefix(browser.URL, "http://127.0.0.1:"))
	if upstream.calls.Load() != 7 {
		t.Fatal("unexpected manual batch request count")
	}
}

// Fixed numeric samples for the pinned release. Only the loopback upstream is
// scripted: the workbench executes the real scorer, policy and route selection.
func localFingerprintNumbers(question int, matched bool) string {
	seed, width := uint64(273), 160 // mimo-v2.6-pro
	if matched {
		seed, width = 278, 170 // gpt-4o
	}
	random := randv2.New(randv2.NewPCG(seed, uint64(question+1)))
	var text strings.Builder
	for i := range [...]int{296, 311, 327}[question] {
		fmt.Fprintf(&text, "%d ", random.IntN(width)+1+(355-width)*(i%2))
	}
	return text.String()
}

const fingerprintBrowserEndpoint = "https://fingerprint.fixture.example"

func fingerprintBrowserUpstream(t *testing.T) (http.HandlerFunc, func()) {
	var samples, works, business atomic.Int32
	handler := func(w http.ResponseWriter, r *http.Request) {
		var in generationResponsesRequest
		if r.Method != http.MethodPost || r.URL.String() != fingerprintBrowserEndpoint+"/v1/responses" || json.NewDecoder(r.Body).Decode(&in) != nil || in.Model != "gpt-4o" || !in.Stream {
			t.Error("unexpected request to fingerprint flow fixture")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		primary := r.Header.Get("Authorization") == "Bearer fixture-primary"
		if in.Input == "route-check" {
			business.Add(1)
			switch {
			case primary:
				writeGenerationStream(w, "fixture-first")
			case r.Header.Get("Authorization") == "Bearer fixture-backup":
				writeGenerationStream(w, "fixture-second")
			default:
				t.Error("unexpected business channel")
				w.WriteHeader(http.StatusUnauthorized)
			}
			return
		}
		if !primary {
			t.Error("paid detection crossed groups")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if in.valid() {
			works.Add(1)
			writeGenerationStream(w, stubPreview)
			return
		}
		n := int(samples.Add(1) - 1)
		question := n % 3
		content, _ := json.Marshal(in.Input)
		prompt, _ := json.Marshal(fingerprintChallenges[question].Prompt)
		if !strings.Contains(string(content), string(prompt)) || in.Reasoning["effort"] != "low" {
			t.Errorf("unexpected fingerprint challenge at request %d", n+1)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		// Each viewport drives two mismatches followed by two matches.
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":%q}\n\n", localFingerprintNumbers(question, n/3%4 >= 2))
		fmt.Fprint(w, `data: {"type":"response.completed","response":{"status":"completed","model":"gpt-4o","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":40},"output_tokens":50,"total_tokens":150}}}`+"\n\n")
	}
	return handler, func() {
		t.Helper()
		if samples.Load() != 24 || works.Load() != 1 || business.Load() != 7 {
			t.Fatalf("unexpected loopback calls: samples=%d work=%d business=%d", samples.Load(), works.Load(), business.Load())
		}
	}
}

func localFingerprintFlow(t *testing.T, db *sql.DB, s *store) {
	t.Helper()
	const endpoint = fingerprintBrowserEndpoint
	// Use the same approved first import as an active multi-endpoint workspace.
	s.endpointCheck = func(_ context.Context, base string) error {
		if base != endpoint+"/v1" {
			return errRelayAddress
		}
		return nil
	}
	connection, err := s.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: endpoint,
		BaseURL: endpoint + "/v1", Name: "指纹闭环验收", AccountID: "42", Session: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	approval, err := s.reviewImport(t.Context(), connection, nil)
	if err != nil || approval == nil {
		t.Fatalf("缺少指纹验收端点确认：%v", err)
	}
	var targets []detectionTarget
	for _, input := range []relayGroupInput{
		{Name: "首选组", APIKey: "fixture-primary", Multiplier: 2, initial: approval},
		{Name: "备用组", APIKey: "fixture-backup", Multiplier: 1},
	} {
		input.ConnectionID, input.Revision = connection.ID, connection.Revision
		input.RemoteID, input.RemoteKeyID, input.StableID = input.Name, input.Name, true
		input.Model, input.Models = "gpt-4o", []string{"gpt-4o"}
		group, err := s.saveRelayGroup(t.Context(), input)
		if err != nil {
			t.Fatal(err)
		}
		if connection.StationID == 0 {
			connection, err = s.loadRelayConnection(connection.ID)
			if err != nil {
				t.Fatal(err)
			}
		}
		targets = append(targets, detectionTarget{connection.StationID, group.ID, input.Model})
	}
	setPelicanTestRoutes(t, s, targets...)
	for _, query := range []string{
		`UPDATE auto_pelican_settings SET enabled=0 WHERE id=1`,
		`UPDATE official_price_sync_runs SET next_at=UTC_TIMESTAMP(6)+INTERVAL 1 DAY WHERE id=1`,
	} {
		if _, err := db.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `REPLACE INTO official_model_prices(model,data) VALUES ('gpt-4o','{"version":"synthetic","active":{"input":"1","cached":"0.5","output":"5"}}')`); err != nil {
		t.Fatal(err)
	}
	if err := s.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
}
