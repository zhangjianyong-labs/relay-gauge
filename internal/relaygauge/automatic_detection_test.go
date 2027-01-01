package relaygauge

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestAutomaticDetectionLocalUsage(t *testing.T) {
	now := time.Date(2026, 1, 1, 15, 56, 0, 0, time.UTC)
	rules := detectionRules{validity: 120, cooldown: 15, threshold: 200}
	var a, b detectionUsage
	for _, node := range []*detectionUsage{&a, &b} {
		if !slices.Equal(node.observe(rules, now, true), []string{"first"}) {
			t.Fatal("missing first selection")
		}
		node.completed(now, 0)
		for range 100 {
			if len(node.observe(rules, now.Add(20*time.Minute), false)) != 0 {
				t.Fatal("shared progress")
			}
		}
	}
	for range 99 {
		if len(a.observe(rules, now.Add(21*time.Minute), false)) != 0 {
			t.Fatal("early count")
		}
	}
	if !slices.Equal(a.observe(rules, now.Add(21*time.Minute), false), []string{"count"}) {
		t.Fatal("unique success 200")
	}
	covered := a.successes
	for range 200 {
		a.observe(rules, now.Add(22*time.Minute), false)
	}
	a.completed(now.Add(23*time.Minute), covered)
	if len(a.observe(rules, now.Add(37*time.Minute), true)) != 0 || !slices.Equal(a.observe(rules, now.Add(38*time.Minute), true), []string{"count"}) {
		t.Fatal("lost increments during run or wrong cooldown")
	}
	for range 100 {
		b.observe(rules, now.Add(22*time.Minute), false)
	}
	if !slices.Equal(b.observe(rules, now.Add(120*time.Minute), true), []string{"expired", "count"}) {
		t.Fatal("combined reasons or peer count lost")
	}
}

func TestAutomaticDetectionMigrationDrain(t *testing.T) {
	s := &store{ctx: t.Context()}
	c := &nodeConfig{
		channels:  map[string][]int64{"gpt-5": {2}},
		groups:    map[int64]nodeGroup{2: {stationID: 1}},
		auto:      autoPelicanSettings{Enabled: true, RequestThreshold: 1, CooldownMinutes: 15, ValidityMinutes: 120},
		reminders: reviewReminderSettings{Enabled: true, IntervalMinutes: 5},
	}
	s.config.current.Store(c)
	now := time.Now()
	s.reviews.now = func() time.Time { return now }
	s.scheduleReviewReminder(runTask{id: 3, stationID: 1, groupID: 2, model: "gpt-5"})
	r := responses.RequestRecord{StationID: 1, GroupID: 2, Model: "gpt-5", FinishedAt: now.Add(time.Minute), TotalTokens: codexOverviewTokens(7)}
	s.observeCodexSuccess(r)
	if len(s.reviews.pending) != 1 {
		t.Fatal("missing local review reminder")
	}
	if s.localMigrationBusy() || !s.reviews.pending[0].firstUse.IsZero() {
		t.Fatal("non-CLI success triggered a pelican check or reminder")
	}
	r.CodexCLI = true
	r.TotalTokens = codexOverviewTokens(11)
	s.observeCodexSuccess(r)
	if got := s.rates.snapshot(r.FinishedAt); got.RPM != 2 || got.TPM != "18" {
		t.Fatalf("each client success must count once: %d/%s", got.RPM, got.TPM)
	}
	if s.takeReviewReminder(now.Add(5*time.Minute)) != 3 {
		t.Fatal("CLI success did not activate the local reminder")
	}
	if !s.localMigrationBusy() {
		t.Fatal("migration ignored a waiting detection before queue admission")
	}
	disabled := *c
	disabled.auto.Enabled = false
	s.config.current.Store(&disabled)
	s.submitDetections()
	if s.localMigrationBusy() {
		t.Fatal("retained usage blocked migration after cancellation")
	}
}

