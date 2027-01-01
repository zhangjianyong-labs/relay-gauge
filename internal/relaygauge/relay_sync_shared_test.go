package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/relayprotocol"
)

func secondRelayTestStore(t *testing.T, db *sql.DB) *store {
	t.Helper()
	s, err := startTestStore(t, db, readTestTarget(t, db), bytes.Repeat([]byte{73}, 32))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.close)
	return s
}

func saveRelaySyncTestStation(t *testing.T, db *store, connection relayConnection, remoteID string) relayConnection {
	t.Helper()
	connection, err := db.saveRelayConnection(connection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.saveRelayGroup(t.Context(), relayGroupInput{
		ConnectionID: connection.ID, Revision: connection.Revision, RemoteID: remoteID, RemoteKeyID: "original",
		Name: "已导入组", Model: "gpt-5", APIKey: "fixture-original", Multiplier: 1, StableID: true,
	}); err != nil {
		t.Fatal(err)
	}
	connection, err = db.loadRelayConnection(connection.ID)
	if err != nil {
		t.Fatal(err)
	}
	return connection
}

type blockingRelayGroups struct {
	*relayScenario
	once    sync.Once
	started chan struct{}
	resume  chan struct{}
}

func (protocol *blockingRelayGroups) Groups(ctx context.Context, session *relayprotocol.Session) ([]relayprotocol.Group, error) {
	protocol.once.Do(func() {
		close(protocol.started)
		select {
		case <-protocol.resume:
		case <-ctx.Done():
		}
	})
	return protocol.relayScenario.Groups(ctx, session)
}

func TestSharedRelayManagementStationWaitsAndReusesKeyMySQL(t *testing.T) {
	for _, batchFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("batch-first-%t", batchFirst), func(t *testing.T) {
			db, _ := openRelayTestStore(t)
			batch := newRelayService(db)
			manual := batch
			initial := saveRelaySyncTestStation(t, db, relayConnection{
				Name: "管理站点", Provider: "sub2api", AccountID: "42",
				PanelURL: "https://sync-panel.example.com", BaseURL: "https://sync-panel.example.com/v1",
				Session: []byte(`{"AccessToken":"fixture-panel-session"}`),
			}, "11")
			scenario := &relayScenario{
				t: t, groups: []relayprotocol.Group{{ID: "11", Name: "已导入组", Multiplier: 2}},
				keys: make(map[string][]relayprotocol.Key), models: map[string][]string{"fixture-secret-new-key": {"gpt-5"}},
			}
			protocol := &blockingRelayGroups{relayScenario: scenario, started: make(chan struct{}), resume: make(chan struct{})}
			batch.factory = func(string, string) (relayprotocol.Protocol, error) { return protocol, nil }
			var release sync.Once
			resume := func() { release.Do(func() { close(protocol.resume) }) }
			defer resume()
			waitStarted := func() {
				t.Helper()
				select {
				case <-protocol.started:
				case <-time.After(5 * time.Second):
					t.Fatal("first operation did not reach the upstream catalog")
				}
			}
			manualResult := make(chan error, 1)
			startManual := func() {
				go func() {
					response, err := manual.action(t.Context(), "session", "import", relayRequest{
						ConnectionID: initial.ID, Groups: []relaySelection{{GroupID: "11", Model: "gpt-5"}},
					})
					if err == nil {
						results := response.(map[string]any)["results"].([]relayGroupResult)
						if len(results) != 1 || !results[0].OK {
							err = fmt.Errorf("manual import failed: %+v", results)
						}
					}
					manualResult <- err
				}()
			}
			var jobID string
			startBatch := func() {
				job, err := batch.startRelaySync(relaySyncStart{Owner: "batch-page"})
				if err != nil {
					t.Fatal(err)
				}
				jobID = job["job_id"].(string)
			}
			if batchFirst {
				startBatch()
				waitStarted()
				startManual()
			} else {
				startManual()
				waitStarted()
				startBatch()
			}
			if lock, err := manual.lockRelayStation(t.Context(), initial.ID, false); err != nil || lock != nil {
				t.Fatalf("station is not held by the first operation: %v", err)
			}
			select {
			case err := <-manualResult:
				t.Fatalf("manual operation returned while the station was blocked: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			assertBatchRunning, err := manual.relaySyncStatus(jobID)
			if err != nil || assertBatchRunning["status"] != "running" || assertBatchRunning["processed"] != 0 {
				t.Fatalf("batch completed before the first operation was released: %v, %v", assertBatchRunning, err)
			}
			resume()
			select {
			case err := <-manualResult:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("manual operation did not finish")
			}
			state := waitRelaySyncStatus(t, manual, jobID, "completed")
			if len(state["results"].([]relaySyncResult)) != 1 || len(scenario.createIDs) != 1 {
				t.Fatalf("shared batch results = %v, upstream create count = %d", state, len(scenario.createIDs))
			}
		})
	}
}

func waitRelaySyncStatus(t *testing.T, service *relayService, jobID, status string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		state, err := service.relaySyncStatus(jobID)
		if err != nil {
			t.Fatal(err)
		}
		if state["status"] == status {
			return state
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch state = %v, want %s", state, status)
		}
	}
}

