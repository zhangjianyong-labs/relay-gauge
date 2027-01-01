package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
)

// Inject at the MySQL boundary, after the server really committed. The other
// node and the independent history reader keep their original connections.
type reviewFault struct {
	driver.Connector
	loseTerminal  atomic.Bool
	failCheck     atomic.Bool
	checks        atomic.Int32
	afterTerminal func()
	admission     string
	attempts      chan string
}

type reviewConn struct {
	dbtraffic.MySQLConn
	f         *reviewFault
	terminal  bool
	admission string
}

func (f *reviewFault) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := f.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &reviewConn{MySQLConn: c.(dbtraffic.MySQLConn), f: f}, nil
}

func (c *reviewConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(q, "INSERT INTO model_fingerprint_runs") && len(args) > 5 && args[5].Value == fpReview {
		c.f.attempts <- args[0].Value.(string)
		if len(c.f.attempts) == 1 {
			c.admission = c.f.admission
		}
		if c.admission == "different owner" {
			args[6].Value = "another-process"
		}
	}
	if (c.admission == "statement" || c.admission == "near expiry") && strings.HasPrefix(q, "INSERT INTO model_fingerprint_evidence") {
		return nil, &mysql.MySQLError{Number: 1213}
	}
	if strings.HasPrefix(q, "UPDATE model_fingerprint_runs SET status=") {
		c.terminal = c.f.loseTerminal.Swap(false)
	}
	return c.MySQLConn.ExecContext(ctx, q, args)
}

func (c *reviewConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(q, "JOIN model_fingerprint_evidence") && strings.Contains(q, "r.accepted_instance=") {
		c.f.checks.Add(1)
		if c.f.failCheck.Swap(false) {
			return nil, context.DeadlineExceeded
		}
	}
	return c.MySQLConn.QueryContext(ctx, q, args)
}

func (c *reviewConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.MySQLConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.terminal = false
	c.admission = ""
	return &reviewTx{tx, c}, nil
}

type reviewTx struct {
	driver.Tx
	c *reviewConn
}

func (tx *reviewTx) Commit() error {
	if tx.c.admission == "rollback" {
		if err := tx.Tx.Rollback(); err != nil {
			return err
		}
		return context.DeadlineExceeded
	}
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.c.admission != "" {
		return context.DeadlineExceeded
	}
	if tx.c.terminal {
		tx.c.f.afterTerminal()
		return context.DeadlineExceeded
	}
	return nil
}

func reviewFaultFixture(t *testing.T, runner fingerprintRunner) (*store, *store, detectionTarget, *reviewFault) {
	t.Helper()
	peer, _, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	fpToggle(t, peer, true)
	settings := preflightTestTarget(t, db)
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr = "unix", settings.Socket
	cfg.DBName, cfg.User, cfg.Passwd = settings.Database, settings.User, settings.Password
	cfg.InterpolateParams, cfg.ParseTime = true, true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := &reviewFault{Connector: connector}
	pool := sql.OpenDB(f)
	t.Cleanup(func() { pool.Close() })
	owner, err := startTestStoreOnNode(t, pool, readTestTarget(t, db), bytes.Repeat([]byte{73}, 32), "review-owner")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.close)
	owner.queueMu.Lock()
	owner.fingerprintPackage, owner.fingerprintRunner = peer.fingerprintCatalog(), runner
	owner.queueMu.Unlock()
	return owner, peer, target, f
}

func reviewRound(t *testing.T, s *store, target detectionTarget, seq int) int64 {
	t.Helper()
	accepted, err := s.startFingerprintBatch(fingerprintBatchInput{SubmissionID: fmt.Sprintf("ad00ff18-ec46-49ee-b9e2-5b6cbbe0%04d", seq), Rounds: 1,
		Targets: []fingerprintSelection{{StationID: target.StationID, GroupID: target.GroupID, Model: target.Model}}})
	if err != nil {
		t.Fatal(err)
	}
	return accepted.RunIDs[0]
}

