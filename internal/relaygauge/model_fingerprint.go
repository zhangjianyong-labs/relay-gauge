package relaygauge

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"relaygauge/internal/relaytransport"
)

const (
	fingerprintQuestionSetSHA256 = "73c3976a80e38d3a68aca3182ea92c21c0b618e12cb86f684f58d3ad8443489c"
	fingerprintQueueTimeout      = 5 * time.Minute
	fingerprintTotalTimeout      = 5 * time.Minute
	fingerprintIdleTimeout       = time.Minute
	fingerprintTargetLost        = "冻结采样目标失效。"
)

type fingerprintRunner func(context.Context, fingerprintTask) (fingerprintResult, error)

type fingerprintPackage struct {
	Version    string
	Candidates []string
	Metadata   []fingerprintCandidateMetadata
	Calibrated bool
	Directory  string
	Digest     string
	// Empty in the service: verification and scoring re-exec the running binary.
	executable string
}

type fingerprintCandidateMetadata struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Family      string `json:"family"`
	FamilyName  string `json:"family_name"`
}

var fingerprintVersion = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,127}$`)

type fingerprintTask struct {
	endpoint   endpointHistory
	triggers   []string
	cycle      int64
	Package    fingerprintPackage
	Parameters fingerprintParameters
	Price      fingerprintPrice
	runner     fingerprintRunner
	ID         int64
	WorkID     int64
	StationID  int64
	GroupID    int64
	Model      string
	BaseURL    string
	APIKey     string
	keyVersion [sha256.Size]byte
	invalid    *atomic.Bool
	Relay      bool
	Route      egressSnapshot
	Total      time.Duration
	Idle       time.Duration
	progress   func(fingerprintResult)
	authorize  func(context.Context, int) error
	ctx        context.Context
	cancel     context.CancelFunc
}

type fingerprintRunView struct {
	Actions         []fingerprintActionView `json:"actions,omitempty"`
	Decision        json.RawMessage         `json:"decision,omitempty"`
	BatchID         string                  `json:"batch_id,omitempty"`
	Round           int                     `json:"round"`
	Source          string                  `json:"source"`
	WorkAvailable   bool                    `json:"work_available"`
	PackageVersion  string                  `json:"package_version"`
	SourceRoute     json.RawMessage         `json:"source_route"`
	SamplingRoute   json.RawMessage         `json:"sampling_route"`
	Parameters      json.RawMessage         `json:"parameters"`
	Price           json.RawMessage         `json:"price"`
	Result          json.RawMessage         `json:"result"`
	QueueMS         int64                   `json:"queue_timeout_ms"`
	TotalMS         int64                   `json:"total_timeout_ms"`
	IdleMS          int64                   `json:"idle_timeout_ms"`
	ID              int64                   `json:"id"`
	WorkID          int64                   `json:"work_id"`
	StationID       int64                   `json:"station_id"`
	GroupID         int64                   `json:"group_id"`
	Model           string                  `json:"model"`
	Status          string                  `json:"status"`
	Error           *string                 `json:"error"`
	CreatedAt       time.Time               `json:"created_at"`
	StartedAt       *time.Time              `json:"started_at"`
	FinishedAt      *time.Time              `json:"finished_at"`
	CancelRequested bool                    `json:"cancel_requested"`
}

type fingerprintPackageView struct {
	Enabled    bool                           `json:"enabled"`
	Version    string                         `json:"version,omitempty"`
	Digest     string                         `json:"digest,omitempty"`
	Models     []fingerprintCandidateMetadata `json:"models,omitempty"`
	Calibrated bool                           `json:"calibrated"`
	Ready      int                            `json:"ready_nodes"`
	Required   int                            `json:"required_nodes"`
}

type fingerprintRouteSnapshot struct {
	endpointHistory
	Mode     string `json:"mode"`
	NodeID   string `json:"node_id,omitempty"`
	NodeName string `json:"node_name,omitempty"`
	Name     string `json:"name,omitempty"`
	Version  int64  `json:"version"`
}

type fingerprintParameters struct {
	Protocol          string `json:"protocol"`
	ReasoningEffort   string `json:"reasoning_effort"`
	MaxOutputTokens   int    `json:"max_output_tokens"`
	Store             bool   `json:"store"`
	Stream            bool   `json:"stream"`
	QuestionSetSHA256 string `json:"question_set_sha256"`
	PackageDigest     string `json:"package_digest,omitempty"`
	Calibrated        bool   `json:"calibrated"`
}

var errFingerprintDisabled = validationError("内置特征库尚未就绪或模型指纹旁证已停用。")

func (s *store) fingerprintAvailable() bool {
	return s.fingerprintPackageStatus().Enabled
}

func (task fingerprintTask) samplingRoute() fingerprintRouteSnapshot {
	r := task.Route
	history := task.endpoint
	// Before migration the legacy station URL is not an authorized endpoint.
	if history.EndpointID == 0 {
		history.EndpointURL = ""
	}
	return fingerprintRouteSnapshot{endpointHistory: history, Mode: r.mode(), NodeName: task.endpoint.InstanceID, NodeID: r.id, Name: r.name, Version: r.version}
}

func (s *store) previewFingerprintRoute(workID int64) (*fingerprintRouteSnapshot, error) {
	var task fingerprintTask
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return s.loadFingerprintTarget(ctx, tx, workID, &task, &fingerprintRouteSnapshot{}, nil)
	})
	if err != nil {
		return nil, validationError("当前采样路线不可用。")
	}
	snapshot := task.samplingRoute()
	return &snapshot, nil
}

func validFingerprintSubmissionID(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	compact := strings.ReplaceAll(value, "-", "")
	if len(compact) != 32 {
		return false
	}
	_, err := hex.DecodeString(compact)
	return err == nil
}

// Preflight and send authorization roll back on failure, and the sampler may
// replace their errors. Remember only confirmed target loss, not a DB failure.
func (task fingerprintTask) invalidateTarget(err error) error {
	if task.invalid != nil {
		task.invalid.Store(true)
	}
	return err
}

func (s *store) loadFingerprintTarget(ctx context.Context, tx *sql.Tx, workID int64, task *fingerprintTask, source *fingerprintRouteSnapshot, pinned *fingerprintTask) error {
	var history []byte
	if workID > 0 {
		err := tx.QueryRowContext(ctx, `SELECT r.station_id,rg.group_id,r.model,
			COALESCE(rd.egress_mode,''),COALESCE(rd.proxy_name,''),COALESCE(rd.node_name,''),COALESCE(ep.proxy_node_id,''),ep.snapshot
			FROM runs r JOIN run_groups rg ON rg.run_id=r.id
			LEFT JOIN run_request_details rd ON rd.run_id=r.id
			LEFT JOIN run_endpoints ep ON ep.run_id=r.id
			WHERE r.id=? AND r.status='success' AND r.html IS NOT NULL FOR UPDATE`, workID).
			Scan(&task.StationID, &task.GroupID, &task.Model, &source.Mode, &source.Name, &source.NodeName, &source.NodeID, &history)
		if errors.Is(err, sql.ErrNoRows) {
			return validationError("作品不存在、尚不可评审或原分组已不可用。")
		}
		if err != nil {
			return err
		}
	}
	var sealed []byte
	var unavailable, relay bool
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(generation.base_url,s.base_url),sgs.ciphertext,
		COALESCE(b.unavailable,0),b.group_id IS NOT NULL OR generation.base_url IS NOT NULL,
		IF(b.group_id IS NULL,sg.multiplier,q.multiplier),
		COALESCE(DATE_FORMAT(qt.updated_at,'%Y-%m-%dT%H:%i:%s.%fZ'),'')
		FROM stations s JOIN station_groups sg ON s.id=sg.station_id
		JOIN station_group_secrets sgs ON sgs.group_id=sg.id
		LEFT JOIN relay_group_bindings b ON b.group_id=sg.id
		LEFT JOIN relay_group_quotes q ON q.group_id=sg.id
		LEFT JOIN relay_quote_times qt ON qt.group_id=q.group_id AND qt.multiplier=q.multiplier
		LEFT JOIN station_generation_settings generation ON generation.station_id=s.id
		WHERE s.id=? AND sg.id=? AND sg.active=1 FOR UPDATE`, task.StationID, task.GroupID).
		Scan(&task.BaseURL, &sealed, &unavailable, &relay, &task.Price.Multiplier, &task.Price.QuoteUpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return task.invalidateTarget(validationError("指定分组不存在、已停用或缺少凭据。"))
	}
	if err != nil {
		return err
	}
	if unavailable {
		return task.invalidateTarget(errRelayGroupUnavailable)
	}
	if err := validateGPTModel(task.Model); err != nil {
		return task.invalidateTarget(err)
	}
	if len(history) > 0 {
		if err := json.Unmarshal(history, &source.endpointHistory); err != nil {
			return err
		}
		source.Version = source.RouteVersion
	}
	task.APIKey, err = s.decryptGroupKey(task.GroupID, sealed)
	if err != nil {
		return task.invalidateTarget(err)
	}
	// Same-value sync preserves the ciphertext; rotating away and back does not.
	task.keyVersion = credentialVersion(sealed)
	task.WorkID = workID
	if pinned == nil {
		task.Route, err = s.siteEgressNode(ctx, tx, task.StationID)
	} else {
		if err := s.lockFingerprintRoute(ctx, tx, *pinned); err != nil {
			return err
		}
		task.Route = pinned.Route
		err = s.recheckEgressTx(ctx, tx, task.StationID, task.Route)
	}
	if errors.Is(err, relaytransport.ErrNoRoute) || errors.Is(err, relaytransport.ErrProxyUnavailable) {
		return task.invalidateTarget(err)
	}
	if err != nil {
		return err
	}
	historyRoute, safe, err := s.detectionEndpoint(ctx, tx, task.StationID, task.Route, task.BaseURL, relay)
	if errors.Is(err, endpointChanged) {
		return task.invalidateTarget(err)
	}
	if err != nil {
		return err
	}
	task.freezeRoute(task.Route, historyRoute, safe)
	return nil
}

