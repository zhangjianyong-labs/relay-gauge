package relaygauge

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

const refusalClientVersion = "mysql  Ver 8.4.0"

func TestLocalUpgradeFailureRedaction(t *testing.T) {
	const raw = "private-marker mysql --defaults-file=private-fixture MYSQL_PWD=private-value"
	for _, tc := range []struct {
		line, version, want string
	}{
		{"无法确认 MySQL 客户端登录文件隔离", refusalClientVersion, "phase=client version=8.4.0 reason=client_incompatible"},
		{"mysql: [ERROR] unknown option '--no-login-paths'", "mysql  Ver 8.0.46", "phase=client version=8.0.46 reason=client_incompatible"},
		{"无法确认迁移账号在目标库的直接库级权限：ALTER。", "mysql  Ver 8.4.1", "phase=grants version=8.4.1 reason=insufficient_grants"},
		{"旧排名表 codex_relay_request_stations 的标记列删除失败；", "mysql  Ver 8.4.1", "phase=ddl version=8.4.1 reason=ddl_failed"},
		{"[本机] 核验数据库身份失败，耗时 38 ms", "mysql  Ver 8.4.1", "phase=identity version=8.4.1 reason=unknown"},
		{"", "unverified", "phase=unknown version=unknown reason=unknown"},
	} {
		err := exec.Command("/bin/sh", "-c", "exit 23").Run()
		got := localUpgradeFailure([]byte(raw+"\n"+tc.line+"\r\n"), []byte(tc.version+" "+raw), err)
		if got != "mysql_upgrade "+tc.want+" exit_code=23" {
			t.Error("expected only the fixed failure category, version and exit status")
		}
	}
	if got := localUpgradeFailure(nil, nil, errors.New(raw)); got != "mysql_upgrade phase=unknown version=unknown reason=unknown exit_code=unknown" {
		t.Error("missing process evidence must remain unknown")
	}
}

// The deployment transcript may contain private paths and client errors.
// Emit only fixed categories and numeric evidence, even on startup failure.
func localUpgradeFailure(output, version []byte, err error) string {
	client, status := "unknown", "unknown"
	if match := regexp.MustCompile(`(?:^|/)mysql\s+Ver\s+([0-9]+\.[0-9]+\.[0-9]+)\b`).FindSubmatch(version); match != nil {
		client = string(match[1])
	}
	var exit *exec.ExitError
	if err == nil {
		status = "0"
	} else if errors.As(err, &exit) && exit.ExitCode() >= 0 {
		status = fmt.Sprint(exit.ExitCode())
	}
	phase, reason := "unknown", "unknown"
	text := string(output)
	switch {
	case strings.Contains(text, "unknown option '--no-login-paths'"), strings.Contains(text, "无法确认 MySQL 客户端登录文件隔离"):
		phase, reason = "client", "client_incompatible"
	case strings.Contains(text, "无法确认迁移账号在目标库的直接库级权限"), strings.Contains(text, "ERROR 1142 "):
		phase, reason = "grants", "insufficient_grants"
	case strings.Contains(text, "请求表 DDL 失败"), strings.Contains(text, "旧排名退役前置语句失败"),
		strings.Contains(text, "的标记列删除失败"), strings.Contains(text, "日统计 DDL 失败"):
		phase, reason = "ddl", "ddl_failed"
	case strings.Contains(text, "版本留存文件校验失败"):
		phase, reason = "backup", "incompatible_backup"
	default:
		for label, name := range map[string]string{
			"核验环境": "environment", "构建升级候选": "build", "核验数据库身份": "identity", "核验迁移目标身份": "identity",
			"核验客户端登录文件隔离": "client", "核验迁移账号权限": "grants", "检查本机服务": "service",
			"停止本机旧服务": "stop", "升级请求表结构": "ddl", "退役旧排名结构": "ddl",
			"升级日统计结构": "ddl", "复核数据库结构": "verify", "安装新版程序": "install",
			"启动新版服务": "start", "等待新版健康检查": "health",
		} {
			if strings.Contains(text, "[本机] "+label+"失败，耗时 ") {
				phase = name
				break
			}
		}
	}
	return fmt.Sprintf("mysql_upgrade phase=%s version=%s reason=%s exit_code=%s", phase, client, reason, status)
}

