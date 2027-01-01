package relaygauge

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFingerprintRequestUnactivatedCatalogMySQL(t *testing.T) {
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	fpToggle(t, one, true)
	batch, err := one.startFingerprintBatch(fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe01234", Rounds: 1, Confirmed: true, Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}}})
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[0], "success")
	// The SQL status becomes visible before commitConfig publishes the
	// owner's in-memory progress. Wait for that writer to finish.
	one.config.mu.Lock()
	one.config.mu.Unlock()
	before := fpOverview(t, one).Targets[0]
	if before.Mismatches != 1 || before.LastValidMS == 0 {
		t.Fatal("missing valid first mismatch")
	}
	// The peer has a different local release and has not synchronized the new settings.
	two.queueMu.Lock()
	two.fingerprintCatalogMu.Lock()
	two.fingerprintPackage.Version = "next"
	two.fingerprintPackage.Digest = strings.Repeat("a", 64)
	two.fingerprintCatalogMu.Unlock()
	two.queueMu.Unlock()
	if err := two.recordCodexRequest(countBusinessRecord("unactivated", target)); err != nil {
		t.Fatal(err)
	}
	after := fpOverview(t, one).Targets[0]
	if after.Mismatches != 1 || after.LastValidMS != before.LastValidMS || after.Successes != 0 || after.LastUseMS != before.LastUseMS {
		t.Fatal("unactivated peer modified shared evidence or counters")
	}
}

func TestFingerprintRelayResyncMySQL(t *testing.T) {
	started, release := make(chan int64, 1), make(chan struct{})
	one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		started <- task.ID
		select {
		case <-release:
			return syntheticFingerprint(false), nil
		case <-ctx.Done():
			return fingerprintResult{}, ctx.Err()
		}
	})
	configClient(t, two)(syncURL, "{}", 200)
	connections, err := two.listRelayConnections()
	if err != nil || len(connections) != 1 {
		t.Fatal("missing relay fixture")
	}
	c := connections[0]
	original, err := two.lookupGroupKey(target.StationID, target.GroupID, c.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	syncGroup := func(key string) {
		t.Helper()
		group, err := two.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: c.ID, Revision: c.Revision, RemoteID: c.Name, RemoteKeyID: c.Name + "-id", Name: c.Name, Model: target.Model, Models: []string{target.Model, "gpt-5.4"}, APIKey: key, Multiplier: 1, StableID: true})
		if err != nil || group.ID != target.GroupID {
			t.Fatal("resync failed or replaced group")
		}
	}
	fpToggle(t, one, true)
	if err := one.recordCodexRequest(fingerprintBusiness(1, target, true)); err != nil {
		t.Fatal(err)
	}
	var run int64
	select {
	case run = <-started:
	case <-time.After(6 * time.Second):
		t.Fatal("first selection did not start a check")
	}
	syncGroup(original)
	close(release)
	waitFingerprintStatus(t, db, run, "success")
	page, err := one.fingerprintHistory(fingerprintHistoryQuery{})
	var d fingerprintDecision
	if err != nil || len(page.Runs) != 1 || json.Unmarshal(page.Runs[0].Decision, &d) != nil || d.Verdict != "mismatch" {
		t.Fatal("same credential prevented adoption of in-flight evidence")
	}
	first := fpOverview(t, one).Targets[0]
	if first.Mismatches != 1 || first.LastValidMS == 0 {
		t.Fatal("missing first mismatch")
	}
	syncGroup(original)
	same := fpOverview(t, one).Targets[0]
	if same.Mismatches != 1 || same.LastValidMS != first.LastValidMS || same.NextMS != first.NextMS {
		t.Fatal("same credential cleared evidence or validity")
	}
	syncGroup("fixture-replacement")
	configClient(t, one)(syncURL, "{}", 200)
	changed := fpOverview(t, one).Targets[0]
	if changed.Mismatches != 0 || changed.LastValidMS != 0 || changed.NextMS != 0 {
		t.Fatal("actual credential change kept old evidence")
	}
	if key, err := one.lookupGroupKey(target.StationID, target.GroupID, c.BaseURL); err != nil || key != "fixture-replacement" {
		t.Fatal("replacement credential not saved")
	}
}

func TestFingerprintGroupResaveMySQL(t *testing.T) {
	one, db := openRelayTestStore(t)
	in := StationInput{Name: "local", BaseURL: "https://local.fixture.example", Groups: []GroupInput{{Name: "manual", Model: "gpt-5", Models: []string{"gpt-5"}, Multiplier: 1, APIKey: "fixture-original"}}}
	result, err := one.saveStation(in)
	if err != nil {
		t.Fatal(err)
	}
	station := result.(stationView)
	in.ID = &station.ID
	in.Groups[0].ID = station.Groups[0].ID
	one.queueMu.Lock()
	one.fingerprintCatalogMu.Lock()
	one.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{"gpt-5", "gpt-5.4"}, Calibrated: true}
	one.fingerprintCatalogMu.Unlock()
	one.fingerprintRunner = func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	}
	one.queueMu.Unlock()
	fpToggle(t, one, true)
	batch, err := one.startFingerprintBatch(fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe01234", Rounds: 1, Confirmed: true, Targets: []fingerprintSelection{{StationID: station.ID, GroupID: station.Groups[0].ID, Model: "gpt-5"}}})
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintStatus(t, db, batch.RunIDs[0], "success")
	before := fpOverview(t, one).Targets[0]
	if before.Mismatches != 1 || before.LastValidMS == 0 {
		t.Fatal("missing first mismatch")
	}
	if _, err := one.saveStation(in); err != nil {
		t.Fatal(err)
	}
	if after := fpOverview(t, one).Targets[0]; after.Mismatches != 1 || after.LastValidMS != before.LastValidMS {
		t.Fatal("resaving same key cleared local evidence")
	}
	in.Groups[0].APIKey = "fixture-replacement"
	if _, err := one.saveStation(in); err != nil {
		t.Fatal(err)
	}
	if after := fpOverview(t, one).Targets[0]; after.Mismatches != 0 || after.LastValidMS != 0 {
		t.Fatal("changed key retained local evidence")
	}
	// An unreadable external change must not overwrite the published configuration.
	if _, err := db.ExecContext(t.Context(), `UPDATE station_group_secrets SET ciphertext='broken' WHERE group_id=?`, in.Groups[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := one.saveStation(in); err == nil {
		t.Fatal("overwrote an unreadable external change")
	}
	c, err := one.currentConfig()
	if err != nil || c.groups[in.Groups[0].ID].key != in.Groups[0].APIKey {
		t.Fatal("lost the last published credential")
	}
}
