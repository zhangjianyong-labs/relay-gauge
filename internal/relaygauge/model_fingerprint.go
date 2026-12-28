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

	"github.com/go-sql-driver/mysql"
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
	live             fingerprintRunView
	finishing        bool
	stopReason       string
	endpoint         endpointHistory
	triggers         []string
	review           fingerprintReview
	covered          int64
	cycle            int64
	confidence       int
	Package          fingerprintPackage
	Parameters       fingerprintParameters
	Price            fingerprintPrice
	runner           fingerprintRunner
	ID               int64
	WorkID           int64
	StationID        int64
	GroupID          int64
	Model            string
	BaseURL          string
	APIKey           string
	keyVersion       [sha256.Size]byte
	evidenceIdentity string
	invalid          *atomic.Bool
	Relay            bool
	Route            egressSnapshot
	Total            time.Duration
	Idle             time.Duration
	progress         func(fingerprintResult)
	authorize        func(context.Context, int) error
	ctx              context.Context
	cancel           context.CancelFunc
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

// Keep target loss even if the sampler replaces the validation error.
func (task fingerprintTask) invalidateTarget(err error) error {
	if task.invalid != nil {
		task.invalid.Store(true)
	}
	return err
}

func (s *store) loadFingerprintTarget(ctx context.Context, tx *sql.Tx, workID int64, task *fingerprintTask, source *fingerprintRouteSnapshot, pinned *fingerprintTask) error {
	var history []byte
	if workID > 0 && pinned == nil {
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
	if len(history) > 0 {
		if err := json.Unmarshal(history, &source.endpointHistory); err != nil {
			return err
		}
		source.Version = source.RouteVersion
	}
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	task.WorkID = workID
	return s.freezeFingerprintTarget(c, task, pinned)
}

func (s *store) freezeFingerprintTarget(c *nodeConfig, task, pinned *fingerprintTask) error {
	automatic := len(task.triggers) > 0
	if automatic && (!c.fingerprint.Enabled || pinned != nil && pinned.cycle != c.fingerprintCycle) {
		return context.Canceled
	}
	p, err := s.planDetection(c, task.StationID, task.GroupID, task.Model, automatic)
	if err != nil {
		return task.invalidateTarget(err)
	}
	if pinned != nil {
		if err := pinned.Route.checkCurrent(p.route); err != nil {
			return task.invalidateTarget(err)
		}
		if p.group.credential != pinned.keyVersion || p.base != pinned.BaseURL || p.safe != pinned.Relay || p.endpoint.EndpointID != pinned.endpoint.EndpointID || p.endpoint.EndpointVersion != pinned.endpoint.EndpointVersion {
			return task.invalidateTarget(validationError(fingerprintTargetLost))
		}
		return nil
	}
	task.BaseURL, task.APIKey, task.keyVersion = p.base, p.group.key, p.group.credential
	task.Route, task.endpoint, task.Relay = p.route, p.endpoint, p.safe
	task.Price = c.detectionPrice(task.GroupID, task.Model)
	task.cycle, task.confidence = c.fingerprintCycle, c.fingerprint.ConfidencePercent
	if !c.fingerprint.Enabled {
		task.cycle = -1
	} else if task.Package.supports(task.Model) {
		task.evidenceIdentity = c.fingerprintIdentity(task.target(), task.Package.Version)
	}
	return nil
}

// Match the identity of older evidence without reading the credential again.
func (c *nodeConfig) fingerprintIdentity(t detectionTarget, version string) string {
	station := c.stations[t.StationID]
	base := station.BaseURL
	if station.GenerationBaseURL != "" && (c.phase != "active" && c.phase != "frozen" || slices.ContainsFunc(c.endpoints[t.StationID], stationEndpoint.keepsLegacyDetection)) {
		base = station.GenerationBaseURL
	}
	h := sha256.New()
	h.Write([]byte(version + "\x00" + base + "\x00"))
	h.Write(c.groups[t.GroupID].fingerprintSeal)
	return hex.EncodeToString(h.Sum(nil))
}

func (s *store) recheckFingerprintTarget(ctx context.Context, _ *sql.Tx, task fingerprintTask) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if task.invalid != nil && task.invalid.Load() {
		return validationError(fingerprintTargetLost)
	}
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	return s.freezeFingerprintTarget(c, &task, &task)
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
	lookup := func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT id,COALESCE(source_work_id,0) FROM model_fingerprint_runs WHERE submission_id=?`, submissionID).Scan(&runID, &task.WorkID)
		if err == nil && task.WorkID != workID {
			return validationError("提交编号已用于另一份作品。")
		}
		return err
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		err := lookup(ctx, tx)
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
		if err := s.checkFingerprintOccupancy(task.GroupID, ""); err != nil {
			return err
		}
		if err := s.insertFingerprintRun(ctx, tx, &task, sourceRoute, submissionID, "workspace_admin"); err != nil {
			return err
		}
		runID, created = task.ID, true
		return nil
	})
	if fingerprintSubmissionConflict(err) {
		// The unique submission key, not a global queue lock, arbitrates
		// simultaneous retries. Only the successful inserter may dispatch.
		err = s.transaction(lookup)
		created = false
	}
	if err != nil {
		return 0, err
	}
	if created {
		s.enqueueFingerprintLocked(task)
		s.wakeScheduler()
	}
	return runID, nil
}

func fingerprintSubmissionConflict(err error) bool {
	var duplicate *mysql.MySQLError
	return errors.As(err, &duplicate) && duplicate.Number == 1062
}

// Empty model preserves the original work-preview conflict behaviour.
func (s *store) checkFingerprintOccupancy(groupID int64, model string) error {
	for _, task := range s.pendingTasks {
		if task.groupID == groupID {
			return errGroupRunActive
		}
	}
	for _, task := range s.fingerprintPending {
		if task.GroupID == groupID && (model == "" || model == task.Model) {
			return errGroupRunActive
		}
	}
	return nil
}

func (s *store) enqueueFingerprintLocked(task fingerprintTask) {
	v := &task.live
	v.ID, v.WorkID, v.StationID, v.GroupID, v.Model = task.ID, task.WorkID, task.StationID, task.GroupID, task.Model
	v.PackageVersion = task.Package.Version
	v.Status, v.CreatedAt = "queued", time.Now().UTC()
	v.QueueMS, v.TotalMS, v.IdleMS = fingerprintQueueTimeout.Milliseconds(), task.Total.Milliseconds(), task.Idle.Milliseconds()
	s.fingerprintPending[task.ID] = task
	s.signalWorkbench()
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
	task.live.Source = initiator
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
	task, ok := s.fingerprintPending[runID]
	if !ok || task.WorkID != workID || task.finishing {
		return sql.ErrNoRows
	}
	s.stopFingerprintLocked(task, fingerprintCancelledReason)
	return nil
}

func (s *store) stopFingerprintLocked(task fingerprintTask, reason string) {
	if task.finishing || task.stopReason != "" {
		return
	}
	if task.ctx != nil {
		if task.ctx.Err() != nil {
			return
		}
		task.cancel()
	}
	task.live.CancelRequested = true
	task.stopReason = reason
	s.fingerprintPending[task.ID] = task
	s.signalWorkbench()
	s.wakeScheduler()
}

func (s *store) releaseFingerprints(ids []int64) {
	s.queueMu.Lock()
	for _, id := range ids {
		delete(s.fingerprintPending, id)
	}
	s.queueMu.Unlock()
	s.workbench.advance(&s.workbench.fingerprintResults)
	s.wakeScheduler()
}

func (s *store) archiveQueuedFingerprints(ids []int64, reason string) {
	defer s.releaseFingerprints(ids)
	args := []any{reason, s.instanceID}
	for _, id := range ids {
		args = append(args, id)
	}
	for s.ctx.Err() == nil {
		err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status='error',error=?,finished_at=CURRENT_TIMESTAMP(3)
 WHERE status='queued' AND accepted_instance=? AND id IN (`+strings.Repeat("?,", len(ids)-1)+"?)", args...)
			return err
		})
		if err == nil {
			return
		}
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

