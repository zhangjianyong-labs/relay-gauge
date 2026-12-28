package relaygauge

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
)

const (
	legacyChannelOriginFixture = "https://channel.workbench.test"
	legacyChannelTokenFixture  = "old-channel-token-fixture"
)

func TestSharedDatabaseUpgradeAndRollbackMySQL(t *testing.T) {
	legacyBinary := os.Getenv("PELICAN_TEST_WORKBENCH_LEGACY")
	if legacyBinary == "" {
		t.Skip("set PELICAN_TEST_WORKBENCH_LEGACY to the pre-upgrade binary")
	}
	if os.Getenv("PELICAN_TEST_WORKBENCH_A") == "" || os.Getenv("PELICAN_TEST_WORKBENCH_B") == "" {
		t.Fatal("set both candidate binary paths to rehearse upgrading and rolling back")
	}
	binaries := sharedTestBinaries(t)
	for _, build := range []struct{ label, path string }{{"legacy", legacyBinary}, {"A", binaries[0]}, {"B", binaries[1]}} {
		t.Logf("build %s sha256=%s", build.label, upgradeFileDigest(t, build.path))
	}
	backupDir := os.Getenv("PELICAN_TEST_BACKUP_DIR")
	if backupDir == "" {
		backupDir = t.TempDir()
	}
	backupDir, err := os.MkdirTemp(backupDir, "relaygauge-upgrade-")
	if err != nil {
		t.Fatal(err)
	}

	f := newSharedGenerationUpstream(t, newTestDatabase(t), 2)
	legacyConfig := f.config
	legacyDir := writePreflightTestConfig(t, legacyConfig, hex.EncodeToString(f.key))
	mysqlAdminConfig := mysqlTestAdminConfig(t)
	mysqlAdminConfig.Net, mysqlAdminConfig.Addr = "unix", legacyConfig.Socket
	admin, err := sql.Open("mysql", mysqlAdminConfig.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close() })
	var serverVersion string
	if err := admin.QueryRowContext(t.Context(), "SELECT VERSION()").Scan(&serverVersion); err != nil {
		t.Fatal(err)
	}
	t.Logf("disposable MySQL %s", serverVersion)

	upgradeRunCommand(t, legacyBinary, legacyDir, "-init-db-identity", "")
	legacy := f.startWithConfig(t, legacyBinary, legacyDir, "A")
	if upgradeHasColumn(t, f.db, "codex_relay_request_nodes", "node_id") && !upgradeHasColumn(t, f.db, "newapi_channel_settings", "id") {
		if !upgradeHasColumn(t, f.db, "codex_relay_requests", "id") || upgradeHasColumn(t, f.db, "codex_relay_requests", "node_id") {
			t.Fatal("expected a pre-expansion request table")
		}
		t.Log("scenario: node request snapshots")
		rehearseNodeUpgrade(t, f, admin, legacy, legacyDir, legacyBinary, binaries, backupDir)
		return
	}
	t.Log("scenario: legacy channel management")
	var browserConnectionID, browserGroupID int64
	func() {
		s, err := connectStore(t.Context(), f.db, f.key)
		if err != nil {
			t.Fatal(err)
		}
		defer s.conn.Close()
		f.station = upgradeSeedStation(t, s, sharedStationInput(2))
		seedLegacyNewAPIChannelSettings(t, s, legacyChannelOriginFixture, legacyChannelTokenFixture)
		conn, station := upgradeSeedBrowser(t, s, relayConnection{
			Provider: "sub2api", PanelURL: browserRelayOrigin, BaseURL: browserRelayLegacyGateway,
			AccountID: "42", Session: []byte(`{"account_id":"42"}`),
		})
		browserConnectionID, browserGroupID = conn.ID, station.Groups[0].ID
	}()
	requireLegacyChannelSettings(t, legacy, legacyChannelOriginFixture, legacyChannelTokenFixture)
	workbench := upgradeTestWriteGate(t, legacy)
	prior := workbench.bench.submit(t, 0)
	draining := f.waitForUpstream(t, 0, "A")
	beforeSync := upgradeClaimBrowserSync(t, workbench.bench, browserConnectionID)
	workbench.pause(t)
	draining.result <- http.StatusOK
	upgradeFinishBrowserSync(t, workbench.bench, beforeSync)
	legacy.waitForRun(t, prior, "success")
	legacy.requirePreview(t, prior)
	upgradeRequireNoPending(t, f.db)
	upgradeRequireInstanceLock(t, admin, legacyConfig.Database, prior, true)
	legacy.stop()
	legacy.waitForExit(t)
	upgradeRequireInstanceLock(t, admin, legacyConfig.Database, prior, false)
	privateConfig := filepath.Join(backupDir, "legacy-config")
	if err := os.Mkdir(privateConfig, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mysql.json", "master-key", "access-password"} {
		data, err := os.ReadFile(filepath.Join(legacyDir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(privateConfig, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	upgradeRequireNoSessions(t, f, admin)
	oldSchema := upgradeSchemaFingerprint(t, legacyConfig.Database, admin)
	oldCiphertexts := upgradeCiphertexts(t, f.db)
	priorDump := filepath.Join(backupDir, "before-upgrade.sql")
	upgradeDump(t, legacyConfig, priorDump)
	t.Logf("before upgrade schema sha256=%s", oldSchema)

	oldRestore := newTestDatabase(t)
	oldRestoreConfig := preflightTestTarget(t, oldRestore)
	upgradeRestore(t, oldRestoreConfig, priorDump)
	if got := upgradeSchemaFingerprint(t, oldRestoreConfig.Database, admin); got != oldSchema {
		t.Fatalf("old restoration schema fingerprint = %s, want %s", got, oldSchema)
	}
	if got := upgradeCiphertexts(t, oldRestore); !reflect.DeepEqual(got, oldCiphertexts) {
		t.Fatal("restored legacy ciphertext differs from before-upgrade ciphertext")
	}
	upgradeExpandRequests(t, f.db)

	replacement := legacyConfig
	replacement.User += "_v2"
	randomPassword := make([]byte, 18)
	if _, err := rand.Read(randomPassword); err != nil {
		t.Fatal(err)
	}
	replacement.Password = hex.EncodeToString(randomPassword)
	replacement.Target.Account = replacement.User + "@localhost"
	account := "'" + replacement.User + "'@'localhost'"
	oldAccount := "'" + legacyConfig.User + "'@'localhost'"
	execSQL := func(statement string) {
		t.Helper()
		if _, err := admin.ExecContext(t.Context(), statement); err != nil {
			t.Fatalf("manage disposable-test privileges: %v", err)
		}
	}
	execSQL("CREATE USER " + account + " IDENTIFIED BY '" + replacement.Password + "'")
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP USER " + account); err != nil {
			t.Error(err)
		}
	})
	execSQL("GRANT CREATE, SELECT, INSERT, UPDATE, DELETE, REFERENCES ON `" + mysqlGrantSchemaIdentifier(legacyConfig.Database) + "`.* TO " + account)
	// Revoked database grants take effect after the account's next USE or reconnect.
	upgradeRequireNoSessions(t, f, admin)
	execSQL("REVOKE CREATE, INSERT, UPDATE ON `" + mysqlGrantSchemaIdentifier(legacyConfig.Database) + "`.* FROM " + oldAccount)
	f.config = replacement

	requireRetired := func() {
		t.Helper()
		upgradeRunCommand(t, legacyBinary, legacyDir, "-check-db", "")
		upgradeRunCommand(t, legacyBinary, legacyDir, "", "command denied")
		if _, err := f.db.ExecContext(t.Context(), "UPDATE stations SET name = 'retired credential wrote' WHERE id = ?", f.station.ID); err == nil {
			t.Fatal("retired application credentials can update the migrated database")
		} else {
			var denied *mysql.MySQLError
			if !errors.As(err, &denied) || denied.Number != 1142 {
				t.Fatalf("expected a write privilege error, got %v", err)
			}
		}
	}

	firstDir := writePreflightTestConfig(t, replacement, hex.EncodeToString(f.key))
	secondDir := writePreflightTestConfig(t, replacement, hex.EncodeToString(f.key))
	a := upgradeFirstNode(t, f, binaries[0], firstDir, "A", secondDir)
	var configuredMultiplier float64
	var quoteID sql.NullInt64
	if err := f.db.QueryRowContext(t.Context(), `SELECT g.multiplier, q.group_id FROM station_groups AS g
		LEFT JOIN relay_group_quotes AS q ON q.group_id = g.id WHERE g.id = ?`, browserGroupID).
		Scan(&configuredMultiplier, &quoteID); err != nil || configuredMultiplier != 1.25 || quoteID.Valid {
		t.Fatalf("upgraded browser group has configuration %v and quote row %+v, want configuration 1.25 and no quote, error %v",
			configuredMultiplier, quoteID, err)
	}
	var rankings groupRankings
	if err := json.Unmarshal(a.call(t, http.MethodGet, "/api/group-rankings", nil, http.StatusOK), &rankings); err != nil {
		t.Fatal(err)
	}
	if len(rankings.Groups) != 1 || rankings.Groups[0].GroupID != browserGroupID ||
		rankings.Groups[0].Multiplier != nil || rankings.Groups[0].Source != "unknown" {
		t.Fatalf("upgraded browser group should have no ranking multiplier: %+v", rankings.Groups)
	}
	upgradedSchema := upgradeSchemaFingerprint(t, legacyConfig.Database, admin)
	if oldSchema == upgradedSchema {
		t.Fatal("the migration left the legacy schema unchanged")
	}
	t.Logf("after upgrade schema sha256=%s", upgradedSchema)
	a.requirePreview(t, prior)
	requireRetired()

	invalidSecondDir := writePreflightTestConfig(t, replacement, strings.Repeat("f1", 32))
	upgradeRunCommand(t, binaries[1], invalidSecondDir, "-check-db", "主密钥")
	a.requirePreview(t, prior)
	upgradeRunCommand(t, binaries[1], secondDir, "-check-db", "")
	b := f.startWithConfig(t, binaries[1], secondDir, "B")
	for _, bench := range []sharedWorkbench{a, b} {
		bench.requirePreview(t, prior)
	}
	if upgraded := upgradeCiphertexts(t, f.db); !reflect.DeepEqual(upgraded, oldCiphertexts) {
		t.Fatal("upgrade changed stored identity, group credentials or channel token ciphertext")
	}

	gateA, gateB := upgradeTestWriteGate(t, a), upgradeTestWriteGate(t, b)
	added := gateB.bench.submit(t, 1)
	addedUpstream := f.waitForUpstream(t, 1, "B")
	afterSync := upgradeClaimBrowserSync(t, gateA.bench, browserConnectionID)
	upgradeRequireSyncStatus(t, gateA.bench, afterSync.JobID, "running")
	gateA.bench.call(t, http.MethodPost, "/api/model-settings", map[string]string{"default_model": "gpt-5-after-upgrade"}, http.StatusOK)
	gateA.pause(t)
	gateB.pause(t)
	addedUpstream.result <- http.StatusOK
	upgradeFinishBrowserSync(t, gateA.bench, afterSync)
	upgradeRequireSyncStatus(t, gateA.bench, afterSync.JobID, "completed")
	a.waitForRun(t, added, "success")
	a.requirePreview(t, added)
	b.requirePreview(t, added)
	upgradeRequireNoPending(t, f.db)

	b.stop()
	b.waitForExit(t)
	a.requirePreview(t, added)
	a.stop()
	a.waitForExit(t)
	requireRetired()
	upgradedDump := filepath.Join(backupDir, "after-upgrade.sql")
	upgradeDump(t, replacement, upgradedDump)

	// Restore both dumps into independent schemas. The original upgraded test schema is never overwritten.
	oldRestoreDir := writePreflightTestConfig(t, oldRestoreConfig, hex.EncodeToString(f.key))
	upgradeRunCommand(t, legacyBinary, oldRestoreDir, "-check-db", "")
	restoredLegacy := f.startWithConfig(t, legacyBinary, oldRestoreDir, "A")
	requireLegacyChannelSettings(t, restoredLegacy, legacyChannelOriginFixture, legacyChannelTokenFixture)
	restoredLegacy.requirePreview(t, prior)
	restoredLegacy.call(t, http.MethodGet, fmt.Sprintf("/api/runs/%d/preview", added), nil, http.StatusNotFound)
	restoredRun := restoredLegacy.submit(t, 0)
	f.waitForUpstream(t, 0, "A").result <- http.StatusOK
	restoredLegacy.waitForRun(t, restoredRun, "success")
	restoredLegacy.requirePreview(t, restoredRun)
	restoredLegacy.stop()

	newRestore := newTestDatabase(t)
	newRestoreConfig := preflightTestTarget(t, newRestore)
	upgradeRestore(t, newRestoreConfig, upgradedDump)
	if got := upgradeSchemaFingerprint(t, newRestoreConfig.Database, admin); got != upgradedSchema {
		t.Fatalf("new restoration schema fingerprint = %s, want %s", got, upgradedSchema)
	}
	newRestoreDir := writePreflightTestConfig(t, newRestoreConfig, hex.EncodeToString(f.key))
	preserved := f.startWithConfig(t, binaries[0], newRestoreDir, "A")
	preserved.requirePreview(t, prior)
	preserved.requirePreview(t, added)
	var model string
	if err := newRestore.QueryRowContext(t.Context(), "SELECT default_model FROM model_settings WHERE id = 1").Scan(&model); err != nil || model != "gpt-5-after-upgrade" {
		t.Fatalf("updated configuration was not preserved in the post-upgrade backup: %q, %v", model, err)
	}
	preserved.stop()
	t.Log("old build recovers pre-upgrade history in its own schema, while post-upgrade backup retains both generations and updated configuration")
}