func TestSharedRelayBrowserLeaseHandoffMySQL(t *testing.T) {
	db, sqlDB := openRelayTestStore(t)
	batch := newRelayService(db)
	manual := batch
	const origin = "https://handoff.example.com"
	station := saveRelaySyncTestStation(t, db, relayConnection{
		Name: "交接站", Provider: browserSub2APIProvider, PanelURL: origin, BaseURL: origin + "/v1",
		AccountID: browserAccountID("sub2api", "53"), Session: []byte(`{}`),
	}, "7")
	if _, err := sqlDB.ExecContext(t.Context(), "CREATE TABLE handoff_probe (id INT PRIMARY KEY) ENGINE=InnoDB"); err != nil {
		t.Fatal(err)
	}
	start, err := batch.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "page"})
	if err != nil {
		t.Fatal(err)
	}
	claim := relaySyncBrowserClaim{JobID: start["job_id"].(string), Owner: "page", BrowserParallel: true}
	assertBatchClaim := func(wantTask bool, wantErr error) {
		t.Helper()
		got, err := batch.claimBrowserSync(claim)
		task, present := got["task"]
		if !present || (task != nil) != wantTask || !errors.Is(err, wantErr) {
			t.Fatalf("batch claim: present=%t, hasTask=%t, wantTask=%t, err=%v, wantErr=%v", present, task != nil, wantTask, err, wantErr)
		}
	}
	assertBatchClaim(true, nil)
	claim.ConnectionID = station.ID
	key := batchBrowserStationKey(claim.JobID, claim.Owner, station.ID)
	defer batch.releaseBrowserStation(key, "")
	request := browserStationRequest{ConnectionID: station.ID, Owner: "manual", Action: "start"}
	defer manual.releaseBrowserStation(browserStationKey{owner: request.Owner, connectionID: station.ID}, "session")
	ctx, done, err := batch.useBrowserStation(t.Context(), key, "")
	if err != nil {
		t.Fatal(err)
	}
	written, resume, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var writeErr error
	go func() {
		defer close(finished)
		defer done()
		writeErr = db.relayStationTransaction(ctx, func(ctx context.Context, tx *sql.Tx) error {
			// The channel keeps this transaction open through the handoff.
			if _, err := tx.ExecContext(ctx, "INSERT INTO handoff_probe VALUES (1)"); err != nil {
				return err
			}
			close(written)
			<-resume
			return nil
		})
	}()
	finishWrite := sync.OnceFunc(func() {
		close(resume)
		<-finished
	})
	defer finishWrite()
	select {
	case <-written:
	case <-finished:
		t.Fatalf("batch write ended before handoff: %v", writeErr)
	}
	assertBatchClaim(true, nil)
	assertManualReady := func(want bool) {
		t.Helper()
		got, err := manual.browserStation(request, "session")
		ready, present := got["ready"]
		if err != nil || !present || ready != want {
			t.Fatalf("manual %s: present=%t, ready=%t, want=%t, err=%v", request.Action, present, ready, want, err)
		}
	}
	assertManualReady(false)
	const wantRows = 1

	batch.releaseBrowserStation(key, "")
	assertBatchClaim(false, nil)
	assertManualReady(false)
	finishWrite()
	assertManualReady(true)
	if writeErr != nil {
		t.Fatal(writeErr)
	}
	request.Action = "heartbeat"
	assertManualReady(true)
	var count int
	if err := sqlDB.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM handoff_probe").Scan(&count); err != nil || count != wantRows {
		t.Fatalf("batch write left %d rows, want %d: %v", count, wantRows, err)
	}
}