const fingerprintReviewExpired = "疑似异常的复核依据已失效。"

// Caller holds queueMu, including at the final authorization of each question.
func (s *store) reviewExpiredLocked(task fingerprintTask) bool {
	if task.review.until.IsZero() {
		return false
	}
	c, err := s.currentConfig()
	return err != nil || !c.fingerprint.Enabled || c.fingerprintCycle != task.cycle ||
		!task.review.current(c, task.target(), s.detections.now()) ||
		task.evidenceIdentity != c.fingerprintIdentity(task.target(), s.fingerprintPackage.Version)
}

func (s *store) authorizeFingerprintSend(ctx context.Context, task fingerprintTask, number int) error {
	if err := s.checkDetectionTarget(ctx, task.endpoint, task.Relay); err != nil {
		return err
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	active, ok := s.fingerprintPending[task.ID]
	if !ok || active.live.StartedAt == nil || active.finishing || active.stopReason != "" || ctx.Err() != nil {
		return context.Canceled
	}
	// The sampler checks the release before each question. Once we hold
	// queueMu, revocations and cancellation cannot race this final target check.
	if err := s.validateFingerprintTask(task); err != nil {
		return err
	}
	if s.reviewExpiredLocked(task) {
		return validationError(fingerprintReviewExpired)
	}
	var report fingerprintResult
	if len(active.live.Result) > 0 {
		if err := json.Unmarshal(active.live.Result, &report); err != nil {
			return err
		}
	}
	if number != len(report.Questions)+1 || number > len(fingerprintChallenges) || number > 1 && !report.Questions[number-2].Completed {
		return validationError("采样题次已失效。")
	}
	report.Questions = append(report.Questions, fingerprintQuestion{Number: number, Status: "in_flight"})
	report.EstimateUSD = nil
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	active.live.Result = data
	s.fingerprintPending[task.ID] = active
	s.signalWorkbench()
	return nil
}

func (s *store) executeFingerprint(task fingerprintTask) {
	defer s.releaseFingerprints([]int64{task.ID})
	defer task.cancel()
	ctx, release := s.watchEndpoint(task.ctx, task.endpoint.EndpointID)
	defer release()
	var invalid atomic.Bool
	if task.WorkID == 0 && len(task.triggers) == 0 {
		task.invalid = &invalid
	}
	task.authorize = func(runContext context.Context, number int) error {
		return s.authorizeFingerprintSend(runContext, task, number)
	}
	task.progress = func(report fingerprintResult) {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		current, ok := s.fingerprintPending[task.ID]
		if !ok || current.finishing {
			return
		}
		var previous fingerprintResult
		if len(current.live.Result) > 0 && json.Unmarshal(current.live.Result, &previous) != nil {
			return
		}
		report.Questions = mergeFingerprintQuestions(previous.Questions, report.Questions)
		report.estimate(task.Price)
		if data, err := json.Marshal(report); err == nil {
			current.live.Result = data
			s.fingerprintPending[task.ID] = current
			s.signalWorkbench()
		}
	}
	var report fingerprintResult
	err := s.recheckFingerprintTarget(ctx, nil, task)
	if err == nil && !task.review.until.IsZero() {
		s.queueMu.Lock()
		if s.reviewExpiredLocked(task) {
			err = validationError(fingerprintReviewExpired)
		}
		s.queueMu.Unlock()
	}
	if err == nil {
		report, err = task.runner(ctx, task)
	}
	// This is the sole arbitration point. Never let delayed progress, a late
	// score or a second cancel modify an already sealed result.
	s.queueMu.Lock()
	current, ok := s.fingerprintPending[task.ID]
	if !ok || s.ctx.Err() != nil {
		s.queueMu.Unlock()
		return
	}
	current.finishing = true
	s.fingerprintPending[task.ID] = current
	reason := current.stopReason
	if reason == "" && s.reviewExpiredLocked(task) {
		reason = fingerprintReviewExpired
	}
	if ctx.Err() != nil {
		err = ctx.Err()
		if task.ctx.Err() == nil {
			task.invalidateTarget(err)
		}
		if errors.Is(task.ctx.Err(), context.DeadlineExceeded) {
			reason = "模型指纹运行超时。"
		}
	}
	if invalid.Load() && reason == "" {
		reason = fingerprintTargetLost
		for _, later := range s.fingerprintPending {
			if later.live.BatchID == task.live.BatchID && later.live.Round > task.live.Round && later.target() == task.target() {
				s.stopFingerprintLocked(later, reason)
			}
		}
	}
	s.queueMu.Unlock()
	var previous fingerprintResult
	if len(current.live.Result) > 0 {
		_ = json.Unmarshal(current.live.Result, &previous)
	}
	report.Questions = mergeFingerprintQuestions(previous.Questions, report.Questions)
	if reason != "" {
		err = errors.New(reason)
	}
	failure := report.finalize(task, err)
	if reason == "" {
		reason = failure
	}
	var unconfirmedArchive time.Time
	for s.saveFingerprintReport(task, reason, report, &unconfirmedArchive) != nil {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

func mergeFingerprintQuestions(previous, incoming []fingerprintQuestion) []fingerprintQuestion {
	for index, question := range incoming {
		number := question.Number
		if number == 0 {
			number = index + 1
		}
		if number < 1 || number > len(fingerprintChallenges) || number > len(previous)+1 {
			continue
		}
		if number > len(previous) {
			previous = append(previous, question)
			continue
		}
		stored := &previous[number-1]
		if stored.Status == "in_flight" {
			*stored = question
			continue
		}
		if !stored.Completed && question.Sent {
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

// A config stamp can be replaced by another node before we see COMMIT.
// Retain only this round's proposed local effects, never the sampler or key.
type fingerprintWrite struct {
	target                detectionTarget
	runID, cycle, covered int64
	identity, status      string
	at                    time.Time
	decision              fingerprintDecision
	progress              fingerprintProgress
}

// Called after configWitness or a terminal CAS waited out the writer. A queued row
// permits another terminal CAS, not another upstream request.
func (w *fingerprintWrite) committed(ctx context.Context, db workbenchReader, s *store) (bool, error) {
	if s.instanceID == "" || s.nodeID == "" {
		return false, errConfigPending
	}
	var queued, finished bool
	err := db.QueryRowContext(ctx, `SELECT r.status='queued' AND r.started_at IS NULL AND r.finished_at IS NULL,
 r.status=? AND r.finished_at IS NOT NULL AND e.decision->>'$.verdict'=?
 AND e.decision->>'$.last_run_id'=CAST(r.id AS CHAR)
 FROM model_fingerprint_runs r JOIN model_fingerprint_evidence e ON e.run_id=r.id
 WHERE r.id=? AND r.accepted_instance=? AND BINARY JSON_EXTRACT(r.sampling_egress_json,'$.instance_id')=BINARY JSON_QUOTE(?)
 AND r.station_id=? AND r.group_id=? AND BINARY r.model=? AND e.cycle=? AND BINARY e.identity_hash=?`,
		w.status, w.decision.Verdict, w.runID, s.instanceID, s.nodeID, w.target.StationID, w.target.GroupID, w.target.Model, w.cycle, w.identity).Scan(&queued, &finished)
	if err != nil {
		return false, err
	}
	if !queued && !finished {
		return false, errConfigPending
	}
	return finished, nil
}

func (s *store) saveFingerprintReport(task fingerprintTask, reason string, report fingerprintResult, unconfirmedArchive *time.Time) error {
	status := "success"
	if reason != "" {
		status = "error"
	}
	payload, err := json.Marshal(report)
	if err != nil {
		return err
	}
	s.queueMu.Lock()
	at := s.detections.now()
	s.queueMu.Unlock()
	w := fingerprintWrite{target: task.target(), runID: task.ID, cycle: task.cycle, covered: task.covered,
		identity: task.evidenceIdentity, status: status, at: at}
	writeResult := func(ctx context.Context, tx *sql.Tx) (bool, error) {
		result, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs SET status=?,error=NULLIF(?,''),result_json=?,started_at=FROM_UNIXTIME(?/1000),finished_at=CURRENT_TIMESTAMP(3)
 WHERE id=? AND status='queued' AND accepted_instance=?`, status, reason, payload, task.live.StartedAt.UnixMilli(), task.ID, s.instanceID)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		return n == 1, err
	}
	// Archive failures even while an unrelated configuration write is pending.
	// Never replace this round's own pending commit witness or publish config.
	c := s.config.current.Load()
	unrelatedPending := c != nil && c.status.Pending && (c.fpWrite == nil || c.fpWrite.runID != task.ID)
	if reason != "" && (unrelatedPending || !unconfirmedArchive.IsZero()) {
		w.decision = fingerprintDecision{Verdict: "ignored", Triggers: task.triggers}
		if len(task.triggers) > 0 && reason != fingerprintCancelledReason && reason != fingerprintReviewExpired {
			w.decision.Verdict = "error"
		}
		var updated bool
		err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			var err error
			updated, err = writeResult(ctx, tx)
			// The CAS waits out a previous COMMIT. On a lost reply, verify
			// that exact terminal row before applying local backoff once.
			if err == nil && !updated && !unconfirmedArchive.IsZero() {
				w.at = *unconfirmedArchive
				updated, err = w.committed(ctx, tx, s)
				return err
			}
			if err != nil || !updated {
				return err
			}
			_, err = tx.ExecContext(ctx, `UPDATE model_fingerprint_evidence SET started_day=?,
 decision=JSON_SET(decision,'$.verdict',?,'$.reason','配置提交结果待核实','$.last_run_id',run_id)
 WHERE run_id=?`, fingerprintDay(task.live.StartedAt.UnixMilli()), w.decision.Verdict, task.ID)
			if err == nil && w.decision.Verdict == "error" {
				*unconfirmedArchive = w.at
			}
			return err
		})
		if err == nil && updated && w.decision.Verdict == "error" {
			s.observeFingerprintDecision(w)
		}
		return err
	}
	return s.commitConfig(context.Background(), func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		if updated, err := writeResult(ctx, tx); err != nil || !updated {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE model_fingerprint_evidence SET started_day=? WHERE run_id=?", fingerprintDay(task.live.StartedAt.UnixMilli()), task.ID); err != nil {
			return err
		}
		if err := next.finishFingerprintDecision(ctx, tx, task, report, reason, &w.decision); err != nil {
			return err
		}
		if w.decision.Verdict != "ignored" {
			w.progress = next.fpProgress[task.target()]
			next.fpWrite = &w
		}
		return nil
	})
}