type upgradeWriteGate struct {
	bench  sharedWorkbench
	paused atomic.Bool
}

func upgradeTestWriteGate(t *testing.T, bench sharedWorkbench) *upgradeWriteGate {
	return upgradeTestGate(t, bench, false)
}

func upgradeTestGate(t *testing.T, bench sharedWorkbench, rollback bool) *upgradeWriteGate {
	t.Helper()
	origin, err := url.Parse(bench.baseURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(origin)
	gate := &upgradeWriteGate{bench: bench}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rollback && !allowRollbackRequest(r.Method, r.URL.Path) ||
			gate.paused.Load() && r.Method == http.MethodPost && r.URL.Path != "/api/relay/sync/browser/finish" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	gate.bench.baseURL = server.URL
	return gate
}

func (g *upgradeWriteGate) pause(t *testing.T) {
	t.Helper()
	g.paused.Store(true)
	for _, path := range []string{"/api/runs", "/api/relay/sync/start", "/v1/responses", "/api/official-prices/schedule"} {
		g.bench.call(t, http.MethodPost, path, map[string]string{}, http.StatusServiceUnavailable)
	}
}

func upgradeRequireNoPending(t *testing.T, db *sql.DB) {
	t.Helper()
	var pending int
	if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM runs WHERE status = 'running'").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("expected an idle workbench, got %d unfinished tasks: %v", pending, err)
	}
}

