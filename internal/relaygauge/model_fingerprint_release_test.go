package relaygauge

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"relaygauge/internal/dbtraffic"
	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
	"relaygauge/internal/fingerprinttest"
)

func releaseRequest(t *testing.T, entry *store, action string, want int) fingerprintPackageView {
	t.Helper()
	handler := newHandler(entry, false)
	cookie := &http.Cookie{Name: sessionCookie, Value: handler.createSession()}
	const path = "/api/model-fingerprint/package"
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if action != "" {
		request = newWebJSON(path, action)
	}
	response := callWeb(handler, request, cookie)
	if response.Code != want {
		t.Fatalf("package control: got %d, want %d", response.Code, want)
	}
	var status fingerprintPackageView
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	return status
}

func releaseFixture(t *testing.T, version string) fingerprintPackage {
	t.Helper()
	return releaseFixtureWithCalibration(t, version, true)
}

func releaseFixtureWithCalibration(t *testing.T, version string, calibrated bool) fingerprintPackage {
	t.Helper()
	dir, _ := fingerprinttest.NewPackage(t, calibrated)
	questions, err := json.Marshal(fingerprintChallenges)
	if err != nil {
		t.Fatal(err)
	}
	manifestPath := filepath.Join(dir, dubiaspackage.ManifestName)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err = json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest["reviewer"] = version
	manifest["questions_sha256"] = fmt.Sprintf("%x", sha256.Sum256(questions))
	data, err = json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string][]byte{manifestPath: data, filepath.Join(dir, dubiaspackage.QuestionsName): questions} {
		if err = os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(path, body, 0400); err != nil {
			t.Fatal(err)
		}
		if err = os.Chmod(path, 0400); err != nil {
			t.Fatal(err)
		}
	}
	digest, err := dubiaspackage.PackageDigest(dir)
	if err != nil {
		t.Fatal(err)
	}
	return fingerprintPackage{Version: version, Directory: dir, Digest: digest}
}

func releaseAction(pkg fingerprintPackage) string {
	return fmt.Sprintf(`{"action":"activate","version":%q,"digest":%q,"directory":%q}`, pkg.Version, pkg.Digest, pkg.Directory)
}

func TestFingerprintReleaseRequiresIndependentApprovalMySQL(t *testing.T) {
	owner, _, _ := testNodePair(t)
	pkg := releaseFixture(t, "unapproved")
	if err := dubiaspackage.Verify(pkg.Directory, pkg.Digest, true); err != nil {
		t.Fatal(err)
	}
	releaseRequest(t, owner, releaseAction(pkg), 400)
}

func runTestFingerprintScore() {
	dir, digest := fingerprint.ParseEnvironment(os.Environ())
	os.Clearenv()
	if _, err := os.Stat(dir + ".fault"); err == nil {
		const python = "/usr/bin/python3"
		_ = syscall.Exec(python, []string{python, "-I", "-c", fingerprinttest.ScorerScript, "fingerprint-score"}, fingerprint.AllowedEnvironment(dir, digest))
		os.Exit(1)
	}
	if fingerprint.FingerprintScoreCommand(context.Background(), os.Stdin, os.Stdout, []string{dir, digest}) != nil {
		os.Exit(1)
	}
}

func runTestFingerprintVerify() {
	dir, _ := fingerprint.ParseEnvironment(os.Environ())
	if filepath.Base(dir) == "verify" {
		if err := os.WriteFile(dir+".started", nil, 0600); err != nil {
			os.Exit(1)
		}
		for {
			if data, _ := os.ReadFile(dir); string(data) != "hold" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if fingerprint.FingerprintVerifyCommand() != nil {
		os.Exit(1)
	}
}

func TestFingerprintReleaseVerificationAllowsCancelMySQL(t *testing.T) {
	started := make(chan struct{})
	owner, _, work, id := startFingerprintFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		close(started)
		<-ctx.Done()
		return fingerprintResult{}, ctx.Err()
	})
	waitFingerprintRequest(t, started)
	pkg := releaseFixture(t, "held")
	gate := filepath.Join(t.TempDir(), "verify")
	pkg.Directory = gate
	if err := os.WriteFile(gate, []byte("hold"), 0600); err != nil {
		t.Fatal(err)
	}
	checked := make(chan error, 1)
	go func() { checked <- owner.verifyFingerprintBuiltin(pkg) }()
	for {
		if _, err := os.Stat(gate + ".started"); err == nil {
			break
		}
		select {
		case <-checked:
			t.Fatal("self-test did not run in the isolated child")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := owner.cancelFingerprintRun(work, id); err != nil {
		t.Fatal(err)
	}
	select {
	case <-checked:
		t.Fatal("cancel waited for self-test")
	default:
	}
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if <-checked == nil {
		t.Fatal("invalid package accepted")
	}
}

func TestFingerprintLegacyCatalogIgnored(t *testing.T) {
	var output bytes.Buffer
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&output, nil)))
	t.Setenv("RELAYGAUGE_FINGERPRINT_RELEASES", filepath.Join(t.TempDir(), "private-fixture"))
	warnLegacyFingerprintConfig()
	var record map[string]any
	if json.Unmarshal(output.Bytes(), &record) != nil || record["event"] != "fingerprint.catalog_ignored" || strings.Contains(output.String(), "private-fixture") {
		t.Fatal("legacy catalog requires a stable, sanitized event")
	}
}