func TestSharedRelayBrowserLeaseResumeAndKeyRecoveryMySQL(t *testing.T) {
	db, peer, _ := testNodePair(t)
	service := newRelayService(db)
	old := saveRelaySyncTestStation(t, db, relayConnection{
		Name: "已完成站", Provider: "sub2api", PanelURL: "https://finished.example.com",
		BaseURL: "https://finished.example.com/v1", AccountID: "42", Session: []byte(`{}`),
	}, "7")
	if err := db.disconnectRelayConnection(t.Context(), old.ID); err != nil {
		t.Fatal(err)
	}
	const origin = "https://fixture-sub2api.example.com"
	accountID := browserAccountID("sub2api", "53")
	station := saveRelaySyncTestStation(t, db, relayConnection{
		Name: "扩展站", Provider: browserSub2APIProvider, PanelURL: origin, BaseURL: origin + "/v1", AccountID: accountID,
		// The fixture seeds the connection using the management save helper.
		Session: []byte(`{}`),
	}, "7")
	mock := &relayScenario{t: t, models: map[string][]string{"fixture-new-key": {"gpt-5"}}}
	service.factory = func(string, string) (relayprotocol.Protocol, error) { return mock, nil }
	manual := browserStationRequest{ConnectionID: station.ID, Owner: "manual", Action: "start"}
	if got, err := service.browserStation(manual, "manual-session"); err != nil || !got["ready"] {
		t.Fatalf("manual station lease = %v, %v", got, err)
	}
	start, err := service.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "abandoned-page"})
	if err != nil {
		t.Fatal(err)
	}
	jobID := start["job_id"].(string)
	claim := relaySyncBrowserClaim{JobID: jobID, Owner: "abandoned-page", BrowserParallel: true}
	if busy, err := service.claimBrowserSync(claim); err != nil || busy["task"] != nil {
		t.Fatalf("batch claimed a site while a manual lease owned it: %v, %v", busy, err)
	}
	manual.Action = "finish"
	if _, err := service.browserStation(manual, "manual-session"); err != nil {
		t.Fatal(err)
	}
	if task, err := service.claimBrowserSync(claim); err != nil || task["task"] == nil {
		t.Fatalf("waiting batch did not start: %v, %v", task, err)
	}
	manual.Action = "start"
	if got, err := service.browserStation(manual, "manual-session"); err != nil || got["ready"] {
		t.Fatalf("manual task acquired the batch-owned station: %v, %v", got, err)
	}
	complete := true
	multiplier := 2.0
	input := browserRelayRequest{
		BatchJobID: jobID, BatchOwner: claim.Owner, CatalogComplete: &complete, SiteID: "sub2api",
		AccountID: accountID, OfficialAccountID: "53", ConnectionID: station.ID, StationID: station.StationID,
		Groups:        []browserRelayGroup{{ID: "7", OfficialID: "7", Name: "已导入组", Multiplier: &multiplier}},
		PresentGroups: []browserRelayPresentGroup{{ID: "7", OfficialID: "7", Name: "已导入组"}},
		BlockedGroups: []browserRelayBlockedGroup{}, Keys: []browserRelayKey{}, GroupIDs: []string{"7"},
	}
	prepare := func(service *relayService) browserRelayCreate {
		t.Helper()
		data, err := service.browserRelay(t.Context(), "prepare", input)
		if err != nil {
			t.Fatal(err)
		}
		response := data.(browserRelayResponse)
		if len(response.Create) != 1 {
			t.Fatalf("expected one Key plan, got %+v", response)
		}
		return response.Create[0]
	}
	draft := prepare(service)
	if draft.RecoveryOnly || draft.Name == "" {
		t.Fatalf("first extension did not get a creation plan: %+v", draft)
	}

	if err := peer.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	other := newRelayService(peer)
	other.factory = service.factory
	if _, err := other.relaySyncStatus(jobID); err == nil {
		t.Fatal("foreign job visible")
	}
	concurrent, err := other.startRelaySync(relaySyncStart{Owner: "other"})
	if err != nil {
		t.Fatal(err)
	}
	input.BatchJobID, input.BatchOwner = concurrent["job_id"].(string), "other"
	if task, err := other.claimBrowserSync(relaySyncBrowserClaim{JobID: input.BatchJobID, Owner: "other"}); err != nil || task["task"] == nil {
		t.Fatal(err)
	}
	if plan := prepare(other); !plan.RecoveryOnly || plan.Name != draft.Name {
		t.Fatal("second node allowed a duplicate")
	}
	input.BatchJobID, input.BatchOwner = jobID, claim.Owner
	service.syncJob.update(func(job *relaySyncJob) {
		job.browser[station.ID].deadline = job.now()
		job.expireBrowserWork(job.now())
	})
	stationKey := batchBrowserStationKey(jobID, claim.Owner, station.ID)
	service.releaseBrowserStation(stationKey, "")
	waitRelaySyncStatus(t, service, jobID, "paused")
	resumed, err := service.startRelaySync(relaySyncStart{BrowserParallel: true, Owner: "continuing-page"})
	if err != nil || resumed["job_id"] != jobID || resumed["processed"] != 1 || resumed["browser_owned"] != true {
		t.Fatalf("local resume lost job progress: %v, %v", resumed, err)
	}
	if result, err := service.claimBrowserSync(claim); err != nil || result["task"] != nil {
		t.Fatalf("old page reclaimed resumed work: %v, %v", result, err)
	}
	if _, err := service.browserRelay(t.Context(), "prepare", input); err == nil {
		t.Fatal("old page used the resumed station")
	}
	claim.Owner = "continuing-page"
	if task, err := service.claimBrowserSync(claim); err != nil || task["task"] == nil {
		t.Fatalf("resuming page did not claim work: %v, %v", task, err)
	}
	input.BatchOwner = claim.Owner
	if retry := prepare(service); retry.Name != draft.Name || !retry.RecoveryOnly {
		t.Fatalf("uncertain extension creation enabled a duplicate: %+v", retry)
	}
	usable := true
	input.Keys = []browserRelayKey{{ID: "27", Name: draft.Name, GroupID: "7", Usable: &usable}}
	if found := prepare(service); found.KeyID != "27" || found.Name != draft.Name {
		t.Fatalf("the follow-up catalog did not reuse the existing Key: %+v", found)
	}
	input.PreparedKey = &browserRelayPreparedKey{ID: "27", GroupID: "7", Name: draft.Name, Secret: "fixture-new-key"}
	synced, err := service.browserRelay(t.Context(), "sync", input)
	if err != nil || !synced.(browserRelayResponse).Results[0].OK {
		t.Fatalf("save the recovered Key: %v, %v", synced, err)
	}
	finish := relaySyncBrowserFinish{JobID: jobID, Owner: claim.Owner, ConnectionID: station.ID, Results: []relaySyncResult{
		{Status: "updated", GroupName: "已导入组"},
		{Kind: "channel", Status: "channel_pending", GroupName: "已导入组"},
	}}
	if _, err := service.finishBrowserSync(finish); err != nil {
		t.Fatal(err)
	}
	if _, err := service.finishBrowserSync(finish); err != nil {
		t.Fatalf("retrying a completed request: %v", err)
	}
	finish.Owner = "abandoned-page"
	if _, err := service.finishBrowserSync(finish); err == nil {
		t.Fatal("old page submitted its result after completion")
	}
	state := waitRelaySyncStatus(t, service, jobID, "completed")
	if state["processed"] != 2 || len(state["results"].([]relaySyncResult)) != 2 {
		t.Fatalf("local final results = %v", state)
	}
	readKey, err := service.db.lookupRelayKeySecret(station.ID, "7", "27")
	if err != nil || readKey != "fixture-new-key" {
		t.Fatalf("confirmed Key was not saved: %v", err)
	}
}