func upgradeClaimBrowserSync(t *testing.T, bench sharedWorkbench, id int64) relaySyncBrowserFinish {
	t.Helper()
	const owner = "upgrade-rehearsal-page"
	var job struct {
		ID string `json:"job_id"`
	}
	// The legacy decoder rejects even zero-valued fields added by newer clients.
	start := map[string]any{"owner": owner, "browser_parallel": true}
	data := bench.call(t, http.MethodPost, "/api/relay/sync/start", start, http.StatusAccepted)
	if err := json.Unmarshal(data, &job); err != nil || job.ID == "" {
		t.Fatalf("start sync on %s: %s (%v)", bench.source, data, err)
	}
	claim := relaySyncBrowserClaim{JobID: job.ID, Owner: owner, BrowserParallel: true}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var state struct{ Task *relaySyncBrowserTask }
		data := bench.call(t, http.MethodPost, "/api/relay/sync/browser/claim", claim, http.StatusOK)
		if err := json.Unmarshal(data, &state); err != nil {
			t.Fatal(err)
		}
		if state.Task != nil {
			if state.Task.ConnectionID != id {
				t.Fatalf("claimed unexpected connection %d, want %d", state.Task.ConnectionID, id)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sync job %s did not issue its browser task: %s", job.ID, data)
		}
	}
	upgradeRequireSyncStatus(t, bench, job.ID, "running")
	return relaySyncBrowserFinish{JobID: job.ID, Owner: owner, ConnectionID: id,
		Results: []relaySyncResult{{Status: "disconnected", Message: "Fixture browser task completed without remote writes"}},
	}
}

