package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"testing"

	"relaygauge/internal/responses"
)

func fingerprintRelaySync(t *testing.T, peer *store, target detectionTarget) (string, func(string)) {
	t.Helper()
	connections, err := peer.listRelayConnections()
	if err != nil || len(connections) != 1 {
		t.Fatal("missing relay fixture")
	}
	c := connections[0]
	original, err := peer.lookupGroupKey(target.StationID, target.GroupID, c.BaseURL)
	if err != nil {
		t.Fatal("missing fixture credential")
	}
	return original, func(key string) {
		t.Helper()
		group, err := peer.saveRelayGroup(t.Context(), relayGroupInput{
			ConnectionID: c.ID, Revision: c.Revision, RemoteID: c.Name, RemoteKeyID: c.Name + "-id",
			Name: c.Name, Model: target.Model, Models: []string{target.Model, "gpt-5.4"},
			APIKey: key, Multiplier: 1, StableID: true,
		})
		if err != nil || group.ID != target.GroupID {
			t.Fatal("resync failed or replaced group")
		}
	}
}

func TestFingerprintTransientTargetLossMySQL(t *testing.T) {
	for _, stage := range []string{"preflight", "authorize"} {
		t.Run(stage, func(t *testing.T) {
			var check func(context.Context, fingerprintTask) error
			var attempts, other atomic.Int32
			owner, peer, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
				var result fingerprintResult
				if task.Model == "gpt-5.4" {
					if other.Add(1) == 1 {
						return result, errors.New("ordinary sampling failure")
					}
					return syntheticFingerprint(false), nil
				}
				if attempts.Add(1) > 1 {
					return syntheticFingerprint(true), nil
				}
				if stage == "authorize" {
					if err := task.authorize(ctx, 1); err != nil {
						return result, err
					}
					result.Questions = testFingerprintResult().Questions[:1]
					task.progress(result)
				}
				if !errors.Is(check(ctx, task), errRelayGroupUnavailable) {
					t.Error("target loss was not detected")
				}
				// Sampling may replace the original error before finalization.
				return result, errors.New("sampling stopped")
			})
			check = func(ctx context.Context, task fingerprintTask) error {
				setUnavailable := func(value bool) {
					if _, err := db.ExecContext(ctx, `UPDATE relay_group_bindings SET unavailable=? WHERE group_id=?`, value, target.GroupID); err != nil {
						t.Error("could not change fixture availability")
					}
				}
				setUnavailable(true)
				defer setUnavailable(false) // Restore before the runner returns.
				if stage == "preflight" {
					return owner.validateFingerprintTask(task)
				}
				return task.authorize(ctx, 2)
			}
			in := fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe00012", Rounds: 3, Confirmed: true,
				Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model},
					{StationID: target.StationID, GroupID: target.GroupID, Model: "gpt-5.4"}}}
			batch, err := owner.startFingerprintBatch(in)
			if err != nil {
				t.Fatal(err)
			}
			waitFingerprintStatus(t, db, batch.RunIDs[5], "success")
			if replay, err := peer.startFingerprintBatch(in); err != nil || !slices.Equal(replay.RunIDs, batch.RunIDs) {
				t.Fatal("replay did not preserve the original rounds")
			}
			if attempts.Load() != 1 || other.Load() != 3 {
				t.Fatalf("started %d rounds for invalid target and %d for ordinary failure; want 1 and 3", attempts.Load(), other.Load())
			}
			page, err := peer.fingerprintHistory(fingerprintHistoryQuery{BatchID: batch.BatchID, Model: target.Model})
			if err != nil || len(page.Runs) != 3 || page.Runs[2].Status != "error" {
				t.Fatal("missing failed round or queued history")
			}
			for _, run := range page.Runs[:2] {
				var decision fingerprintDecision
				if run.Status != "error" || run.StartedAt != nil || run.FinishedAt == nil || string(run.Result) != "null" ||
					json.Unmarshal(run.Decision, &decision) != nil || decision.Verdict != "ignored" || decision.Reason == "" {
					t.Fatal("stopped round must be unstarted, uncharged and ignored")
				}
			}
			var result fingerprintResult
			if stage == "authorize" && (json.Unmarshal(page.Runs[2].Result, &result) != nil || len(result.Questions) != 1 || !result.Questions[0].Sent || result.Questions[0].InputTokens == nil) {
				t.Fatal("lost usage for the first question")
			}
		})
	}
}

