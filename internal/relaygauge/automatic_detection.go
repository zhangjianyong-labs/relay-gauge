package relaygauge

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"relaygauge/internal/responses"
)

type detectionRules struct {
	validity, cooldown int
	threshold          int64
}

func (c *nodeConfig) detectionRules(k detectionKey) detectionRules {
	if k.fingerprint {
		f := c.fingerprint
		return detectionRules{f.ValidityMinutes, f.CooldownMinutes, int64(f.SuccessThreshold)}
	}
	p := c.auto
	return detectionRules{p.ValidityMinutes, p.CooldownMinutes, int64(p.RequestThreshold)}
}

type detectionUsage struct {
	identity  string
	successes int64
	lastValid time.Time
	lastWork  int64
	failures  int
	retryAt   time.Time
}

// Selection can trigger first use or expiry. A slow response completing after
// expiry is not another use; only the success crossing the threshold can arm it.
func (u *detectionUsage) observe(r detectionRules, now time.Time, selected bool) []string {
	if !selected {
		u.successes++
		if u.successes != r.threshold {
			return nil
		}
	}
	if now.Before(u.retryAt) {
		return nil
	}
	var reasons []string
	if selected {
		if u.lastValid.IsZero() {
			reasons = append(reasons, "first")
		} else if u.expired(r, now) {
			reasons = append(reasons, "expired")
		}
	}
	if u.countDue(r, now) {
		reasons = append(reasons, "count")
	}
	return reasons
}

func (u *detectionUsage) expired(r detectionRules, at time.Time) bool {
	return !u.lastValid.IsZero() && at.Sub(u.lastValid) >= time.Duration(r.validity)*time.Minute
}

func (u *detectionUsage) countDue(r detectionRules, at time.Time) bool {
	return u.successes >= r.threshold && at.Sub(u.lastValid) >= time.Duration(r.cooldown)*time.Minute
}

func (u *detectionUsage) completed(now time.Time, covered int64) {
	u.retryAt = time.Time{}
	u.failures = 0
	u.lastValid = now
	u.successes = max(0, u.successes-covered)
}

type detectionKey struct {
	detectionTarget
	fingerprint bool
}

func (t runTask) detectionKey() detectionKey {
	return detectionKey{detectionTarget{t.stationID, t.groupID, t.model}, false}
}

// Owned by the local executor under queueMu. Never wait for config publication
// or a probe demand registration while holding this lock.
type detectionActivity struct {
	usage   map[detectionKey]*detectionUsage
	waiting map[detectionKey]detectionDemand
	clock   func() time.Time
}

type detectionDemand struct {
	requestID string
	selected  bool
	reasons   []string
	at        time.Time
	// Revalidate each reason at its last qualifying use, not at slot
	// release. Waiting longer must not turn idle time into a new use.
	expiryUse, countUse time.Time
	generation          uint64
	submissionID        string
	retries             int
	fingerprintReview
}

// Bind a review to the effective mismatch. An inconclusive manual round
// changes LastRunID but must leave this review intact.
type fingerprintReview struct {
	runID int64
	until time.Time
}

func (r fingerprintReview) current(c *nodeConfig, t detectionTarget, now time.Time) bool {
	if r.until.IsZero() {
		return true
	}
	state := c.fpProgress[t]
	state.expire(c.fingerprint, now.UnixMilli())
	return r.runID > 0 && now.Before(r.until) && !state.Avoiding && state.Mismatches > 0 && state.EffectiveRunID == r.runID
}

func (d detectionDemand) current(c *nodeConfig, k detectionKey, now time.Time) bool {
	if k.fingerprint {
		if !c.fingerprint.Enabled || d.generation != uint64(c.fingerprintCycle) {
			return false
		}
		return d.fingerprintReview.current(c, k.detectionTarget, now)
	}
	return c.auto.Enabled && c.auto.Generation == d.generation
}

