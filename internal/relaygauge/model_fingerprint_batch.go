package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
)

type fingerprintGroup struct {
	StationID int64    `json:"station_id"`
	GroupID   int64    `json:"group_id"`
	Models    []string `json:"models"`
}

// The catalogue is an aid to selection, not a requirement to route traffic.
// No probing or model requests are made while preparing a selection.
func (s *store) fingerprintTargets() ([]fingerprintGroup, error) {
	targets := []fingerprintGroup{}
	c, err := s.currentConfig()
	if err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(c.stations)) {
		if _, err := s.configEgressNode(c, id); err != nil {
			continue
		}
		for _, view := range c.stations[id].Groups {
			g := c.groups[view.ID]
			if !g.active || g.key == "" || g.RelayUnavailable {
				continue
			}
			models := filterGPTModels(slices.Clone(g.Models))
			if models == nil {
				models = []string{}
			}
			targets = append(targets, fingerprintGroup{StationID: id, GroupID: g.ID, Models: models})
		}
	}
	return targets, nil
}

type fingerprintSelection struct {
	StationID      int64  `json:"station_id"`
	GroupID        int64  `json:"group_id"`
	Model          string `json:"model"`
	OutsideCatalog bool   `json:"outside_catalog"`
}

type fingerprintBatchInput struct {
	SubmissionID string                 `json:"submission_id"`
	Targets      []fingerprintSelection `json:"targets"`
	Rounds       int                    `json:"rounds"`
	Confirmed    bool                   `json:"confirmed"`
}

type fingerprintBatch struct {
	BatchID string  `json:"batch_id"`
	RunIDs  []int64 `json:"run_ids"`
}

func (in *fingerprintBatchInput) normalize() error {
	if !validFingerprintSubmissionID(in.SubmissionID) || in.Rounds < 1 || in.Rounds > 3 || len(in.Targets) == 0 {
		return validationError("请指定检测目标、有效提交编号和 1～3 轮检测。")
	}
	in.SubmissionID = strings.ToLower(in.SubmissionID)
	seen := make(map[fingerprintSelection]int)
	targets := make([]fingerprintSelection, 0, len(in.Targets))
	for _, target := range in.Targets {
		if target.StationID <= 0 || target.GroupID <= 0 {
			return validationError("分组编号无效。")
		}
		if err := validateGPTModel(target.Model); err != nil {
			return err
		}
		key := target
		key.OutsideCatalog = false
		if index, ok := seen[key]; ok {
			targets[index].OutsideCatalog = targets[index].OutsideCatalog || target.OutsideCatalog
			continue
		}
		seen[key] = len(targets)
		targets = append(targets, target)
	}
	if len(targets) > 100 {
		return validationError("一次最多检测 100 个组合。")
	}
	if len(targets)*in.Rounds > 1 && !in.Confirmed {
		return validationError("批量或多轮检测前请确认请求次数和费用风险。")
	}
	in.Targets = targets
	return nil
}

// Replay an accepted submission even after its
// targets disappear. Never reinterpret the same ID as a different paid batch.
func (s *store) previousFingerprintBatch(ctx context.Context, tx *sql.Tx, in fingerprintBatchInput) ([]int64, error) {
	const conflict = validationError("提交编号已用于其他检测。")
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.station_id,r.group_id,r.model,b.round_number,
  r.status='queued' AND r.accepted_instance=?
  FROM model_fingerprint_batch_runs b JOIN model_fingerprint_runs r ON r.id=b.run_id
  WHERE b.batch_id=? ORDER BY b.run_id`, s.instanceID, in.SubmissionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		var target fingerprintSelection
		var round int
		var local bool
		if err := rows.Scan(&id, &target.StationID, &target.GroupID, &target.Model, &round, &local); err != nil {
			return nil, err
		}
		i := len(ids) / in.Rounds
		if i >= len(in.Targets) || round != len(ids)%in.Rounds+1 {
			return nil, conflict
		}
		want := in.Targets[i]
		want.OutsideCatalog = false
		if target != want {
			return nil, conflict
		}
		// With queueMu held a local queued row cannot be between commit
		// and publication. Never report an unverified orphan as dispatched.
		if _, ok := s.fingerprintPending[id]; local && !ok {
			return nil, errFingerprintBatchUnverified
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) > 0 {
		if len(ids) != len(in.Targets)*in.Rounds {
			return nil, conflict
		}
		return ids, nil
	}
	var used bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_runs WHERE submission_id=?)`, in.SubmissionID).Scan(&used); err != nil {
		return nil, err
	}
	if used {
		return nil, conflict
	}
	return nil, nil
}