func TestAutomaticDetectionBothMySQL(t *testing.T) {
	one, two, db := testNodePair(t)
	first := time.Date(2026, 1, 1, 15, 50, 0, 0, time.UTC)
	clock := func(delta time.Duration) {
		setPelicanTestClock(t, first.Add(delta), one, two)
		one.wakeScheduler()
		two.wakeScheduler()
	}
	clock(0)
	var calls atomic.Int32
	target := pelicanTestTarget(t, one, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writeGenerationStream(w, "<html><svg>fixture</svg></html>")
	})
	starts := make(chan int64, 10)
	for _, n := range []*store{one, two} {
		n.queueMu.Lock()
		n.fingerprintCatalogMu.Lock()
		n.fingerprintPackage = fingerprintPackage{Version: "synthetic", Candidates: []string{"gpt-5", "gpt-5.4"}, Calibrated: true}
		n.fingerprintRunner = func(_ context.Context, t fingerprintTask) (fingerprintResult, error) {
			starts <- t.ID
			return syntheticFingerprint(true), nil
		}
		n.fingerprintCatalogMu.Unlock()
		n.queueMu.Unlock()
	}
	// Default 200-request boundaries are exercised by the usage and owner tests.
	autoSettingsAPI(t, one, `,"auto_pelican_enabled":true,"auto_pelican_pending_limit":false,"auto_pelican_request_threshold":2`)
	policy := fpOverview(t, one).Policy
	policy.Enabled, policy.SuccessThreshold = true, 2
	if err := one.applyFingerprintPolicy(fingerprintPolicyChange{Policy: policy, Confirmed: true}); err != nil {
		t.Fatal(err)
	}
	if err := two.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	wait := func(n *store, count int, reason string) {
		t.Helper()
		select {
		case id := <-starts:
			waitFingerprintStatus(t, db, id, "success")
			var got, owner string
			if err := db.QueryRow("SELECT initiator,accepted_instance FROM model_fingerprint_runs WHERE id=?", id).Scan(&got, &owner); err != nil || got != reason || owner != n.instanceID {
				t.Fatalf("unexpected fingerprint: %s, %v", got, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing fingerprint")
		}
		w := waitPelicanWorks(t, n, count, "success")
		if calls.Load() != int32(count) || !slices.Equal(w.PelicanReasons, []string{reason}) {
			t.Fatalf("wrong pelican count/reason: %d %v", calls.Load(), w.PelicanReasons)
		}
		if w.Endpoint.InstanceID != n.nodeID {
			t.Fatal("pelican history has the wrong accepting node")
		}
		waitDetectionDrain(t, n)
	}
	for i, n := range []*store{one, two} {
		reviewBusinessRequest(t, n, target, 400)
		wait(n, i+1, "first")
	}
	clock(20 * time.Minute)
	for i, n := range []*store{one, two, one, two} {
		r := fingerprintBusiness(i, target, true)
		r.Status, r.FinishedAt = "success", time.Now()
		for range 2 {
			if err := n.recordCodexRequest(r); err != nil {
				t.Fatal(err)
			}
		}
		if i < 2 {
			waitDetectionDrain(t, n)
			if len(starts) > 0 || calls.Load() != 2 || fpOverview(t, n).Targets[0].Successes != 1 {
				t.Fatal("duplicate or cross-node count")
			}
		} else {
			wait(n, i+1, "count")
		}
	}
	clock(140 * time.Minute)
	for _, n := range []*store{one, two} {
		n.submitDetections()
		waitDetectionDrain(t, n)
	}
	if len(starts) != 0 || calls.Load() != 4 {
		t.Fatal("expiry alone started a detection")
	}
	for i, n := range []*store{two, one} {
		reviewBusinessRequest(t, n, target, 400)
		wait(n, i+5, "expired")
	}
}

func TestAutomaticDetectionRestartMySQL(t *testing.T) {
	starts := make(chan fingerprintTask, 4)
	runner := func(_ context.Context, task fingerprintTask) (fingerprintResult, error) {
		starts <- task
		return syntheticFingerprint(true), nil
	}
	one, two, db, target := fingerprintAutoFixture(t, runner)
	now := time.Date(2026, 1, 1, 13, 0, 0, 0, time.UTC)
	fpToggle(t, one, true)
	if err := two.syncConfig(t.Context()); err != nil {
		t.Fatal(err)
	}
	sample := func(n *store, minute int, reason string) {
		t.Helper()
		setPelicanTestClock(t, now.Add(time.Duration(minute)*time.Minute), n)
		reviewBusinessRequest(t, n, target, 400)
		select {
		case task := <-starts:
			if task.live.Source != reason {
				t.Fatalf("got %s instead of %s", task.live.Source, reason)
			}
			waitFingerprintStatus(t, db, task.ID, "success")
		case <-time.After(4 * time.Second):
			t.Fatalf("missing %s", reason)
		}
	}
	sample(one, 0, "first")
	sample(two, 90, "first")
	pkg := one.fingerprintCatalog()
	one.close()
	restarted, err := startTestStoreOnNode(t, db, readTestTarget(t, db), bytes.Repeat([]byte{73}, 32), "node-a")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.close)
	restarted.queueMu.Lock()
	restarted.fingerprintPackage, restarted.fingerprintRunner = pkg, runner
	restarted.queueMu.Unlock()
	setPelicanTestClock(t, now.Add(119*time.Minute), restarted)
	reviewBusinessRequest(t, restarted, target, 400)
	sample(restarted, 120, "expired")
}