func upgradeFinishBrowserSync(t *testing.T, bench sharedWorkbench, finish relaySyncBrowserFinish) {
	t.Helper()
	bench.call(t, http.MethodPost, "/api/relay/sync/browser/finish", finish, http.StatusOK)
	upgradeRequireSyncStatus(t, bench, finish.JobID, "completed")
}

func upgradeRequireSyncStatus(t *testing.T, bench sharedWorkbench, id, status string) {
	t.Helper()
	var progress struct {
		Status         string
		Processed      int
		Total          int
		ActiveStations []relaySyncStation `json:"active_stations"`
		BrowserPending bool               `json:"browser_pending"`
	}
	data := bench.call(t, http.MethodGet, "/api/relay/sync/status?job_id="+id, nil, http.StatusOK)
	if err := json.Unmarshal(data, &progress); err != nil {
		t.Fatal(err)
	}
	inFlight := status == "running"
	if progress.Status != status || progress.Total != 1 || progress.BrowserPending != inFlight ||
		inFlight && (len(progress.ActiveStations) != 1 || progress.Processed != 0) ||
		!inFlight && (len(progress.ActiveStations) != 0 || progress.Processed != progress.Total) {
		t.Fatalf("%s expected sync job %s in status %q: %s", bench.source, id, status, data)
	}
}