// Recheck under queueMu before admission, even when the group is still
// occupied. Discarding a reason never consumes the accumulated successes.
func (s *store) recheckDemand(c *nodeConfig, k detectionKey, d *detectionDemand) bool {
	if !d.current(c, k, s.detections.now()) {
		delete(s.detections.waiting, k)
		return false
	}
	if !d.until.IsZero() {
		return true
	}
	rules := c.detectionRules(k)
	u := s.detections.usage[k]
	before := len(d.reasons)
	d.reasons = slices.DeleteFunc(d.reasons, func(reason string) bool {
		switch reason {
		case "expired":
			return !u.expired(rules, d.expiryUse)
		case "count":
			return !u.countDue(rules, d.countUse)
		}
		return false
	})
	if len(d.reasons) != before {
		if len(d.reasons) == 0 {
			delete(s.detections.waiting, k)
		} else {
			s.detections.waiting[k] = *d
		}
		s.signalWorkbench()
	}
	return len(d.reasons) > 0
}

func (a *detectionActivity) now() time.Time {
	if a.clock != nil {
		return a.clock()
	}
	return time.Now()
}

func (a *detectionActivity) progress(k detectionKey) *detectionUsage {
	if a.usage == nil {
		a.usage = make(map[detectionKey]*detectionUsage)
		a.waiting = make(map[detectionKey]detectionDemand)
	}
	if a.usage[k] == nil {
		a.usage[k] = &detectionUsage{}
	}
	return a.usage[k]
}