func (task *fingerprintTask) freezeRoute(route egressSnapshot, history endpointHistory, safe bool) {
	task.Route, task.endpoint, task.Relay = route, history, safe
	if route.endpointID != 0 {
		task.BaseURL = history.EndpointURL
	}
}

// After locking the station and group, protect both the selected pair and a
// possible legacy generation endpoint. Take current reads before the first
// consistent read, in the same order as revocation. No lock spans network I/O.
func (s *store) lockFingerprintRoute(ctx context.Context, tx *sql.Tx, task fingerprintTask) error {
	if task.Route.endpointID == 0 {
		return nil
	}
	// Read the version, not just an ID covered by a secondary index: changes
	// to authorization must conflict on the primary record itself.
	var count int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM station_endpoints
		WHERE station_id=? AND ((id=? AND version=?) OR (id=? AND version=?)) FOR SHARE`,
		task.StationID, task.Route.endpointID, task.Route.endpointVersion,
		task.endpoint.EndpointID, task.endpoint.EndpointVersion).Scan(&count)
	if err != nil {
		return err
	}
	if count == 0 || count == 1 && task.Route.endpointID != task.endpoint.EndpointID {
		return task.invalidateTarget(endpointChanged)
	}
	// Direct routing may follow the default with no saved node settings.
	var version int64
	err = tx.QueryRowContext(ctx, `SELECT config_version FROM station_egress_settings
		WHERE node_id=? AND station_id=? FOR SHARE`, s.nodeID, task.StationID).Scan(&version)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if err == nil && version != task.Route.version {
		return task.invalidateTarget(relaytransport.ErrNoRoute)
	}
	return err
}

func (s *store) recheckFingerprintTarget(ctx context.Context, tx *sql.Tx, task fingerprintTask) error {
	if task.invalid != nil && task.invalid.Load() {
		return validationError(fingerprintTargetLost)
	}
	current := fingerprintTask{StationID: task.StationID, GroupID: task.GroupID, Model: task.Model, invalid: task.invalid}
	if err := s.loadFingerprintTarget(ctx, tx, task.WorkID, &current, &fingerprintRouteSnapshot{}, &task); err != nil {
		return err
	}
	if current.StationID != task.StationID || current.GroupID != task.GroupID || current.Model != task.Model ||
		current.BaseURL != task.BaseURL || current.Relay != task.Relay || current.keyVersion != task.keyVersion ||
		current.endpoint.EndpointID != task.endpoint.EndpointID || current.endpoint.EndpointVersion != task.endpoint.EndpointVersion {
		return task.invalidateTarget(validationError("模型指纹采样目标已失效。"))
	}
	return nil
}

func (s *store) startFingerprintRun(workID int64, submissionID string) (int64, error) {
	if workID <= 0 || !validFingerprintSubmissionID(submissionID) {
		return 0, validationError("作品或提交编号无效。")
	}
	submissionID = strings.ToLower(submissionID)
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return 0, errStoreUnavailable
	}

	validCopy := s.checkFingerprintCopy()
	var task fingerprintTask
	var runID int64
	var created bool
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT id,COALESCE(source_work_id,0) FROM model_fingerprint_runs WHERE submission_id=?`, submissionID).
			Scan(&runID, &task.WorkID)
		if err == nil {
			if task.WorkID != workID {
				return validationError("提交编号已用于另一份作品。")
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		active, err := s.readFingerprintRelease(ctx, tx)
		if err != nil {
			return err
		}
		task.Package, task.runner = s.localFingerprintRelease(active)
		if !validCopy || task.runner == nil {
			return errFingerprintDisabled
		}
		task.Package.Candidates = slices.Clone(task.Package.Candidates)
		task.Package.Metadata = slices.Clone(task.Package.Metadata)

		var sourceRoute fingerprintRouteSnapshot
		if err := s.loadFingerprintTarget(ctx, tx, workID, &task, &sourceRoute, nil); err != nil {
			return err
		}
		if err := checkFingerprintOccupancy(ctx, tx, task.GroupID, ""); err != nil {
			return err
		}
		if err := s.insertFingerprintRun(ctx, tx, &task, sourceRoute, submissionID, "workspace_admin"); err != nil {
			return err
		}
		runID, created = task.ID, true
		return nil
	})
	if err != nil {
		return 0, err
	}
	if created {
		s.fingerprintPending[runID] = task
		s.wakeScheduler()
	}
	return runID, nil
}

