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
	elapsed := now.Sub(u.lastValid)
	var reasons []string
	if selected {
		if u.lastValid.IsZero() {
			reasons = append(reasons, "first")
		} else if elapsed >= time.Duration(r.validity)*time.Minute {
			reasons = append(reasons, "expired")
		}
	}
	if u.successes >= r.threshold && elapsed >= time.Duration(r.cooldown)*time.Minute {
		reasons = append(reasons, "count")
	}
	return reasons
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
	requestID  string
	selected   bool
	reasons    []string
	at         time.Time
	generation uint64
	until      time.Time
}

func (d detectionDemand) current(c *nodeConfig, k detectionKey, now time.Time) bool {
	if k.fingerprint {
		if !c.fingerprint.Enabled || d.generation != uint64(c.fingerprintCycle) {
			return false
		}
		if d.until.IsZero() {
			return true
		}
		// A threshold change can clear a suspicion without changing the enable cycle.
		state := c.fpProgress[k.detectionTarget]
		state.expire(c.fingerprint, now.UnixMilli())
		return !state.Avoiding && state.Mismatches > 0 && now.Before(d.until)
	}
	return c.auto.Enabled && c.auto.Generation == d.generation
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
		s.observeUsage(c, key, detectionRules{p.ValidityMinutes, p.CooldownMinutes, int64(p.RequestThreshold)}, record.ID, selected, pending, p.Generation)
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
		s.observeUsage(c, key, detectionRules{f.ValidityMinutes, f.CooldownMinutes, int64(f.SuccessThreshold)}, record.ID, selected, false, uint64(c.fingerprintCycle))
	}
}

func (s *store) observeUsage(c *nodeConfig, k detectionKey, rules detectionRules, requestID string, selected, pending bool, generation uint64) {
	now := s.detections.now()
	u := s.detections.progress(k)
	reasons := u.observe(rules, now, selected)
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
	s.detections.waiting[k] = detectionDemand{reasons: reasons, at: now, generation: generation, requestID: requestID, selected: selected}
	s.signalWorkbench()
	s.wakeScheduler()
}

// Wakeups come from an eligible use or a slot release, never from ordinary
// expiry. A different task occupying the group leaves this demand intact.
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
	if !d.current(c, k, s.detections.now()) || !s.fingerprintPackage.supports(k.Model) || c.fingerprintIdentity(k.detectionTarget, s.fingerprintPackage.Version) != s.detections.progress(k).identity {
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
	task := fingerprintTask{StationID: k.StationID, GroupID: k.GroupID, Model: k.Model, triggers: d.reasons}
	task.Package, task.runner = s.localFingerprintRelease(active)
	if task.runner == nil {
		return errFingerprintDisabled
	}
	if err := s.freezeFingerprintTarget(c, &task, nil); err != nil {
		return err
	}
	if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		return s.insertFingerprintRun(ctx, tx, &task, fingerprintRouteSnapshot{}, rand.Text(), d.reasons[0])
	}); err != nil {
		return err
	}
	s.enqueueFingerprintLocked(task)
	return nil
}

// Only a committed valid round covers successes present when execution began.
// A suspected mismatch schedules one review, including when business is idle.
func (s *store) observeFingerprintDecision(task fingerprintTask, d fingerprintDecision) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	c, err := s.currentConfig()
	if err != nil || !c.fingerprint.Enabled || task.cycle != c.fingerprintCycle || task.evidenceIdentity != c.fingerprintIdentity(task.target(), s.fingerprintPackage.Version) {
		return
	}
	k := detectionKey{task.target(), true}
	u := s.detections.progress(k)
	now := s.detections.now()
	switch d.Verdict {
	case "match", "mismatch", "uncertain":
		u.identity = task.evidenceIdentity
		u.completed(now, task.covered)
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
				s.detections.waiting[k] = detectionDemand{reasons: []string{fpReview}, at: due, generation: uint64(task.cycle), until: until}
			}
		}
	case "error":
		if len(task.triggers) > 0 {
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