func TestFingerprintManualCredentialRotationMySQL(t *testing.T) {
	completed, resume := make(chan struct{}, 2), make(chan struct{}, 1)
	var authorized atomic.Int32
	one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		var result fingerprintResult
		for i, q := range testFingerprintResult().Questions {
			if err := task.authorize(ctx, i+1); err != nil {
				return result, err
			}
			if n := authorized.Add(1); int(n) != i+1 || n > 2 {
				return result, errors.New("unexpected question or round")
			}
			result.Questions = append(result.Questions, q)
			task.progress(result)
			completed <- struct{}{}
			select {
			case <-resume:
			case <-ctx.Done():
				return result, ctx.Err()
			}
		}
		return result, nil
	})
	defer close(resume)
	original, syncGroup := fingerprintRelaySync(t, two, target)
	if fpOverview(t, one).Policy.Enabled {
		t.Fatal("expected automatic checks to be off")
	}
	batch, err := one.startFingerprintBatch(fingerprintBatchInput{
		SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe00011", Rounds: 3, Confirmed: true,
		Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}},
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFingerprintRequest(t, completed)
	syncGroup(original)
	syncGroup(original)
	resume <- struct{}{}
	waitFingerprintRequest(t, completed)
	syncGroup("fixture-replacement")
	syncGroup(original)
	resume <- struct{}{}
	waitFingerprintStatus(t, db, batch.RunIDs[2], "error")
	page, err := two.fingerprintHistory(fingerprintHistoryQuery{BatchID: batch.BatchID})
	if err != nil || len(page.Runs) != 3 || page.Runs[0].StartedAt != nil || page.Runs[1].StartedAt != nil {
		t.Fatal("stale credential must stop queued rounds before admission")
	}
	if n := authorized.Load(); n != 2 {
		t.Fatalf("authorized %d questions; rotation back to original must stop current and queued rounds", n)
	}
}

func TestFingerprintTerminalOrderMySQL(t *testing.T) {
	for _, tc := range []struct {
		name        string
		interrupt   bool
		cancelFirst bool
	}{
		{"timeout_then_cancel", false, false},
		{"cancel_then_timeout", false, true},
		{"timeout_then_cancel_then_stop", true, false},
		{"cancel_then_stop", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{}, 1)
			var calls atomic.Int32
			one, two, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
				var result fingerprintResult
				if calls.Add(1) != 1 {
					return result, errors.New("unexpected replay")
				}
				if err := task.authorize(ctx, 1); err != nil {
					return result, err
				}
				amount := "0.001"
				result.Questions = testFingerprintResult().Questions[:1]
				result.Questions[0].EstimateUSD = &amount
				task.progress(result)
				if err := task.authorize(ctx, 2); err != nil {
					return result, err
				}
				close(started)
				<-release
				return result, context.Canceled
			})
			defer close(release)
			fpToggle(t, one, true)
			if err := one.recordCodexRequest(fingerprintBusiness(1, target, true)); err != nil {
				t.Fatal(err)
			}
			waitFingerprintRequest(t, started)
			var id int64
			// Both events are in the past. Only the recorded cancellation time
			// relative to the database deadline determines the winning event.
			offset := 1000
			if tc.cancelFirst {
				offset = -1000
			}
			if err := two.transaction(func(ctx context.Context, tx *sql.Tx) error {
				if err := lockGenerationScheduler(ctx, tx); err != nil {
					return err
				}
				var instance string
				if err := tx.QueryRowContext(ctx, `SELECT id,accepted_instance FROM model_fingerprint_runs WHERE status='running' FOR UPDATE`).Scan(&id, &instance); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET started_at=CURRENT_TIMESTAMP(3)-INTERVAL 6 MINUTE WHERE id=?`, id); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO model_fingerprint_cancel_requests(run_id,created_at)
					SELECT id,TIMESTAMPADD(MICROSECOND,total_timeout_ms*1000+?,started_at) FROM model_fingerprint_runs WHERE id=?`, offset, id); err != nil {
					return err
				}
				if tc.interrupt {
					return failInstanceRuns(ctx, tx, instance)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			release <- struct{}{}
			waitFingerprintStatus(t, db, id, "error")
			if _, err := two.fingerprintTick(); err != nil {
				t.Fatal(err)
			}
			view := fpOverview(t, two)
			if calls.Load() != 1 || view.Used != 1 || view.Requests != 1 || view.EstimateUSD != "0.00100000" || len(view.Targets) != 1 {
				t.Fatal("terminal classification replayed a request or lost usage or quota")
			}
			row := view.Targets[0]
			page, err := two.fingerprintHistory(fingerprintHistoryQuery{GroupID: target.GroupID})
			if err != nil || len(page.Runs) != 1 || page.Runs[0].CancelRequested {
				t.Fatal("missing terminal history or pending cancellation")
			}
			run := page.Runs[0]
			if tc.cancelFirst {
				if run.Status != "cancelled" || row.LastVerdict != "ignored" || row.Failures != 0 || row.BackoffMS != 0 {
					t.Error("earlier cancellation must not count as a technical failure")
				}
			} else if valueOrEmpty(run.Error) != "模型指纹运行超时。" || row.LastVerdict != "error" || row.Failures != 1 || row.BackoffMS == 0 {
				t.Error("late cancellation must not suppress timeout backoff")
			}
			var result fingerprintResult
			if tc.interrupt && (json.Unmarshal(run.Result, &result) != nil || !result.SendUnknown || result.EstimateUSD != nil ||
				len(result.Questions) != 2 || result.Questions[1].Status != "send_unknown" || view.UnknownCosts != 1) {
				t.Fatal("interruption lost the uncertain send or treated its cost as known")
			}
		})
	}
}

