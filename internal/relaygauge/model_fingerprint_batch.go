package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"relaygauge/internal/relaytransport"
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
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT g.station_id,g.id,k.ciphertext,COALESCE(m.models_json,'[]')
   FROM station_groups g JOIN stations s ON s.id=g.station_id
   JOIN station_group_secrets k ON k.group_id=g.id
   LEFT JOIN station_group_models m ON m.group_id=g.id AND BINARY m.base_url=BINARY s.base_url
   LEFT JOIN relay_group_bindings b ON b.group_id=g.id
   WHERE g.active=1 AND COALESCE(b.unavailable,0)=0 ORDER BY g.station_id,g.position,g.id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		var groups []fingerprintGroup
		for rows.Next() {
			var g fingerprintGroup
			var sealed, models []byte
			if err := rows.Scan(&g.StationID, &g.GroupID, &sealed, &models); err != nil {
				return err
			}
			if _, err := s.decryptGroupKey(g.GroupID, sealed); err != nil {
				continue
			}
			if err := json.Unmarshal(models, &g.Models); err != nil {
				return err
			}
			g.Models = filterGPTModels(g.Models)
			if g.Models == nil {
				g.Models = []string{}
			}
			groups = append(groups, g)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		var station int64
		var available bool
		for _, g := range groups {
			if station != g.StationID {
				station = g.StationID
				_, err := s.siteEgressNode(ctx, tx, station)
				if err != nil && !errors.Is(err, relaytransport.ErrNoRoute) && !errors.Is(err, relaytransport.ErrProxyUnavailable) {
					return err
				}
				available = err == nil
			}
			if available {
				targets = append(targets, g)
			}
		}
		return nil
	})
	return targets, err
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

// Under the scheduler lock, replay an accepted submission even after its
// targets disappear. Never reinterpret the same ID as a different paid batch.
func (in fingerprintBatchInput) previous(ctx context.Context, tx *sql.Tx) ([]int64, error) {
	const conflict = validationError("提交编号已用于其他检测。")
	rows, err := tx.QueryContext(ctx, `SELECT r.id,r.station_id,r.group_id,r.model,b.round_number
  FROM model_fingerprint_batch_runs b JOIN model_fingerprint_runs r ON r.id=b.run_id
  WHERE b.batch_id=? ORDER BY b.run_id`, in.SubmissionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		var target fingerprintSelection
		var round int
		if err := rows.Scan(&id, &target.StationID, &target.GroupID, &target.Model, &round); err != nil {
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
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		ids, err := in.previous(ctx, tx)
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
		policy, cycle, _, err := readFingerprintPolicy(ctx, tx)
		if err != nil {
			return err
		}
		if !policy.Enabled {
			cycle = -1
		}
		targets, err := s.fingerprintBatchTargets(ctx, tx, in.Targets, pkg, runner, policy.Enabled)
		if err != nil {
			return err
		}
		pending, err = s.insertFingerprintBatch(ctx, tx, in, targets, cycle, policy.ConfidencePercent)
		return err
	})
	if err != nil {
		return fingerprintBatch{}, err
	}
	for _, task := range pending {
		s.fingerprintPending[task.ID] = task
		batch.RunIDs = append(batch.RunIDs, task.ID)
	}
	if len(pending) > 0 {
		s.wakeScheduler()
	}
	return batch, nil
}

type fingerprintBatchTarget struct {
	fingerprintTask
	identity string
}