func (s *store) startFingerprintBatch(in fingerprintBatchInput) (fingerprintBatch, error) {
	var batch fingerprintBatch
	if err := in.normalize(); err != nil {
		return batch, err
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return batch, errStoreUnavailable
	}
	validCopy := s.checkFingerprintCopy()
	batch.BatchID = in.SubmissionID
	var pending []fingerprintTask
	err := s.fingerprintTransaction(storeTimeout, func(ctx context.Context, tx *sql.Tx) error {
		ids, err := s.previousFingerprintBatch(ctx, tx, in)
		if err != nil || len(ids) > 0 {
			batch.RunIDs = ids
			return err
		}
		active, err := s.readFingerprintRelease(ctx, tx)
		if err != nil {
			return err
		}
		pkg, runner := s.localFingerprintRelease(active)
		if !validCopy || runner == nil {
			return errFingerprintDisabled
		}
		pkg.Candidates = slices.Clone(pkg.Candidates)
		pkg.Metadata = slices.Clone(pkg.Metadata)
		targets, err := s.fingerprintBatchTargets(in.Targets, pkg, runner)
		if err != nil {
			return err
		}
		pending, err = s.insertFingerprintBatch(ctx, tx, in, targets)
		return err
	})
	// Only a complete insert can have reached COMMIT. Hold queueMu until
	// the original tasks are either verified and published or discarded.
	if err != nil && len(pending) != 0 {
		err = s.verifyFingerprintBatch(in.SubmissionID, pending)
	} else if fingerprintSubmissionConflict(err) {
		conflict := err
		pending = nil
		err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			ids, lookupErr := s.previousFingerprintBatch(ctx, tx, in)
			if lookupErr != nil {
				return lookupErr
			}
			if len(ids) == 0 {
				return conflict
			}
			batch.RunIDs = ids
			return nil
		})
	}
	if err != nil {
		return fingerprintBatch{}, err
	}
	for _, task := range pending {
		s.enqueueFingerprintLocked(task)
		batch.RunIDs = append(batch.RunIDs, task.ID)
	}
	if len(pending) > 0 {
		s.wakeScheduler()
	}
	return batch, nil
}

func (s *store) fingerprintBatchTargets(selections []fingerprintSelection, pkg fingerprintPackage, runner fingerprintRunner) ([]fingerprintTask, error) {
	c, err := s.currentConfig()
	if err != nil {
		return nil, err
	}
	targets := make([]fingerprintTask, len(selections))
	for i, sel := range selections {
		if err := s.checkFingerprintOccupancy(sel.GroupID, sel.Model); err != nil {
			return nil, err
		}
		task := fingerprintTask{StationID: sel.StationID, GroupID: sel.GroupID, Model: sel.Model, Package: pkg, runner: runner}
		if err := s.freezeFingerprintTarget(c, &task, nil); err != nil {
			return nil, err
		}
		if !sel.OutsideCatalog && !slices.Contains(c.groups[sel.GroupID].Models, sel.Model) {
			return nil, validationError("分组目录未列出该模型，请显式选择目录外组合。")
		}
		targets[i] = task
	}
	return targets, nil
}