func TestRelayKeyRecoveryRequiresUniqueRecord(t *testing.T) {
	operation := relayKeyOperation{ID: relayNamedOperationPrefix + strings.Repeat("a", 24), Status: "unknown"}
	matching := []relayprotocol.Key{{ID: "1", Name: operation.dedicatedName()}, {ID: "2", Name: operation.dedicatedName()}}
	if _, err := uniqueRelayOperationKey(matching, operation); !errors.Is(err, relayprotocol.ErrCreateUnknown) {
		t.Fatalf("ambiguous upstream ownership = %v", err)
	}
}

func TestRelayKeyOperationUsesRelayGaugeNameAndRecoversLegacyOperation(t *testing.T) {
	suffix := strings.Repeat("a", 24)
	for _, tc := range []struct {
		id, want string
	}{
		{relayNamedOperationPrefix + suffix, "relaygauge-" + suffix},
		{legacyRelayNamedOperationPrefix + suffix, "model-check-" + suffix},
	} {
		operation := relayKeyOperation{ID: tc.id, Status: "unknown"}
		if got := operation.dedicatedName(); got != tc.want {
			t.Errorf("dedicatedName() for %q = %q, want %q", tc.id, got, tc.want)
		}
		if !operation.matches(relayprotocol.Key{ID: "remote-fixture", Name: tc.want}) {
			t.Errorf("operation %q did not match its persisted Key name %q", tc.id, tc.want)
		}
	}
}

