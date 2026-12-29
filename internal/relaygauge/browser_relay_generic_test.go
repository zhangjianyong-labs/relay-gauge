package relaygauge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

type sub2APIWorkflowCalls struct {
	lookups, generations, forwards atomic.Int32
}

func mockSub2APIWorkflow(t *testing.T, origin, model string) *sub2APIWorkflowCalls {
	t.Helper()
	var calls sub2APIWorkflowCalls
	mockRecoveryGeneration(t, func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.String() {
		case origin + "/api/status", origin + "/api/v1/settings/public":
			if request.Method != http.MethodGet || request.Header.Get("Authorization") != "" {
				t.Error("unexpected credentials or method during public discovery")
			}
			if request.URL.Path == "/api/status" {
				writer.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprint(writer, `{"code":0,"data":{"version":"2.5.19","backend_mode_enabled":false,"site_name":"梦幻 AI"}}`)
		case origin + "/v1/models", origin + "/v1/responses":
			if request.Header.Get("Authorization") != "Bearer fixture-group-key" {
				t.Error("expected dedicated group Key")
			}
			if request.URL.Path == "/v1/models" && request.Method == http.MethodGet {
				calls.lookups.Add(1)
				fmt.Fprintf(writer, `{"data":[{"id":%q}]}`, model)
				return
			}
			var body generationResponsesRequest
			if request.URL.Path != "/v1/responses" || request.Method != http.MethodPost || json.NewDecoder(request.Body).Decode(&body) != nil || body.Model != model {
				t.Error("unexpected Responses request")
				writer.WriteHeader(http.StatusBadRequest)
				return
			}
			if body.Stream {
				if !body.valid() {
					t.Error("invalid pelican generation request")
				}
				if calls.generations.Add(1) == 1 {
					writer.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				writeGenerationStream(writer, stubPreview)
				return
			}
			calls.forwards.Add(1)
			writer.Header().Set("Content-Type", "application/json")
			writer.Header().Set("X-Client-Request-ID", "fixture-sub2api")
			writer.Header().Set("X-Request-ID", "other-diagnostic")
			fmt.Fprint(writer, `{"status":"completed","output":[],"usage":{"input_tokens":7,"output_tokens":2,"total_tokens":9}}`)
		default:
			t.Error("unexpected upstream request")
			writer.WriteHeader(http.StatusNotFound)
		}
	})
	return &calls
}

func browserRelayTestCaller(t *testing.T, service *relayService, input *browserRelayRequest) func(string) browserRelayResponse {
	t.Helper()
	return func(action string) browserRelayResponse {
		t.Helper()
		result, err := service.browserRelay(t.Context(), action, *input)
		if err != nil {
			t.Fatal(err)
		}
		return result.(browserRelayResponse)
	}
}

func TestSub2APIBrowserWorkflowMySQL(t *testing.T) {
	const origin = "https://menghuan.example"
	const gateway = origin + "/v1"
	const model = "gpt-6.3-astra"
	const session = "fixture-session"
	calls := mockSub2APIWorkflow(t, origin, model)
	db, sqlDB := openRelayTestStore(t)
	activateTestEndpoints(t, db)
	service := newRelayService(db)
	panel, err := service.browserRelayDiscover(t.Context(), origin, session)
	if err != nil || panel.Status != browserRelayVerifyLogin || panel.SiteID != "sub2api" || panel.Version != "2.5.19" || panel.Gateway != gateway {
		t.Fatalf("expected standard Sub2API discovery: %v", err)
	}
	rate, usable := 0.75, true
	input := browserRelayRequest{
		SiteID: panel.SiteID, workspaceSession: session, DiscoveryProof: panel.Proof,
		AccountID: browserAccountID(panel.SiteID, "42"), OfficialAccountID: "42",
		Groups: []browserRelayGroup{{ID: "8", OfficialID: "8", Name: "Regular", Multiplier: &rate}},
		Mode:   "plan", Keys: []browserRelayKey{},
	}
	call := browserRelayTestCaller(t, service, &input)
	review := call("prepare")
	if review.EndpointReview == nil || review.EndpointReview.BaseURL != gateway || len(review.Create) != 0 || calls.lookups.Load() != 0 {
		t.Fatal("expected gateway approval before Key creation or model lookup")
	}
	input.EndpointApproval = review.EndpointReview
	start := call("prepare")
	if start.Run == "" || !slices.Equal(start.Order, []string{"8"}) {
		t.Fatal("expected one group in the initial sync plan")
	}
	input.ConnectionID, input.Run = start.ConnectionID, start.Run
	input.Mode, input.GroupIDs = "work", start.Order
	plan := call("prepare")
	if len(plan.Create) != 1 || plan.Create[0].GroupID != "8" || plan.Create[0].KeyID != "" || plan.Create[0].RecoveryOnly {
		t.Fatal("expected one dedicated Key for the imported group")
	}
	if _, err := sqlDB.Exec("DELETE FROM relay_browser_quota"); err != nil {
		t.Fatal(err)
	}
	if retry := call("prepare"); len(retry.Create) != 1 || !retry.Create[0].RecoveryOnly || retry.Create[0].Name != plan.Create[0].Name {
		t.Fatal("a stale Key list after cooldown must not authorize another creation in the same run")
	}
	key := browserRelayKey{ID: "17", Name: plan.Create[0].Name, GroupID: plan.Create[0].GroupID, Usable: &usable}
	input.Keys = []browserRelayKey{key}
	prepared := &browserRelayPreparedKey{ID: key.ID, Name: key.Name, GroupID: key.GroupID, Secret: "fixture-group-key"}
	input.PreparedKey = prepared
	saved := call("sync")
	if saved.StationID == 0 || len(saved.Results) != 1 || !saved.Results[0].OK || calls.lookups.Load() != 1 {
		t.Fatal("expected verified import")
	}
	groupID := saved.Results[0].LocalGroupID
	input.StationID, input.PreparedKey, input.EndpointApproval = saved.StationID, nil, nil
	input.Mode, input.GroupIDs = "finish", nil
	call("prepare")
	input.Mode, input.Run, input.GroupIDs = "", "", start.Order
	verifyGroupAndLoadRuns := func(unavailable bool) []runView {
		t.Helper()
		state, err := db.state()
		if err != nil {
			t.Fatal(err)
		}
		stations := state.(benchmarkState).Stations
		if len(stations) != 1 || stations[0].ID != saved.StationID || stations[0].OfficialURL != origin || stations[0].BaseURL != gateway || len(stations[0].Groups) != 1 {
			t.Fatal("expected one bound station and one group")
		}
		group := stations[0].Groups[0]
		if group.ID != groupID || group.Multiplier != rate || !slices.Equal(group.Models, []string{model}) || group.RelayUnavailable != unavailable {
			t.Fatal("imported group lost its identity, rate or model availability")
		}
		return state.(benchmarkState).Runs
	}
	verifyGroupAndLoadRuns(false)
	target := detectionTarget{StationID: saved.StationID, GroupID: groupID, Model: model}
	if _, err := db.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	failed := waitPelicanWorks(t, db, 1, "error")
	if _, err := db.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, db, 2, "success")
	if err := db.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	if err := db.saveCodexModelRoute(model, groupID); err != nil {
		t.Fatal(err)
	}

	rate = 1.25
	if retry := call("prepare"); len(retry.Create) != 0 || len(retry.Results) != 1 || !retry.Results[0].OK {
		t.Fatal("repeat sync did not reuse the saved Key")
	}
	if updated := call("sync"); len(updated.Results) != 1 || !updated.Results[0].OK || calls.lookups.Load() != 2 {
		t.Fatal("repeat sync did not revalidate the model directory")
	}
	verifyGroupAndLoadRuns(false)
	requireCodexRoutes(t, db, map[string]int64{model: groupID})
	complete := true
	input.BatchJobID, input.BatchOwner, input.CatalogComplete = "sub2api-workflow", "page", &complete
	service.syncJob = &relaySyncJob{ID: input.BatchJobID, Status: "running", browser: map[int64]*relaySyncBrowserWork{
		input.ConnectionID: {task: relaySyncBrowserTask{ConnectionID: input.ConnectionID}, owner: input.BatchOwner, deadline: time.Now().Add(time.Minute)},
	}}
	leaseTestBatch(t, service)
	group := input.Groups[0]
	input.Groups, input.Keys, input.GroupIDs = []browserRelayGroup{}, []browserRelayKey{}, nil
	input.PresentGroups, input.BlockedGroups = []browserRelayPresentGroup{}, []browserRelayBlockedGroup{}
	if removed := call("reconcile").Results; len(removed) != 1 || removed[0].Status != "unavailable" || removed[0].LocalGroupID != groupID {
		t.Fatal("a complete empty catalog should mark the original group unavailable")
	}
	if history := verifyGroupAndLoadRuns(true); len(history) != 2 || history[0].ID != work.ID {
		t.Fatal("unavailable group lost its history")
	}
	input.Groups, input.Keys, input.GroupIDs = []browserRelayGroup{group}, []browserRelayKey{key}, start.Order
	input.PresentGroups = []browserRelayPresentGroup{{ID: group.ID, OfficialID: group.OfficialID, Name: group.Name}}
	if restore := call("prepare"); len(restore.Create) != 1 || restore.Create[0].KeyID != key.ID {
		t.Fatal("restoration must reuse the existing dedicated Key")
	}
	input.PreparedKey = prepared
	if restored := call("sync").Results; len(restored) != 1 || !restored[0].OK || restored[0].LocalGroupID != groupID {
		t.Fatal("restoring the group changed its identity")
	}
	runs := verifyGroupAndLoadRuns(false)
	if len(runs) != 2 || runs[1].ID != failed.ID || runs[1].Status != "error" || runs[0].ID != work.ID ||
		runs[0].Judgment == nil || *runs[0].Judgment != "pass" || runs[0].Multiplier != 0.75 || runs[0].Model != model ||
		runs[0].StationID != saved.StationID || runs[0].GroupID == nil || *runs[0].GroupID != groupID {
		t.Fatal("sync changed detection history or its original group rate")
	}
	if preview, err := db.preview(work.ID); err != nil || preview != stubPreview {
		t.Fatal("reviewed preview unavailable after sync")
	}
	requireCodexRoutes(t, db, map[string]int64{model: groupID})
	checkSub2APIForward(t, db, target)
	if calls.generations.Load() != 2 || calls.forwards.Load() != 1 {
		t.Fatal("expected two manual attempts and one forwarded request")
	}
}

