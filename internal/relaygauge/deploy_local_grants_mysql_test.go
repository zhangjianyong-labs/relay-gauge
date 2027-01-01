package relaygauge

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const upgradeGrantID = "0123456789abcdef0123456789abcdef"
const upgradePrivileges = "SELECT, ALTER, CREATE, INSERT, UPDATE, TRIGGER"

func upgradeSQL(t *testing.T, db *sql.DB, statement string) {
	t.Helper()
	if _, err := db.Exec(statement); err != nil {
		t.Fatalf("upgrade grant fixture failed: %v", err)
	}
}

func TestDeployLocalUpgradeGrantsMySQL(t *testing.T) {
	t.Run("plain", func(t *testing.T) { testExactUpgradeGrant(t, "upgrade", false) })
	t.Run("escaped", func(t *testing.T) { testExactUpgradeGrant(t, "upgrade_case%_", false) })
	t.Run("literal", func(t *testing.T) { testExactUpgradeGrant(t, "upgrade_case%_", true) })
	for _, scenario := range []string{
		"wildcardUnderscores", "wildcardPercent", "similar", "other", "global", "role", "table",
		"differentAccountCase", "applicationAccount", "server", "databaseID", "ALTER", "UPDATE", "TRIGGER",
	} {
		t.Run(scenario, func(t *testing.T) { testRefusedUpgradeGrant(t, scenario) })
	}
	t.Run("requestsOnly", testRequestUpgradeGrants)
	t.Run("resume", testResumeUpgradeGrants)
}

func testExactUpgradeGrant(t *testing.T, prefix string, literal bool) {
	reference := newTestDatabase(t)
	db, user, password := newLegacyUpgradeDatabaseWithPrefix(t, reference, upgradeGrantID, prefix)
	target := readTestTarget(t, db)
	target.DatabaseID = upgradeGrantID
	app := readTestTarget(t, reference).Account
	runExactUpgrade(t, db, target, app, user, password, literal)
	assertUpgradedSchema(t, db, target.Database, reference)
}

func runExactUpgrade(t *testing.T, db *sql.DB, target databaseTarget, app, user, password string, literal bool) {
	t.Helper()
	// The test runner starts a fresh MySQL with wildcard grants. Keep this
	// test serial and restore its setting before using the reference account.
	var enabled bool
	if err := db.QueryRow("SELECT @@GLOBAL.partial_revokes").Scan(&enabled); err != nil || enabled {
		t.Fatal("expected private MySQL with partial_revokes OFF", err)
	}
	if literal {
		account := "'" + user + "'@'localhost'"
		upgradeSQL(t, db, "REVOKE ALL PRIVILEGES, GRANT OPTION FROM "+account)
		upgradeSQL(t, db, "SET GLOBAL partial_revokes=ON")
		defer func() { upgradeSQL(t, db, "SET GLOBAL partial_revokes=OFF") }()
		if err := db.QueryRow("SELECT @@GLOBAL.partial_revokes").Scan(&enabled); err != nil || !enabled {
			t.Fatal("expected private MySQL with partial_revokes ON", err)
		}
		upgradeSQL(t, db, "GRANT "+upgradePrivileges+" ON `"+target.Database+"`.* TO "+account)
	}
	fixture, dir, run := newLocalUpgradeFixture(t, target, app, user, password, true)
	assertUpgradeSucceeded(t, fixture, dir, run)
}

