package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"relaygauge/internal/dbtraffic"
)

func recoveryBrowserStation(t *testing.T, db *store) relayConnection {
	t.Helper()
	const origin = "https://resume.example.com"
	return saveRelaySyncTestStation(t, db, relayConnection{
		Name: "续作站", Provider: browserSub2APIProvider, PanelURL: origin, BaseURL: origin + "/v1",
		AccountID: browserAccountID("sub2api", "51"), Session: []byte("{}"),
	}, "7")
}

func TestRelaySyncResumeRevisionMySQL(t *testing.T) {
	for _, mode := range []string{"station", "batch", "expired"} {
		t.Run(mode, func(t *testing.T) {
			db, peer, _ := testNodePair(t)
			c := recoveryBrowserStation(t, db)
			p := browserProgress{Run: "interrupted", Plan: []string{"7", "8"}, Done: map[string]browserCheckpoint{"7": {Checked: 1}}}
			if err := db.saveBrowserProgress(t.Context(), c.ID, p, 0); err != nil {
				t.Fatal(err)
			}
			s := newRelayService(db)
			start, err := s.startRelaySync(relaySyncStart{Owner: "old"})
			if err != nil {
				t.Fatal(err)
			}
			id := start["job_id"].(string)
			stopRelaySyncBrowserTimers(s.syncJob)
			if mode == "expired" {
				s.syncJob.mu.Lock()
				s.syncJob.expireBrowserWork(time.Now().Add(time.Minute))
				s.syncJob.mu.Unlock()
			} else {
				s = newRelayService(db)
			}
			waitRelaySyncStatus(t, s, id, "paused")
			if err := peer.syncConfig(t.Context()); err != nil {
				t.Fatal(err)
			}
			renewed, err := peer.saveRelayConnection(c)
			if err != nil || renewed.Revision <= c.Revision {
				t.Fatal("未更新连接修订", err)
			}
			input := relaySyncStart{Owner: "new"}
			if mode == "station" {
				input.JobID, input.StationID, input.ResumeStation = id, c.StationID, true
			}
			if _, err := s.startRelaySync(input); err == nil {
				t.Fatal("本节点未同步新修订就允许续作")
			}
			waitRelaySyncStatus(t, s, id, "paused")
			if err := db.syncConfig(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.startRelaySync(input); err != nil {
				t.Fatal(err)
			}
			defer stopRelaySyncBrowserTimers(s.syncJob)
			claim := relaySyncBrowserClaim{JobID: id, Owner: "new"}
			got, err := s.claimBrowserSync(claim)
			if err != nil || got["task"] == nil || got["task"].(relaySyncBrowserTask).ConnectionID != c.ID {
				t.Fatal("同步配置后未能领取原站点", err)
			}
			defer s.releaseBrowserStation(batchBrowserStationKey(id, "new", c.ID), "")
			state := waitRelaySyncStatus(t, s, id, "running")
			flag := state["browser_stations"].(map[int64]map[string]any)[c.StationID]
			if flag["processed_groups"] != 1 || state["processed"] != 0 {
				t.Fatal("丢失分组断点或提前完成站点")
			}
			c.Revision = renewed.Revision
			if _, err := peer.saveRelayConnection(c); err != nil {
				t.Fatal(err)
			}
			if err := db.syncConfig(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got, err := s.claimBrowserSync(claim); err == nil || got["task"] != nil {
				t.Fatal("旧修订仍可续租")
			}
			if err := s.validateBrowserSyncTask(id, "new", c.ID); err == nil {
				t.Fatal("旧页面仍可继续官网操作")
			}
		})
	}
}

func queuedPersonalStation(t *testing.T, s *relayService) relayConnection {
	t.Helper()
	recoveryBrowserStation(t, s.db)
	s.syncLimit = 1
	if _, err := s.startRelaySync(relaySyncStart{Owner: "busy"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopRelaySyncBrowserTimers(s.syncJob) })
	const origin = "https://queue.example.com"
	c := saveRelaySyncTestStation(t, s.db, relayConnection{
		Name: "排队站", Provider: browserNewAPIProvider, PanelURL: origin, BaseURL: origin + "/v1",
		AccountID: browserAccountID("newapi", "42"), Session: []byte("{}"),
	}, "test")
	mockPersonal(t, s, func(r *http.Request) (int, string) {
		switch r.URL.Path {
		case "/api/user/self":
			return 200, `{"success":true,"data":{"id":42}}`
		case "/api/user/self/groups":
			return 200, `{"success":true,"data":{"test":{"ratio":1}}}`
		case "/api/token/":
			return 200, `{"success":true,"data":{"page":1,"page_size":100,"total":0,"items":[]}}`
		}
		return 0, ""
	})
	if _, err := s.accessAction(t.Context(), "save", accessRequest{ConnectionID: c.ID, Token: "nap_fixture"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRelaySyncForceQueuedProgressMySQL(t *testing.T) {
	db, _, sqlDB := testNodePair(t)
	s := newRelayService(db)
	c := queuedPersonalStation(t, s)
	until := time.Now().Add(time.Minute).UnixMilli()
	p := browserProgress{Run: "old", Plan: []string{"test", "next"}, Done: map[string]browserCheckpoint{"test": {Checked: 1}}}
	if err := db.saveBrowserProgress(t.Context(), c.ID, p, until); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		saved, err := db.loadBrowserProgress(t.Context(), c.ID)
		if err != nil || want && saved.Run != "old" || !want && saved.Run != "" {
			t.Fatal("持久断点与排队结果不符", err)
		}
		state, err := s.relaySyncStatus("")
		if err != nil {
			t.Fatal(err)
		}
		flag := state["browser_stations"].(map[int64]map[string]any)[c.StationID]
		if state["total"] != 2 || state["processed"] != 0 || flag["pending"] != want ||
			want && (flag["retry_until"] != until || flag["processed_groups"] != 1) ||
			!want && (flag["retry_until"] != nil || flag["processed_groups"] != nil) {
			t.Errorf("排队期间站点进度不一致，期望保留旧进度=%t，实际 pending=%v", want, flag["pending"])
		}
	}
	in := accessRequest{ConnectionID: c.ID, Force: true}
	ddl := historyListWriter(t, rankingTestAdmin(t, sqlDB))
	ddl("CREATE TRIGGER reject_queue BEFORE UPDATE ON relay_node_sync_batch FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'")
	if _, err := s.accessAction(t.Context(), "sync", in); err == nil {
		t.Fatal("未拒绝断点写入")
	}
	check(true)
	ddl("DROP TRIGGER reject_queue")
	if _, err := s.accessAction(t.Context(), "sync", in); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func claimRecoveryBrowser(t *testing.T, s *relayService, c relayConnection) relaySyncBrowserFinish {
	t.Helper()
	start, err := s.startRelaySync(relaySyncStart{Owner: "page"})
	if err != nil {
		t.Fatal(err)
	}
	id := start["job_id"].(string)
	t.Cleanup(func() { stopRelaySyncBrowserTimers(s.syncJob) })
	task, err := s.claimBrowserSync(relaySyncBrowserClaim{JobID: id, Owner: "page"})
	if err != nil || task["task"] == nil {
		t.Fatal("未能领取站点", err)
	}
	t.Cleanup(func() { s.releaseBrowserStation(batchBrowserStationKey(id, "page", c.ID), "") })
	return relaySyncBrowserFinish{JobID: id, Owner: "page", ConnectionID: c.ID, Results: []relaySyncResult{{Status: "updated", GroupName: "已导入组"}}}
}

func checkRecoveryBrowser(t *testing.T, s *relayService, id string, stationID int64, status string, processed int) {
	t.Helper()
	state, err := s.relaySyncStatus(id)
	if err != nil {
		t.Fatal(err)
	}
	history := state["station_statuses"].(map[int64]relayStationSyncStatus)[stationID]
	if state["processed"] != processed || state["status"] != status || len(state["results"].([]relaySyncResult)) != processed ||
		len(history.Results) != processed || processed == 1 && history.LastSuccessAt == nil {
		t.Errorf("批次和历史不一致: status=%v processed=%v history=%d", state["status"], state["processed"], len(history.Results))
	}
}

func TestRelaySyncBrowserFinishRollbackMySQL(t *testing.T) {
	db, _, sqlDB := testNodePair(t)
	c := recoveryBrowserStation(t, db)
	s := newRelayService(db)
	input := claimRecoveryBrowser(t, s, c)
	ddl := historyListWriter(t, rankingTestAdmin(t, sqlDB))
	ddl("CREATE TRIGGER reject_finish BEFORE INSERT ON relay_station_sync_status FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'")
	if _, err := s.finishBrowserSync(input); err == nil {
		t.Error("回滚却确认完成")
	}
	checkRecoveryBrowser(t, s, input.JobID, c.StationID, "running", 0)
	checkRecoveryBrowser(t, newRelayService(db), input.JobID, c.StationID, "paused", 0)
	ddl("DROP TRIGGER reject_finish")
	for range 2 {
		if _, err := s.finishBrowserSync(input); err != nil {
			t.Fatal(err)
		}
		checkRecoveryBrowser(t, s, input.JobID, c.StationID, "completed", 1)
	}
	checkRecoveryBrowser(t, newRelayService(db), input.JobID, c.StationID, "completed", 1)
}

// Inject a fault at a real transaction boundary. Count checkpoint verification,
// not status reads.
type batchFaultConnector struct {
	driver.Connector
	lose, failRead, rollback atomic.Bool
	writes, reads            atomic.Int32
}
type batchFaultConn struct {
	dbtraffic.MySQLConn
	f            *batchFaultConnector
	batch        bool
	beforeCommit func()
}

func (f *batchFaultConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := f.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &batchFaultConn{MySQLConn: c.(dbtraffic.MySQLConn), f: f}, nil
}
func (c *batchFaultConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(q, "INSERT INTO relay_node_sync_batch") {
		c.batch = true
		c.f.writes.Add(1)
	}
	return c.MySQLConn.ExecContext(ctx, q, args)
}
func (c *batchFaultConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(q, "FROM relay_node_sync_batch") {
		c.f.reads.Add(1)
		if c.f.failRead.Swap(false) {
			return nil, context.DeadlineExceeded
		}
	}
	return c.MySQLConn.QueryContext(ctx, q, args)
}
func (c *batchFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.MySQLConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.batch = false
	return &batchFaultTx{tx, c}, nil
}

type batchFaultTx struct {
	driver.Tx
	c *batchFaultConn
}

func (tx *batchFaultTx) Commit() error {
	if f := tx.c.beforeCommit; f != nil {
		tx.c.beforeCommit = nil
		f()
	}
	if tx.c.batch && tx.c.f.rollback.Swap(false) {
		if err := tx.Tx.Rollback(); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.c.batch && tx.c.f.lose.Swap(false) {
		return context.DeadlineExceeded
	}
	return nil
}

func faultBatchStore(t *testing.T) (*store, *batchFaultConnector, func() *store) {
	t.Helper()
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	settings := preflightTestTarget(t, db)
	target := enrollTestDatabase(t, db, key)
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr = "unix", settings.Socket
	cfg.DBName, cfg.User, cfg.Passwd = settings.Database, settings.User, settings.Password
	cfg.InterpolateParams, cfg.ParseTime = true, true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := &batchFaultConnector{Connector: connector}
	pool := sql.OpenDB(f)
	t.Cleanup(func() { pool.Close() })
	writer, err := startTestStoreOnNode(t, pool, target, key, "writer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(writer.close)
	return writer, f, func() *store {
		t.Helper()
		writer.close()
		restarted, err := startTestStoreOnNode(t, db, target, key, "writer")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(restarted.close)
		return restarted
	}
}

// Station locks are node-local. The ordinary work session owns the group
// transaction, including its binding, credential and latest quote.
func TestSharedRelayStationWriteDisconnectMySQL(t *testing.T) {
	writer, _, _ := faultBatchStore(t)
	site := saveRelaySyncTestStation(t, writer, relayConnection{
		Name: "并发站", Provider: "sub2api", AccountID: "42", PanelURL: "https://write.example.com",
		BaseURL: "https://write.example.com/v1", Session: []byte("{}"),
	}, "7")
	peer, err := startTestStoreOnNode(t, writer.db, readTestTarget(t, writer.db), bytes.Repeat([]byte{73}, 32), "peer")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(peer.close)
	ctx := t.Context()
	stale := relayGroupInput{ConnectionID: site.ID, Revision: site.Revision, StableID: true, RemoteID: "7",
		Name: "旧结果", Model: "gpt-5", RemoteKeyID: "old", APIKey: "fixture-old", Multiplier: 9}
	assertGroup := func(name, keyID, secret string, multiplier float64) {
		t.Helper()
		groups, err := peer.relayLocalGroups(site.StationID)
		if err != nil || len(groups) != 1 || groups[0].Name != name || groups[0].Multiplier != multiplier {
			t.Fatal("分组名称或倍率被覆盖", err)
		}
		if got, err := peer.lookupRelayKeySecret(site.ID, "7", keyID); err != nil || got != secret {
			t.Fatal("分组绑定或凭据被覆盖", err)
		}
		var quote float64
		if err := peer.db.QueryRowContext(ctx, "SELECT multiplier FROM relay_group_quotes WHERE group_id=?", groups[0].ID).Scan(&quote); err != nil || quote != multiplier {
			t.Fatal("分组报价被覆盖", err)
		}
	}
	op := relayNamedOperationPrefix + strings.Repeat("b", 24)
	if _, created, err := writer.beginRelayKeyOperation(ctx, site.ID, site.Revision, "7", op); err != nil || !created {
		t.Fatal("未保留创建操作", err)
	}

	// Cut the actual work session after saveRelayGroup has written all rows,
	// immediately before the driver sends COMMIT.
	id := workSessionID(t, writer)
	var killed bool
	err = writer.withConnection(func(_ context.Context, conn *sql.Conn) error {
		return conn.Raw(func(raw any) error {
			raw.(*batchFaultConn).beforeCommit = func() {
				if _, err := peer.db.ExecContext(ctx, fmt.Sprintf("KILL CONNECTION %d", id)); err != nil {
					t.Error("未能中断写入连接", err)
					return
				}
				killed = true
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.saveRelayGroup(ctx, stale); !killed || !errors.Is(err, errConfigPending) {
		t.Fatal("未在分组提交前断线或错误确认成功", err)
	}
	assertGroup("已导入组", "original", "fixture-original", 1)
	fresh := stale
	fresh.Name, fresh.RemoteKeyID, fresh.APIKey, fresh.Multiplier = "新结果", "new", "fixture-new", 2
	if _, err := peer.saveRelayGroup(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.saveRelayGroup(ctx, stale); !errors.Is(err, errStoreUnavailable) {
		t.Error("原节点断线后仍可写入旧分组", err)
	}
	if err := writer.clearRelayKeyOperation(ctx, site.ID, op); !errors.Is(err, errStoreUnavailable) {
		t.Error("断线后仍可撤销未决操作", err)
	}
	if err := writer.completeRelayKeyOperation(ctx, site.ID, op, stale.RemoteKeyID, stale.APIKey); !errors.Is(err, errStoreUnavailable) {
		t.Error("断线后仍可确认未决操作", err)
	}
	if pending, err := peer.loadRelayKeyOperation(site.ID, "7"); err != nil || pending.ID != op || !pending.awaitingDiscovery() {
		t.Error("未决操作丢失或被改写", err)
	}
	assertGroup("新结果", "new", "fixture-new", 2)
}

func TestRelaySyncBrowserFinishUncertainMySQL(t *testing.T) {
	db, f, restart := faultBatchStore(t)
	c := recoveryBrowserStation(t, db)
	s := newRelayService(db)
	input := claimRecoveryBrowser(t, s, c)
	f.reads.Store(0)
	f.writes.Store(0)
	f.lose.Store(true)
	for range 2 {
		if _, err := s.finishBrowserSync(input); err != nil {
			t.Error("已提交但未能确认", err)
		}
		checkRecoveryBrowser(t, s, input.JobID, c.StationID, "completed", 1)
	}
	if f.lose.Load() || f.reads.Load() != 1 || f.writes.Load() != 1 {
		t.Errorf("回执丢失后应只核对一次: reads=%d writes=%d", f.reads.Load(), f.writes.Load())
	}
	checkRecoveryBrowser(t, newRelayService(restart()), input.JobID, c.StationID, "completed", 1)
}

func TestRelaySyncBrowserFinishUnverifiedMySQL(t *testing.T) {
	db, f, restart := faultBatchStore(t)
	c := recoveryBrowserStation(t, db)
	s := newRelayService(db)
	input := claimRecoveryBrowser(t, s, c)
	f.writes.Store(0)
	f.lose.Store(true)
	f.failRead.Store(true)
	if _, err := s.finishBrowserSync(input); err == nil {
		t.Fatal("核对失败却确认完成")
	}
	if _, err := s.finishBrowserSync(input); err == nil || f.writes.Load() != 1 {
		t.Error("不能覆盖待核实的提交")
	}
	if _, err := s.startRelaySync(relaySyncStart{}); err == nil {
		t.Error("断点未核实却可发起更新")
	}
	checkRecoveryBrowser(t, newRelayService(restart()), input.JobID, c.StationID, "completed", 1)
}

func TestRelaySyncForceUncertainMySQL(t *testing.T) {
	db, f, restart := faultBatchStore(t)
	s := newRelayService(db)
	c := queuedPersonalStation(t, s)
	p := browserProgress{Run: "pending", Plan: []string{"test", "new"}, Done: map[string]browserCheckpoint{"test": {Checked: 1}}}
	if err := db.saveBrowserProgress(t.Context(), c.ID, p, 0); err != nil {
		t.Fatal(err)
	}
	f.writes.Store(0)
	f.reads.Store(0)
	for _, rollback := range []bool{true, false} {
		f.rollback.Store(rollback)
		f.lose.Store(!rollback)
		_, err := s.accessAction(t.Context(), "sync", accessRequest{ConnectionID: c.ID, Force: true})
		if (err != nil) != rollback {
			t.Fatal("强制同步未能区分同一批次的不同提交", err)
		}
		state, err := s.relaySyncStatus("")
		if err != nil {
			t.Fatal(err)
		}
		flag := state["browser_stations"].(map[int64]map[string]any)[c.StationID]
		if flag["pending"] != rollback || state["total"] != 2 || state["processed"] != 0 {
			t.Fatal("强制同步回执不明后队列或进度不符")
		}
	}
	if f.writes.Load() != 2 || f.reads.Load() != 2 {
		t.Fatal("两次强制同步应各写入和核对一次")
	}
	state, err := newRelayService(restart()).relaySyncStatus("")
	if err != nil || state["status"] != "paused" || state["total"] != 2 || state["browser_stations"].(map[int64]map[string]any)[c.StationID]["pending"] != false {
		t.Fatal("重启后未保留排队和重置结果", err)
	}
}

func TestRelaySyncPublishedRevisionBeforeSendMySQL(t *testing.T) {
	for _, mode := range []string{"personal", "managed"} {
		t.Run(mode, func(t *testing.T) {
			db, peer, _ := testNodePair(t)
			s := newRelayService(db)
			var c relayConnection
			if mode == "personal" {
				c = queuedPersonalStation(t, s)
			} else {
				c = saveRelaySyncTestStation(t, db, relayConnection{Name: "管理站点", Provider: "sub2api", AccountID: "42", PanelURL: "https://panel.example.com", BaseURL: "https://panel.example.com/v1", Session: []byte(`{"AccessToken":"fixture-panel-session"}`)}, "11")
			}
			if err := peer.syncConfig(t.Context()); err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			mockPersonal(t, s, func(r *http.Request) (int, string) {
				if requests.Add(1) != 1 {
					return 403, ""
				}
				var err error
				if mode == "personal" {
					_, err = newRelayService(peer).accessAction(t.Context(), "remove", accessRequest{ConnectionID: c.ID})
				} else {
					_, err = peer.saveRelayConnection(c)
				}
				if err != nil {
					t.Error(err)
				}
				if err = db.syncConfig(t.Context()); err != nil {
					t.Error(err)
				}
				if mode == "personal" {
					return 200, `{"success":true,"data":{"id":42}}`
				}
				return 200, `{"code":0,"data":[{"id":11,"name":"已导入组","platform":"openai"}]}`
			})
			start, err := s.startRelaySync(relaySyncStart{Owner: "busy"})
			if err != nil {
				t.Fatal(err)
			}
			id := start["job_id"].(string)
			if mode == "personal" {
				task, err := s.claimBrowserSync(relaySyncBrowserClaim{JobID: id, Owner: "busy"})
				if err != nil || task["task"] == nil {
					t.Fatal(err)
				}
				_, err = s.finishBrowserSync(relaySyncBrowserFinish{JobID: id, Owner: "busy", ConnectionID: task["task"].(relaySyncBrowserTask).ConnectionID, Results: []relaySyncResult{{Status: "updated"}}})
				if err != nil {
					t.Fatal(err)
				}
			}
			state := waitRelaySyncStatus(t, s, id, "completed")
			results := state["results"].([]relaySyncResult)
			if requests.Load() != 1 || len(results) == 0 || results[len(results)-1].Status != "failed" {
				t.Fatalf("修订变更后应中止后续请求，实际发送 %d 次", requests.Load())
			}
		})
	}
}

func TestRelaySyncWorkerRollbackWithBrowserMySQL(t *testing.T) {
	db, _, sqlDB := testNodePair(t)
	browser := recoveryBrowserStation(t, db)
	managed := saveRelaySyncTestStation(t, db, relayConnection{Name: "管理站点", Provider: "sub2api", AccountID: "42", PanelURL: "https://panel.example.com", BaseURL: "https://panel.example.com/v1", Session: []byte(`{"AccessToken":"fixture-panel-session"}`)}, "11")
	ddl := historyListWriter(t, rankingTestAdmin(t, sqlDB))
	ddl("CREATE TRIGGER reject_worker BEFORE INSERT ON relay_station_sync_status FOR EACH ROW SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT='fixture'")
	s := newRelayService(db)
	s.syncLimit = 2
	mockPersonal(t, s, func(*http.Request) (int, string) { return 403, "" })
	state, err := s.startRelaySync(relaySyncStart{Owner: "page"})
	if err != nil {
		t.Fatal(err)
	}
	defer stopRelaySyncBrowserTimers(s.syncJob)
	id := state["job_id"].(string)
	for deadline := time.Now().Add(5 * time.Second); len(state["active_stations"].([]relaySyncStation)) > 1; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("管理站未结束")
		}
		state, err = s.relaySyncStatus(id)
		if err != nil {
			t.Fatal(err)
		}
	}
	ddl("DROP TRIGGER reject_worker")
	if state["status"] != "running" || state["processed"] != 0 {
		t.Fatal("管理站写入失败影响了仍在运行的浏览器站")
	}
	input := claimRecoveryBrowser(t, s, browser)
	if _, err := s.finishBrowserSync(input); err != nil {
		t.Fatal(err)
	}
	state, err = s.relaySyncStatus(id)
	if err != nil {
		t.Fatal(err)
	}
	paused := state["paused_stations"].([]int64)
	if state["status"] != "paused" || state["processed"] != 1 || len(paused) != 1 || paused[0] != managed.StationID {
		t.Fatal("管理站回滚后应保留浏览器站的完成结果，仅暂停管理站")
	}
	checkRecoveryBrowser(t, newRelayService(db), id, browser.StationID, "paused", 1)
}