func requireLegacyChannelSettings(t *testing.T, bench sharedWorkbench, origin, token string) {
	t.Helper()
	settings := bench.call(t, http.MethodGet, "/api/newapi/channel-settings", nil, http.StatusOK)
	var channel struct {
		Origin     string
		Configured bool
	}
	if err := json.Unmarshal(settings, &channel); err != nil || !channel.Configured || channel.Origin != origin ||
		bytes.Contains(settings, []byte(token)) {
		t.Fatalf("%s did not read the legacy channel configuration safely: %v", bench.source, err)
	}
}

func upgradeRequireInstanceLock(t *testing.T, db *sql.DB, database string, runID int64, held bool) {
	t.Helper()
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "USE `"+database+"`"); err != nil {
		t.Fatalf("select database for legacy run lock check: %v", err)
	}
	var instanceID string
	if err := conn.QueryRowContext(t.Context(), "SELECT instance_id FROM run_owners WHERE run_id = ?", runID).Scan(&instanceID); err != nil {
		t.Fatalf("read owner of legacy run %d: %v", runID, err)
	}
	var owner sql.NullInt64
	name := "relaygauge:instance:" + instanceID
	if err := conn.QueryRowContext(t.Context(), "SELECT IS_USED_LOCK(?)", name).Scan(&owner); err != nil || owner.Valid != held {
		t.Fatalf("legacy instance lock held = %t, want %t: %v", owner.Valid, held, err)
	}
}