func testRefusedUpgradeGrant(t *testing.T, scenario string) {
	reference := newTestDatabase(t)
	db, user, password := newLegacyUpgradeDatabase(t, reference, upgradeGrantID)
	target := readTestTarget(t, db)
	target.DatabaseID = upgradeGrantID
	app := readTestTarget(t, reference).Account
	account := "'" + user + "'@'localhost'"
	scope := "`" + mysqlGrantSchemaIdentifier(target.Database) + "`.*"
	reason := "直接库级权限：SELECT"
	switch scenario {
	case "applicationAccount":
		app = user + "@localhost"
		reason = "复用应用账号"
	case "server":
		target.ServerUUID = "unexpected-server"
		reason = "MySQL 服务器或数据库与 mysql.json 预期不符"
	case "databaseID":
		target.DatabaseID = strings.Repeat("a", 32)
		reason = "数据库节点切换标记与当前目标不符"
	case "ALTER", "UPDATE", "TRIGGER":
		upgradeSQL(t, db, "REVOKE "+scenario+" ON "+scope+" FROM "+account)
		reason = "直接库级权限：" + scenario
	default:
		upgradeSQL(t, db, "REVOKE ALL PRIVILEGES, GRANT OPTION FROM "+account)
		switch scenario {
		case "wildcardUnderscores":
			upgradeSQL(t, db, "GRANT "+upgradePrivileges+" ON `"+target.Database+"`.* TO "+account)
		case "wildcardPercent":
			upgradeSQL(t, db, "GRANT "+upgradePrivileges+" ON `upgrade%`.* TO "+account)
		case "similar", "other", "table":
			// A table grant allows selecting the database so these cases
			// actually reach the grant preflight.
			upgradeSQL(t, db, "GRANT SELECT ON `"+target.Database+"`.independent_node_cutover TO "+account)
			if scenario == "similar" {
				upgradeSQL(t, db, "GRANT "+upgradePrivileges+" ON `"+mysqlGrantSchemaIdentifier(target.Database+"x")+"`.* TO "+account)
			} else if scenario == "other" {
				upgradeSQL(t, db, "GRANT "+upgradePrivileges+" ON `"+mysqlGrantSchemaIdentifier(readTestTarget(t, reference).Database)+"`.* TO "+account)
			}
		case "global":
			upgradeSQL(t, db, "GRANT "+upgradePrivileges+" ON *.* TO "+account)
		case "role":
			// MySQL 8.0 may deny selecting the database before it evaluates
			// the role's escaped schema grant. Allow USE via one table only,
			// so both servers reach the direct schema privilege check.
			upgradeSQL(t, db, "GRANT SELECT ON `"+target.Database+"`.independent_node_cutover TO "+account)
			role := "'r" + user + "'@'localhost'"
			upgradeSQL(t, db, "CREATE ROLE "+role)
			t.Cleanup(func() { upgradeSQL(t, db, "DROP ROLE "+role) })
			upgradeSQL(t, db, "GRANT "+upgradePrivileges+" ON "+scope+" TO "+role)
			upgradeSQL(t, db, "GRANT "+role+" TO "+account)
			upgradeSQL(t, db, "SET DEFAULT ROLE "+role+" TO "+account)
		case "differentAccountCase":
			// Global SELECT makes the other account's grants visible.
			other := "'" + strings.ToUpper(user) + "'@'localhost'"
			upgradeSQL(t, db, "CREATE USER "+other+" ACCOUNT LOCK")
			t.Cleanup(func() { upgradeSQL(t, db, "DROP USER "+other) })
			upgradeSQL(t, db, "GRANT "+upgradePrivileges+" ON "+scope+" TO "+other)
			upgradeSQL(t, db, "GRANT SELECT ON *.* TO "+account)
		default:
			t.Fatal("unknown grant fixture")
		}
	}
	fixture, dir, run := newLocalUpgradeFixture(t, target, app, user, password, true)
	output, err := run()
	assertUpgradeRefused(t, output, err, reason)
	calls := mustRead(t, filepath.Join(fixture, "systemctl.calls"))
	if strings.Contains(calls, " stop ") || strings.Contains(calls, " start ") || strings.TrimSpace(mustRead(t, filepath.Join(fixture, "state"))) != "active" {
		t.Fatal("refused first upgrade must keep service running")
	}
	if _, err := os.Lstat(filepath.Join(dir, ".relaygauge-upgrade-in-progress")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused first upgrade created a marker")
	}
	assertRankingTriggers(t, db, 1)
	var added int
	if err := db.QueryRow("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema=DATABASE() AND table_name='codex_relay_requests' AND column_name='node_id'").Scan(&added); err != nil || added != 0 {
		t.Fatal("refused first upgrade must leave requests unchanged", err)
	}
}