// Lock the same configuration rows as loadFingerprintTarget, once per group.
// The catalogue belongs to the station URL, not the generation override.
func (s *store) fingerprintBatchTargets(ctx context.Context, tx *sql.Tx, selections []fingerprintSelection, pkg fingerprintPackage, runner fingerprintRunner, enabled bool) ([]fingerprintBatchTarget, error) {
	// Only send lookup keys, never a task (which holds decrypted credentials).
	type groupKey struct {
		StationID int64 `json:"station_id"`
		GroupID   int64 `json:"group_id"`
		Catalogue bool  `json:"catalogue"`
	}
	keys := make([]groupKey, 0, len(selections))
	indices := make(map[int64]int)
	const missing = validationError("指定分组不存在、已停用或缺少凭据。")
	for _, selection := range selections {
		i, ok := indices[selection.GroupID]
		if !ok {
			i = len(keys)
			indices[selection.GroupID] = i
			keys = append(keys, groupKey{StationID: selection.StationID, GroupID: selection.GroupID})
		}
		if keys[i].StationID != selection.StationID {
			return nil, missing
		}
		keys[i].Catalogue = keys[i].Catalogue || !selection.OutsideCatalog
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT g.id,g.station_id,COALESCE(gs.base_url,s.base_url),k.ciphertext,
		COALESCE(b.unavailable,0),b.group_id IS NOT NULL OR gs.base_url IS NOT NULL,
		IF(b.group_id IS NULL,g.multiplier,q.multiplier),COALESCE(DATE_FORMAT(qt.updated_at,'%Y-%m-%dT%H:%i:%s.%fZ'),''),
		IF(?,SHA2(CONCAT(?,`+fingerprintTargetBytesSQL+`),256),''),m.models_json,
		EXISTS(SELECT 1 FROM generation_jobs WHERE group_id=g.id AND phase IN ('queued','running')) OR
		EXISTS(SELECT 1 FROM auto_pelican_targets WHERE group_id=g.id AND run_id IS NULL)
		FROM JSON_TABLE(?, '$[*]' COLUMNS (station_id BIGINT PATH '$.station_id',group_id BIGINT PATH '$.group_id',
		catalogue BOOLEAN PATH '$.catalogue')) wanted
		STRAIGHT_JOIN stations s ON s.id=wanted.station_id
		STRAIGHT_JOIN station_groups g ON g.id=wanted.group_id AND g.station_id=s.id AND g.active=1
		JOIN station_group_secrets k ON k.group_id=g.id
		LEFT JOIN relay_group_bindings b ON b.group_id=g.id
		LEFT JOIN relay_group_quotes q ON q.group_id=g.id
		LEFT JOIN relay_quote_times qt ON qt.group_id=q.group_id AND qt.multiplier=q.multiplier
		LEFT JOIN station_generation_settings gs ON gs.station_id=s.id
		LEFT JOIN station_group_models m ON wanted.catalogue AND m.group_id=g.id AND BINARY m.base_url=BINARY s.base_url
		FOR UPDATE OF g,s,k,b,q,qt,gs`, enabled, pkg.Version, string(data))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	groups := make([]struct {
		fingerprintBatchTarget
		models []string
	}, len(keys))
	for rows.Next() {
		var t fingerprintBatchTarget
		var sealed, models []byte
		var unavailable, occupied bool
		if err := rows.Scan(&t.GroupID, &t.StationID, &t.BaseURL, &sealed, &unavailable, &t.Relay,
			&t.Price.Multiplier, &t.Price.QuoteUpdatedAt, &t.identity, &models, &occupied); err != nil {
			return nil, err
		}
		if unavailable {
			return nil, errRelayGroupUnavailable
		}
		if occupied {
			return nil, errGroupRunActive
		}
		t.APIKey, err = s.decryptGroupKey(t.GroupID, sealed)
		if err != nil {
			return nil, err
		}
		t.keyVersion = credentialVersion(sealed)
		t.Package, t.runner = pkg, runner
		g := &groups[indices[t.GroupID]]
		g.fingerprintBatchTarget = t
		if models != nil {
			if err := json.Unmarshal(models, &g.models); err != nil {
				return nil, err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Resolve a station once per detection purpose, not once per group or
	// round. Reuse the same authorization and legacy rules as work samples.
	type destination struct {
		station int64
		relay   bool
	}
	type frozenRoute struct {
		egress  egressSnapshot
		history endpointHistory
		safe    bool
	}
	routes := make(map[destination]frozenRoute)
	targets := make([]fingerprintBatchTarget, len(selections))
	for i, selection := range selections {
		g := &groups[indices[selection.GroupID]]
		if g.StationID != selection.StationID {
			return nil, missing
		}
		if !selection.OutsideCatalog && !slices.Contains(g.models, selection.Model) {
			return nil, validationError("分组目录未列出该模型，请显式选择目录外组合。")
		}
		key := destination{g.StationID, g.Relay}
		route, ok := routes[key]
		if !ok {
			route.egress, err = s.siteEgressNode(ctx, tx, g.StationID)
			if err != nil {
				return nil, err
			}
			route.history, route.safe, err = s.detectionEndpoint(ctx, tx, g.StationID, route.egress, g.BaseURL, g.Relay)
			if err != nil {
				return nil, err
			}
			routes[key] = route
		}
		targets[i] = g.fingerprintBatchTarget
		targets[i].freezeRoute(route.egress, route.history, route.safe)
		targets[i].Model = selection.Model
		if !pkg.supports(selection.Model) {
			targets[i].identity = ""
		}
	}
	return targets, checkFingerprintBatchModels(ctx, tx, targets)
}

// Occupancy uses the exact upstream ID; pricing uses the normalized model.
func checkFingerprintBatchModels(ctx context.Context, tx *sql.Tx, targets []fingerprintBatchTarget) error {
	type lookup struct {
		detectionTarget
		PriceModel string `json:"price_model"`
	}
	keys := make([]lookup, len(targets))
	for i, t := range targets {
		keys[i] = lookup{t.target(), priceModel(t.Model)}
	}
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT p.data,EXISTS(SELECT 1 FROM model_fingerprint_runs r
		WHERE r.group_id=t.group_id AND BINARY r.model=BINARY t.model AND r.status IN ('queued','running'))
		FROM JSON_TABLE(?, '$[*]' COLUMNS (pos FOR ORDINALITY,group_id BIGINT PATH '$.group_id',
		model TEXT CHARACTER SET utf8mb4 PATH '$.model',price_model TEXT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin PATH '$.price_model')) t
		LEFT JOIN official_model_prices p ON p.model=t.price_model ORDER BY t.pos`, string(data))
	if err != nil {
		return err
	}
	defer rows.Close()
	for i := range targets {
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return sql.ErrNoRows
		}
		var occupied bool
		var raw []byte
		if err := rows.Scan(&raw, &occupied); err != nil {
			return err
		}
		if occupied {
			return errGroupRunActive
		}
		if raw != nil {
			var price modelPrice
			if err := json.Unmarshal(raw, &price); err != nil {
				return err
			}
			targets[i].Price.Rate, targets[i].Price.Version = price.Active, price.Version
		}
	}
	return rows.Close()
}

