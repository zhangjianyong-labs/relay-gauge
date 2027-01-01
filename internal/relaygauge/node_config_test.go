package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

type configPage struct {
	KeyID        string        `json:"key_id"`
	DefaultModel string        `json:"default_model"`
	Runs         []runView     `json:"runs"`
	Stations     []stationView `json:"stations"`
	Revision     int64         `json:"config"`
	Status       struct {
		Pending  bool   `json:"pending"`
		LastSync string `json:"last_sync"`
		Error    string `json:"error"`
	} `json:"node_config"`
}

func configClient(t *testing.T, s *store) func(string, string, int) configPage {
	h := newHandler(s, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	return func(path, body string, status int) configPage {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if body != "" {
			req = newWebJSON(path, body)
		}
		res := callWeb(h, req, cookie)
		if res.Code != status {
			t.Fatalf("%s status=%d want %d", path, res.Code, status)
		}
		var page configPage
		if status == 200 {
			if err := json.Unmarshal(res.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
		}
		return page
	}
}

const configURL = "/api/workbench/config"
const syncURL = "/api/workbench/sync-config"

func TestNodeConfigMySQL(t *testing.T) {
	t.Run("local", testConfigLocal)
	t.Run("failure", testConfigFailure)
	t.Run("fields", testConfigFields)
	t.Run("auth", testConfigAuthorization)
	t.Run("station", testConfigStation)
	t.Run("order", testConfigOrder)
	t.Run("pending", testConfigPending)
	t.Run("route", testConfigRoute)
}

func testConfigLocal(t *testing.T) {
	a, b, db := testNodePair(t)
	h := newHandler(a, false)
	if callWeb(h, newWebJSON(syncURL, "{}"), nil).Code != 401 {
		t.Fatal("同步须登录")
	}
	req := newWebJSON(syncURL, "{}")
	req.Header.Set("Origin", "https://other.example")
	if callWeb(h, req, &http.Cookie{Name: sessionCookie, Value: h.createSession()}).Code != 403 {
		t.Fatal("跨站同步未被拒绝")
	}
	first, second := configClient(t, a), configClient(t, b)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeGenerationStream(w, stubPreview)
	}))
	t.Cleanup(upstream.Close)
	station := sharedStationInput(1)
	station.BaseURL = upstream.URL
	station.Groups[0].Model = "gpt-5"
	station.Groups[0].Models = []string{"gpt-5", "gpt-5-mini", "gpt-5-nano"}
	if _, err := a.saveStation(station); err != nil {
		t.Fatal(err)
	}
	if len(first(configURL, "", 200).Stations) != 1 {
		t.Fatal("本地保存应立即可见")
	}
	second("/api/workbench/changes", "", 200)
	if len(second(configURL, "", 200).Stations) != 0 {
		t.Fatal("刷新不能同步其他节点的配置")
	}
	second(syncURL, "{}", 200)
	page := second(configURL, "", 200)
	if len(page.Stations) != 1 || page.Status.LastSync == "" {
		t.Fatal("同步应加载整代并记录成功时间")
	}

	count := 0
	generateGroup := func(s *store, want string) runView {
		t.Helper()
		ids, err := s.startGroupRuns([]RunTarget{{StationID: 1, GroupID: 1}})
		if err != nil || len(ids) != 1 {
			t.Fatalf("group generation: %v", err)
		}
		count++
		work := waitPelicanWorks(t, s, count, "success")
		if work.ID != ids[0] || work.Model != want {
			t.Fatalf("generation %d used %q, want %q", count, work.Model, want)
		}
		return work
	}
	const mini = `{"station_id":1,"group_id":1,"model":"gpt-5-mini"}`
	const nano = `{"station_id":1,"group_id":1,"model":"gpt-5-nano"}`
	first("/api/group-model", mini, 200)
	work := generateGroup(a, "gpt-5-mini")
	history := second("/api/workbench/history?group_id=1", "", 200)
	if len(history.Runs) != 1 || history.Runs[0].ID != work.ID || history.Runs[0].Model != "gpt-5-mini" {
		t.Fatal("missing shared generation history")
	}
	if second(configURL, "", 200).Stations[0].Groups[0].Model != "gpt-5" {
		t.Fatal("history refreshed the local model")
	}
	generateGroup(b, "gpt-5")
	second(syncURL, "{}", 200)
	generateGroup(b, "gpt-5-mini")

	// The station write follows the group update in the same transaction.
	admin := rankingTestAdmin(t, db)
	defer admin.Close()
	if _, err := admin.Exec(`CREATE TRIGGER reject_model BEFORE UPDATE ON stations FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'`); err != nil {
		t.Fatal(err)
	}
	first("/api/group-model", nano, 503)
	var stored string
	if err := db.QueryRow("SELECT model FROM station_groups WHERE id=1").Scan(&stored); err != nil || stored != "gpt-5-mini" {
		t.Fatalf("group write survived rollback: %q, %v", stored, err)
	}
	generateGroup(a, "gpt-5-mini")
	if _, err := admin.Exec("DROP TRIGGER reject_model"); err != nil {
		t.Fatal(err)
	}
	first("/api/group-model", nano, 200)
	b.close()
	generateGroup(openQualityNode(t, db, b.nodeID), "gpt-5-nano")
}