func (s *store) observeAutomaticDetection(record responses.RequestRecord, selected bool) {
	t := detectionTarget{record.StationID, record.GroupID, record.Model}
	if t.StationID <= 0 || t.GroupID <= 0 || !isGPTModel(t.Model) {
		return
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	c, err := s.currentConfig()
	if err != nil || !slices.Contains(c.channels[t.Model], t.GroupID) || c.groups[t.GroupID].stationID != t.StationID {
		return
	}
	p := c.auto
	if p.Enabled && record.CodexCLI {
		key := detectionKey{t, false}
		u := s.detections.progress(key)
		latest := c.judgments[c.groups[t.GroupID].qualityKey(t, "manual")]
		pending := p.PendingLimit && (latest.Pending || u.lastWork > latest.LatestWorkID)
		s.observeUsage(c, key, record.ID, selected, pending, p.Generation)
	}
	f := c.fingerprint
	pkg := s.fingerprintPackage
	if f.Enabled && (record.CodexCLI || f.AllClients) && pkg.supports(t.Model) && c.release.check(pkg) == nil {
		key := detectionKey{t, true}
		u := s.detections.progress(key)
		identity := c.fingerprintIdentity(t, pkg.Version)
		if u.identity != identity {
			*u = detectionUsage{identity: identity}
			delete(s.detections.waiting, key)
		}
		s.observeUsage(c, key, record.ID, selected, false, uint64(c.fingerprintCycle))
	}
}

func (s *store) observeUsage(c *nodeConfig, k detectionKey, requestID string, selected, pending bool, generation uint64) {
	now := s.detections.now()
	u := s.detections.progress(k)
	reasons := u.observe(c.detectionRules(k), now, selected)
	if pending {
		reasons = slices.DeleteFunc(reasons, func(reason string) bool { return reason == "count" })
	}
	if len(reasons) == 0 {
		return
	}
	if d, ok := s.detections.waiting[k]; ok && d.current(c, k, now) {
		if !d.until.IsZero() {
			return
		}
		for _, reason := range reasons {
			switch reason {
			case "count":
				d.countUse = now
			case "expired":
				d.expiryUse = now
			}
			if !slices.Contains(d.reasons, reason) {
				d.reasons = append(d.reasons, reason)
				s.signalWorkbench()
			}
		}
		s.detections.waiting[k] = d
		return
	}
	for _, task := range s.pendingTasks {
		if task.automatic && task.detectionKey() == k {
			return
		}
	}
	if k.fingerprint {
		for _, task := range s.fingerprintPending {
			if len(task.triggers) > 0 && task.target() == k.detectionTarget {
				return
			}
		}
	}
	s.detections.waiting[k] = detectionDemand{
		reasons: reasons, at: now, countUse: now, expiryUse: now,
		generation: generation, requestID: requestID, selected: selected,
	}
	s.signalWorkbench()
	s.wakeScheduler()
}

// Wakeups come from an eligible use, a review deadline or a slot release,
// never from ordinary expiry. A different task occupying the group leaves this demand intact.
func (s *store) submitDetections() time.Time {
	s.queueMu.Lock()
	var next time.Time
	var keys []detectionKey
	now := s.detections.now()
	c, err := s.currentConfig()
	if err != nil {
		s.queueMu.Unlock()
		return next
	}
	for k, d := range s.detections.waiting {
		if !d.current(c, k, now) {
			delete(s.detections.waiting, k)
		} else if now.Before(d.at) {
			next = earlier(next, time.Now().Add(d.at.Sub(now)))
		} else {
			keys = append(keys, k)
		}
	}
	slices.SortFunc(keys, func(a, b detectionKey) int { return s.detections.waiting[a].at.Compare(s.detections.waiting[b].at) })
	s.queueMu.Unlock()
	for _, k := range keys {
		if k.fingerprint {
			s.submitFingerprintDemand(k)
		} else {
			s.enqueueGenerationRuns([]RunTarget{{StationID: k.StationID, GroupID: k.GroupID}}, k.Model, localPelicanDemand)
		}
	}
	return next
}

// Attribute coalesced work to the request that created the demand. A scheduled
// review has no originating business request.
func (d detectionDemand) warnSubmission(k detectionKey, err error) {
	if err == nil || errors.Is(err, errGroupRunActive) {
		return
	}
	if d.requestID == "" {
		slog.Warn("自动检测未能入队", "group_id", k.GroupID, "fingerprint", k.fingerprint, "error_type", fmt.Sprintf("%T", err))
		return
	}
	kind, phase := "pelican", "_request_succeeded"
	if k.fingerprint {
		kind = "fingerprint"
	}
	if d.selected {
		phase = "_channel_selected"
	}
	record := responses.RequestRecord{ID: d.requestID}
	record.WarnStorageFailure("codex."+kind+"_submit_failed", kind+phase, err)
}

func (s *store) submitFingerprintDemand(k detectionKey) (err error) {
	s.queueMu.Lock()
	d, ok := s.detections.waiting[k]
	defer func() { d.warnSubmission(k, err) }()
	defer s.queueMu.Unlock()
	if !ok || s.closed || s.ctx.Err() != nil || s.detections.now().Before(d.at) {
		return nil
	}
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	if !s.recheckDemand(c, k, &d) {
		return nil
	}
	if !s.fingerprintPackage.supports(k.Model) || c.fingerprintIdentity(k.detectionTarget, s.fingerprintPackage.Version) != s.detections.progress(k).identity {
		delete(s.detections.waiting, k)
		return nil
	}
	if err := s.checkFingerprintOccupancy(k.GroupID, k.Model); err != nil {
		return err
	}
	delete(s.detections.waiting, k)
	if !s.checkFingerprintCopy() {
		return errFingerprintDisabled
	}
	active, err := s.readFingerprintRelease(s.ctx, nil)
	if err != nil {
		return err
	}
	task := fingerprintTask{StationID: k.StationID, GroupID: k.GroupID, Model: k.Model, triggers: d.reasons, review: d.fingerprintReview}
	task.Package, task.runner = s.localFingerprintRelease(active)
	if task.runner == nil {
		return errFingerprintDisabled
	}
	if err := s.freezeFingerprintTarget(c, &task, nil); err != nil {
		return err
	}
	if d.submissionID == "" {
		d.submissionID = rand.Text()
	}
	var written bool
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := s.insertFingerprintRun(ctx, tx, &task, fingerprintRouteSnapshot{}, d.submissionID, d.reasons[0]); err != nil {
			return err
		}
		written = true
		return nil
	})
	if err != nil && !d.until.IsZero() {
		if written {
			committed, checkErr := s.verifyReviewAdmission(d.submissionID, task)
			if checkErr != nil {
				return checkErr
			}
			if committed {
				err = nil
			}
		}
		// Only a known rollback can rearm a review. No upstream work
		// has started. Recompute the scheduler deadline even when idle.
		if err != nil && d.retries < 3 {
			d.at = s.detections.now().Add(time.Second << d.retries)
			d.retries++
			if d.current(c, k, d.at) {
				s.detections.waiting[k] = d
				s.wakeScheduler()
			}
		}
	}
	if err == nil {
		s.enqueueFingerprintLocked(task)
	}
	return err
}