func reportLocalUpgradeFailure(t *testing.T, output []byte, err error) {
	t.Helper()
	cmd := exec.Command("mysql", "--no-defaults", "--version")
	cmd.Env = []string{"HOME=/dev/null", "MYSQL_TEST_LOGIN_FILE=/dev/null/.mylogin.cnf"}
	version, versionErr := cmd.Output()
	if versionErr != nil {
		version = nil
	}
	t.Fatal(localUpgradeFailure(output, version, err))
}

// Exercises the real deploy-local mysql CLI/DDL path against the runner's
// disposable MySQL. Service management and candidate build are fixtures.
func TestDeployLocalUpgradeMySQL(t *testing.T) {
	t.Run("upgrade", func(t *testing.T) { testDeployLocalUpgrade(t, false, false) })
	t.Run("resumeAfterPartialDDL", func(t *testing.T) { testDeployLocalUpgrade(t, true, true) })
	t.Run("rejectIncompatibleBackup", func(t *testing.T) { testDeployLocalUpgrade(t, true, false) })
}

func testDeployLocalUpgrade(t *testing.T, resume, compatibleBackup bool) {
	referenceDB := newTestDatabase(t)
	const databaseID = "0123456789abcdef0123456789abcdef"
	db, user, password := newLegacyUpgradeDatabase(t, referenceDB, databaseID)
	legacy := readTestTarget(t, db)
	legacy.DatabaseID = databaseID
	appAccount := readTestTarget(t, referenceDB).Account
	fixture, targetDir, runUpgrade := newLocalUpgradeFixture(t, legacy, appAccount, user, password, compatibleBackup)
	assertLoginIsolation := prepareUpgradeLoginConflict(t, fixture, db, referenceDB, user)
	marker := filepath.Join(targetDir, ".relaygauge-upgrade-in-progress")
	assertStopped := func() {
		t.Helper()
		calls := mustRead(t, filepath.Join(fixture, "systemctl.calls"))
		if !strings.Contains(calls, " stop ") || strings.Contains(calls, " start ") ||
			strings.TrimSpace(mustRead(t, filepath.Join(fixture, "state"))) != "inactive" ||
			strings.TrimSpace(mustRead(t, marker)) != databaseID {
			t.Fatal("failed upgrade must leave service stopped and retain database marker")
		}
	}
	assertClientRefusal := func() {
		t.Helper()
		// Simulate a client that advertises 8.4 but lacks login isolation.
		// Never forward arguments or SQL to another client.
		unavailable := filepath.Join(fixture, "mysql")
		writeFixture(t, fixture, "mysql", `#!/bin/sh
if [ "$*" = "--no-defaults --version" ]; then echo '`+refusalClientVersion+`'; exit 0; fi
echo private-diagnostic >&2
exit 1
`)
		output, err := runUpgrade()
		if removeErr := os.Remove(unavailable); removeErr != nil {
			t.Fatal(removeErr)
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 ||
			!bytes.Contains(output, []byte("无法确认 MySQL 客户端登录文件隔离")) ||
			bytes.Contains(output, []byte("private-diagnostic")) {
			t.Fatal(localUpgradeFailure(output, []byte(refusalClientVersion), err))
		}
	}
	if !resume {
		assertClientRefusal()
		if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) ||
			strings.Contains(mustRead(t, filepath.Join(fixture, "systemctl.calls")), " stop ") ||
			strings.TrimSpace(mustRead(t, filepath.Join(fixture, "state"))) != "active" {
			t.Fatal("client failure changed service or upgrade marker")
		}
		var added int
		if err := db.QueryRow("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='codex_relay_requests' AND column_name='node_id'").Scan(&added); err != nil || added != 0 {
			t.Fatal("client failure changed legacy schema")
		}
	} else {
		// A generated column blocks the second DROP COLUMN in MySQL. The
		// preceding ALTER statements must remain committed across attempts.
		if _, err := db.Exec(`ALTER TABLE codex_relay_request_stations
			ADD COLUMN keep_ranking BOOLEAN GENERATED ALWAYS AS (ranking_changed) VIRTUAL`); err != nil {
			t.Fatal(err)
		}
		output, err := runUpgrade()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 ||
			!bytes.Contains(output, []byte("旧排名表 codex_relay_request_stations 的标记列删除失败")) {
			reportLocalUpgradeFailure(t, output, err)
		}
		var upgraded, dropped, blocked int
		if err := db.QueryRow(`SELECT
			COUNT(CASE WHEN table_name='codex_relay_requests' AND column_name='node_id' THEN 1 END),
			COUNT(CASE WHEN table_name='codex_relay_requests' AND column_name='ranking_changed' THEN 1 END),
			COUNT(CASE WHEN table_name='codex_relay_request_stations' AND column_name='ranking_changed' THEN 1 END)
			FROM information_schema.columns WHERE table_schema=DATABASE()
			AND table_name IN ('codex_relay_requests', 'codex_relay_request_stations')`).Scan(&upgraded, &dropped, &blocked); err != nil {
			t.Fatal(err)
		}
		if upgraded != 1 || dropped != 0 || blocked != 1 {
			t.Fatalf("expected partial DDL: node_id=%d first ranking flag=%d second=%d", upgraded, dropped, blocked)
		}
		assertStopped()
		if _, err := db.Exec("ALTER TABLE codex_relay_request_stations DROP COLUMN keep_ranking"); err != nil {
			t.Fatal(err)
		}
		if compatibleBackup {
			before, err := os.Stat(marker)
			if err != nil {
				t.Fatal(err)
			}
			assertClientRefusal()
			assertStopped()
			if _, err := db.Exec("UPDATE independent_node_cutover SET database_id=REPEAT('a',32) WHERE id=1"); err != nil {
				t.Fatal(err)
			}
			output, err := runUpgrade()
			if err == nil || !bytes.Contains(output, []byte("数据库节点切换标记与当前目标不符")) {
				reportLocalUpgradeFailure(t, output, err)
			}
			assertStopped()
			if _, err := db.Exec("UPDATE independent_node_cutover SET database_id=? WHERE id=1", databaseID); err != nil {
				t.Fatal(err)
			}
			if after, err := os.Stat(marker); err != nil || !os.SameFile(before, after) {
				t.Fatal("refused resume replaced original marker")
			}
			if _, err := db.Exec("SELECT ranking_changed FROM codex_relay_request_stations LIMIT 0"); err != nil {
				t.Fatal("refused resume advanced DDL")
			}
		}
	}
	output, err := runUpgrade()
	if resume && !compatibleBackup {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 ||
			!bytes.Contains(output, []byte("版本留存文件校验失败")) {
			reportLocalUpgradeFailure(t, output, err)
		}
		assertStopped()
		assertLoginIsolation(2)
		return
	}
	if err != nil || !bytes.Contains(output, []byte("数据库升级和新版部署成功")) {
		reportLocalUpgradeFailure(t, output, err)
	}
	if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected upgrade marker to be removed, got %v", err)
	}

	// Request expansion, six ranking columns and daily statistics.
	assertLoginIsolation(8)
	assertUpgradedSchema(t, db, legacy.Database, referenceDB)
	calls := mustRead(t, filepath.Join(fixture, "systemctl.calls"))
	for _, invocation := range []string{" stop ", " start "} {
		if !strings.Contains(calls, invocation) {
			t.Fatalf("fixture systemctl did not observe %q", invocation)
		}
	}
	if got := strings.TrimSpace(mustRead(t, filepath.Join(fixture, "state"))); got != "active" {
		t.Fatalf("fixture service state: %q", got)
	}
}