func TestSharedRelayResumeOneAfterRestartMySQL(t *testing.T) {
	db, peer, sqlDB := testNodePair(t)
	s := newRelayService(db)
	a := saveRelaySyncTestStation(t, db, relayConnection{Name: "浏览器站", Provider: browserSub2APIProvider, PanelURL: "https://one.example.com", BaseURL: "https://one.example.com/v1", AccountID: browserAccountID("sub2api", "51"), Session: []byte("{}")}, "7")
	b := saveRelaySyncTestStation(t, db, relayConnection{Name: "服务端站", Provider: browserSub2APIProvider, PanelURL: "https://two.example.com", BaseURL: "https://two.example.com/v1", AccountID: browserAccountID("sub2api", "52"), Session: []byte("{}")}, "7")
	p := browserProgress{Plan: []string{"1", "2"}, GroupName: "第二组", Stage: "同步模型", Run: "interrupted", Done: map[string]browserCheckpoint{"1": {Checked: 1}}}
	if err := db.saveBrowserProgress(t.Context(), a.ID, p, 0); err != nil {
		t.Fatal(err)
	}

	start, err := s.startRelaySync(relaySyncStart{Owner: "old"})
	if err != nil {
		t.Fatal(err)
	}
	jobID := start["job_id"].(string)
	stopRelaySyncBrowserTimers(s.syncJob)
	db.close()
	if err := peer.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	other := newRelayService(peer)
	if state, err := other.relaySyncStatus(""); err != nil || state["status"] != "idle" {
		t.Fatal("peer received queue", err)
	}
	input := relaySyncStart{JobID: jobID, StationID: a.StationID, ResumeStation: true, Owner: "new"}
	if _, err := other.startRelaySync(input); err == nil {
		t.Fatal("peer resumed another node's batch")
	}
	db, err = startTestStoreOnNode(t, sqlDB, readTestTarget(t, sqlDB), bytes.Repeat([]byte{73}, 32), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.close)
	next := newRelayService(db)
	state := waitRelaySyncStatus(t, next, jobID, "paused")
	assertMemoryStatus(t, next, "paused")
	if len(state["paused_stations"].([]int64)) != 2 || state["processed"] != 0 {
		t.Fatal(state)
	}
	flag := state["browser_stations"].(map[int64]map[string]any)[a.StationID]
	if flag["total_groups"] != 2 || flag["processed_groups"] != 1 || flag["group_name"] != "" || flag["running"] != false {
		t.Fatal(flag)
	}
	if _, err := next.startRelaySync(input); err != nil {
		t.Fatal(err)
	}
	claim, err := next.claimBrowserSync(relaySyncBrowserClaim{JobID: jobID, Owner: "new"})
	if err != nil || claim["task"] == nil {
		t.Fatal(claim, err)
	}
	finish := relaySyncBrowserFinish{JobID: jobID, Owner: "old", ConnectionID: a.ID, Results: []relaySyncResult{{Status: "updated", GroupName: "已导入组"}}}
	if _, err := next.finishBrowserSync(finish); err == nil {
		t.Fatal("old page finished a resumed task")
	}
	finish.Owner = "new"
	if _, err = next.finishBrowserSync(finish); err != nil {
		t.Fatal(err)
	}
	state = waitRelaySyncStatus(t, next, jobID, "paused")
	if state["processed"] != 1 || len(state["paused_stations"].([]int64)) != 1 || state["paused_stations"].([]int64)[0] != b.StationID {
		t.Fatal(state)
	}

	restarted := newRelayService(db)
	state = waitRelaySyncStatus(t, restarted, jobID, "paused")
	if state["processed"] != 1 || len(state["results"].([]relaySyncResult)) != 1 {
		t.Fatal("missing completed result")
	}
	if _, err := restarted.startRelaySync(input); err == nil {
		t.Fatal("accepted already completed station")
	}
}