// Manual runs share their package, sampling parameters and policy snapshot.
// Keep the row layout in sync with insertFingerprintRun and registerFingerprintEvidence.
func (s *store) insertFingerprintBatch(ctx context.Context, tx *sql.Tx, in fingerprintBatchInput, targets []fingerprintBatchTarget, cycle int64, confidence int) ([]fingerprintTask, error) {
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
	decision, err := json.Marshal(fingerprintDecision{ConfidencePercent: confidence})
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
			pending = append(pending, t.fingerprintTask)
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
		evidence = append(evidence, pending[i].ID, cycle, targets[i/in.Rounds].identity, decisionJSON)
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
	return pending, err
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
	var ids []int64
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		const scope = `model_fingerprint_batch_runs b JOIN model_fingerprint_runs r ON r.id=b.run_id`
		const match = ` WHERE b.batch_id=? AND (?=0 OR (r.group_id=? AND BINARY r.model=?))`
		args := []any{strings.ToLower(in.BatchID), in.GroupID, in.GroupID, in.Model}
		rows, err := tx.QueryContext(ctx, `SELECT r.id FROM `+scope+match+` FOR UPDATE`, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ids) == 0 {
			return sql.ErrNoRows
		}
		// Keep the number of statements under the shared scheduler lock constant,
		// even when cancelling all 300 rounds of a batch.
		if _, err := tx.ExecContext(ctx, `UPDATE `+scope+` SET r.status='error',r.error='模型指纹运行已取消。',r.finished_at=CURRENT_TIMESTAMP(3)`+match+` AND r.status='queued'`, args...); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_cancel_requests(run_id) SELECT r.id FROM `+scope+match+` AND r.status='running'`, args...)
		return err
	})
	if err != nil {
		return err
	}
	for _, id := range ids {
		delete(s.fingerprintPending, id)
		if cancel := s.fingerprintCancels[id]; cancel != nil {
			cancel()
		}
	}
	s.wakeScheduler()
	return nil
}