// A real login file overrides --defaults-file even in batch mode. Prove
// the conflict on the private socket first, then check server-side evidence.
func prepareUpgradeLoginConflict(t *testing.T, fixture string, db, referenceDB *sql.DB, user string) func(int) {
	t.Helper()
	app := readTestTarget(t, referenceDB)
	appUser, _, _ := strings.Cut(app.Account, "@")
	socket := mysqlTestAdminConfig(t).Addr
	login := filepath.Join(fixture, ".mylogin.cnf")
	env := []string{"HOME=" + fixture, "MYSQL_TEST_LOGIN_FILE=" + login}
	editor := exec.Command("mysql_config_editor", "set", "--login-path=client", "--user="+appUser)
	editor.Env = env
	if err := editor.Run(); err != nil {
		t.Fatal("could not prepare conflicting client login", err)
	}
	control := exec.Command("mysql", "--defaults-file="+filepath.Join(fixture, "migration.cnf"),
		"--protocol=socket", "--socket="+socket, "--batch", "--execute=SELECT CURRENT_USER()")
	control.Env = env
	output, err := control.CombinedOutput()
	if err == nil || !bytes.Contains(output, []byte("ERROR 1045")) ||
		!bytes.Contains(output, []byte(appUser)) {
		t.Fatal("conflicting login did not override migration user in control")
	}
	return func(wantAlters int) {
		t.Helper()
		var alters, selects, updates, otherTables int
		if err := db.QueryRow(`SELECT
			COALESCE(SUM(IF(event_name='statement/sql/alter_table',count_star-sum_errors,0)),0),
			COALESCE(SUM(IF(event_name='statement/sql/select',count_star,0)),0),
			COALESCE(SUM(IF(event_name='statement/sql/update',count_star,0)),0)
			FROM performance_schema.events_statements_summary_by_user_by_event_name WHERE user=?`, user).Scan(&alters, &selects, &updates); err != nil ||
			alters != wantAlters || selects == 0 || updates == 0 {
			t.Fatalf("unexpected migration account activity: ALTER=%d SELECT=%d UPDATE=%d err=%v", alters, selects, updates, err)
		}
		if err := referenceDB.QueryRow("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=DATABASE()").Scan(&otherTables); err != nil || otherTables != 0 {
			t.Fatal("conflicting login's database must remain empty", err)
		}
	}
}