func testRequestUpgradeGrants(t *testing.T) {
	reference := newTestDatabase(t)
	db, user, password := newLegacyUpgradeDatabase(t, reference, upgradeGrantID)
	target := readTestTarget(t, db)
	target.DatabaseID = upgradeGrantID
	upgradeSQL(t, db, "DROP TRIGGER ranking_codex_relay_requests_delete")
	upgradeSQL(t, db, "ALTER TABLE codex_relay_requests DROP COLUMN ranking_changed")
	upgradeSQL(t, db, "DROP TABLE codex_relay_request_stations,codex_relay_request_details,codex_relay_request_usage,codex_relay_request_costs,codex_cache_estimates,codex_daily_stats")
	upgradeSQL(t, db, "REVOKE UPDATE, TRIGGER ON `"+mysqlGrantSchemaIdentifier(target.Database)+"`.* FROM '"+user+"'@'localhost'")
	fixture, dir, run := newLocalUpgradeFixture(t, target, readTestTarget(t, reference).Account, user, password, true)
	assertUpgradeSucceeded(t, fixture, dir, run)
	upgradeSQL(t, db, "SELECT node_id FROM codex_relay_requests LIMIT 0")
}

func testResumeUpgradeGrants(t *testing.T) {
	reference := newTestDatabase(t)
	db, user, password := newLegacyUpgradeDatabase(t, reference, upgradeGrantID)
	target := readTestTarget(t, db)
	target.DatabaseID = upgradeGrantID
	fixture, dir, run := newLocalUpgradeFixture(t, target, readTestTarget(t, reference).Account, user, password, true)
	upgradeSQL(t, db, "ALTER TABLE codex_relay_request_stations ADD COLUMN keep_ranking BOOLEAN GENERATED ALWAYS AS (ranking_changed) VIRTUAL")
	output, err := run()
	assertUpgradeRefused(t, output, err, "旧排名表 codex_relay_request_stations 的标记列删除失败")
	upgradeSQL(t, db, "SELECT node_id FROM codex_relay_requests LIMIT 0")
	marker := filepath.Join(dir, ".relaygauge-upgrade-in-progress")
	before, err := os.Stat(marker)
	if err != nil || strings.TrimSpace(mustRead(t, marker)) != upgradeGrantID {
		t.Fatal("expected upgrade marker after partial DDL")
	}
	upgradeSQL(t, db, "ALTER TABLE codex_relay_request_stations DROP COLUMN keep_ranking")
	scope := "`" + mysqlGrantSchemaIdentifier(target.Database) + "`.*"
	account := "'" + user + "'@'localhost'"
	checkRefusedResume := func(reason string) {
		t.Helper()
		output, err := run()
		assertUpgradeRefused(t, output, err, reason)
		after, err := os.Stat(marker)
		if err != nil || !os.SameFile(before, after) || strings.TrimSpace(mustRead(t, marker)) != upgradeGrantID ||
			strings.TrimSpace(mustRead(t, filepath.Join(fixture, "state"))) != "inactive" || strings.Contains(mustRead(t, filepath.Join(fixture, "systemctl.calls")), " start ") {
			t.Fatal("refused resume must retain the same marker and keep service stopped")
		}
		upgradeSQL(t, db, "SELECT ranking_changed FROM codex_relay_request_stations LIMIT 0")
	}
	upgradeSQL(t, db, "UPDATE independent_node_cutover SET database_id=REPEAT('a',32) WHERE id=1")
	checkRefusedResume("数据库节点切换标记与当前目标不符")
	upgradeSQL(t, db, "UPDATE independent_node_cutover SET database_id='"+upgradeGrantID+"' WHERE id=1")
	upgradeSQL(t, db, "REVOKE ALTER ON "+scope+" FROM "+account)
	checkRefusedResume("直接库级权限：ALTER")
	upgradeSQL(t, db, "GRANT ALTER ON "+scope+" TO "+account)
	assertUpgradeSucceeded(t, fixture, dir, run)
	assertUpgradedSchema(t, db, target.Database, reference)
}

func assertUpgradeRefused(t *testing.T, output []byte, err error, reason string) {
	t.Helper()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !bytes.Contains(output, []byte(reason)) {
		t.Fatalf("expected upgrade refusal %q, got %v", reason, err)
	}
}

func assertUpgradeSucceeded(t *testing.T, fixture, dir string, run func() ([]byte, error)) {
	t.Helper()
	output, err := run()
	if err != nil || !bytes.Contains(output, []byte("数据库升级和新版部署成功")) ||
		strings.TrimSpace(mustRead(t, filepath.Join(fixture, "state"))) != "active" {
		t.Fatalf("upgrade did not complete: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".relaygauge-upgrade-in-progress")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("successful upgrade left a marker")
	}
}