func leaseTestBatch(t *testing.T, s *relayService) {
	t.Helper()
	for id, work := range s.syncJob.browser {
		key := batchBrowserStationKey(s.syncJob.ID, work.owner, id)
		if ok, err := s.renewBrowserStation(key, ""); err != nil || !ok {
			t.Fatal("claim test batch", err)
		}
		t.Cleanup(func() { s.releaseBrowserStation(key, "") })
	}
}

// Hold one empty catalog response until the competing node has completed.
type delayedRelayList struct {
	*relayScenario
	read, release chan struct{}
}

func (p *delayedRelayList) Keys(ctx context.Context, session *relayprotocol.Session, id string) ([]relayprotocol.Key, error) {
	keys, err := p.relayScenario.Keys(ctx, session, id)
	close(p.read)
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return keys, err
}

type lostRelayCreate struct{ *relayScenario }

func (p lostRelayCreate) Create(ctx context.Context, session *relayprotocol.Session, id, name, op string) (relayprotocol.Key, error) {
	_, _ = p.relayScenario.Create(ctx, session, id, name, op)
	return relayprotocol.Key{}, context.DeadlineExceeded
}

type cancelRelayCreate struct {
	*relayScenario
	cancel context.CancelFunc
}

func (p cancelRelayCreate) Create(ctx context.Context, session *relayprotocol.Session, id, name, op string) (relayprotocol.Key, error) {
	key, err := p.relayScenario.Create(ctx, session, id, name, op)
	p.cancel() // The caller loses its context after the remote commit, before local writeback.
	return key, err
}

func TestRelaySyncCreateFenceMySQL(t *testing.T) {
	a, b, _ := testNodePair(t)
	for _, mode := range []string{"stale", "lost", "writeback"} {
		t.Run(mode, func(t *testing.T) {
			// Each station has its own reservation and independent upstream.
			origin := "https://" + mode + ".example.com"
			c := saveRelaySyncTestStation(t, a, relayConnection{Name: "管理站点" + mode, Provider: "sub2api", AccountID: "42", PanelURL: origin, BaseURL: origin + "/v1", Session: []byte("{}")}, "11")
			if err := b.syncConfig(t.Context()); err != nil {
				t.Fatal(err)
			}
			one, two := newRelayService(a), newRelayService(b)
			mock := &relayScenario{t: t, keys: map[string][]relayprotocol.Key{}}
			ctx := t.Context()
			ensure := func(s *relayService, p relayprotocol.Protocol) error {
				k, secret, err := s.ensureRelayKey(ctx, p, &relayprotocol.Session{}, relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: "11"}, "", "original")
				if err == nil && (k.ID != "new-key" || secret != "fixture-secret-new-key") {
					return errors.New("wrong key")
				}
				return err
			}
			switch mode {
			case "stale":
				p := &delayedRelayList{mock, make(chan struct{}), make(chan struct{})}
				done := make(chan error, 1)
				go func() { done <- ensure(one, p) }()
				select {
				case <-p.read:
				case <-time.After(3 * time.Second):
					t.Fatal("no catalog read")
				}
				err := ensure(two, mock)
				close(p.release)
				staleErr := <-done
				if err != nil || !errors.Is(staleErr, relayprotocol.ErrCreateUnknown) {
					t.Fatal("stale list allowed a second create", err, staleErr)
				}
			case "lost":
				mock.createDelayed = true
				if err := ensure(one, lostRelayCreate{mock}); !errors.Is(err, relayprotocol.ErrCreateUnknown) {
					t.Fatal("lost response must be pending", err)
				}
				if err := ensure(two, mock); !errors.Is(err, relayprotocol.ErrCreateUnknown) {
					t.Fatal("missing result must be pending", err)
				}
				duplicate := mock.pendingKey
				duplicate.ID = "duplicate"
				mock.keys["11"] = []relayprotocol.Key{mock.pendingKey, duplicate}
				if err := ensure(two, mock); !errors.Is(err, relayprotocol.ErrCreateUnknown) {
					t.Fatal("ambiguous result must remain pending", err)
				}
				if op, err := a.loadRelayKeyOperation(c.ID, "11"); err != nil || !op.awaitingDiscovery() {
					t.Fatal("ambiguous result changed reservation", err)
				}
				mock.keys["11"] = []relayprotocol.Key{mock.pendingKey}
			case "writeback":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(t.Context())
				err := ensure(one, cancelRelayCreate{mock, cancel})
				cancel()
				ctx = t.Context()
				if !errors.Is(err, relayprotocol.ErrCreateUnknown) {
					t.Fatal("missing writeback must be pending", err)
				}
				if op, err := a.loadRelayKeyOperation(c.ID, "11"); err != nil || !op.awaitingDiscovery() {
					t.Fatal("operation must remain pending", err)
				}
			}
			if err := ensure(two, mock); err != nil {
				t.Fatal(err)
			}
			op, err := a.loadRelayKeyOperation(c.ID, "11")
			if err != nil || op.RemoteKeyID != "new-key" || op.Status != "completed" || len(mock.createIDs) != 1 {
				t.Fatal("operation not reconciled exactly once", err, len(mock.createIDs))
			}
		})
	}
}