func builtinFingerprintFixture(t *testing.T) fingerprintPackage {
	t.Helper()
	dir, cleanup, err := dubiaspackage.ExtractBuiltin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	// Use the actual CLI for the full detector. A race-instrumented test binary
	// can exceed the 5s subprocess budget even after writing the correct digest.
	return fingerprintPackage{
		Directory: dir, Version: dubiaspackage.BuiltinVersion, Digest: dubiaspackage.BuiltinDigest,
		executable: currentWorkbench(t),
	}
}

func TestFingerprintBuiltinIndependentVerification(t *testing.T) {
	pkg := builtinFingerprintFixture(t)
	verified, err := verifyFingerprintRelease(t.Context(), pkg)
	if err != nil {
		t.Fatal(err)
	}
	if !verified.Calibrated || len(verified.Candidates) != dubiaspackage.ExpectedCandidates {
		t.Fatal("incomplete built-in catalog")
	}
	// Keep the full SDK self-test under the parent's race detector too, without
	// conflating instrumentation overhead with the CLI's wall-clock contract.
	if err := dubiaspackage.Verify(pkg.Directory, pkg.Digest, true); err != nil {
		t.Fatal(err)
	}
	missing := pkg
	missing.executable = filepath.Join(t.TempDir(), "missing")
	if _, err := verifyFingerprintRelease(t.Context(), missing); err == nil {
		t.Fatal("fell back to the test binary when the CLI was missing")
	}
	pkg.Digest = strings.Repeat("0", 64)
	if _, err := verifyFingerprintRelease(t.Context(), pkg); err == nil {
		t.Fatal("accepted a different trusted digest")
	}
}

func verifyBuiltinFixture(t *testing.T, entry *store, pkg fingerprintPackage) {
	t.Helper()
	if err := entry.verifyFingerprintBuiltin(pkg); err != nil {
		t.Fatal(err)
	}
}

func TestFingerprintReleaseConfigUnavailable(t *testing.T) {
	s := &store{ctx: t.Context(), fingerprintPackage: testFingerprintPackage()}
	check := func(want error) {
		t.Helper()
		if status, err := s.readFingerprintRelease(t.Context(), nil); err != want || status.Enabled {
			t.Fatal("admission did not reject unavailable configuration")
		}
		if err := s.validateFingerprintRelease(fingerprintTask{Package: s.fingerprintPackage}); err != want {
			t.Fatal("send or scoring preflight bypassed configuration error")
		}
	}
	check(errStoreUnavailable)
	s.config.current.Store(&nodeConfig{status: configStatus{Pending: true}, release: fingerprintReleaseControl{enabled: true}})
	check(errConfigPending)
}

func TestFingerprintReleaseIndependentNodesMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	owner, peer, db := testNodePair(t)
	first, second := releaseFixture(t, "v1"), releaseFixture(t, "v2")
	// Legacy membership cannot block a new or upgraded node.
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS model_fingerprint_active_nodes (node_id VARCHAR(32) PRIMARY KEY, instance_id CHAR(32) NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO model_fingerprint_active_nodes(node_id,instance_id) VALUES (?,?)`, peer.nodeID, peer.instanceID); err != nil {
		t.Fatal(err)
	}
	verifyBuiltinFixture(t, owner, first)
	if got := releaseRequest(t, owner, "", 200); !got.Enabled || got.Version != first.Version {
		t.Fatal("waiting for an unverified peer")
	}
	mismatch := releaseFixture(t, "other-content")
	mismatch.Version = first.Version
	if peer.verifyFingerprintBuiltin(mismatch) == nil || releaseRequest(t, peer, "", 200).Enabled {
		t.Fatal("same version with different content accepted")
	}
	verifyBuiltinFixture(t, peer, second)
	for entry, pkg := range map[*store]fingerprintPackage{owner: first, peer: second} {
		if got := releaseRequest(t, entry, "", 200); !got.Enabled || got.Version != pkg.Version || got.Digest != pkg.Digest || len(got.Models) != 89 {
			t.Fatal("independent catalog unavailable")
		}
	}
	releaseRequest(t, owner, `{"action":"activate","version":"v2"}`, 400)
	releaseRequest(t, owner, `{"action":"rollback"}`, 400)
	peer.close()
	if !releaseRequest(t, owner, "", 200).Enabled {
		t.Fatal("offline node blocked a verified catalog")
	}
}

func TestFingerprintReleaseScoringMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	db := newTestDatabase(t)
	key := bytes.Repeat([]byte{73}, 32)
	target := enrollTestDatabase(t, db, key)
	meter := new(dbtraffic.Meter)
	config := preflightTestTarget(t, db)
	config.meter = meter
	pool, err := config.openPool(false, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	var nodes []*store
	for _, version := range []string{"v1", "v2"} {
		node, err := startTestStoreOnNode(t, pool, target, key, version)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(node.close)
		verifyBuiltinFixture(t, node, releaseFixture(t, version))
		nodes = append(nodes, node)
	}
	fingerprintSQL := func(sample dbtraffic.Sample) int64 {
		var count int64
		for _, row := range sample.Rows {
			if row.Business == "fingerprint" {
				count += row.SQL
			}
		}
		return count
	}
	meter.Drain()
	releaseRequest(t, nodes[0], "", 200)
	if count := fingerprintSQL(meter.Drain()); count != 0 {
		t.Errorf("package status: %d fingerprint SQL", count)
	}
	upstream := &fingerprintUpstream{steps: make(chan fingerprintReply, 3)}
	serve := upstream.serve(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The admission write proves the test pool is metered. Only measure
		// the gaps between requests, excluding admission and terminal writes.
		sample := meter.Drain()
		if upstream.calls.Load()%3 == 0 {
			if fingerprintSQL(sample) == 0 {
				t.Error("meter missed fingerprint admission")
			}
		} else if sample.Total.SQL != 0 {
			// Target, configuration and release checks can be classified
			// separately from fingerprint writes. All must stay in memory.
			t.Errorf("between questions: unexpected SQL on metered pool: %+v", sample.Rows)
		}
		serve(w, r)
	}))
	defer server.Close()
	saved, err := nodes[0].saveStation(StationInput{Name: "sample", BaseURL: server.URL, Groups: []GroupInput{{Name: "one", Model: "gpt-5-mini", APIKey: "fixture-key"}}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
	configClient(t, nodes[1])(syncURL, "{}", 200)
	// Even an explicit revocation on the peer must not alter this node until sync.
	releaseRequest(t, nodes[1], `{"action":"revoke","version":"v1"}`, 200)
	for i, node := range nodes {
		for n, count := range []int{296, 311, 327} {
			upstream.steps <- fingerprintReply{question: n + 1, count: count, model: "gpt-5-mini"}
		}
		h := newHandler(node, false)
		cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
		body := fmt.Sprintf(`{"work_id":%d,"submission_id":"fe5a5aa6-9047-4b22-9c30-%012d"}`, work, i+1)
		response := callWeb(h, newWebJSON(fingerprintRunsAPI, body), cookie)
		var accepted struct{ ID int64 }
		if response.Code != 202 || json.Unmarshal(response.Body.Bytes(), &accepted) != nil || accepted.ID <= 0 {
			t.Fatalf("node %d: not accepted, HTTP %d", i, response.Code)
		}
		waitFingerprintStatus(t, db, accepted.ID, "success")
	}
	configClient(t, nodes[0])(syncURL, "{}", 200)
	if releaseRequest(t, nodes[0], "", 200).Enabled || upstream.calls.Load() != 6 {
		t.Fatal("unexpected readiness or upstream count after sync")
	}
	h := newHandler(nodes[0], false)
	cookie := &http.Cookie{Name: sessionCookie, Value: h.createSession()}
	response := callWeb(h, httptest.NewRequest(http.MethodGet, fmt.Sprintf("%s?work_id=%d", fingerprintRunsAPI, work), nil), cookie)
	var runs []fingerprintRunView
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &runs) != nil || len(runs) != 2 {
		t.Fatal("missing shared history")
	}
	for i, want := range []string{"v1", "v2"} {
		var result fingerprintResult
		if runs[i].PackageVersion != want || json.Unmarshal(runs[i].Result, &result) != nil || result.PackageVersion != want || len(result.Ranking) != 89 {
			t.Fatal("history lost the actual scoring release")
		}
	}
}

func TestFingerprintReleaseRevokeAndRecheckMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	owner, peer, _ := testNodePair(t)
	first, second := releaseFixture(t, "v1"), releaseFixture(t, "v2")
	for _, pkg := range []fingerprintPackage{first, second} {
		verifyBuiltinFixture(t, owner, pkg)
		verifyBuiltinFixture(t, peer, pkg)
	}
	releaseRequest(t, owner, `{"action":"revoke","version":"v1"}`, 200)
	if !owner.fingerprintAvailable() {
		t.Fatal("revoking inactive release disabled current version")
	}
	// Each application has a distinct local copy, even with an identical digest.
	otherCopy := releaseFixture(t, "v2")
	verifyBuiltinFixture(t, owner, otherCopy)
	if err := os.Chmod(second.Directory, 0700); err != nil {
		t.Fatal(err)
	}
	if peer.fingerprintAvailable() {
		t.Fatal("writable package advertised as ready")
	}
	if !owner.fingerprintAvailable() {
		t.Fatal("local integrity failure disabled an independent peer")
	}
	verifyBuiltinFixture(t, peer, otherCopy)
	if !owner.fingerprintAvailable() {
		t.Fatal("verified restart failed to recover readiness")
	}
	for _, version := range []string{"v1", "renamed"} {
		first.Version = version
		if peer.verifyFingerprintBuiltin(first) == nil || !owner.fingerprintAvailable() {
			t.Fatal("accepted revoked content")
		}
	}
}

func TestFingerprintCancelAfterPreflightMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	owner, peer, db := testNodePair(t)
	pkg := releaseFixture(t, "cancel")
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusBadRequest)
	}))
	defer upstream.Close()
	saved, err := owner.saveStation(StationInput{Name: "fixture", BaseURL: upstream.URL, Groups: []GroupInput{{Name: "one", Model: "gpt-5-mini", APIKey: "fixture-key"}}})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		checks := 0
		runner := configuredFingerprintRunnerWithPreflight(pkg.Directory, pkg.Digest, func(task fingerprintTask) error {
			if err := owner.validateFingerprintTask(task); err != nil {
				return err
			}
			checks++
			if checks == 2 {
				return owner.cancelFingerprintRun(work, task.ID)
			}
			return nil
		})
		return runner(context.WithoutCancel(ctx), task)
	}
	if _, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710003"); err != nil {
		t.Fatal(err)
	}
	_, result := fingerprintHistoryAt(t, peer, work, "cancelled")
	if calls.Load() != 0 || len(result.Questions) != 1 || result.Questions[0].Sent || result.Questions[0].Status != "cancelled" {
		t.Fatal("local cancellation committed before send but sampling proceeded")
	}
}

func TestFingerprintReleaseFrozenQueueAndMidSampleMySQL(t *testing.T) {
	t.Setenv("RELAYGAUGE_FINGERPRINT_CONCURRENCY", "1")
	for _, event := range []string{"disable", "revoke", "tamper", "switch", "unavailable", "rotate", "missing"} {
		t.Run(event, func(t *testing.T) {
			parallelDatabaseTest(t)
			owner, peer, db := testNodePair(t)
			first, second := releaseFixture(t, "first"), releaseFixture(t, "second")
			for _, entry := range []*store{owner, peer} {
				verifyBuiltinFixture(t, entry, first)
			}
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				count := calls.Add(1)
				if count == 1 {
					close(started)
					select {
					case <-release:
					case <-request.Context().Done():
						return
					case <-time.After(10 * time.Second):
						return
					}
				}
				if count != 1 {
					writer.WriteHeader(http.StatusBadRequest)
					return
				}
				writer.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":%s}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\",\"model\":\"gpt-5-mini\",\"usage\":{\"input_tokens\":100,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens\":50,\"total_tokens\":150}}}\n\n", mustJSON(t, numberSequence(296)))
			}))
			defer upstream.Close()
			saved, err := owner.saveStation(StationInput{Name: "fixture", BaseURL: upstream.URL, Groups: []GroupInput{{Name: "one", Model: "gpt-5-mini", APIKey: "fixture-key"}, {Name: "two", Model: "gpt-5-mini", APIKey: "fixture-key"}}})
			if err != nil {
				t.Fatal(err)
			}
			station := saved.(stationView)
			groupID := station.Groups[0].ID
			bindUnavailable := func() {
				connection, err := owner.saveRelayConnection(relayConnection{StationID: station.ID, Provider: "newapi", PanelURL: upstream.URL, BaseURL: upstream.URL, Name: "fixture", AccountID: "42", Session: []byte(`{}`)})
				if err != nil {
					t.Fatal(err)
				}
				hash := relayIdentity("one")
				if _, err := db.Exec(`INSERT INTO relay_group_bindings(group_id,connection_id,remote_id,remote_hash,remote_key_id,stable_id) VALUES(?,?,'one',?,'one',1)`, groupID, connection.ID, hash[:]); err != nil {
					t.Fatal(err)
				}
			}
			work := insertReviewableWork(t, db, station.ID, station.Groups[0].ID, "direct")
			queued := insertReviewableWork(t, db, station.ID, station.Groups[1].ID, "direct")
			if _, err := owner.startFingerprintRun(work, "fe5a5aa6-9047-4b22-9c30-c340d5710001"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("sampling never started")
			}
			if _, err := owner.startFingerprintRun(queued, "fe5a5aa6-9047-4b22-9c30-c340d5710002"); err != nil {
				t.Fatal(err)
			}
			for _, entry := range []*store{owner, peer} {
				verifyBuiltinFixture(t, entry, second)
			}
			switch event {
			case "unavailable":
				bindUnavailable()
				_, err = db.Exec(`UPDATE relay_group_bindings SET unavailable=1 WHERE group_id=?`, groupID)
			case "rotate":
				sealed, sealErr := owner.encryptGroupKey(groupID, "rotated-fixture")
				if sealErr != nil {
					t.Fatal(sealErr)
				}
				_, err = db.Exec(`UPDATE station_group_secrets SET ciphertext=? WHERE group_id=?`, sealed, groupID)
			case "missing":
				// Missing secrets for active groups invalidate the entire sync.
				// Simulate a removed group, not a corrupt configuration.
				if _, err := db.Exec(`UPDATE station_groups SET active=0 WHERE id=?`, groupID); err != nil {
					t.Fatal(err)
				}
				_, err = db.Exec(`DELETE FROM station_group_secrets WHERE group_id=?`, groupID)
			case "tamper":
				path := filepath.Join(first.Directory, dubiaspackage.DetectorName)
				if err := os.Chmod(path, 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("replaced"), 0400); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, 0400); err != nil {
					t.Fatal(err)
				}
			case "revoke":
				releaseRequest(t, peer, `{"action":"revoke","version":"first"}`, 200)
			case "disable":
				releaseRequest(t, owner, `{"action":"disable"}`, 200)
				releaseRequest(t, owner, `{"action":"resume"}`, 200)
			}
			if err != nil {
				t.Fatal(err)
			}
			if event == "revoke" || event == "unavailable" || event == "rotate" || event == "missing" {
				configClient(t, owner)(syncURL, "{}", 200)
			}
			close(release)
			for _, id := range []int64{work, queued} {
				deadline := time.Now().Add(9 * time.Second)
				for {
					runs, err := peer.fingerprintRunsForWork(id)
					if err != nil || len(runs) != 1 || runs[0].PackageVersion != "first" || !strings.Contains(string(runs[0].Parameters), first.Digest) {
						t.Fatal("frozen release missing")
					}
					if runs[0].Status == "error" || runs[0].Status == "cancelled" {
						reason := map[string]string{"disable": "停用", "revoke": "撤销", "tamper": "复核失败"}[event]
						if reason != "" && (runs[0].Error == nil || !strings.Contains(*runs[0].Error, reason)) {
							t.Fatal("stop reason missing")
						}
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("run did not stop")
					}
					time.Sleep(30 * time.Millisecond)
				}
			}
			want := int32(1)
			if event == "switch" {
				want = 3
			} else if event == "unavailable" || event == "rotate" || event == "missing" {
				want = 2
				_, history := fingerprintHistoryAt(t, peer, work, "error")
				if len(history.Questions) != 2 || history.Questions[1].Sent || history.Questions[1].Status != "target_invalid" {
					t.Fatal("invalid target used for a subsequent question")
				}
			}
			if event != "disable" && !releaseRequest(t, owner, "", 200).Enabled {
				t.Fatal("old release invalidation affected the replacement")
			}
			if calls.Load() != want {
				t.Fatalf("%s: sent %d, want %d", event, calls.Load(), want)
			}
		})
	}
}

func TestFingerprintReleaseStopDuringScoreMySQL(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	owner, peer, work, _ := startFingerprintFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return testFingerprintResult(), nil
	})
	waitFingerprintRequest(t, started)
	releaseRequest(t, owner, `{"action":"disable"}`, 200)
	close(release)
	run, result := fingerprintHistoryAt(t, peer, work, "error")
	if !strings.Contains(valueOrEmpty(run.Error), "停用") || len(result.Ranking) != 0 || result.RequestedMatch != "" {
		t.Fatal("late score bypassed emergency stop")
	}
}

func TestFingerprintReleaseDisableAcrossEntriesMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	owner, peer, db := testNodePair(t)
	first := releaseFixture(t, "v1")
	alias := first
	alias.Version = "alias"
	verifyBuiltinFixture(t, owner, first)
	verifyBuiltinFixture(t, peer, alias)
	prior, err := owner.currentConfig()
	if err != nil {
		t.Fatal(err)
	}
	if releaseRequest(t, owner, `{"action":"disable"}`, 200).Enabled {
		t.Fatal("disable did not apply locally")
	}
	if !releaseRequest(t, peer, "", 200).Enabled {
		t.Fatal("remote stop applied before sync")
	}
	// An administrator on a stale node must not undo the emergency stop.
	releaseRequest(t, peer, `{"action":"resume"}`, http.StatusConflict)
	restart := func() *store {
		t.Helper()
		fresh, err := startTestStoreOnNode(t, db, owner.target, bytes.Repeat([]byte{73}, 32), "restarted")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(fresh.close)
		return fresh
	}
	fresh := restart()
	verifyBuiltinFixture(t, fresh, first)
	if releaseRequest(t, fresh, "", 200).Enabled {
		t.Fatal("startup ignored the emergency stop")
	}
	fresh.close()
	syncPeer := configClient(t, peer)
	syncPeer(syncURL, "{}", 200)
	if releaseRequest(t, peer, "", 200).Enabled {
		t.Fatal("sync did not load emergency stop")
	}
	if !releaseRequest(t, owner, `{"action":"resume"}`, 200).Enabled || releaseRequest(t, peer, "", 200).Enabled {
		t.Fatal("resume did not respect local configuration")
	}
	syncPeer(syncURL, "{}", 200)
	if releaseRequest(t, owner, `{"action":"revoke","version":"v1"}`, 200).Enabled || !releaseRequest(t, peer, "", 200).Enabled {
		t.Fatal("revoke should only apply to the writing node until sync")
	}
	syncPeer(syncURL, "{}", 200)
	if releaseRequest(t, peer, "", 200).Enabled || releaseRequest(t, peer, `{"action":"resume"}`, 200).Enabled {
		t.Fatal("renamed revoked content became available")
	}
	fresh = restart()
	if fresh.verifyFingerprintBuiltin(alias) == nil || releaseRequest(t, fresh, "", 200).Enabled {
		t.Fatal("restart accepted a revoked alias")
	}
	if !prior.release.enabled || prior.release.revoked[first.Digest] {
		t.Fatal("mutated a previously published configuration")
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM model_fingerprint_releases WHERE revoked").Scan(&count); err != nil || count != 2 {
		t.Fatal("digest revocation not persisted")
	}
}

func TestFingerprintReleaseVersionEvidenceMySQL(t *testing.T) {
	parallelDatabaseTest(t)
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	fpToggle(t, one, true)
	configClient(t, two)(syncURL, "{}", 200)
	two.queueMu.Lock()
	two.fingerprintCatalogMu.Lock()
	two.fingerprintPackage.Version = "replacement"
	two.fingerprintCatalogMu.Unlock()
	two.queueMu.Unlock()

	for i, node := range []*store{one, two} {
		row := fingerprintManualSampler(t, node, node, db, target)(i+1, 1)
		if row.Avoiding || row.Mismatches != 1 {
			t.Fatal("mismatches from different releases were combined")
		}
	}
	closed := fingerprintManualSampler(t, two, two, db, target)(3, 1)
	if !closed.Avoiding || closed.AffectingRunID == 0 {
		t.Fatal("same-release evidence did not take effect")
	}
	verifyBuiltinFixture(t, two, releaseFixture(t, "upgraded"))
	if row := fpOverview(t, two).Targets[0]; !row.Avoiding || row.AffectingRunID != closed.AffectingRunID {
		t.Fatal("upgrading the catalog lifted an existing restriction")
	}
}