// Lock by unique submission alone to wait out COMMIT. A different owner or
// missing evidence must not look like a missing submission (safe to retry).
func (s *store) verifyReviewAdmission(submission string, task fingerprintTask) (bool, error) {
	if s.nodeID == "" || s.instanceID == "" {
		return false, errStoreUnavailable
	}
	var committed bool
	err := s.fingerprintTransaction(storeTimeout, func(ctx context.Context, tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT r.id=? AND r.accepted_instance=?
 AND BINARY JSON_EXTRACT(r.sampling_egress_json,'$.instance_id')=BINARY JSON_QUOTE(?)
 AND r.station_id=? AND r.group_id=? AND BINARY r.model=? AND BINARY r.package_version=?
 AND r.initiator=? AND r.status='queued' AND r.started_at IS NULL AND r.finished_at IS NULL
 AND e.cycle=? AND BINARY e.identity_hash=? AND e.automatic AND NOT e.ordinary
 FROM model_fingerprint_runs r LEFT JOIN model_fingerprint_evidence e ON e.run_id=r.id
 WHERE r.submission_id=? FOR SHARE`, task.ID, s.instanceID, s.nodeID, task.StationID, task.GroupID,
			task.Model, task.Package.Version, fpReview, task.cycle, task.evidenceIdentity, submission).Scan(&committed)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err == nil && !committed {
			return validationError("模型指纹复核提交记录不符。")
		}
		return err
	})
	return committed, err
}

// Only a committed valid round covers successes present when execution began.
// A suspected mismatch schedules one review, including when business is idle.
func (s *store) observeFingerprintDecision(w fingerprintWrite) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	c, err := s.currentConfig()
	// Only a technical backoff can use the last published snapshot while
	// configuration is pending. It never authorizes work or affects quality.
	if errors.Is(err, errConfigPending) && w.decision.Verdict == "error" {
		c = s.config.current.Load()
	}
	if c == nil || !c.fingerprint.Enabled || w.cycle != c.fingerprintCycle || w.identity != c.fingerprintIdentity(w.target, s.fingerprintPackage.Version) {
		return
	}
	k := detectionKey{w.target, true}
	u := s.detections.progress(k)
	d, now := w.decision, w.at
	switch d.Verdict {
	case "match", "mismatch", "uncertain":
		u.identity = w.identity
		u.completed(now, w.covered)
		// A review is consumed when admitted. An inconclusive manual round
		// must leave a still-pending review at its original deadline.
		if d.Verdict == "uncertain" && !s.detections.waiting[k].until.IsZero() {
			return
		}
		delete(s.detections.waiting, k)
		if d.Verdict == "mismatch" && d.Mismatches > 0 && !d.Avoiding {
			due := now.Add(time.Duration(c.fingerprint.ReviewMinutes) * time.Minute)
			until := now.Add(time.Duration(c.fingerprint.WindowHours) * time.Hour)
			if d.SinceMS > 0 {
				until = time.UnixMilli(d.SinceMS).Add(time.Duration(c.fingerprint.WindowHours) * time.Hour)
			}
			if due.Before(until) {
				s.detections.waiting[k] = detectionDemand{reasons: []string{fpReview}, at: due, generation: uint64(w.cycle),
					fingerprintReview: fingerprintReview{runID: w.runID, until: until}}
			}
		}
	case "error":
		if len(d.Triggers) > 0 {
			u.failed(now)
		}
	}
}

const localPelicanDemand = -2

func (u *detectionUsage) failed(now time.Time) {
	delays := [...]int{5, 15, 30, 60}
	u.retryAt = now.Add(time.Duration(delays[min(u.failures, len(delays)-1)]) * time.Minute)
	u.failures = min(u.failures+1, len(delays))
}

// Only startup reads history. Both snapshots carry the stable accepting node,
// unlike the per-process owner used to arbitrate terminal writes.
func (s *store) restoreDetectionTimes(ctx context.Context) error {
	if s.nodeID == "" {
		return nil
	}
	rows, err := s.conn.QueryContext(ctx, `SELECT r.station_id,g.group_id,r.model,MAX(r.id),MAX(n.created_at),''
 FROM runs r JOIN run_groups g ON g.run_id=r.id JOIN run_endpoints ep ON ep.run_id=r.id
 JOIN workspace_notifications n ON n.kind='detection' AND n.source_id=r.id AND n.outcome='success'
 WHERE r.status='success' AND r.html IS NOT NULL AND g.group_id IS NOT NULL
 AND BINARY JSON_EXTRACT(IF(JSON_VALID(ep.snapshot),ep.snapshot,'{}'),'$.instance_id')=BINARY JSON_QUOTE(?)
 GROUP BY r.station_id,g.group_id,r.model
 UNION ALL
 SELECT r.station_id,r.group_id,r.model,0,MAX(r.finished_at),e.identity_hash
 FROM model_fingerprint_runs r JOIN model_fingerprint_evidence e ON e.run_id=r.id
 WHERE r.status='success' AND r.finished_at IS NOT NULL AND e.identity_hash<>''
 AND e.decision->>'$.verdict' IN ('match','mismatch','uncertain')
 AND BINARY JSON_EXTRACT(IF(JSON_VALID(r.sampling_egress_json),r.sampling_egress_json,'{}'),'$.instance_id')=BINARY JSON_QUOTE(?)
 GROUP BY r.station_id,r.group_id,r.model,e.identity_hash`, s.nodeID, s.nodeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k detectionKey
		var u detectionUsage
		if err := rows.Scan(&k.StationID, &k.GroupID, &k.Model, &u.lastWork, &u.lastValid, &u.identity); err != nil {
			return err
		}
		k.fingerprint = u.identity != ""
		current := s.detections.progress(k)
		if u.lastValid.After(current.lastValid) {
			*current = u
		}
	}
	return rows.Err()
}

func (s *store) localFingerprintProgress(t detectionTarget, p *fingerprintProgress) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	k := detectionKey{t, true}
	p.Successes, p.Failures, p.LastValidMS, p.BackoffMS, p.LastUseMS, p.WaitingMS = 0, 0, 0, 0, 0, 0
	if !p.Avoiding {
		p.NextMS = 0
	}
	u := s.detections.usage[k]
	c, err := s.currentConfig()
	if err != nil || u == nil || u.identity != c.fingerprintIdentity(t, s.fingerprintPackage.Version) {
		return
	}
	p.Successes, p.Failures = u.successes, u.failures
	if !u.lastValid.IsZero() {
		p.LastValidMS = u.lastValid.UnixMilli()
	}
	if !u.retryAt.IsZero() {
		p.BackoffMS = u.retryAt.UnixMilli()
	}
	if d, ok := s.detections.waiting[k]; ok && d.current(c, k, s.detections.now()) {
		if d.until.IsZero() {
			p.WaitingMS = d.at.UnixMilli()
		} else {
			p.NextMS = d.at.UnixMilli()
		}
	}
}