func TestFingerprintRouteCredentialIdentityMySQL(t *testing.T) {
	var matching atomic.Bool
	one, two, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(matching.Load()), nil
	})
	original, syncGroup := fingerprintRelaySync(t, two, target)
	key, _, err := one.issueCodexKey()
	if err != nil {
		t.Fatal("could not issue fixture client key")
	}
	fpToggle(t, one, true)
	sample := fingerprintManualSampler(t, one, two, db, target)
	check := func(want string, avoiding bool) {
		t.Helper()
		routes, err := one.listResponsesRoutes()
		if err != nil || len(routes) != 1 || len(routes[0].Channels) != 1 {
			t.Fatal("missing route preview")
		}
		upstream, err := two.responsesUpstream(key, target.Model)
		if (!avoiding && err != nil) || (avoiding && !errors.Is(err, responses.ErrQualityUnavailable)) {
			t.Fatal("unexpected strict routing outcome")
		}
		var snapshot codexRouteSnapshot
		if json.Unmarshal([]byte(upstream.RouteReason), &snapshot) != nil || len(snapshot.Channels) != 1 {
			t.Fatal("missing request snapshot")
		}
		for source, c := range map[string]responsesRouteGroup{"preview": routes[0].Channels[0], "snapshot": snapshot.Channels[0]} {
			if c.FingerprintStatus != want || c.FingerprintAvoiding != avoiding {
				t.Errorf("%s: got %q, avoiding=%t; want %q, avoiding=%t", source, c.FingerprintStatus, c.FingerprintAvoiding, want, avoiding)
			}
		}
	}
	sample(1, 1)
	syncGroup(original)
	check("疑似异常，未避让", false)
	syncGroup("fixture-replacement")
	if row := fpOverview(t, one).Targets[0]; row.Mismatches != 0 || row.Avoiding {
		t.Fatal("overview retained an old mismatch")
	}
	check("", false)
	sample(2, 2)
	matching.Store(true)
	row := sample(3, 1)
	check("恢复观察，仍避让", true)
	syncGroup(original)
	if after := fpOverview(t, one).Targets[0]; after.Matches != 0 || !after.Avoiding || after.AffectingRunID != row.AffectingRunID {
		t.Fatal("credential change must reset partial recovery but preserve avoidance")
	}
	check("避让中", true)
}