func upgradeRunCommand(t *testing.T, binary, dir, flag, reason string) {
	t.Helper()
	args := []string{"-listen", "127.0.0.1:0", "-config-dir", dir}
	if flag != "" {
		args = append(args, flag)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil || reason == "" && err != nil || reason != "" && (err == nil || !strings.Contains(string(output), reason) || workbenchListeningAddress(output) != "") {
		t.Fatalf("workbench preflight %q, wanted reason %q: %v\n%s", flag, reason, err, output)
	}
}

func upgradeCiphertexts(t *testing.T, db *sql.DB) [][]string {
	t.Helper()
	return [][]string{
		preflightTestRows(t, db, "SELECT SHA2(key_check, 256) FROM relaygauge_database_identity ORDER BY id"),
		preflightTestRows(t, db, "SELECT SHA2(ciphertext, 256) FROM station_secrets ORDER BY station_id"),
		preflightTestRows(t, db, "SELECT SHA2(ciphertext, 256) FROM station_group_secrets ORDER BY group_id"),
		preflightTestRows(t, db, "SELECT SHA2(token_ciphertext, 256) FROM newapi_channel_settings ORDER BY id"),
	}
}

func upgradeSchemaFingerprint(t *testing.T, database string, admin *sql.DB) string {
	t.Helper()
	hash := sha256.New()
	queries := []string{
		"SELECT JSON_ARRAY(TABLE_NAME, ENGINE, TABLE_COLLATION) FROM information_schema.TABLES WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME",
		"SELECT JSON_ARRAY(TABLE_NAME, COLUMN_NAME, COLUMN_TYPE, IS_NULLABLE, COLUMN_DEFAULT, COLLATION_NAME, EXTRA) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME, ORDINAL_POSITION",
		"SELECT JSON_ARRAY(TABLE_NAME, INDEX_NAME, COLUMN_NAME, NON_UNIQUE, INDEX_TYPE) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME, INDEX_NAME, SEQ_IN_INDEX",
	}
	for _, query := range queries {
		rows, err := admin.QueryContext(t.Context(), query, database)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			fmt.Fprintln(hash, line)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func upgradeDump(t *testing.T, config mysqlSettings, path string) {
	t.Helper()
	startedAt := time.Now().UTC()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "mysqldump", "--no-defaults", "--protocol=socket", "--socket="+config.Socket, "--user="+config.User,
		"--single-transaction", "--skip-lock-tables", "--no-tablespaces", "--set-gtid-purged=OFF", "--column-statistics=0", "--hex-blob", config.Database)
	cmd.Env = append(workbenchEnvironment(), "MYSQL_TEST_LOGIN_FILE=/dev/null/.mylogin.cnf", "MYSQL_PWD="+config.Password)
	var diagnostics bytes.Buffer
	cmd.Stdout, cmd.Stderr = file, &diagnostics
	runErr := cmd.Run()
	if closeErr := file.Close(); runErr != nil || closeErr != nil {
		t.Fatalf("consistent dump: %v, %v\n%s", runErr, closeErr, &diagnostics)
	}
	t.Logf("backup %s at %s sha256=%s", filepath.Base(path), startedAt.Format(time.RFC3339), upgradeFileDigest(t, path))
}

func upgradeRestore(t *testing.T, config mysqlSettings, path string) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	admin := mysqlTestAdminConfig(t)
	admin.DBName = config.Database
	cmd := exec.CommandContext(t.Context(), "mysql", "--no-defaults", "--protocol=socket", "--socket="+config.Socket, "--user="+admin.User, config.Database)
	cmd.Env = append(workbenchEnvironment(), "MYSQL_TEST_LOGIN_FILE=/dev/null/.mylogin.cnf", "MYSQL_PWD="+admin.Passwd)
	cmd.Stdin = file
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore an isolated schema: %v\n%s", err, output)
	}
}