func checkSub2APIForward(t *testing.T, db *store, target detectionTarget) {
	t.Helper()
	key, _, err := db.issueCodexKey()
	if err != nil {
		t.Fatal(err)
	}
	request := newWebJSON("/v1/responses", fmt.Sprintf(`{"model":%q,"input":[]}`, target.Model))
	request.Header.Set("Authorization", "Bearer "+key)
	if result := callWeb(newHandler(db, false), request, nil); result.Code != http.StatusOK {
		t.Fatalf("forward after sync returned HTTP %d", result.Code)
	}
	records, err := db.listCodexRequests()
	if err != nil || len(records) != 1 {
		t.Fatalf("expected only the business request in history: %v", err)
	}
	record := records[0]
	if record.StationID == nil || *record.StationID != target.StationID || record.GroupID != target.GroupID || record.Model != target.Model ||
		record.UpstreamRequest == nil || record.UpstreamRequest.ID != "fixture-sub2api" || record.UpstreamRequest.IDStatus != "protocol" ||
		record.InputTokens == nil || *record.InputTokens != 7 || record.OutputTokens == nil || *record.OutputTokens != 2 {
		t.Fatal("wrong station, group, model, protocol request ID or usage")
	}
}

func TestSub2APIGroupKeyModelsMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	service := newRelayService(db)
	const origin = "https://panel.example"
	const gateway = origin + "/v1"
	const session = "fixture-session"
	status, body := http.StatusOK, ""
	requests := 0
	service.factory = func(platform, baseURL string) (relayprotocol.Protocol, error) {
		return relayprotocol.New(platform, baseURL, relayTestTransport(func(r *http.Request) (*http.Response, error) {
			requests++
			if r.Method != http.MethodGet || r.URL.String() != gateway+"/models" || r.Header.Get("Authorization") != "Bearer fixture-group-key" {
				t.Fatal("expected a model lookup with the group's dedicated Key")
			}
			if status == 0 {
				return nil, context.DeadlineExceeded
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
	}
	proof, err := db.sealBrowserDiscovery(browserRelayDiscovery{
		SiteID: "sub2api", Origin: origin, Gateway: gateway, Name: "测试站",
	}, session)
	if err != nil {
		t.Fatal(err)
	}
	rate, active := 0.01, true
	group := browserRelayGroup{ID: "2", OfficialID: "2", Name: "gpt不降智", Multiplier: &rate}
	input := browserRelayRequest{
		SiteID: "sub2api", workspaceSession: session, DiscoveryProof: proof,
		OfficialAccountID: "42", AccountID: browserAccountID("sub2api", "42"),
		Groups: []browserRelayGroup{group}, GroupIDs: []string{group.ID}, Keys: []browserRelayKey{},
	}
	call := browserRelayTestCaller(t, service, &input)
	plan := call("prepare")
	if len(plan.Create) != 1 || requests != 0 {
		t.Fatal("expected one Key creation plan before model lookup")
	}
	input.ConnectionID = plan.ConnectionID
	key := browserRelayKey{ID: "17", Name: plan.Create[0].Name, GroupID: group.ID, Usable: &active}
	input.Keys = []browserRelayKey{key}
	prepared := &browserRelayPreparedKey{ID: key.ID, Name: key.Name, GroupID: group.ID, Secret: "fixture-group-key"}
	input.PreparedKey = prepared
	for _, tc := range []struct {
		status       int
		body, reason string
	}{
		{200, `{"data":[]}`, "GPT 文本模型"},
		{200, `{"data":[{"id":"gpt-image-1"},{"id":"claude-opus"}]}`, "GPT 文本模型"},
		{200, `{"data":null}`, "稍后重试"},
		{403, `{}`, "权限"},
		{403, `{"code":"INSUFFICIENT_BALANCE","message":"Insufficient account balance"}`, "余额不足"},
		{0, "", "稍后重试"},
	} {
		status, body = tc.status, tc.body
		failed := call("sync")
		result := failed.Results[0]
		if result.OK || failed.StationID != 0 || result.Stage != "查询模型" {
			t.Fatalf("unexpected save: %+v", result)
		}
		if tc.reason == "GPT 文本模型" {
			if result.Status != "skipped" || result.Error != "" || !strings.Contains(result.Message, tc.reason) {
				t.Fatalf("skip = %+v", result)
			}
		} else if !strings.Contains(result.Error, tc.reason) ||
			!strings.Contains(result.Error, "复用") || !strings.Contains(result.Error, "官网删除") {
			t.Fatalf("invalid verification outcome: %+v", failed)
		}
		input.PreparedKey = nil
		if retry := call("prepare"); len(retry.Create) != 0 || !retry.Results[0].OK {
			t.Fatalf("retry did not reuse the Key: %+v", retry)
		}
	}
	status, body = 200, `{"data":[{"id":"gpt-5"},{"id":"gpt-image-1"},{"id":"gpt-5"},{"id":"openai/GPT6.2Astra"}]}`
	saved := call("sync")
	if saved.StationID == 0 || !saved.Results[0].OK || !slices.Equal(saved.Results[0].Models, []string{"gpt-5", "openai/GPT6.2Astra"}) {
		t.Fatalf("unexpected verified models: %+v", saved)
	}

	// A failed batch lookup must not change the saved group or look like a removal.
	input.StationID, input.BatchJobID, input.BatchOwner = saved.StationID, "sub2api-sync", "page"
	service.syncJob = &relaySyncJob{ID: input.BatchJobID, Status: "running", browser: map[int64]*relaySyncBrowserWork{
		input.ConnectionID: {task: relaySyncBrowserTask{ConnectionID: input.ConnectionID}, owner: input.BatchOwner, deadline: time.Now().Add(time.Minute)},
	}}
	leaseTestBatch(t, service)
	complete := true
	input.CatalogComplete = &complete
	input.PresentGroups = []browserRelayPresentGroup{
		{ID: group.ID, OfficialID: group.ID, Name: group.Name}, {ID: "11", OfficialID: "11", Name: "管理专属"},
	}
	input.BlockedGroups = []browserRelayBlockedGroup{{ID: "11", Name: "管理专属", Code: browserRelayNoGPTModels}}
	rate, body = 2, `{"data":[]}`
	if retry := call("prepare"); len(retry.Create) != 1 || retry.Create[0].KeyID != key.ID {
		t.Fatalf("batch did not select the existing Key: %+v", retry)
	}
	input.PreparedKey = prepared
	if result := call("sync").Results[0]; result.Status != "skipped" || !strings.Contains(result.Message, "保留原配置") || strings.Contains(result.Message, "删除") {
		t.Fatalf("batch failure: %+v", result)
	}
	input.PreparedKey, input.GroupIDs = nil, nil
	if results := call("reconcile").Results; len(results) != 1 || results[0].GroupID != "11" || results[0].Status != "skipped" {
		t.Fatalf("unexpected reconciliation: %+v", results)
	}
	var model string
	var savedRate float64
	var unavailable bool
	if err := sqlDB.QueryRow(`SELECT sg.model, sg.multiplier, b.unavailable FROM station_groups sg
		JOIN relay_group_bindings b ON b.group_id = sg.id WHERE sg.id = ?`, saved.Results[0].LocalGroupID).
		Scan(&model, &savedRate, &unavailable); err != nil || unavailable || model != "openai/GPT6.2Astra" || savedRate != 0.01 {
		t.Fatalf("unexpected saved group %q, %v, %v, %v", model, savedRate, unavailable, err)
	}
}

func TestPendingSub2APIKeyRetry(t *testing.T) {
	service := &relayService{}
	group := browserRelayGroup{ID: "153", OfficialID: "153"}
	operation := relayKeyOperation{ID: relayNamedOperationPrefix + "abcdef0123456789abcdef01", Status: "unknown"}
	name := operation.dedicatedName()
	active := relayprotocol.Key{ID: "17", GroupID: group.ID, Name: name, Usable: true}
	disabled := relayprotocol.Key{ID: "18", GroupID: group.ID, Name: name}
	for _, tc := range []struct {
		label        string
		provider     string
		keys         []relayprotocol.Key
		keyID        string
		recoveryOnly bool
		wantError    bool
	}{
		{label: "never recreate missing", provider: browserSub2APIProvider, recoveryOnly: true},
		{label: "reuse existing", provider: browserSub2APIProvider, keys: []relayprotocol.Key{active}, keyID: active.ID},
		{label: "disabled is present", provider: browserSub2APIProvider, keys: []relayprotocol.Key{disabled}, recoveryOnly: true},
		{label: "ambiguous matches", provider: browserSub2APIProvider, keys: []relayprotocol.Key{active, disabled}, wantError: true},
		{label: "other protocol", provider: browserNewAPIProvider, recoveryOnly: true},
	} {
		for _, mode := range []string{"import", "batch"} {
			t.Run(tc.label+"/"+mode, func(t *testing.T) {
				_, _, plan, err := service.shuaiBrowserRelayKey(t.Context(), relayConnection{Provider: tc.provider}, relayBinding{},
					group, tc.keys, operation, nil, true, mode == "batch")
				if tc.wantError {
					if err == nil || plan != nil {
						t.Fatalf("ambiguous retry produced plan %+v, error %v", plan, err)
					}
					return
				}
				want := browserRelayCreate{GroupID: group.ID, Name: name, KeyID: tc.keyID, RecoveryOnly: tc.recoveryOnly}
				if err != nil || plan == nil || *plan != want {
					t.Fatalf("retry plan = %+v, error %v, want %+v", plan, err, want)
				}
			})
		}
	}
}

func TestGenericBrowserRelayGatewayMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db, sqlDB := openRelayTestStore(t)
	service := newRelayService(db)
	const origin = "https://relay-panel.example.com"
	const oldGateway = origin + "/v1"
	const newGateway = "https://relay-gateway.example.com/v1"
	const groupID = "21"
	const session = "fixture-session"
	oldModel := &relayScenario{t: t, models: map[string][]string{
		"fixture-key": {"gpt-6.2-astra"},
	}}
	newModel := &relayScenario{t: t, models: map[string][]string{}}
	queried := 0
	service.factory = func(platform, baseURL string) (relayprotocol.Protocol, error) {
		if platform != "sub2api" {
			t.Fatalf("unexpected platform %q", platform)
		}
		queried++
		switch baseURL {
		case oldGateway:
			return oldModel, nil
		case newGateway:
			return newModel, nil
		default:
			t.Fatalf("unexpected gateway %q", baseURL)
			return nil, nil
		}
	}
	rate := 1.0
	usable := true
	input := browserRelayRequest{
		SiteID: "sub2api", workspaceSession: session, OfficialAccountID: "53",
		AccountID: browserAccountID("sub2api", "53"),
		Groups:    []browserRelayGroup{{ID: groupID, OfficialID: groupID, Name: "GPT", Multiplier: &rate}},
		Keys:      []browserRelayKey{}, GroupIDs: []string{groupID},
	}
	setProof := func(gateway string) {
		t.Helper()
		var err error
		input.DiscoveryProof, err = db.sealBrowserDiscovery(browserRelayDiscovery{
			SiteID: "sub2api", Origin: origin, Gateway: gateway, Version: "v0.2.28", Name: "Fixture relay", StationID: input.StationID,
		}, session)
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(action string) browserRelayResponse {
		t.Helper()
		raw, err := service.browserRelay(t.Context(), action, input)
		if err != nil {
			t.Fatal(err)
		}
		return raw.(browserRelayResponse)
	}
	setProof(oldGateway)
	input.workspaceSession = "different-session"
	if _, err := service.browserRelay(t.Context(), "prepare", input); !errors.Is(err, browserDiscoveryExpired) {
		t.Fatalf("a different workspace session reused the proof: %v", err)
	}
	input.workspaceSession = session
	prepared := run("prepare")
	if len(prepared.Create) != 1 || prepared.Create[0].APIKey != "" || prepared.Create[0].RecoveryOnly {
		t.Fatalf("unexpected creation plan: %+v", prepared)
	}
	input.ConnectionID = prepared.ConnectionID
	if retry := run("prepare"); len(retry.Create) != 1 || !retry.Create[0].RecoveryOnly || retry.Create[0].Name != prepared.Create[0].Name {
		t.Fatalf("missing Key should only be reconciled using its original name: %+v", retry)
	}
	name := prepared.Create[0].Name
	input.Keys = []browserRelayKey{{ID: "5", Name: name, GroupID: groupID, Usable: &usable}}
	input.PreparedKey = &browserRelayPreparedKey{ID: "5", Name: name, GroupID: groupID, Secret: "fixture-key"}
	synced := run("sync")
	if synced.StationID == 0 || !synced.Results[0].OK {
		t.Fatalf("initial sync failed: %+v", synced)
	}
	input.StationID = synced.StationID
	input.PreparedKey = nil
	sites, err := db.browserRelayShortcuts()
	if err != nil || len(sites) != 1 || sites[0].Version != "v0.2.28" || sites[0].Gateway != oldGateway {
		t.Fatalf("verified import shortcut: %+v, %v", sites, err)
	}

	setProof(newGateway)
	if _, err := service.browserRelay(t.Context(), "sync", input); err == nil || queried != 1 {
		t.Fatalf("unconfirmed cross-origin gateway was contacted: %v, %d", err, queried)
	}
	input.CrossConfirmed = true
	newModel.models["fixture-key"] = []string{"claude-sonnet-4"}
	if failed := run("sync"); failed.Results[0].OK || failed.Results[0].Status != "skipped" {
		t.Fatalf("unsupported models should leave original gateway: %+v", failed)
	}
	var savedGateway string
	if err := sqlDB.QueryRow(`SELECT base_url FROM stations WHERE id = ?`, input.StationID).Scan(&savedGateway); err != nil || savedGateway != oldGateway {
		t.Fatalf("gateway changed on failed verification: %q, %v", savedGateway, err)
	}
	newModel.models["fixture-key"] = []string{"gpt-6.2-astra"}
	if updated := run("sync"); !updated.Results[0].OK || updated.Results[0].LocalGroupID != synced.Results[0].LocalGroupID {
		t.Fatalf("confirmed gateway did not update original group: %+v", updated)
	}
	sites, err = db.browserRelayShortcuts()
	if err != nil || len(sites) != 1 || sites[0].Gateway != newGateway {
		t.Fatalf("verified gateway was not saved: %+v, %v", sites, err)
	}
	input.OfficialAccountID, input.AccountID, input.ConnectionID = "54", browserAccountID("sub2api", "54"), 0
	if _, err := service.browserRelay(t.Context(), "prepare", input); !errors.Is(err, browserRelayStationConflict) {
		t.Fatalf("another account could claim the saved station: %v", err)
	}
}