func waitReviewIdle(t *testing.T, s *store) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(s.localDetections()["fingerprints"].([]fingerprintRunView)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("fingerprint still pending")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFingerprintReviewLostTerminalMySQL(t *testing.T) {
	var calls atomic.Int32
	var owner *store
	owner, peer, target, f := reviewFaultFixture(t, func(_ context.Context, task fingerprintTask) (fingerprintResult, error) {
		n := calls.Add(1)
		record := fingerprintBusiness(int(n), task.target(), true)
		record.Status = "success"
		owner.observeCodexSuccess(record)
		return syntheticFingerprint(n == 2), nil
	})
	lost, release := make(chan struct{}, 2), make(chan struct{}, 2)
	f.afterTerminal = func() {
		lost <- struct{}{}
		select {
		case <-release:
		case <-owner.ctx.Done():
		}
	}
	for index, wantChecks := range []int32{1, 4, 4} {
		seq := index + 1
		f.loseTerminal.Store(seq <= 2)
		id := reviewRound(t, owner, target, seq)
		if seq <= 2 {
			select {
			case <-lost:
			case <-time.After(5 * time.Second):
				t.Fatal("missing terminal commit")
			}
			reviewRound(t, peer, target, 100+seq)
			waitReviewIdle(t, peer)
			// The second result can only be confirmed by manual synchronization.
			f.failCheck.Store(seq == 2)
			release <- struct{}{}
			if seq == 2 {
				// A matching verdict with a foreign round number cannot settle
				// this process's pending write. Restore it for the next sync.
				setRound := func(round int64) {
					t.Helper()
					if _, err := peer.db.ExecContext(t.Context(), "UPDATE model_fingerprint_evidence SET decision=JSON_SET(decision,'$.last_run_id',?) WHERE run_id=?", round, id); err != nil {
						t.Fatal(err)
					}
				}
				setRound(id + 1)
				if owner.syncConfig(t.Context()) == nil {
					t.Fatal("accepted another round's evidence")
				}
				setRound(id)
			}
			for range 2 {
				if err := owner.syncConfig(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		}
		waitReviewIdle(t, owner)
		if f.checks.Load() != wantChecks {
			t.Fatalf("round %d: terminal confirmation count %d", seq, f.checks.Load())
		}
		row := fpOverview(t, owner).Targets[0]
		if row.EffectiveRunID != id || row.Mismatches != seq%2 || row.Avoiding || (row.NextMS != 0) != (seq != 2) || row.Successes != 1 || row.LastValidMS == 0 || calls.Load() != int32(seq) {
			t.Errorf("round %d: effective=%d mismatches=%d closed=%t review=%t successes=%d calls=%d", seq, row.EffectiveRunID, row.Mismatches, row.Avoiding, row.NextMS != 0, row.Successes, calls.Load())
		}
	}
}

func TestFingerprintReviewStaleMySQL(t *testing.T) {
	for _, tc := range []string{"policy reset in queue", "window expired in queue", "reset before first question"} {
		t.Run(tc, func(t *testing.T) {
			var blocker int64
			var sent, started atomic.Int32
			held, release := make(chan struct{}), make(chan struct{})
			owner, _, db, target := fingerprintAutoFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
				if task.GroupID == blocker || task.live.Source == fpReview && tc == "reset before first question" {
					close(held)
					select {
					case <-release:
					case <-ctx.Done():
						return fingerprintResult{}, ctx.Err()
					}
				}
				if task.live.Source == fpReview {
					started.Add(1)
					if err := task.authorize(ctx, 1); err != nil {
						return fingerprintResult{}, err
					}
					sent.Add(1)
				}
				return syntheticFingerprint(task.GroupID == blocker), nil
			})
			blocker = saveCodexFixtureGroup(t, owner, "busy", target.Model)
			owner.queueMu.Lock()
			owner.fingerprintSlots = 1
			owner.queueMu.Unlock()
			fpToggle(t, owner, true)
			reviewRound(t, owner, target, 1)
			waitReviewIdle(t, owner)
			first := fpOverview(t, owner).Targets[0]
			if first.NextMS == 0 || first.EffectiveVerdict != "mismatch" || first.EffectiveRunID == 0 {
				t.Fatal("missing mismatch or review deadline")
			}
			queued := tc != "reset before first question"
			if queued {
				var station int64
				if err := db.QueryRowContext(t.Context(), "SELECT station_id FROM station_groups WHERE id=?", blocker).Scan(&station); err != nil {
					t.Fatal(err)
				}
				reviewRound(t, owner, detectionTarget{station, blocker, target.Model}, 2)
			}
			setPelicanTestClock(t, time.UnixMilli(first.NextMS+1), owner)
			owner.wakeScheduler()
			select {
			case <-held:
			case <-time.After(5 * time.Second):
				t.Fatal("missing blocked round")
			}
			var review int64
			for deadline := time.Now().Add(4 * time.Second); review == 0; time.Sleep(time.Millisecond) {
				for _, row := range owner.localDetections()["fingerprints"].([]fingerprintRunView) {
					if row.Source == fpReview && (row.Status == "queued") == queued {
						review = row.ID
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("missing pending review")
				}
			}
			if tc == "window expired in queue" {
				setPelicanTestClock(t, time.UnixMilli(first.SinceMS).Add(24*time.Hour), owner)
			} else {
				p := fpOverview(t, owner).Policy
				p.ConfidencePercent++
				if err := owner.applyFingerprintPolicy(fingerprintPolicyChange{Policy: p, Confirmed: true}); err != nil {
					t.Fatal(err)
				}
			}
			before := fpOverview(t, owner).Targets[0]
			close(release)
			waitReviewIdle(t, owner)
			if sent.Load() != 0 || queued && started.Load() != 0 || !queued && started.Load() != 1 {
				t.Fatalf("stale review started=%d sent=%d", started.Load(), sent.Load())
			}
			waitFingerprintStatus(t, db, review, "error")
			after := fpOverview(t, owner).Targets[0]
			if after.Avoiding || after.NextMS != 0 || after.Failures != 0 || after.LastValidMS != first.LastValidMS ||
				after.BackoffMS != before.BackoffMS || after.EffectiveRunID != before.EffectiveRunID || after.EffectiveVerdict != before.EffectiveVerdict {
				t.Fatal("expired review changed the local decision or backoff")
			}
		})
	}
}

func TestFingerprintReviewAdmissionMySQL(t *testing.T) {
	for _, tc := range []struct {
		fault            string
		attempts, checks int
		send             bool
	}{
		{"statement", 2, 0, true},
		{"near expiry", 1, 0, false},
		{"rollback", 2, 1, true},
		{"lost receipt", 1, 1, true},
		{"different owner", 1, 1, false},
		{"check failed", 1, 1, false},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			var sent atomic.Int32
			owner, _, target, f := reviewFaultFixture(t, func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
				if task.live.Source == fpReview {
					if err := task.authorize(ctx, 1); err != nil {
						return fingerprintResult{}, err
					}
					sent.Add(1)
				}
				return syntheticFingerprint(false), nil
			})
			reviewRound(t, owner, target, 1)
			waitReviewIdle(t, owner)
			f.attempts, f.admission = make(chan string, 8), tc.fault
			f.failCheck.Store(tc.fault == "check failed")
			now := func() time.Time { return time.Now().Add(5 * time.Minute) }
			if tc.fault == "near expiry" {
				since := fpOverview(t, owner).Targets[0].SinceMS
				now = func() time.Time { return time.UnixMilli(since).Add(24*time.Hour - time.Millisecond) }
			}
			owner.queueMu.Lock()
			owner.detections.clock = now
			owner.queueMu.Unlock()
			start := time.Now()
			owner.wakeScheduler()
			for len(f.attempts) < tc.attempts && time.Since(start) < 4*time.Second {
				time.Sleep(10 * time.Millisecond)
			}
			waitReviewIdle(t, owner)
			if n := len(f.attempts); n != tc.attempts || int(f.checks.Load()) != tc.checks {
				t.Fatalf("attempts=%d checks=%d", n, f.checks.Load())
			}
			if tc.attempts == 2 && (<-f.attempts != <-f.attempts || time.Since(start) < time.Second) {
				t.Fatal("retry changed submission or skipped backoff")
			}
			row := fpOverview(t, owner).Targets[0]
			if row.NextMS != 0 || row.Avoiding != tc.send || sent.Load() > 1 || (sent.Load() == 1) != tc.send {
				t.Fatalf("review pending=%t closed=%t sent=%d", row.NextMS != 0, row.Avoiding, sent.Load())
			}
		})
	}
}