// Empty model preserves the original work-preview conflict behaviour.
func checkFingerprintOccupancy(ctx context.Context, tx *sql.Tx, groupID int64, model string) error {
	var occupied bool
	if err := tx.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM generation_jobs WHERE group_id=? AND phase IN ('queued','running')) OR
			EXISTS(SELECT 1 FROM auto_pelican_targets WHERE group_id=? AND run_id IS NULL) OR
			EXISTS(SELECT 1 FROM model_fingerprint_runs WHERE group_id=? AND (?='' OR BINARY model=?) AND status IN ('queued','running'))`,
		groupID, groupID, groupID, model, model).Scan(&occupied); err != nil {
		return err
	}
	if occupied {
		return errGroupRunActive
	}
	return nil
}

func (pkg fingerprintPackage) samplingParameters() fingerprintParameters {
	return fingerprintParameters{
		Protocol: "responses", ReasoningEffort: "low", MaxOutputTokens: 4096,
		Store: false, Stream: true, QuestionSetSHA256: fingerprintQuestionSetSHA256,
		PackageDigest: pkg.Digest, Calibrated: pkg.Calibrated,
	}
}

func (s *store) insertFingerprintRun(ctx context.Context, tx *sql.Tx, task *fingerprintTask, sourceRoute fingerprintRouteSnapshot, submissionID, initiator string) error {
	task.Total = fingerprintTotalTimeout
	task.Idle = fingerprintIdleTimeout
	samplingRoute := task.samplingRoute()
	sourceJSON, err := json.Marshal(sourceRoute)
	if err != nil {
		return err
	}
	samplingJSON, err := json.Marshal(samplingRoute)
	if err != nil {
		return err
	}
	task.Parameters = task.Package.samplingParameters()
	parametersJSON, err := json.Marshal(task.Parameters)
	if err != nil {
		return err
	}
	var priceJSON sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT data FROM official_model_prices WHERE model=?", priceModel(task.Model)).Scan(&priceJSON); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if priceJSON.Valid {
		var official modelPrice
		if err := json.Unmarshal([]byte(priceJSON.String), &official); err != nil {
			return err
		}
		task.Price.Rate, task.Price.Version = official.Active, official.Version
	}
	price, err := json.Marshal(task.Price)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO model_fingerprint_runs
			(submission_id,source_work_id,station_id,group_id,model,initiator,accepted_instance,base_url,
			source_egress_json,sampling_egress_json,parameters_json,question_set_sha256,package_version,price_json,
			queue_timeout_ms,total_timeout_ms,idle_timeout_ms,status)
			VALUES (?,NULLIF(?,0),?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'queued')`, submissionID, task.WorkID,
		task.StationID, task.GroupID, task.Model, initiator, s.instanceID, task.BaseURL, sourceJSON, samplingJSON,
		parametersJSON, fingerprintQuestionSetSHA256, task.Package.Version, price, fingerprintQueueTimeout.Milliseconds(),
		task.Total.Milliseconds(), task.Idle.Milliseconds())
	if err != nil {
		return err
	}
	task.ID, err = result.LastInsertId()
	if err != nil {
		return err
	}
	return registerFingerprintEvidence(ctx, tx, *task)
}