func TestRelaySyncLegacyReadOnlyMySQL(t *testing.T) {
	a, b, db := testNodePair(t)
	c := saveRelaySyncTestStation(t, a, relayConnection{Name: "旧站", Provider: "sub2api", AccountID: "42", PanelURL: "https://legacy.example.com", BaseURL: "https://legacy.example.com/v1", Session: []byte("{}")}, "11")
	legacy := fmt.Sprintf(`{"ID":"foreign","Status":"running","UpdatedAt":"2024-01-01T00:00:00Z","Results":[{"station_id":%d,"status":"updated"}],"Pending":[{"id":%d}]}`, c.StationID, c.ID)
	if _, err := db.Exec("UPDATE relay_sync_batch SET state=? WHERE id=1", legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO relay_browser_progress VALUES(?,1,TRUE,'{"Run":"unowned"}')`, c.ID); err != nil {
		t.Fatal(err)
	}
	// Back up the legacy rows, rerun the additive migration and verify an
	// isolated restore using only the columns available to the old reader.
	for _, table := range []string{"relay_sync_batch", "relay_browser_progress"} {
		if _, err := db.Exec("CREATE TABLE backup_" + table + " AS SELECT * FROM " + table); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.createRelayTables(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, store := range []*store{a, b} {
		service := newRelayService(store)
		state, err := service.relaySyncStatus("")
		if err != nil || state["status"] != "idle" || state["station_statuses"].(map[int64]relayStationSyncStatus)[c.StationID].Source != "legacy" {
			t.Fatal("legacy result or ownership", err)
		}
		if p, err := store.loadBrowserProgress(t.Context(), c.ID); err != nil || p.Run != "" {
			t.Fatal("claimed unowned checkpoint", err)
		}
		assertMemoryStatus(t, service, "idle")
	}
	var saved, run string
	if err := db.QueryRow("SELECT b.state,p.state FROM relay_sync_batch b CROSS JOIN relay_browser_progress p WHERE b.id=1 AND p.connection_id=?", c.ID).Scan(&saved, &run); err != nil || saved != legacy || run != `{"Run":"unowned"}` {
		t.Fatal("rollback data changed", err)
	}
	for _, table := range []string{"relay_sync_batch", "relay_browser_progress"} {
		if _, err := db.Exec("CREATE TABLE restored_" + table + " LIKE " + table); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("INSERT INTO restored_" + table + " SELECT * FROM backup_" + table); err != nil {
			t.Fatal(err)
		}
	}
	var oldBatch, oldProgress string
	if err := db.QueryRow("SELECT b.state,p.state FROM restored_relay_sync_batch b CROSS JOIN restored_relay_browser_progress p WHERE b.id=1 AND p.connection_id=?", c.ID).Scan(&oldBatch, &oldProgress); err != nil || oldBatch != saved || oldProgress != run {
		t.Fatal("legacy restore failed", err)
	}
}

func assertMemoryStatus(t *testing.T, s *relayService, status string) {
	t.Helper()
	s.db.connMu.Lock()
	defer s.db.connMu.Unlock()
	done := make(chan bool, 1)
	go func() {
		for range 5 {
			view, err := s.relaySyncStatus("")
			if err != nil || view["status"] != status {
				done <- false
				return
			}
		}
		done <- true
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("unexpected status")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("progress poll waited for SQL connection")
	}
}

// Interrupt after the first group is committed but before the next model
// response. A resumed run must verify the first key without replaying its work.
type interruptedRelayModels struct {
	*relayScenario
	started, stopped       chan struct{}
	firstModels, firstKeys int
}

func (p *interruptedRelayModels) Keys(ctx context.Context, session *relayprotocol.Session, id string) ([]relayprotocol.Key, error) {
	if id == "11" {
		p.firstKeys++
	}
	return p.relayScenario.Keys(ctx, session, id)
}

func (p *interruptedRelayModels) Models(ctx context.Context, secret string) ([]string, error) {
	if secret == "fixture-secret-new-key" {
		p.firstModels++
	} else if p.started != nil {
		close(p.started)
		<-ctx.Done()
		close(p.stopped)
		return nil, ctx.Err()
	}
	return p.relayScenario.Models(ctx, secret)
}

func TestRelaySyncManagedCheckpointMySQL(t *testing.T) {
	db, peer, sqlDB := testNodePair(t)
	c := saveRelaySyncTestStation(t, db, relayConnection{Name: "管理站点", Provider: "sub2api", AccountID: "42", PanelURL: "https://resume.example.com", BaseURL: "https://resume.example.com/v1", Session: []byte(`{"AccessToken":"fixture-panel-session"}`)}, "11")
	mock := &relayScenario{t: t, groups: []relayprotocol.Group{{ID: "11", Name: "已导入组", Multiplier: 2}, {ID: "22", Name: "第二组", Multiplier: 1}},
		keys:   map[string][]relayprotocol.Key{"22": {{ID: "second", GroupID: "22", Name: "relaygauge-second", Usable: true}}},
		models: map[string][]string{"fixture-secret-new-key": {"gpt-5"}, "fixture-secret-second": {"gpt-5"}}}
	first := &interruptedRelayModels{relayScenario: mock, started: make(chan struct{}), stopped: make(chan struct{})}
	service := newRelayService(db)
	service.factory = func(string, string) (relayprotocol.Protocol, error) { return first, nil }
	state, err := service.startRelaySync(relaySyncStart{})
	if err != nil {
		t.Fatal(err)
	}
	id := state["job_id"].(string)
	select {
	case <-first.started:
	case <-time.After(5 * time.Second):
		t.Fatal("second group never started")
	}
	p, err := db.loadBrowserProgress(t.Context(), c.ID)
	if err != nil || len(p.Managed) != 1 || p.Managed["11"].KeyID != "new-key" || p.Stage != "" {
		t.Fatal("first checkpoint not durable", err)
	}
	if other, err := peer.loadBrowserProgress(t.Context(), c.ID); err != nil || other.Run != "" {
		t.Fatal("peer inherited a checkpoint", err)
	}
	db.close()
	select {
	case <-first.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop")
	}
	// A checkpoint only needs its Key rechecked. A newer quote saved while
	// this node is down must survive even if the old catalog still says 2.
	if err := peer.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.saveRelayGroup(t.Context(), relayGroupInput{
		ConnectionID: c.ID, Revision: c.Revision, RemoteID: "11", RemoteKeyID: "new-key",
		Name: "已导入组", Model: "gpt-5", APIKey: "fixture-secret-new-key", Multiplier: 3, StableID: true,
	}); err != nil {
		t.Fatal(err)
	}
	db, err = startTestStoreOnNode(t, sqlDB, readTestTarget(t, sqlDB), bytes.Repeat([]byte{73}, 32), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.close)
	next := newRelayService(db)
	second := &interruptedRelayModels{relayScenario: mock}
	next.factory = func(string, string) (relayprotocol.Protocol, error) { return second, nil }
	assertMemoryStatus(t, next, "paused")
	if _, err = next.startRelaySync(relaySyncStart{}); err != nil {
		t.Fatal(err)
	}
	result := waitRelaySyncStatus(t, next, id, "completed")["results"].([]relaySyncResult)
	if p, err := db.loadBrowserProgress(t.Context(), c.ID); err != nil || p.Run != "" {
		t.Fatal("completed checkpoint remained pending", err)
	}
	if groups, err := peer.relayLocalGroups(c.StationID); err != nil || len(groups) != 2 || groups[0].Name != "已导入组" || groups[0].Multiplier != 3 {
		t.Error("resume overwrote the completed group or lost the second group", err)
	}
	if len(result) != 2 || result[0].Status != "multiplier_changed" || result[1].Status != "added" || first.firstModels != 1 || second.firstModels != 0 || second.firstKeys != 1 || len(mock.createIDs) != 1 {
		t.Fatal("completed group was lost or replayed", len(result), first.firstModels, second.firstModels, second.firstKeys, len(mock.createIDs))
	}
}
