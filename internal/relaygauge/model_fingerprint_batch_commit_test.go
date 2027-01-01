package relaygauge

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-sql-driver/mysql"

	"relaygauge/internal/dbtraffic"
)

// Lose only the receipt for a batch creation on the ordinary pool. The
// dedicated session, history reader and peer still talk to the real database.
type fingerprintBatchFault struct {
	driver.Connector
	writes, reads        atomic.Int32
	failNextRead         atomic.Bool
	rejectLink, rollback bool
	afterCommit          func()
}

type fingerprintBatchConn struct {
	dbtraffic.MySQLConn
	fault *fingerprintBatchFault
	batch bool
}

func (f *fingerprintBatchFault) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := f.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &fingerprintBatchConn{MySQLConn: c.(dbtraffic.MySQLConn), fault: f}, nil
}

func (c *fingerprintBatchConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(q, "INSERT INTO model_fingerprint_runs") {
		c.batch = true
		c.fault.writes.Add(1)
	}
	if strings.HasPrefix(q, "INSERT INTO model_fingerprint_batch_runs") && c.fault.rejectLink {
		return nil, context.DeadlineExceeded
	}
	return c.MySQLConn.ExecContext(ctx, q, args)
}

func (c *fingerprintBatchConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(q, "FROM model_fingerprint_batch_runs") {
		c.fault.reads.Add(1)
		if c.fault.failNextRead.Swap(false) {
			return nil, context.DeadlineExceeded
		}
	}
	return c.MySQLConn.QueryContext(ctx, q, args)
}

func (c *fingerprintBatchConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.MySQLConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.batch = false
	return &fingerprintBatchTx{tx, c}, nil
}

type fingerprintBatchTx struct {
	driver.Tx
	c *fingerprintBatchConn
}

func (tx *fingerprintBatchTx) Commit() error {
	if !tx.c.batch {
		return tx.Tx.Commit()
	}
	f := tx.c.fault
	if f.rollback {
		if err := tx.Tx.Rollback(); err != nil {
			return err
		}
		return driver.ErrBadConn
	}
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if f.afterCommit != nil {
		f.afterCommit()
	}
	return context.DeadlineExceeded
}