func testConfigFailure(t *testing.T) {
	a, b, db := testNodePair(t)
	if _, err := a.saveStation(sharedStationInput(1)); err != nil {
		t.Fatal(err)
	}
	second := configClient(t, b)
	second(syncURL, "{}", 200)
	prior := second(configURL, "", 200)
	if _, err := a.saveStation(sharedStationInput(1)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE station_group_secrets SET ciphertext='invalid' WHERE group_id=2"); err != nil {
		t.Fatal(err)
	}
	if third, err := startTestStoreOnNode(t, db, a.target, bytes.Repeat([]byte{73}, 32), "node-c"); err == nil {
		third.close()
		t.Fatal("首次配置读取失败仍启动了节点")
	}
	second(syncURL, "{}", 503)
	after := second(configURL, "", 200)
	if len(after.Stations) != 1 || after.Status.Error == "" || after.Status.LastSync != prior.Status.LastSync || after.Revision != prior.Revision {
		t.Fatal("关联数据损坏时须保留原配置并显示失败")
	}
}

func testConfigFields(t *testing.T) {
	a, b, _ := testNodePair(t)
	first, second := configClient(t, a), configClient(t, b)
	station := sharedStationInput(1)
	station.Groups[0].Model = "gpt-5"
	station.Groups[0].Models = []string{"gpt-5", "gpt-5-mini", "gpt-5-nano"}
	if _, err := a.saveStation(station); err != nil {
		t.Fatal(err)
	}
	second(syncURL, "{}", 200)
	const model = `{"station_id":1,"group_id":1,"model":"gpt-5-mini"}`
	const def = `{"station_id":1,"group_id":1,"model":"gpt-5-nano"}`
	first("/api/group-model", model, 200)
	second("/api/detection/default-model", def, 200)
	left, right := first(configURL, "", 200).Stations[0].Groups[0], second(configURL, "", 200).Stations[0].Groups[0]
	if left.Model != "gpt-5-mini" || left.DefaultGenerationModel != "" || right.Model != "gpt-5" || right.DefaultGenerationModel != "gpt-5-nano" {
		t.Fatal("保存独立字段不得顺带加载远端配置")
	}
	second("/api/group-model", def, 409)
	first("/api/group-model", `{"station_id":1,"group_id":1,"model":"gpt-5","expected":"gpt-5"}`, 409)
	first("/api/detection/default-model", model, 409)
	second(syncURL, "{}", 200)
	second("/api/detection/default-model", `{"station_id":1,"group_id":1,"model":"gpt-5","expected":""}`, 409)
	merged := second(configURL, "", 200).Stations[0].Groups[0]
	if merged.Model != "gpt-5-mini" || merged.DefaultGenerationModel != "gpt-5-nano" {
		t.Fatal("旧页面不能覆盖已保存字段")
	}
}