func TestAutomaticDetectionObservationCostMySQL(t *testing.T) {
	one, _, db, target := fingerprintAutoFixture(t, nil)
	autoSettingsAPI(t, one, combinedPelicanFields)
	fpToggle(t, one, true)
	reader, meter := meteredFingerprintReader(t, one, db)
	meter.Drain()
	for i := range 100 {
		r := fingerprintBusiness(i, target, true)
		r.Status, r.FinishedAt = "success", time.Now()
		reader.observeCodexSuccess(r)
	}
	if got := meter.Drain().Total; got.SQL != 0 || got.Turns != 0 {
		t.Fatalf("ordinary counting used the database: %+v", got)
	}
	if view := fpOverview(t, reader); len(view.Targets) != 1 || view.Targets[0].Successes != 100 {
		t.Fatal("missing local successful requests")
	}
	fpToggle(t, one, false)
	reader.config.current.Store(one.config.current.Load())
	reader.observeCodexSuccess(countBusinessRecord("disabled", target))
	if view := fpOverview(t, reader); view.Targets[0].Successes != 100 {
		t.Fatal("counted a success while disabled")
	}
}

func TestAutomaticDetectionLocalReview(t *testing.T) {
	s := &store{ctx: t.Context()}
	policy := defaultFingerprintPolicy()
	policy.Enabled = true
	c := &nodeConfig{fingerprint: policy, fingerprintCycle: 1}
	task := fingerprintTask{StationID: 1, GroupID: 2, Model: "gpt-5", cycle: 1}
	task.evidenceIdentity = c.fingerprintIdentity(task.target(), "")
	var mismatch fingerprintDecision
	mismatch.EffectiveRunID = 41
	mismatch.Verdict, mismatch.Mismatches, mismatch.SinceMS = "mismatch", 1, time.Now().UnixMilli()
	c.fpProgress = map[detectionTarget]fingerprintProgress{task.target(): {fingerprintEvidence: mismatch.fingerprintEvidence}}
	s.config.current.Store(c)
	w := fingerprintWrite{runID: 41, target: task.target(), cycle: task.cycle, identity: task.evidenceIdentity, at: time.Now(), decision: mismatch}
	s.observeFingerprintDecision(w)
	var local fingerprintProgress
	s.localFingerprintProgress(task.target(), &local)
	due := local.NextMS
	if due == 0 || !s.localMigrationBusy() {
		t.Fatal("suspected mismatch must schedule a review that blocks migration")
	}
	w.decision = fingerprintDecision{Verdict: "uncertain"}
	s.observeFingerprintDecision(w)
	local.NextMS = 0
	s.localFingerprintProgress(task.target(), &local)
	if local.NextMS != due {
		t.Fatal("inconclusive manual result cancelled the pending review")
	}
	var peer fingerprintProgress
	peer.NextMS = due
	other := &store{ctx: t.Context()}
	other.config.current.Store(c)
	other.localFingerprintProgress(task.target(), &peer)
	if peer.NextMS != 0 {
		t.Fatal("shared history advertised another node's pending review")
	}
	w.decision = fingerprintDecision{Verdict: "match"}
	s.observeFingerprintDecision(w)
	s.localFingerprintProgress(task.target(), &local)
	if local.NextMS != 0 {
		t.Fatal("conclusive match did not cancel pending review")
	}
}
