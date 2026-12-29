package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"relaygauge/internal/relaytransport"
)

func TestEndpointRenameSnapshotMySQL(t *testing.T) {
	owner, peer, _ := testNodePair(t)
	station := recoveryRelay(t, owner, "https://rename.example/v1", "rename", "gpt-5").StationID
	activateTestEndpoints(t, owner)
	peer.endpointCheck = owner.endpointCheck
	configClient(t, peer)(syncURL, "{}", 200)
	call := endpointAdmin(t, peer, station)
	before := call("list", nil, 200).Endpoints[0]
	freeze := func(s *store) egressSnapshot {
		t.Helper()
		snap, err := s.siteEgressNode(t.Context(), nil, station)
		if err != nil || snap.endpointID != before.ID {
			t.Fatal("未冻结当前端点")
		}
		if err := s.recheckEgress(t.Context(), station, snap); err != nil {
			t.Fatal("当前授权的新快照不可用")
		}
		return snap
	}
	ownerRoute, peerRoute := freeze(owner), freeze(peer)
	syncOwner := configClient(t, owner)
	rename := func(e stationEndpoint, name string, want int) {
		t.Helper()
		call("rename", map[string]any{"id": e.ID, "version": e.Version, "name": name}, want)
	}
	rename(before, "新名称", 200)
	ownerAdmin := endpointAdmin(t, owner, station)
	if got := ownerAdmin("list", nil, 200).Endpoints[0].Name; got != before.Name {
		t.Fatal("未同步时管理页采用了其他节点的改名")
	}
	after := call("list", nil, 200).Endpoints[0]
	if after.Name != "新名称" || after.Version == before.Version {
		t.Fatal("改名未更新管理版本")
	}
	rename(before, "过期编辑", 400)
	if err := owner.recheckEgress(t.Context(), station, ownerRoute); err != nil {
		t.Fatal("同步前改名不应阻断已冻结端点的下一次发送")
	}
	if err := peer.recheckEgress(t.Context(), station, peerRoute); err != nil {
		t.Fatal("本节点仅改名不应阻断已冻结端点的下一次发送")
	}
	syncOwner(syncURL, "{}", 200)
	if got := ownerAdmin("list", nil, 200).Endpoints[0].Name; got != after.Name {
		t.Fatal("同步后未采用新的端点显示名")
	}
	if err := owner.recheckEgress(t.Context(), station, ownerRoute); err != nil {
		t.Fatal("同步改名不应阻断已冻结端点的下一次发送")
	}
	rename(after, "再次改名", 200)
	rename(after, "过期编辑", 400)
	current := call("list", nil, 200).Endpoints[0]
	call("revoke", map[string]any{"id": current.ID, "version": current.Version}, 200)
	if err := peer.recheckEgress(t.Context(), station, peerRoute); !errors.Is(err, relaytransport.ErrNoRoute) {
		t.Fatal("本节点撤销后仍可沿用旧授权")
	}
	if err := owner.recheckEgress(t.Context(), station, ownerRoute); err != nil {
		t.Fatal("另一节点同步前不应采用撤销")
	}
	row := call("preview", map[string]any{"addresses": []string{before.BaseURL}}, 200).Preview[0]
	prior := safeRelayTransport
	t.Cleanup(func() { safeRelayTransport = prior })
	safeRelayTransport = relayTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
	})
	call("authorize", map[string]any{"base_url": row.BaseURL, "review": row.Review}, 200)
	if view := call("list", nil, 200); view.Blocked || view.Current != before.ID {
		t.Fatal("重新授权未恢复同一端点")
	}
	freeze(peer)
	if err := peer.recheckEgress(t.Context(), station, peerRoute); !errors.Is(err, relaytransport.ErrNoRoute) {
		t.Fatal("本节点撤销再授权不应恢复旧快照")
	}
	if err := owner.recheckEgress(t.Context(), station, ownerRoute); err != nil {
		t.Fatal("另一节点同步前不应采用新授权")
	}
	syncOwner(syncURL, "{}", 200)
	freeze(owner)
	if err := owner.recheckEgress(t.Context(), station, ownerRoute); !errors.Is(err, relaytransport.ErrNoRoute) {
		t.Fatal("同步后同址新授权不应恢复旧快照")
	}
}

