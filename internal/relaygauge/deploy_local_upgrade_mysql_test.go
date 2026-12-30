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
	"strings"
	"syscall"
	"testing"

	_ "github.com/go-sql-driver/mysql"
)

// Exercises the real deploy-local mysql CLI/DDL path against the runner's
// disposable MySQL. Service management and candidate build are fixtures.
func TestDeployLocalUpgradeMySQL(t *testing.T) {
	db := newTestDatabase(t)
	var database, serverUUID, appAccount string
	if err := db.QueryRow("SELECT DATABASE(), @@server_uuid, CURRENT_USER()").Scan(&database, &serverUUID, &appAccount); err != nil {
		t.Fatal(err)
	}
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
	const databaseID = "0123456789abcdef0123456789abcdef"
	if _, err := db.Exec("INSERT INTO independent_node_cutover(id,database_id) VALUES(1,?)", databaseID); err != nil {
		t.Fatal(err)
	}

	admin := mysqlTestAdminConfig(t)
	admin.Net, admin.Addr = "unix", os.Getenv("PELICAN_TEST_MYSQL_SOCKET")
	admin.DBName = database
	adminDB, err := sql.Open("mysql", admin.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	suffix := make([]byte, 12)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	user, password := "upgrade_fixture_"+hex.EncodeToString(suffix[:6]), hex.EncodeToString(suffix)
	account := "'" + user + "'@'localhost'"
	if _, err := adminDB.Exec("CREATE USER " + account + " IDENTIFIED BY '" + password + "'"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := adminDB.Exec("DROP USER IF EXISTS " + account); err != nil {
			t.Error(err)
		}
	})
	if _, err := adminDB.Exec("GRANT ALTER, CREATE, INSERT, SELECT, UPDATE, TRIGGER ON `" + database + "`.* TO " + account); err != nil {
		t.Fatal(err)
	}
	if _, err := adminDB.Exec("CREATE TRIGGER ranking_codex_relay_requests_delete AFTER DELETE ON codex_relay_requests FOR EACH ROW SET @ranking_fixture=1"); err != nil {
		t.Fatal(err)
	}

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
	if err := exec.Command("cp", "/bin/bash", target).Run(); err != nil {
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
	config, err := json.Marshal(map[string]any{"database": database, "expected_target": map[string]string{
		"server_uuid": serverUUID, "account": appAccount, "database_id": databaseID,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "mysql.json"), config, 0600); err != nil {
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
	*' stop '*) if [[ -s $FIXTURE/pid ]]; then kill "$(cat "$FIXTURE/pid")"; rm -f "$FIXTURE/pid"; fi; echo inactive >"$FIXTURE/state" ;;
  *' start '*) "$FIXTURE/target/relaygauge" -c 'read -t 60 <>"$FIXTURE/mock-input"' >/dev/null 2>&1 & echo $! >"$FIXTURE/pid"; echo active >"$FIXTURE/state" ;;
  *) exit 2 ;;
esac
`)
	candidateBinary := filepath.Join(fixture, "candidate-bin")
	if err := exec.Command("cp", "/bin/bash", candidateBinary).Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(candidateBinary, 0700); err != nil {
		t.Fatal(err)
	}
	if file, err := os.OpenFile(candidateBinary, os.O_APPEND|os.O_WRONLY, 0); err != nil {
		t.Fatal(err)
	} else {
		_, writeErr := file.WriteString("relaygauge:estimate-only:v1 relaygauge:multi-endpoint:v1")
		closeErr := file.Close()
		if writeErr != nil {
			t.Fatal(writeErr)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
	}
	writeFixture(t, fixture, "go", `#!/usr/bin/env bash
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
	if err := os.MkdirAll(fixture, 0700); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("mkfifo", filepath.Join(fixture, "mock-input")).Run(); err != nil {
		t.Fatal(err)
	}
	service := exec.Command(target, "-c", "read -t 60 <>\"$FIXTURE/mock-input\"")
	service.Env = append(os.Environ(), "FIXTURE="+fixture)
	if err := service.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop := exec.Command(filepath.Join(fixture, "systemctl"), "--user", "stop", "relaygauge.service")
		stop.Env = append(os.Environ(), "FIXTURE="+fixture)
		if output, err := stop.CombinedOutput(); err != nil {
			t.Errorf("fixture systemctl cleanup failed: %v: %s", err, output)
			if service.Process != nil {
				if killErr := service.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
					t.Errorf("fixture service fallback kill failed: %v", killErr)
				}
			}
		}
		if service.Process != nil {
			if err := service.Wait(); err != nil {
				var exitErr *exec.ExitError
				status, ok := func() (syscall.WaitStatus, bool) {
					if !errors.As(err, &exitErr) {
						return 0, false
					}
					value, ok := exitErr.Sys().(syscall.WaitStatus)
					return value, ok
				}()
				if !ok || !status.Signaled() || (status.Signal() != syscall.SIGTERM && status.Signal() != syscall.SIGKILL) {
					t.Errorf("fixture service process cleanup failed: %v", err)
				}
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

	env := append(os.Environ(), "PATH="+fixture+":"+os.Getenv("PATH"), "FIXTURE="+fixture,
		"RELAYGAUGE_DEPLOY_CONFIG="+deployConfig, "RELAYGAUGE_DB_MIGRATION_CNF="+cnf)
	command := exec.Command("script", "-qec", "./deploy/deploy-local.sh --upgrade", "/dev/null")
	command.Dir, command.Env = root, env
	command.Stdin = strings.NewReader("y\n")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("upgrade command failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "数据库升级和新版部署成功") {
		t.Fatalf("upgrade completion missing: %s", output)
	}

	// The reference schema is created by the current application's normal
	// startup DDL, the canonical target rather than a copied expectation.
	referenceDB := newTestDatabase(t)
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
	var retiredColumns, rankingTriggers, rankingState int
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name IN ('codex_relay_requests','codex_relay_request_stations','codex_relay_request_details','codex_relay_request_usage','codex_relay_request_costs','codex_cache_estimates') AND column_name='ranking_changed'`).Scan(&retiredColumns); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM group_ranking_meta WHERE id=1 AND enabled=0 AND serving=0 AND ready=0`).Scan(&rankingState); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM information_schema.triggers WHERE trigger_schema=DATABASE() AND LEFT(trigger_name,8)='ranking_'`).Scan(&rankingTriggers); err != nil {
		t.Fatal(err)
	}
	if retiredColumns != 0 || rankingTriggers != 0 || rankingState != 1 {
		t.Fatalf("ranking retirement invariants not reached: columns=%d triggers=%d state=%d", retiredColumns, rankingTriggers, rankingState)
	}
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