func (s *store) cancelFingerprintRun(workID, runID int64) error {
	if workID <= 0 || runID <= 0 {
		return validationError("作品或运行编号无效。")
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	var status string
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT status FROM model_fingerprint_runs WHERE id=? AND source_work_id=? FOR UPDATE`, runID, workID).Scan(&status); err != nil {
			return err
		}
		switch status {
		case "queued":
			_, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error='模型指纹运行已取消。',finished_at=CURRENT_TIMESTAMP(3) WHERE id=? AND source_work_id=? AND status='queued'`, runID, workID)
			return err
		case "running":
			_, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_cancel_requests (run_id) VALUES (?)`, runID)
			return err
		case "error", "success":
			return nil
		default:
			return validationError("模型指纹运行状态无效。")
		}
	})
	if err != nil {
		return err
	}
	if status == "queued" {
		delete(s.fingerprintPending, runID)
		s.wakeScheduler()
	}
	if cancel := s.fingerprintCancels[runID]; cancel != nil {
		cancel()
	}
	return nil
}

// A cancellation may come from a peer for any subset of the local slots.
// Deliver every committed cancellation independently of scheduler admission.
// Caller holds queueMu so a finishing task cannot be replaced during the scan.
func (s *store) cancelRequestedFingerprints() error {
	if len(s.fingerprintCancels) == 0 {
		return nil
	}
	return s.withConnection(func(ctx context.Context, c *sql.Conn) error {
		rows, err := c.QueryContext(ctx, `SELECT r.id FROM model_fingerprint_runs r
            JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id
            WHERE r.accepted_instance=? AND r.status='running'`, s.instanceID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if cancel := s.fingerprintCancels[id]; cancel != nil {
				cancel()
			}
		}
		return rows.Err()
	})
}

func (s *store) dispatchFingerprints(automaticDue bool) error {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return nil
	}
	if err := s.cancelRequestedFingerprints(); err != nil {
		return err
	}
	if len(s.fingerprintPending) == 0 && !automaticDue {
		return nil
	}
	var queuedOwned []int64
	var task fingerprintTask
	var deadline time.Time
	verified := false
	var notices fingerprintNotices
	dispatch := func(ctx context.Context, tx *sql.Tx) error {
		queuedOwned = nil
		notices = fingerprintNotices{}
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if len(s.fingerprintPending) > 0 {
			rows, err := tx.QueryContext(ctx, `SELECT id,TIMESTAMPDIFF(MICROSECOND,created_at,CURRENT_TIMESTAMP(3)) >= queue_timeout_ms*1000 FROM model_fingerprint_runs WHERE accepted_instance=? AND status='queued'`, s.instanceID)
			if err != nil {
				return err
			}
			var hasExpired bool
			for rows.Next() {
				var id int64
				var expired bool
				if err := rows.Scan(&id, &expired); err != nil {
					rows.Close()
					return err
				}
				if expired {
					hasExpired = true
					continue
				}
				queuedOwned = append(queuedOwned, id)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if hasExpired {
				if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error='模型指纹排队超时。',finished_at=CURRENT_TIMESTAMP(3)
			WHERE status='queued' AND accepted_instance=? AND TIMESTAMPDIFF(MICROSECOND,created_at,CURRENT_TIMESTAMP(3)) >= queue_timeout_ms*1000`, s.instanceID); err != nil {
					return err
				}
			}
		}
		started := time.Now()
		var err error
		task, err = s.pickFingerprint(ctx, tx, verified, &notices)
		deadline = started.Add(task.Total)
		return err
	}
	err := s.transaction(dispatch)
	if errors.Is(err, errVerifyFingerprintCopy) && s.checkFingerprintCopy() {
		verified = true
		err = s.transaction(dispatch)
	}
	if errors.Is(err, errFingerprintDayChanged) {
		signalBackground(s.schedulerWake)
		return nil
	}
	if err != nil {
		return err
	}
	if notices.created {
		signalBackground(s.feishuWake)
	}
	queued := make(map[int64]bool, len(queuedOwned))
	for _, id := range queuedOwned {
		queued[id] = true
	}
	for id := range s.fingerprintPending {
		if !queued[id] {
			delete(s.fingerprintPending, id)
		}
	}
	if task.ID == 0 {
		return nil
	}
	delete(s.fingerprintPending, task.ID)
	task.ctx, task.cancel = context.WithDeadline(s.ctx, deadline)
	s.fingerprintCancels[task.ID] = task.cancel
	s.group.Go(func() { s.executeFingerprint(task) })
	signalBackground(s.schedulerWake)
	return nil
}