func TestFingerprintBatchUncertainCommitMySQL(t *testing.T) {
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
	fault := &fingerprintBatchFault{Connector: connector}
	pool := sql.OpenDB(fault)
	defer pool.Close()
	owner, err := startTestStoreOnNode(t, pool, target, key, "owner")
	if err != nil {
		t.Fatal(err)
	}
	defer owner.close()
	peer, err := startTestStoreOnNode(t, db, target, key, "peer")
	if err != nil {
		t.Fatal(err)
	}
	defer peer.close()
	station, err := owner.saveStation(StationInput{Name: "fixture", BaseURL: "https://example.test", Groups: []GroupInput{
		{Name: "sample", Model: "gpt-5-mini", Models: []string{"gpt-5-mini"}, APIKey: "fixture"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	view := station.(stationView)
	in := fingerprintBatchInput{SubmissionID: "ad00ff18-ec46-49ee-b9e2-5b6cbbe00018", Rounds: 1,
		Targets: []fingerprintSelection{{StationID: view.ID, GroupID: view.Groups[0].ID, Model: "gpt-5-mini"}}}
	var calls atomic.Int32
	release := make(chan struct{})
	owner.queueMu.Lock()
	owner.fingerprintPackage = testFingerprintPackage()
	owner.fingerprintRunner = func(ctx context.Context, task fingerprintTask) (fingerprintResult, error) {
		calls.Add(1)
		select {
		case <-release:
			return testFingerprintResult(), nil
		case <-ctx.Done():
			return fingerprintResult{}, ctx.Err()
		}
	}
	owner.queueMu.Unlock()
	localRuns := func(s *store) []fingerprintRunView {
		return s.localDetections()["fingerprints"].([]fingerprintRunView)
	}

	t.Run("statement failed before commit", func(t *testing.T) {
		fault.rejectLink = true
		defer func() { fault.rejectLink = false }()
		_, err := owner.startFingerprintBatch(in)
		if err != context.DeadlineExceeded || fault.writes.Load() != 1 || fault.reads.Load() != 1 || len(localRuns(owner)) != 0 {
			t.Fatal("failed statement mistaken for uncertain commit", err)
		}
		var residual int
		if err := db.QueryRowContext(t.Context(), `SELECT (SELECT COUNT(*) FROM model_fingerprint_runs) +
			(SELECT COUNT(*) FROM model_fingerprint_evidence) + (SELECT COUNT(*) FROM model_fingerprint_batch_runs)`).Scan(&residual); err != nil || residual != 0 {
			t.Fatalf("link failure left %d rows: %v", residual, err)
		}
	})
	t.Run("verification unavailable", func(t *testing.T) {
		fault.writes.Store(0)
		fault.afterCommit = func() { fault.failNextRead.Store(true) }
		defer func() { fault.afterCommit = nil }()
		for range 2 {
			if _, err := owner.startFingerprintBatch(in); err == nil || !strings.Contains(err.Error(), "待核实") {
				t.Fatal("unverified submission reported as accepted", err)
			}
		}
		history, err := peer.fingerprintHistory(fingerprintHistoryQuery{BatchID: in.SubmissionID})
		if err != nil || len(history.Runs) != 1 || history.Runs[0].Status != "queued" || fault.writes.Load() != 1 ||
			len(localRuns(owner)) != 0 || calls.Load() != 0 {
			t.Fatal("unverified batch rewritten or sampled", err)
		}
	})
	// An identical first round is insufficient. Corrupt just one fact
	// after COMMIT and before verification, using the independent session.
	const update = `UPDATE model_fingerprint_runs r JOIN model_fingerprint_batch_runs b ON b.run_id=r.id SET `
	const second = ` WHERE b.batch_id=? AND b.round_number=2`
	for i, tc := range []struct{ name, change string }{
		{"rollback", ""},
		{"other node", update + `r.sampling_egress_json=JSON_SET(r.sampling_egress_json,'$.instance_id','peer')` + second},
		{"other process", update + `r.accepted_instance='previous'` + second},
		{"terminal", update + `r.status='error'` + second},
		{"missing member", `DELETE FROM model_fingerprint_batch_runs WHERE batch_id=? AND round_number=2`},
		{"wrong target", update + `r.model='gpt-5'` + second},
		{"wrong round", update + `b.round_number=1` + second},
		{"wrong run", update + `r.id=1000,b.run_id=1000` + second},
		{"different submission", `UPDATE model_fingerprint_runs SET submission_id=UUID() WHERE submission_id=?`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := in
			input.SubmissionID = fmt.Sprintf("ad00ff18-ec46-49ee-b9e2-%012d", i)
			input.Rounds, input.Confirmed = 2, true
			fault.writes.Store(0)
			fault.reads.Store(0)
			fault.rollback = tc.change == ""
			fault.afterCommit = func() {
				result, err := db.ExecContext(t.Context(), tc.change, input.SubmissionID)
				if err != nil {
					t.Error(err)
					return
				}
				if n, err := result.RowsAffected(); err != nil || n == 0 {
					t.Error("fault not injected")
				}
			}
			defer func() { fault.rollback, fault.afterCommit = false, nil }()
			if _, err := owner.startFingerprintBatch(input); err != errFingerprintBatchUnverified {
				t.Fatal("accepted an unverified batch", err)
			}
			if fault.writes.Load() != 1 || fault.reads.Load() != 2 || len(localRuns(owner)) != 0 || calls.Load() != 0 {
				t.Fatal("replayed or partially dispatched an unverified batch")
			}
			if fault.rollback {
				history, err := peer.fingerprintHistory(fingerprintHistoryQuery{BatchID: input.SubmissionID})
				if err != nil || len(history.Runs) != 0 {
					t.Fatal("rolled back submission left a batch", err)
				}
			}
		})
	}
	in.SubmissionID = "ad00ff18-ec46-49ee-b9e2-5b6cbbe00019"
	fault.writes.Store(0)
	accepted, err := owner.startFingerprintBatch(in)
	retry, retryErr := owner.startFingerprintBatch(in)
	remote, remoteErr := peer.startFingerprintBatch(in)
	history, historyErr := peer.fingerprintHistory(fingerprintHistoryQuery{BatchID: in.SubmissionID})
	if historyErr != nil || len(history.Runs) != 1 || history.Runs[0].Status != "queued" {
		t.Fatal("expected a committed queued run", historyErr)
	}
	local := localRuns(owner)
	if err != nil || retryErr != nil || remoteErr != nil || !reflect.DeepEqual(retry, accepted) || !reflect.DeepEqual(remote, accepted) ||
		len(accepted.RunIDs) != 1 || accepted.RunIDs[0] != history.Runs[0].ID || len(local) != 1 || local[0].ID != accepted.RunIDs[0] ||
		len(localRuns(peer)) != 0 || fault.writes.Load() != 1 {
		t.Fatalf("committed batch: first=%v retry=%v peer=%v queued locally=%d writes=%d", err, retryErr, remoteErr, len(local), fault.writes.Load())
	}
	close(release)
	waitFingerprintStatus(t, db, accepted.RunIDs[0], "success")
	if again, err := owner.startFingerprintBatch(in); err != nil || !reflect.DeepEqual(again, accepted) || calls.Load() != 1 || fault.writes.Load() != 1 {
		t.Fatalf("completed replay: err=%v calls=%d writes=%d", err, calls.Load(), fault.writes.Load())
	}
}