func testConfigAuthorization(t *testing.T) {
	a, b, _ := testNodePair(t)
	first, second := configClient(t, a), configClient(t, b)
	const settings = "/api/codex/relay-settings"
	issued := first("/api/codex/key/issue", "{}", 200)
	first("/api/codex/key/revoke", `{"expected":""}`, 409)
	if issued.KeyID == "" || first(settings, "", 200).KeyID != issued.KeyID || second(settings, "", 200).KeyID != "" {
		t.Fatal("签发只应用于本节点")
	}
	second(syncURL, "{}", 200)
	first("/api/codex/key/revoke", "{}", 200)
	second("/api/model-settings", `{"default_model":"gpt-5-mini"}`, 200)
	second("/api/model-settings", `{"default_model":"gpt-5","expected":"gpt-5-nano"}`, 409)
	if second(settings, "", 200).KeyID != issued.KeyID || first(settings, "", 200).KeyID != "" {
		t.Fatal("其他设置不能顺带同步撤销")
	}
	second("/api/codex/key/issue", "{}", 409)
	second("/api/codex/key/revoke", "{}", 409)
	first("/api/model-settings", `{"default_model":"gpt-5-mini"}`, 409)
	second(syncURL, "{}", 200)
	if second(settings, "", 200).KeyID != "" {
		t.Fatal("同步后仍可见已撤销授权")
	}
}

func testConfigStation(t *testing.T) {
	a, b, _ := testNodePair(t)
	station := sharedStationInput(1)
	if _, err := a.saveStation(station); err != nil {
		t.Fatal(err)
	}
	first, second := configClient(t, a), configClient(t, b)
	second(syncURL, "{}", 200)
	id := int64(1)
	station.ID = &id
	station.Groups[0].ID = 1
	station.Groups[0].APIKey = ""
	old := station.Groups[0].Name
	station.Groups[0].Name = "改名"
	if _, err := a.saveStation(station); err != nil {
		t.Fatal(err)
	}
	station.Groups[0].Name = old
	station.Groups[0].Multiplier = 2
	if _, err := b.saveStation(station); err != nil {
		t.Fatal(err)
	}
	local := second(configURL, "", 200).Stations[0].Groups[0]
	merged := first(syncURL, "{}", 200).Stations[0].Groups[0]
	if local.Name != old || local.Multiplier != 2 || merged.Name != "改名" || merged.Multiplier != 2 {
		t.Fatal("全表单未按编辑字段合并")
	}
	station.Groups[0].Name = "改名"
	station.Groups[0].APIKey = "new-fixture"
	if _, err := a.saveStation(station); err != nil {
		t.Fatal(err)
	}
	second("/api/detection/default-model", `{"station_id":1,"group_id":1,"model":"gpt-5"}`, 409)
}

func testConfigOrder(t *testing.T) {
	a, _, _ := testNodePair(t)
	if _, err := a.saveStation(sharedStationInput(1)); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() { <-start; done <- a.syncConfig(t.Context()) }()
	go func() { <-start; done <- a.saveGroupDefaultGenerationModel(detectionTarget{1, 1, "gpt-5"}) }()
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if configClient(t, a)(configURL, "", 200).Stations[0].Groups[0].DefaultGenerationModel != "gpt-5" {
		t.Fatal("交错同步回退了已确认保存")
	}
}

func testConfigPending(t *testing.T) {
	a, _, _ := testNodePair(t)
	call := configClient(t, a)
	// End the transaction before the caller's COMMIT. Its result cannot
	// establish success and the independent witness read must not match.
	err := a.commitConfig(t.Context(), func(_ context.Context, tx *sql.Tx, next *nodeConfig) error {
		next.defaultModel = "gpt-5-mini"
		return tx.Rollback()
	})
	if err != errConfigPending || !call(configURL, "", 200).Status.Pending {
		t.Fatal("提交无法确认时须显示待核实")
	}
	call("/api/model-settings", "", 503)
	call("/api/codex/key/issue", "{}", 503)
	if call(syncURL, "{}", 200).Status.Pending || call("/api/model-settings", "", 200).DefaultModel != initialDefaultGPTModel {
		t.Fatal("同步须恢复已提交配置")
	}

	// Commit inside the fixture so the outer COMMIT cannot acknowledge it.
	// A matching witness confirms immediately. A superseded one requires sync.
	for _, replaced := range []bool{false, true} {
		want := "gpt-5-mini"
		if replaced {
			want = "gpt-5-nano"
		}
		err := a.commitConfig(t.Context(), func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
			next.defaultModel = want
			if _, err := tx.ExecContext(ctx, `INSERT INTO model_settings (id,default_model) VALUES(1,?) ON DUPLICATE KEY UPDATE default_model=VALUES(default_model)`, want); err != nil {
				return err
			}
			if replaced {
				if _, err := tx.ExecContext(ctx, "UPDATE config_commit SET stamp=RANDOM_BYTES(16) WHERE id=1"); err != nil {
					return err
				}
			}
			return tx.Commit()
		})
		if replaced {
			if err != errConfigPending || !call(configURL, "", 200).Status.Pending {
				t.Fatalf("missing pending status: %v", err)
			}
			call("/api/model-settings", "", 503)
			if call(syncURL, "{}", 200).Status.Pending {
				t.Fatal("committed setting still pending after sync")
			}
		} else if err != nil {
			t.Fatalf("matching witness not recognized: %v", err)
		}
		if call("/api/model-settings", "", 200).DefaultModel != want {
			t.Fatal("lost a committed setting")
		}
	}
}