func (s *store) authorizeFingerprintSend(runContext context.Context, task fingerprintTask, number int) error {
	if err := s.checkDetectionTarget(runContext, task.endpoint, task.Relay); err != nil {
		return err
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		var previous []byte
		var cancelled, expired bool
		if err := tx.QueryRowContext(ctx, `SELECT r.result_json,c.run_id IS NOT NULL,
			TIMESTAMPDIFF(MICROSECOND,r.started_at,CURRENT_TIMESTAMP(3))>=r.total_timeout_ms*1000
			FROM model_fingerprint_runs r LEFT JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id
			WHERE r.id=? AND r.accepted_instance=? AND r.status='running' FOR UPDATE`, task.ID, s.instanceID).
			Scan(&previous, &cancelled, &expired); err != nil {
			return err
		}
		if cancelled {
			return context.Canceled
		}
		if expired {
			return context.DeadlineExceeded
		}
		if err := s.recheckFingerprintTarget(ctx, tx, task); err != nil {
			return err
		}
		if len(task.triggers) > 0 {
			if err := s.authorizeAutomaticFingerprint(ctx, tx, task); err != nil {
				return err
			}
		}
		var result fingerprintResult
		if len(previous) != 0 {
			if err := json.Unmarshal(previous, &result); err != nil {
				return err
			}
		}
		if number != len(result.Questions)+1 || number > len(fingerprintChallenges) || number > 1 && !result.Questions[number-2].Completed {
			return validationError("采样题次已失效。")
		}
		result.Questions = append(result.Questions, fingerprintQuestion{Number: number, Status: "in_flight"})
		result.EstimateUSD = nil
		payload, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if err := runContext.Err(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET result_json=? WHERE id=?`, payload, task.ID)
		return err
	})
}

// Judge the deadline at the first recorded cancellation, not at a delayed
// report or instance cleanup. A cancellation at the deadline is too late.
const fingerprintTerminalSQL = `c.run_id IS NOT NULL,
	TIMESTAMPDIFF(MICROSECOND,r.started_at,COALESCE(c.created_at,CURRENT_TIMESTAMP(3))) >= r.total_timeout_ms*1000
	FROM model_fingerprint_runs r LEFT JOIN model_fingerprint_cancel_requests c ON c.run_id=r.id`

func fingerprintTerminalReason(fallback string, cancelRequested, expired bool) (reason string, cancelled bool) {
	if expired {
		return "模型指纹运行超时。", false
	}
	if cancelRequested {
		return "模型指纹运行已取消。", true
	}
	return fallback, false
}

func interruptFingerprintRuns(ctx context.Context, tx *sql.Tx, instance string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error='受理实例已停止，采样请求尚未发出。',
		finished_at=CURRENT_TIMESTAMP(3) WHERE accepted_instance=? AND status='queued'`, instance); err != nil {
		return err
	}
	for {
		var id int64
		var data []byte
		var cancelRequested, expired bool
		err := tx.QueryRowContext(ctx, `SELECT r.id,r.result_json,`+fingerprintTerminalSQL+`
			WHERE r.accepted_instance=? AND r.status='running' LIMIT 1 FOR UPDATE`, instance).
			Scan(&id, &data, &cancelRequested, &expired)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var result fingerprintResult
		if len(data) > 0 {
			if err := json.Unmarshal(data, &result); err != nil {
				return err
			}
		}
		result.interrupt()
		payload, err := json.Marshal(result)
		if err != nil {
			return err
		}
		reason, cancelled := fingerprintTerminalReason(fingerprintInterrupted, cancelRequested, expired)
		_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error=?,result_json=?,finished_at=CURRENT_TIMESTAMP(3) WHERE id=? AND status='running'`, reason, payload, id)
		if err != nil {
			return err
		}
		if err := finishFingerprintDecision(ctx, tx, id, result, true, cancelled); err != nil {
			return err
		}
	}
}

func (s *store) executeFingerprint(task fingerprintTask) {
	ctx, release := s.watchEndpoint(task.ctx, task.endpoint.EndpointID)
	defer release()
	var invalid atomic.Bool
	if task.WorkID == 0 && len(task.triggers) == 0 {
		task.invalid = &invalid
	}
	task.authorize = func(runContext context.Context, number int) error {
		return s.authorizeFingerprintSend(runContext, task, number)
	}
	task.progress = func(result fingerprintResult) {
		data, err := json.Marshal(result)
		if err == nil {
			_ = s.updateFingerprintProgress(task.ID, data)
		}
	}
	result, err := task.runner(ctx, task)
	runErr := ctx.Err()
	if runErr != nil {
		// Only endpoint retirement cancels the watcher independently of the run.
		if task.ctx.Err() == nil {
			task.invalidateTarget(runErr)
		}
		err = runErr
	}
	task.cancel()
	s.queueMu.Lock()
	delete(s.fingerprintCancels, task.ID)
	s.queueMu.Unlock()
	finish := fingerprintFinish{reason: result.finalize(task, err), targetInvalid: invalid.Load()}
	if finish.targetInvalid {
		finish.reason = fingerprintTargetLost
	}
	data, err := json.Marshal(result)
	if err != nil {
		finish.reason = "模型指纹结果无效。"
		data = nil
	}
	if s.ctx.Err() != nil {
		finish.reason = fingerprintInterrupted
	}
	for s.saveFingerprintReport(task.ID, &finish, data) != nil {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	s.wakeScheduler()
	signalBackground(s.feishuWake)
}

func (s *store) updateFingerprintProgress(id int64, data []byte) error {
	return s.saveFingerprintReport(id, nil, data)
}

func (s *store) finishFingerprintRun(id int64, reason string, data []byte) error {
	return s.saveFingerprintReport(id, &fingerprintFinish{reason: reason}, data)
}

type fingerprintFinish struct {
	reason        string
	targetInvalid bool
}

func mergeFingerprintQuestions(previous, incoming []fingerprintQuestion, usageOnly bool) []fingerprintQuestion {
	for index, question := range incoming {
		number := question.Number
		if number == 0 {
			number = index + 1
		}
		if number < 1 || number > len(fingerprintChallenges) || number > len(previous)+1 {
			continue
		}
		if number > len(previous) {
			if !usageOnly {
				previous = append(previous, question)
			}
			continue
		}
		stored := &previous[number-1]
		if !usageOnly && stored.Status == "in_flight" {
			*stored = question
			continue
		}
		if !usageOnly && !stored.Completed && question.Sent {
			stored.Status, stored.Completed, stored.Sent = question.Status, question.Completed, true
			stored.Parsed, stored.Scoring, stored.DurationMS = question.Parsed, question.Scoring, question.DurationMS
			stored.ReturnedModel, stored.ResponseModelMissing, stored.ResponseModelDiffers = question.ReturnedModel, question.ResponseModelMissing, question.ResponseModelDiffers
			stored.Error, stored.FailureKind = question.Error, question.FailureKind
		}
		if !stored.Sent {
			continue
		}
		stored.mergeUsage(question)
	}
	return previous
}

func (s *store) saveFingerprintReport(id int64, finish *fingerprintFinish, data []byte) error {
	var report fingerprintResult
	if len(data) != 0 {
		if err := json.Unmarshal(data, &report); err != nil {
			return err
		}
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		var current string
		var previousJSON, priceJSON []byte
		var cancelRequested, expired bool
		if err := tx.QueryRowContext(ctx, `SELECT r.status,r.result_json,r.price_json,`+fingerprintTerminalSQL+`
			WHERE r.id=? AND r.accepted_instance=? AND r.started_at IS NOT NULL FOR UPDATE`, id, s.instanceID).
			Scan(&current, &previousJSON, &priceJSON, &cancelRequested, &expired); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if current == "success" || len(report.Questions) == 0 && (current != "running" || finish == nil) {
			return nil
		}
		var previous fingerprintResult
		if len(previousJSON) > 0 {
			if err := json.Unmarshal(previousJSON, &previous); err != nil {
				return err
			}
		}
		var price fingerprintPrice
		if err := json.Unmarshal(priceJSON, &price); err != nil {
			return err
		}
		status, reason := "success", ""
		if finish != nil {
			reason = finish.reason
		}
		reason, cancelled := fingerprintTerminalReason(reason, cancelRequested, expired)
		if reason != "" {
			status = "error"
		}
		questions := mergeFingerprintQuestions(previous.Questions, report.Questions, current != "running")
		if current != "running" {
			report = previous
		} else if finish == nil || reason != "" {
			report.Ranking, report.Calibration, report.RequestedRank, report.RequestedMatch = nil, "", 0, ""
		}
		report.Questions = questions
		if current == "running" && finish != nil && finish.reason == fingerprintInterrupted {
			report.interrupt()
		}
		report.estimate(price)
		payload, err := json.Marshal(report)
		if err != nil {
			return err
		}
		if current != "running" || finish == nil {
			_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET result_json=? WHERE id=? AND status=? AND accepted_instance=?`, payload, id, current, s.instanceID)
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status=?,error=NULLIF(?,''),result_json=?,finished_at=CURRENT_TIMESTAMP(3)
			WHERE id=? AND status=? AND accepted_instance=?`, status, reason, payload, id, current, s.instanceID)
		if err != nil {
			return err
		}
		if finish.targetInvalid {
			// Release the group and stop its remaining confirmed rounds atomically.
			_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_batch_runs b
				JOIN model_fingerprint_runs r ON r.id=b.run_id
				JOIN model_fingerprint_batch_runs later ON later.batch_id=b.batch_id AND later.round_number>b.round_number
				JOIN model_fingerprint_runs q ON q.id=later.run_id
				SET q.status='error',q.error=?,q.finished_at=CURRENT_TIMESTAMP(3)
				WHERE b.run_id=? AND q.status='queued' AND q.station_id=r.station_id AND q.group_id=r.group_id AND BINARY q.model=r.model`, fingerprintTargetLost, id)
			if err != nil {
				return err
			}
		}
		if err = finishFingerprintDecision(ctx, tx, id, report, reason != "", cancelled); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM model_fingerprint_cancel_requests WHERE run_id=?`, id)
		return err
	})
}