// Manual runs share their package, sampling parameters and policy snapshot.
// Keep the row layout in sync with insertFingerprintRun and registerFingerprintEvidence.
func (s *store) insertFingerprintBatch(ctx context.Context, tx *sql.Tx, in fingerprintBatchInput, targets []fingerprintTask) ([]fingerprintTask, error) {
	pkg := targets[0].Package
	params := pkg.samplingParameters()
	parameters, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	sourceRoute, err := json.Marshal(fingerprintRouteSnapshot{})
	if err != nil {
		return nil, err
	}
	decision, err := json.Marshal(fingerprintDecision{ConfidencePercent: targets[0].confidence})
	if err != nil {
		return nil, err
	}
	source := "manual"
	if len(targets) > 1 {
		source = "batch"
	}
	count := len(targets) * in.Rounds
	pending := make([]fingerprintTask, 0, count)
	submissions := make([]any, 0, count)
	const insert = `INSERT INTO model_fingerprint_runs
		(submission_id,station_id,group_id,model,initiator,accepted_instance,base_url,
		source_egress_json,sampling_egress_json,parameters_json,question_set_sha256,package_version,price_json,
		queue_timeout_ms,total_timeout_ms,idle_timeout_ms,status) VALUES `
	const row = `(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'queued'),`
	// Bound both the escaped packet and placeholders. Small batches use a
	// single statement; long model IDs, prices or endpoint names split it.
	args := make([]any, 0, count*16)
	packet := len(insert)
	flush := func() error {
		values := strings.TrimSuffix(strings.Repeat(row, len(args)/16), ",")
		_, err := tx.ExecContext(ctx, insert+values, args...)
		args, packet = args[:0], len(insert)
		return err
	}
	for _, t := range targets {
		t.Total, t.Idle, t.Parameters = fingerprintTotalTimeout, fingerprintIdleTimeout, params
		route, err := json.Marshal(t.samplingRoute())
		if err != nil {
			return nil, err
		}
		price, err := json.Marshal(t.Price)
		if err != nil {
			return nil, err
		}
		// Account for worst-case SQL escaping and reserve space for the
		// fixed-size submission, numbers, hash, quotes and separators.
		size := 512 + 2*(len(t.Model)+len(source)+len(s.instanceID)+len(t.BaseURL)+len(sourceRoute)+len(route)+len(parameters)+len(pkg.Version)+len(price))
		for range in.Rounds {
			if len(args) != 0 && packet+size > 1<<20 {
				if err := flush(); err != nil {
					return nil, err
				}
			}
			// Only the first row reserves the public ID in the shared namespace.
			submission := in.SubmissionID
			if len(pending) > 0 {
				submission = rand.Text()
			}
			submissions = append(submissions, submission)
			pending = append(pending, t)
			packet += size
			args = append(args, submission, t.StationID, t.GroupID, t.Model, source, s.instanceID, t.BaseURL,
				sourceRoute, route, parameters, fingerprintQuestionSetSHA256, pkg.Version, price,
				fingerprintQueueTimeout.Milliseconds(), t.Total.Milliseconds(), t.Idle.Milliseconds())
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	// Resolve actual IDs by unique submission, never by assuming consecutive AUTO_INCREMENT values.
	rows, err := tx.QueryContext(ctx, `SELECT id,submission_id FROM model_fingerprint_runs WHERE submission_id IN (`+
		strings.Repeat("?,", count-1)+`?) ORDER BY id`, submissions...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	evidence := make([]any, 0, 4*count)
	links := make([]any, 0, 3*count)
	decisionJSON := string(decision)
	for i := range pending {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return nil, err
			}
			return nil, sql.ErrNoRows
		}
		var submission string
		if err := rows.Scan(&pending[i].ID, &submission); err != nil {
			return nil, err
		}
		if submission != submissions[i] {
			return nil, errors.New("模型指纹批次运行顺序不一致。")
		}
		pending[i].live.BatchID, pending[i].live.Round, pending[i].live.Source = in.SubmissionID, i%in.Rounds+1, source
		evidence = append(evidence, pending[i].ID, pending[i].cycle, pending[i].evidenceIdentity, decisionJSON)
		links = append(links, pending[i].ID, in.SubmissionID, i%in.Rounds+1)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO model_fingerprint_evidence(run_id,cycle,identity_hash,automatic,ordinary,decision) VALUES `+
		strings.TrimSuffix(strings.Repeat("(?,?,?,0,0,?),", count), ","), evidence...); err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO model_fingerprint_batch_runs(run_id,batch_id,round_number) VALUES `+
		strings.TrimSuffix(strings.Repeat("(?,?,?),", count), ","), links...)
	if err != nil {
		return nil, err
	}
	return pending, nil
}

const errFingerprintBatchUnverified = validationError("模型指纹批次提交结果待核实，请勿重复发起，请在受理节点重启后查看历史。")

// Reborrow an identity-checked ordinary session with a new deadline. A
// submission ID alone might refer to another node's winning transaction.
func (s *store) verifyFingerprintBatch(batchID string, pending []fingerprintTask) error {
	if s.nodeID == "" || s.instanceID == "" {
		return errFingerprintBatchUnverified
	}
	err := s.fingerprintTransaction(storeTimeout, func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT b.run_id,b.round_number,r.station_id,r.group_id,r.model,r.submission_id=b.batch_id,
			r.accepted_instance=? AND BINARY JSON_EXTRACT(r.sampling_egress_json,'$.instance_id')=BINARY JSON_QUOTE(?)
			AND r.status='queued' AND r.started_at IS NULL AND r.finished_at IS NULL
			FROM model_fingerprint_batch_runs b LEFT JOIN model_fingerprint_runs r ON r.id=b.run_id
			WHERE b.batch_id=? ORDER BY b.run_id`, s.instanceID, s.nodeID, batchID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for i, task := range pending {
			var id int64
			var target detectionTarget
			var round int
			var first, owned bool
			if !rows.Next() {
				return errFingerprintBatchUnverified
			}
			if err := rows.Scan(&id, &round, &target.StationID, &target.GroupID, &target.Model, &first, &owned); err != nil {
				return err
			}
			if !owned || first != (i == 0) || id != task.ID || round != task.live.Round || target != task.target() {
				return errFingerprintBatchUnverified
			}
		}
		if rows.Next() {
			return errFingerprintBatchUnverified
		}
		return rows.Err()
	})
	if err != nil {
		return errFingerprintBatchUnverified
	}
	return nil
}

type fingerprintCancelBatch struct {
	BatchID string `json:"batch_id"`
	GroupID int64  `json:"group_id"`
	Model   string `json:"model"`
}

func (s *store) cancelFingerprintBatch(in fingerprintCancelBatch) error {
	if !validFingerprintSubmissionID(in.BatchID) || in.GroupID < 0 || (in.GroupID == 0) != (in.Model == "") || in.Model != "" && validateGPTModel(in.Model) != nil {
		return validationError("批次或目标无效。")
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	found := false
	for _, task := range s.fingerprintPending {
		if task.live.BatchID != strings.ToLower(in.BatchID) || task.finishing || in.GroupID != 0 && (task.GroupID != in.GroupID || task.Model != in.Model) {
			continue
		}
		s.stopFingerprintLocked(task, fingerprintCancelledReason)
		found = true
	}
	if !found {
		return sql.ErrNoRows
	}
	return nil
}