func testConfigRoute(t *testing.T) {
	a, b, db := testNodePair(t)
	const model = "gpt-5.5"
	group := saveCodexFixtureGroup(t, a, "route", model)
	saveCodexRoutePassingWork(t, a, db, group, model)
	call := configClient(t, b)
	call(syncURL, "{}", 200)
	if _, err := db.Exec("UPDATE relay_group_bindings SET remote_key_id='replacement' WHERE group_id=?", group); err != nil {
		t.Fatal(err)
	}
	call("/api/codex/routes", `{"model":"gpt-5.5","group_id":1}`, 409)
	call(syncURL, "{}", 200)
	call("/api/codex/routes", `{"model":"gpt-5.5","group_id":1}`, 200)
}

func TestNodeConfigConcurrentFieldsMySQL(t *testing.T) {
	a, b, _ := testNodePair(t)
	station := sharedStationInput(1)
	station.Groups[0].Model = "gpt-5"
	station.Groups[0].Models = []string{"gpt-5", "gpt-5-mini", "gpt-5-nano"}
	if _, err := a.saveStation(station); err != nil {
		t.Fatal(err)
	}
	left, right := configClient(t, a), configClient(t, b)
	right(syncURL, "{}", 200)
	const model = "/api/group-model"
	const mini = `{"station_id":1,"group_id":1,"model":"gpt-5-mini"}`
	const nano = `{"station_id":1,"group_id":1,"model":"gpt-5-nano"}`
	race := func(path, first string) (int, int) {
		start := make(chan struct{})
		post := func(s *store, url, body string) <-chan int {
			h := newHandler(s, false)
			admin := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
			done := make(chan int, 1)
			go func() {
				<-start
				done <- callWeb(h, newWebJSON(url, body), admin).Code
			}()
			return done
		}
		x, y := post(a, model, first), post(b, path, nano)
		close(start)
		return <-x, <-y
	}
	if x, y := race("/api/detection/default-model", mini); x != 200 || y != 200 {
		t.Fatalf("independent fields: %d/%d", x, y)
	}
	l, r := left(configURL, "", 200).Stations[0].Groups[0], right(configURL, "", 200).Stations[0].Groups[0]
	if l.Model != "gpt-5-mini" || l.DefaultGenerationModel != "" || r.Model != "gpt-5" || r.DefaultGenerationModel != "gpt-5-nano" {
		t.Fatal("independent saves must publish only the local change")
	}
	checkBoth := func(want string) {
		t.Helper()
		for _, node := range []*store{a, b} {
			client := configClient(t, node)
			client(syncURL, "{}", 200)
			g := client(configURL, "", 200).Stations[0].Groups[0]
			if g.Model != want || g.DefaultGenerationModel != "gpt-5-nano" {
				t.Fatal("sync lost a committed field")
			}
		}
	}
	checkBoth("gpt-5-mini")
	x, y := race(model, `{"station_id":1,"group_id":1,"model":"gpt-5"}`)
	want := "gpt-5"
	if x == 409 && y == 200 {
		want = "gpt-5-nano"
	} else if x != 200 || y != 409 {
		t.Fatalf("same field: %d/%d", x, y)
	}
	loser := b
	if x == 409 {
		loser = a
	}
	if configClient(t, loser)(configURL, "", 200).Stations[0].Groups[0].Model != "gpt-5-mini" {
		t.Fatal("conflict must leave local configuration unchanged")
	}
	checkBoth(want)
}