func newLocalUpgradeFixture(t *testing.T, legacy databaseTarget, appAccount, user, password string, compatibleBackup bool) (string, string, func() ([]byte, error)) {
	t.Helper()
	databaseID, database, serverUUID := legacy.DatabaseID, legacy.Database, legacy.ServerUUID
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	fixture := t.TempDir()
	configDir, targetDir := filepath.Join(fixture, "config"), filepath.Join(fixture, "target")
	if err := os.MkdirAll(configDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(targetDir, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetDir, "relaygauge")
	// A retained release must have both compatibility markers to be reused.
	shell := mustRead(t, "/bin/bash")
	old := shell
	const markers = "relaygauge:estimate-only:v1 relaygauge:multi-endpoint:v1"
	if compatibleBackup {
		old += markers
	}
	if err := os.WriteFile(target, []byte(old), 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"master-key": []byte("fixture"),
		"node-id":    []byte(databaseID + "\n"),
	} {
		if err := os.WriteFile(filepath.Join(configDir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	settings, err := json.Marshal(map[string]any{"database": database, "expected_target": map[string]string{
		"server_uuid": serverUUID, "account": appAccount, "database_id": databaseID,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "mysql.json"), settings, 0600); err != nil {
		t.Fatal(err)
	}
	cnf := filepath.Join(fixture, "migration.cnf")
	cnfBody := fmt.Sprintf("[client]\nuser=%s\npassword=%s\nsocket=%s\n", user, password, os.Getenv("PELICAN_TEST_MYSQL_SOCKET"))
	if err := os.WriteFile(cnf, []byte(cnfBody), 0600); err != nil {
		t.Fatal(err)
	}
	deployConfig := filepath.Join(fixture, "deploy.env")
	if err := os.WriteFile(deployConfig, []byte("RELAYGAUGE_LOCAL_TUNNEL_SERVICE=fixture-db-tunnel.service\nRELAYGAUGE_LOCAL_PORT=29100\n"), 0600); err != nil {
		t.Fatal(err)
	}

	writeFixture(t, fixture, "systemctl", `#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >>"$FIXTURE/systemctl.calls"
case "$*" in
  *ExecStart*) echo "path=$FIXTURE/target/relaygauge ; argv[]=relaygauge -config-dir $FIXTURE/config -secure-cookie ;" ;;
  *ActiveState*) cat "$FIXTURE/state" ;;
  *MainPID*) if [[ -s $FIXTURE/pid ]]; then cat "$FIXTURE/pid"; else echo 0; fi ;;
  *is-active*fixture-db-tunnel.service*) exit 0 ;;
  *is-active*) [[ $(cat "$FIXTURE/state") == active ]] ;;
  *' stop '*)
    if [[ -s $FIXTURE/pid ]]; then
      running=$(cat "$FIXTURE/pid")
      [[ /proc/$running/exe -ef $FIXTURE/target/relaygauge ]] || exit 1
      kill "$running"
      for attempt in {1..200}; do
        [[ -e /proc/$running/exe ]] || break
        sleep 0.01
      done
      [[ ! -e /proc/$running/exe ]] || exit 1
      rm "$FIXTURE/pid"
    fi
    echo inactive >"$FIXTURE/state" ;;
  *' start '*)
    cmp "$FIXTURE/target/relaygauge" "$FIXTURE/candidate-bin"
    trap '' HUP
    "$FIXTURE/target/relaygauge" -c 'read -t 60 <>"$FIXTURE/mock-input"' 9>&- </dev/null >/dev/null 2>&1 &
    echo $! >"$FIXTURE/pid"
    echo active >"$FIXTURE/state" ;;
  *) exit 2 ;;
esac
`)
	candidateBinary := filepath.Join(fixture, "candidate-bin")
	if err := os.WriteFile(candidateBinary, []byte(shell+markers+"candidate"), 0700); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, fixture, "go", `#!/usr/bin/env bash
set -eu
while [[ $1 != -o ]]; do shift; done
cat >"$2" <<'CHECK'
#!/usr/bin/env bash
# relaygauge:estimate-only:v1
# relaygauge:multi-endpoint:v1
[[ $3 == -check-db ]] || exit 1
exec cp "$FIXTURE/candidate-bin" "$0"
CHECK
chmod 0700 "$2"
`)
	writeFixture(t, fixture, "curl", "#!/usr/bin/env bash\necho 200\n")
	writeFixture(t, fixture, "ss", "#!/usr/bin/env bash\nexit 0\n")
	writeFixture(t, fixture, "pgrep", "#!/usr/bin/env bash\nexit 1\n")
	if err := exec.Command("mkfifo", filepath.Join(fixture, "mock-input")).Run(); err != nil {
		t.Fatal(err)
	}
	service := exec.Command(target, "-c", "read -t 60 <>\"$FIXTURE/mock-input\"")
	service.Env = []string{"FIXTURE=" + fixture, "PATH=" + os.Getenv("PATH")}
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop := exec.Command(filepath.Join(fixture, "systemctl"), "--user", "stop", "relaygauge.service")
		stop.Env = service.Env
		if err := stop.Run(); err != nil {
			t.Errorf("fixture systemctl cleanup failed: %v", err)
			if killErr := service.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				t.Errorf("fixture service fallback kill failed: %v", killErr)
			}
		}
		if err := service.Wait(); err != nil {
			status, ok := service.ProcessState.Sys().(syscall.WaitStatus)
			if !ok || !status.Signaled() || (status.Signal() != syscall.SIGTERM && status.Signal() != syscall.SIGKILL) {
				t.Errorf("fixture service process cleanup failed: %v", err)
			}
		}
		if _, err := os.Stat(filepath.Join(fixture, "pid")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("fixture service pid was not cleaned: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(fixture, "state")); err != nil || strings.TrimSpace(string(got)) != "inactive" {
			t.Errorf("fixture service did not stop: state=%q err=%v", got, err)
		}
	})
	if err := os.WriteFile(filepath.Join(fixture, "pid"), []byte(fmt.Sprint(service.Process.Pid)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "state"), []byte("active\n"), 0600); err != nil {
		t.Fatal(err)
	}

	env := []string{"TZ=UTC", "PATH=" + fixture + ":" + os.Getenv("PATH"), "FIXTURE=" + fixture, "SHELL=/bin/bash", "HOME=" + fixture,
		"RELAYGAUGE_DEPLOY_CONFIG=" + deployConfig, "RELAYGAUGE_DB_MIGRATION_CNF=" + cnf,
		"MYSQL_TEST_LOGIN_FILE=" + filepath.Join(fixture, ".mylogin.cnf"), "MYSQL_UNIX_PORT=" + filepath.Join(fixture, "unused.sock")}
	runUpgrade := func() ([]byte, error) {
		command := exec.Command("script", "-qec", `[[ $(command -v systemctl) == "$FIXTURE/systemctl" ]] && exec ./deploy/deploy-local.sh --upgrade`, "/dev/null")
		command.Dir, command.Env = root, env
		command.Stdin = strings.NewReader("y\n")
		return command.CombinedOutput()
	}
	return fixture, targetDir, runUpgrade
}

func newLegacyUpgradeDatabase(t *testing.T, referenceDB *sql.DB, databaseID string) (*sql.DB, string, string) {
	t.Helper()
	return newLegacyUpgradeDatabaseWithPrefix(t, referenceDB, databaseID, "upgrade_case_")
}

func newLegacyUpgradeDatabaseWithPrefix(t *testing.T, referenceDB *sql.DB, databaseID, prefix string) (*sql.DB, string, string) {
	t.Helper()
	defer measureTestPhase(t, "create_database")()
	admin := rankingTestAdmin(t, referenceDB)
	t.Cleanup(func() { admin.Close() })
	suffix := make([]byte, 22)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	database := prefix + hex.EncodeToString(suffix[:6])
	if _, err := admin.Exec("CREATE DATABASE `" + database + "`"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer measureTestPhase(t, "drop_database")()
		if _, err := admin.Exec("DROP DATABASE `" + database + "`"); err != nil {
			t.Error(err)
		}
	})
	config := mysqlTestAdminConfig(t)
	config.DBName = database
	db, err := sql.Open("mysql", config.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE codex_relay_requests (
		id VARCHAR(80) CHARACTER SET ascii COLLATE ascii_bin NOT NULL PRIMARY KEY,
		model TEXT NOT NULL, group_id BIGINT NULL, group_name TEXT NOT NULL,
		started_at DATETIME(6) NOT NULL, finished_at DATETIME(6) NULL,
		status ENUM('running','success','error','disconnected') NOT NULL, error TEXT NULL,
		ranking_changed BOOLEAN NOT NULL DEFAULT FALSE,
		KEY codex_relay_requests_started (started_at),
		KEY codex_relay_requests_status (status, started_at),
		KEY codex_relay_requests_finished (status, finished_at)
	) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE independent_node_cutover (id INT PRIMARY KEY, database_id CHAR(32) NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{
		"codex_relay_request_stations", "codex_relay_request_details", "codex_relay_request_usage",
		"codex_relay_request_costs", "codex_cache_estimates",
	} {
		if _, err := db.Exec("CREATE TABLE `" + table + "` (id BIGINT PRIMARY KEY, ranking_changed BOOLEAN NOT NULL DEFAULT FALSE)"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`CREATE TABLE group_ranking_meta (
		id INT PRIMARY KEY, enabled BOOLEAN NOT NULL, serving BOOLEAN NOT NULL, ready BOOLEAN NOT NULL
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO group_ranking_meta(id,enabled,serving,ready) VALUES(1,1,1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE codex_daily_state (id INT PRIMARY KEY, complete BOOLEAN NOT NULL, revision BIGINT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO codex_daily_state(id,complete,revision) VALUES(1,1,1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE codex_daily_stats (
		node_id CHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
		start_day DATE NOT NULL, part INT NOT NULL, parts INT NOT NULL, requests BIGINT NOT NULL,
		station_id BIGINT NOT NULL, group_id BIGINT NOT NULL, model VARBINARY(1024) NOT NULL,
		protocol VARBINARY(64) NOT NULL, currency VARBINARY(64) NOT NULL, data MEDIUMBLOB NOT NULL,
		PRIMARY KEY(node_id,start_day,part), KEY by_date(start_day,node_id)
	) ENGINE=InnoDB`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO independent_node_cutover(id,database_id) VALUES(1,?)", databaseID); err != nil {
		t.Fatal(err)
	}

	user, password := "upgrade_fixture_"+hex.EncodeToString(suffix[:6]), hex.EncodeToString(suffix[6:])
	account := "'" + user + "'@'localhost'"
	if _, err := db.Exec("CREATE USER " + account + " IDENTIFIED BY '" + password + "'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer measureTestPhase(t, "drop_user")()
		if _, err := db.Exec("DROP USER IF EXISTS " + account); err != nil {
			t.Error(err)
		}
	})
	if _, err := db.Exec("GRANT ALTER, CREATE, INSERT, SELECT, UPDATE, TRIGGER ON `" + mysqlGrantSchemaIdentifier(database) + "`.* TO " + account); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("CREATE TRIGGER ranking_codex_relay_requests_delete AFTER DELETE ON codex_relay_requests FOR EACH ROW SET @ranking_fixture=1"); err != nil {
		t.Fatal(err)
	}

	assertRankingTriggers(t, db, 1)
	return db, user, password
}

func assertRankingTriggers(t *testing.T, db *sql.DB, want int) {
	t.Helper()
	var got int
	if err := db.QueryRow("SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND LEFT(trigger_name,8)='ranking_'").Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("ranking trigger count = %d, want %d", got, want)
	}
}

func assertUpgradedSchema(t *testing.T, db *sql.DB, database string, referenceDB *sql.DB) {
	t.Helper()
	// The reference schema is created by the current application's normal
	// startup DDL, the canonical target rather than a copied expectation.
	referenceKey := bytes.Repeat([]byte{91}, 32)
	referenceTarget := enrollTestDatabase(t, referenceDB, referenceKey)
	referenceStore, err := startTestStore(t, referenceDB, referenceTarget, referenceKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(referenceStore.close)
	for _, table := range []string{"codex_relay_requests", "codex_daily_stats"} {
		actual := readUpgradeTableDefinition(t, db, database, table)
		want := readUpgradeTableDefinition(t, referenceDB, referenceTarget.Database, table)
		if !reflect.DeepEqual(actual, want) {
			t.Fatalf("upgraded %s definition differs from canonical application DDL:\nactual: %#v\nwant: %#v", table, actual, want)
		}
	}
	var retiredColumns, rankingState int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name IN ('codex_relay_requests','codex_relay_request_stations','codex_relay_request_details','codex_relay_request_usage','codex_relay_request_costs','codex_cache_estimates') AND column_name='ranking_changed'`).Scan(&retiredColumns); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM group_ranking_meta WHERE id=1 AND enabled=0 AND serving=0 AND ready=0`).Scan(&rankingState); err != nil {
		t.Fatal(err)
	}
	assertRankingTriggers(t, db, 0)
	if retiredColumns != 0 || rankingState != 1 {
		t.Fatalf("ranking retirement invariants not reached: columns=%d state=%d", retiredColumns, rankingState)
	}
	var invalidated bool
	if err := db.QueryRow("SELECT complete=0 AND revision=2 FROM codex_daily_state WHERE id=1").Scan(&invalidated); err != nil || !invalidated {
		t.Fatal("expected a single daily statistics invalidation", err)
	}
}

type upgradeColumnDefinition struct {
	Position                                int
	Name, Type, Nullable, Extra             string
	Default, Charset, Collation, Generation sql.NullString
}

type upgradeIndexDefinition struct {
	Name                                              string
	NonUnique, Sequence                               int
	Column, Collation, IndexType, Visible, Expression sql.NullString
	SubPart                                           sql.NullInt64
}

type upgradeTableDefinition struct {
	Engine, RowFormat, Collation sql.NullString
	Columns                      []upgradeColumnDefinition
	Indexes                      []upgradeIndexDefinition
}

func readUpgradeTableDefinition(t *testing.T, db *sql.DB, schema, table string) upgradeTableDefinition {
	t.Helper()
	var definition upgradeTableDefinition
	if err := db.QueryRow(`SELECT engine,row_format,table_collation FROM information_schema.tables WHERE table_schema=? AND table_name=?`, schema, table).
		Scan(&definition.Engine, &definition.RowFormat, &definition.Collation); err != nil {
		t.Fatal(err)
	}
	columns, err := db.Query(`SELECT ordinal_position,column_name,column_type,is_nullable,column_default,extra,character_set_name,collation_name,generation_expression
		FROM information_schema.columns WHERE table_schema=? AND table_name=? ORDER BY ordinal_position`, schema, table)
	if err != nil {
		t.Fatal(err)
	}
	for columns.Next() {
		var column upgradeColumnDefinition
		if err := columns.Scan(&column.Position, &column.Name, &column.Type, &column.Nullable, &column.Default, &column.Extra, &column.Charset, &column.Collation, &column.Generation); err != nil {
			columns.Close()
			t.Fatal(err)
		}
		definition.Columns = append(definition.Columns, column)
	}
	if err := columns.Err(); err != nil {
		columns.Close()
		t.Fatal(err)
	}
	if err := columns.Close(); err != nil {
		t.Fatal(err)
	}
	indexes, err := db.Query(`SELECT index_name,non_unique,seq_in_index,column_name,collation,sub_part,index_type,is_visible,expression
		FROM information_schema.statistics WHERE table_schema=? AND table_name=? ORDER BY index_name,seq_in_index`, schema, table)
	if err != nil {
		t.Fatal(err)
	}
	for indexes.Next() {
		var index upgradeIndexDefinition
		if err := indexes.Scan(&index.Name, &index.NonUnique, &index.Sequence, &index.Column, &index.Collation, &index.SubPart, &index.IndexType, &index.Visible, &index.Expression); err != nil {
			indexes.Close()
			t.Fatal(err)
		}
		definition.Indexes = append(definition.Indexes, index)
	}
	if err := indexes.Err(); err != nil {
		indexes.Close()
		t.Fatal(err)
	}
	if err := indexes.Close(); err != nil {
		t.Fatal(err)
	}
	return definition
}

func writeFixture(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0700); err != nil {
		t.Fatal(err)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