func TestEndpointManagementWakeMySQL(t *testing.T) {
	owner, db := openRelayTestStore(t)
	station := recoveryRelay(t, owner, "https://primary.example/v1", "wake", "gpt-5").StationID
	activateTestEndpoints(t, owner)
	// Automatic detection, pelican and fingerprint queues now share the
	// generation scheduler. Observe its wake without racing its consumer.
	conn, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s := &store{conn: conn, cipher: owner.cipher, nodeID: owner.nodeID, endpointCheck: owner.endpointCheck,
		schedulerWake: make(chan struct{}, 1)}
	s.config.current.Store(owner.config.current.Load())
	call := endpointAdmin(t, s, station)
	s.ctx = owner.ctx
	check := func(action string, want bool) {
		t.Helper()
		select {
		case <-s.schedulerWake:
			if !want {
				t.Errorf("%s 意外唤醒检测调度", action)
			}
		default:
			if want {
				t.Errorf("%s 未立即唤醒检测调度", action)
			}
		}
	}
	prior := safeRelayTransport
	t.Cleanup(func() { safeRelayTransport = prior })
	safeRelayTransport = relayTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
	})
	row := call("preview", map[string]any{"addresses": []string{"https://backup.example/v1"}}, 200).Preview[0]
	call("authorize", map[string]any{"base_url": row.BaseURL, "review": row.Review}, 200)
	check("authorize", true)
	for _, op := range []struct {
		action string
		index  int
	}{{"rename", 1}, {"default", 1}, {"disable", 0}, {"enable", 0}, {"revoke", 0}, {"delete", 0}} {
		e := call("list", nil, 200).Endpoints[op.index]
		args := map[string]any{"id": e.ID, "version": e.Version, "name": "新名称"}
		call(op.action, args, 200)
		check(op.action, op.action != "rename")
		call(op.action, args, 400)
		check("过期操作", false)
	}
}

func TestStationEndpointManagementMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	s.endpointCheck = func(context.Context, string) error { return nil }
	c := saveRelaySyncTestStation(t, s, relayConnection{Name: "示例站", Provider: "sub2api", PanelURL: "https://panel.example", BaseURL: "https://api.example/v1", AccountID: "17", Session: []byte(`{}`)}, "1")
	other := saveRelaySyncTestStation(t, s, relayConnection{Name: "另一站", Provider: "sub2api", PanelURL: "https://other.example", BaseURL: "https://other.example", AccountID: "22", Session: []byte(`{}`)}, "2")
	third := saveRelaySyncTestStation(t, s, relayConnection{Name: "第三站", Provider: "sub2api", PanelURL: "https://third.example", BaseURL: "https://third.example", AccountID: "23", Session: []byte(`{}`)}, "3")
	if _, err := s.saveStationGenerationURL(other.StationID, "https://a.example/generate"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.saveStationGenerationURL(third.StationID, "https://a.example/discard"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.endpointMigration(t.Context(), endpointMigrationInput{Action: "prepare"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.endpointMigration(t.Context(), endpointMigrationInput{Action: "activate", OldStopped: true, OldFenced: true, WritesBlocked: true, Drained: true}); err != nil {
		t.Fatal(err)
	}
	call := endpointAdmin(t, s, c.StationID)
	view := call("list", nil, 200)
	if len(view.Endpoints) != 1 || !view.Endpoints[0].Authorized || view.Current != view.Endpoints[0].ID || view.Blocked || view.Backups != 0 {
		t.Fatal("未显示原始授权")
	}
	prior := safeRelayTransport
	t.Cleanup(func() { safeRelayTransport = prior })
	safeRelayTransport = relayTestTransport(func(*http.Request) (*http.Response, error) { t.Fatal("未授权却收到请求"); return nil, nil })
	addresses := []string{"https://A.example/", "https://a.example/v1/", "https://a.example/p", "https://a.example/p/v1", "https://panel.example", "https://other.example/v1", "http://a.example", "https://127.0.0.1", "https://admin@a.example", "https://a.example?#", "https://a.example/#part"}
	rows := call("preview", map[string]any{"addresses": addresses}, 200).Preview
	if len(rows) != 10 || rows[0].Duplicates != 1 || rows[0].BaseURL != "https://a.example/v1" || !rows[0].Cross || rows[1].BaseURL != "https://a.example/p" || rows[2].BaseURL != "https://a.example/p/v1" || rows[3].Cross {
		t.Fatal("预览地址判等或跨域错误")
	}
	for i, row := range rows {
		if (i < 4) != (row.Review != "" && row.Problem == "") {
			t.Fatalf("第 %d 项未按公开地址和站点冲突筛选", i)
		}
	}
	call("authorize", map[string]any{"base_url": rows[0].BaseURL, "review": rows[1].Review}, 400)
	var sent []string
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || r.URL.Host != "a.example" || r.Header.Get("Authorization") != "Bearer fixture-original" || r.Header.Get("Cookie") != "" || r.Body != nil {
			t.Fatal("不是仅使用本站分组凭据的目录请求")
		}
		sent = append(sent, r.URL.Path)
		resp := &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}
		if len(sent) == 1 {
			resp.StatusCode = 302
			resp.Header = http.Header{"Location": {"https://redirect.example"}}
		}
		return resp, nil
	})
	for _, r := range rows[:2] {
		call("authorize", map[string]any{"base_url": r.BaseURL, "review": r.Review}, 200)
	}
	items := call("list", nil, 200).Endpoints
	if len(items) != 3 || !items[1].Authorized || items[1].Verified || items[1].Enabled || !strings.HasPrefix(items[1].Status, "failed_") || !items[2].Enabled || !items[2].Verified {
		t.Fatal("验证失败与成功项未隔离")
	}
	change := func(action string, e stationEndpoint, want int) {
		t.Helper()
		call(action, map[string]any{"id": e.ID, "version": e.Version}, want)
	}
	change("retry", items[1], 200)
	items = call("list", nil, 200).Endpoints
	if !items[1].Enabled || !items[1].Verified {
		t.Fatal("重试未生效")
	}
	change("revoke", items[1], 200)
	change("retry", call("list", nil, 200).Endpoints[1], 400)
	call("authorize", map[string]any{"base_url": rows[0].BaseURL, "review": rows[0].Review}, 400)
	if !slices.Equal(sent, []string{"/v1/models", "/p/models", "/v1/models"}) {
		t.Fatal("验证跟随重定向、发送给错误地址或撤销后仍发送")
	}
	e := view.Endpoints[0]
	change("disable", e, 400)
	change("delete", e, 400)
	call("rename", map[string]any{"id": items[2].ID, "version": items[2].Version, "name": "备用入口"}, 200)
	alt := call("list", nil, 200).Endpoints[2]
	if alt.Name != "备用入口" || alt.ID != items[2].ID || !alt.Verified {
		t.Fatal("改名丢失端点身份或验证状态")
	}
	change("default", alt, 200)
	items = call("list", nil, 200).Endpoints
	if items[0].Default || !items[2].Default {
		t.Fatal("默认端点未切换")
	}
	change("disable", items[0], 200)
	same := call("preview", map[string]any{"addresses": []string{"https://api.example"}}, 200).Preview[0]
	call("authorize", map[string]any{"base_url": same.BaseURL, "review": same.Review}, 200)
	e = call("list", nil, 200).Endpoints[0]
	if e.Enabled || !e.Verified || !slices.Contains(e.Sources, "api") || !slices.Contains(e.Sources, "manual") {
		t.Fatal("合并来源不应恢复停用端点")
	}
	change("enable", e, 200)
	e = call("list", nil, 200).Endpoints[0]
	if !e.Enabled {
		t.Fatal("启用未生效")
	}
	change("delete", items[2], 400)
	change("delete", alt, 400)
	change("delete", call("list", nil, 200).Endpoints[1], 200)
	call("authorize", map[string]any{"base_url": rows[0].BaseURL, "review": rows[0].Review}, 400)
	if len(sent) != 3 || len(call("list", nil, 200).Endpoints) != 2 {
		t.Fatal("删除后复活旧授权")
	}
	alt = call("list", nil, 200).Endpoints[1]
	replace := func() {
		t.Helper()
		row := call("preview", map[string]any{"id": alt.ID, "version": alt.Version, "addresses": []string{"https://a.example/new"}}, 200).Preview[0]
		call("authorize", map[string]any{"id": alt.ID, "version": alt.Version, "base_url": row.BaseURL, "review": row.Review}, 200)
	}
	valid := safeRelayTransport
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/new/models" {
			t.Fatal("换址验证误发往旧目标")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[]}`))}, nil
	})
	replace()
	items = call("list", nil, 200).Endpoints
	if len(items) != 2 || items[1].Version != alt.Version || !items[1].Default || !items[1].Verified {
		t.Fatal("换址验证失败不能改写原配置")
	}
	safeRelayTransport = valid
	replace()
	items = call("list", nil, 200).Endpoints
	if len(items) != 2 || items[1].BaseURL != "https://a.example/new" || items[1].ID == alt.ID || items[1].Name != alt.Name || !items[1].Default || !items[1].Verified {
		t.Fatal("换址成功未替换端点身份或丢失默认与命名")
	}
	change("disable", e, 200)
	change("revoke", call("list", nil, 200).Endpoints[0], 200)
	if call("list", nil, 200).Endpoints[0].Authorized {
		t.Fatal("撤销未生效")
	}
	fresh := call("preview", map[string]any{"addresses": []string{e.BaseURL}}, 200).Preview[0]
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.example" {
			t.Fatal("授权地址不匹配")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
	})
	call("authorize", map[string]any{"base_url": fresh.BaseURL, "review": fresh.Review}, 200)
	restored := call("list", nil, 200).Endpoints[0]
	if restored.Enabled || !restored.Verified || !restored.Authorized {
		t.Fatal("重新授权恢复了停用端点")
	}
	safeRelayTransport = valid
	t.Run("旧独立生成地址须单独确认验证或放弃", func(t *testing.T) {
		manage := endpointAdmin(t, s, other.StationID)
		old := manage("list", nil, 200).Endpoints[1]
		if !old.LegacyGeneration || old.Authorized || old.Enabled {
			t.Fatal("旧目标不应自动扩大用途")
		}
		manage("enable", map[string]any{"id": old.ID, "version": old.Version}, 400)
		row := manage("preview", map[string]any{"id": old.ID, "version": old.Version, "addresses": []string{old.BaseURL}}, 200).Preview[0]
		assertLegacy := func() {
			t.Helper()
			if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
				route, err := s.siteEgressNode(ctx, tx, other.StationID)
				if err != nil {
					return err
				}
				h, _, err := s.detectionEndpoint(ctx, tx, other.StationID, route, old.BaseURL, true)
				if err == nil && h.EndpointID != old.ID {
					t.Error("验证未成功，旧目标却已被切走")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		safeRelayTransport = relayTestTransport(func(*http.Request) (*http.Response, error) {
			assertLegacy()
			return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(""))}, nil
		})
		manage("authorize", map[string]any{"id": old.ID, "version": old.Version, "base_url": row.BaseURL, "review": row.Review}, 200)
		assertLegacy()
		safeRelayTransport = valid
		failed := manage("list", nil, 200).Endpoints[1]
		manage("retry", map[string]any{"id": failed.ID, "version": failed.Version}, 200)
		added := manage("list", nil, 200).Endpoints[1]
		if added.LegacyGeneration || !added.Enabled || !added.Verified || !slices.Contains(added.Sources, "manual") || !slices.Contains(added.Sources, "generation") || sent[len(sent)-1] != "/generate/models" {
			t.Fatal("未保留旧目标来源和独立手动授权")
		}
		discard := endpointAdmin(t, s, third.StationID)
		old = discard("list", nil, 200).Endpoints[1]
		discard("delete", map[string]any{"id": old.ID, "version": old.Version}, 200)
		if len(discard("list", nil, 200).Endpoints) != 1 || sent[len(sent)-1] != "/generate/models" {
			t.Fatal("未放弃旧目标或向其发送了凭据")
		}
	})
	candidate := call("preview", map[string]any{"addresses": []string{"https://a.example/late"}}, 200).Preview[0]
	safeRelayTransport = relayTestTransport(func(r *http.Request) (*http.Response, error) {
		pending := call("list", nil, 200).Endpoints[2]
		if pending.BaseURL != candidate.BaseURL || pending.Verified {
			t.Fatal("验证未完成却已可用")
		}
		change("revoke", pending, 200)
		if r.Context().Err() != context.Canceled {
			t.Fatal("撤销未打断在途验证")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
	})
	call("authorize", map[string]any{"base_url": candidate.BaseURL, "review": candidate.Review}, 400)
	late := call("list", nil, 200).Endpoints[2]
	if late.Authorized || late.Verified || late.Enabled {
		t.Fatal("迟到的成功目录恢复了已撤销目标")
	}
	change("revoke", items[1], 200)
	if latest := call("list", nil, 200); !latest.Blocked || latest.Current != items[1].ID {
		t.Fatal("当前默认失效时未显示阻断状态")
	}
}

type endpointPreviewReply struct {
	BaseURL    string `json:"base_url"`
	Review     string `json:"review"`
	Duplicates int    `json:"duplicates"`
	Cross      bool   `json:"cross_origin"`
	Problem    string `json:"problem"`
}

type endpointReply struct {
	Preview   []endpointPreviewReply `json:"preview"`
	Endpoints []stationEndpoint      `json:"endpoints"`
	Blocked   bool                   `json:"blocked"`
	Current   int64                  `json:"current"`
	Backups   int                    `json:"backups"`
}

func endpointAdmin(t *testing.T, s *store, station int64) func(string, map[string]any, int) endpointReply {
	h := newTestHandler(t, s, "fixture-access-password", false)
	cookie := webLoginCookie(t, callWeb(h, newWebJSON("/api/login", `{"password":"fixture-access-password"}`), nil))
	return func(action string, args map[string]any, want int) endpointReply {
		t.Helper()
		if args == nil {
			args = map[string]any{}
		}
		args["station_id"] = station
		args["action"] = action
		body, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		w := callWeb(h, newWebJSON("/api/station-endpoints", string(body)), cookie)
		if w.Code != want {
			t.Fatalf("%s: HTTP %d, want %d", action, w.Code, want)
		}
		if strings.Contains(w.Body.String(), "fixture-") {
			t.Fatal("管理接口泄露凭据")
		}
		var reply endpointReply
		if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil {
			t.Fatal(err)
		}
		return reply
	}
}