func upgradeFileDigest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// Use only the legacy schema. Starting a candidate store to populate fixtures
// would run migrations before the legacy backup and require a live config snapshot.
func upgradeSeedStation(t *testing.T, s *store, input StationInput) stationView {
	t.Helper()
	st := stationView{Name: input.Name, BaseURL: input.BaseURL, Model: input.Groups[0].Model}
	err := inTransaction(t.Context(), s.conn, func(ctx context.Context, tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, "INSERT INTO stations(name,base_url,model,api_key) VALUES(?,?,?,?)",
			st.Name, st.BaseURL, st.Model, encryptedKey)
		if err != nil {
			return err
		}
		st.ID, err = result.LastInsertId()
		if err != nil {
			return err
		}
		// The old model cache predates endpoint_stale_catalogs.
		inputs := slices.Clone(input.Groups)
		for i := range inputs {
			inputs[i].Models = nil
		}
		groups, err := s.writeActiveGroups(ctx, tx, st.ID, st.BaseURL, inputs, false)
		if err != nil {
			return err
		}
		for i, g := range groups {
			g.Models = input.Groups[i].Models
			if g.Models != nil {
				data, err := json.Marshal(g.Models)
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, "INSERT INTO station_group_models(group_id,base_url,models_json) VALUES(?,?,?)", g.ID, st.BaseURL, data); err != nil {
					return err
				}
			}
			st.Groups = append(st.Groups, g.groupView)
		}
		return s.mirrorStationKey(ctx, tx, st.ID, groups[0].apiKey)
	})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func upgradeSeedBrowser(t *testing.T, s *store, conn relayConnection) (relayConnection, stationView) {
	t.Helper()
	st := upgradeSeedStation(t, s, StationInput{
		Name: "Browser fixture", BaseURL: conn.BaseURL,
		Groups: []GroupInput{{Name: "Browser fixture group", Model: "gpt-5", APIKey: "browser-fixture-key", Multiplier: 1.25}},
	})
	conn.Name, conn.StationID = st.Name, st.ID
	identity := relayIdentity(conn.Provider, conn.PanelURL, conn.AccountID)
	result, err := s.db.ExecContext(t.Context(), `INSERT INTO relay_connections
		(station_id,identity_hash,name,provider,panel_url,base_url,account_id) VALUES (?,?,?,?,?,?,?)`,
		st.ID, identity[:], st.Name, conn.Provider, conn.PanelURL, conn.BaseURL, conn.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	conn.ID, err = result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := s.sealRelayValue("session", relaySessionIdentity(conn), conn.Session)
	if err != nil {
		t.Fatal(err)
	}
	write := historyListWriter(t, s.db)
	write("UPDATE relay_connections SET session_ciphertext=? WHERE id=?", sealed, conn.ID)
	hash := relayIdentity("21")
	write(`INSERT INTO relay_group_bindings(group_id,connection_id,remote_id,remote_hash,remote_key_id,stable_id)
		VALUES(?,?,'21',?,'314',1)`, st.Groups[0].ID, conn.ID, hash[:])
	return conn, st
}

func upgradeRequireNoSessions(t *testing.T, f *sharedGenerationFixture, admin *sql.DB) {
	t.Helper()
	f.db.SetMaxIdleConns(0)
	// MySQL can still be processing the last connection close after the
	// process exits. Never start a dump while this account has a session.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var sessions int
		if err := admin.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM information_schema.PROCESSLIST WHERE USER=?", f.config.User).Scan(&sessions); err != nil {
			t.Fatal(err)
		}
		if sessions == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("upgrade blocked by %d remaining sessions", sessions)
		}
	}
}

func upgradeHasColumn(t *testing.T, db *sql.DB, table, column string) bool {
	t.Helper()
	var found bool
	if err := db.QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM information_schema.columns
		WHERE table_schema=DATABASE() AND table_name=? AND column_name=?)`, table, column).Scan(&found); err != nil {
		t.Fatal(err)
	}
	return found
}

func upgradeExpandRequests(t *testing.T, db *sql.DB) {
	t.Helper()
	if !upgradeHasColumn(t, db, "codex_relay_requests", "id") || upgradeHasColumn(t, db, "codex_relay_requests", "node_id") {
		return
	}
	script, err := os.ReadFile("../../deploy/codex-requests-upgrade.sql")
	if err != nil {
		t.Fatal(err)
	}
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	historyListWriter(t, admin)(string(script))
}

// Only call after fencing the old processes, draining writes and verifying the backup.
func upgradeFirstNode(t *testing.T, f *sharedGenerationFixture, binary, dir, source string, peers ...string) sharedWorkbench {
	t.Helper()
	return upgradeNodeWithProof(t, f, binary, dir, source, "", peers...)
}

func upgradeNodeWithProof(t *testing.T, f *sharedGenerationFixture, binary, dir, source, epoch string, peers ...string) sharedWorkbench {
	t.Helper()
	var nodes []string
	for _, path := range append([]string{dir}, peers...) {
		id, err := loadOrCreateNodeID(path)
		if err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, id)
	}
	proof := map[string]any{
		"database_id": f.config.Target.DatabaseID, "nodes": nodes, "expires": time.Now().UTC().Add(15 * time.Minute).Format(time.RFC3339),
		"old_fenced": true, "writes_blocked": true, "drained": true,
	}
	path := filepath.Join(dir, "endpoint-upgrade.json")
	writeProof := func() {
		t.Helper()
		data, err := json.Marshal(proof)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if epoch != "" {
		// A fresh expiry alone must not let an earlier proof authorize re-upgrade.
		upgradeRunCommand(t, binary, dir, "", "endpoint-upgrade.json")
		writeProof()
		upgradeRunCommand(t, binary, dir, "", "endpoint-upgrade.json")
		proof["rollback_epoch"] = epoch
	}
	writeProof()
	upgradeRunCommand(t, binary, dir, "-check-db", "")
	a := f.startWithConfig(t, binary, dir, source)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	return a
}
