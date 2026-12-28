package relaygauge

import (
	"cmp"
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"
)

// Legacy configuration writers still use this row. Local dispatch never takes it.
func lockGenerationScheduler(ctx context.Context, tx *sql.Tx) error {
	var id int
	return tx.QueryRowContext(ctx, "SELECT id FROM generation_scheduler WHERE id = 1 FOR UPDATE").Scan(&id)
}

func (s *store) wakeScheduler() {
	signalBackground(s.schedulerWake)
}

func (s *store) scheduleGenerations() {
	defer s.group.Done()
	for {
		review := s.submitDetections()
		for s.dispatchNextGeneration() {
		}
		next, _ := s.fingerprintTick()
		next = earlier(next, review)
		var deadline <-chan time.Time
		var timer *time.Timer
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			deadline = timer.C
		}
		select {
		case <-s.ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return
		case <-s.schedulerWake:
			if timer != nil {
				timer.Stop()
			}
		case <-deadline:
		}
	}
}

// Capacity and group ownership last through the terminal write. A queued
// cancellation does not consume a slot or wait for a runner to exit.
func (s *store) fingerprintTick() (time.Time, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	var next time.Time
	if s.closed || s.ctx.Err() != nil {
		return next, nil
	}
	capacity := s.fingerprintSlots
	if capacity == 0 {
		c, err := s.currentConfig()
		if err == nil {
			capacity = max(1, c.fingerprint.Concurrency)
		}
	}
	busy := map[int64]bool{}
	now := time.Now().UTC()
	var queue []fingerprintTask
	stopped := map[string][]int64{}
	for id, task := range s.fingerprintPending {
		if task.live.StartedAt != nil {
			busy[task.GroupID] = true
			capacity--
			continue
		}
		if task.finishing {
			continue
		}
		deadline := task.live.CreatedAt.Add(fingerprintQueueTimeout)
		if task.stopReason == "" && !task.review.until.IsZero() {
			if s.reviewExpiredLocked(task) {
				task.stopReason = fingerprintReviewExpired
			} else {
				deadline = earlier(deadline, now.Add(task.review.until.Sub(s.detections.now())))
			}
		}
		if task.stopReason == "" && !now.Before(deadline) {
			task.stopReason = "模型指纹排队超时。"
		}
		if task.stopReason != "" {
			task.finishing = true
			s.fingerprintPending[id] = task
			stopped[task.stopReason] = append(stopped[task.stopReason], id)
			continue
		}
		queue = append(queue, task)
		next = earlier(next, deadline)
	}
	for reason, ids := range stopped {
		s.group.Go(func() { s.archiveQueuedFingerprints(ids, reason) })
	}
	priority := func(t fingerprintTask) int {
		tier := 0
		if t.live.Source == "batch" {
			tier = 2
		} else if len(t.triggers) > 0 {
			tier = 1
			if !slices.Contains(t.triggers, fpReview) && !slices.Contains(t.triggers, fpRecovery) {
				tier = 3
			}
		}
		return max(0, tier-int(now.Sub(t.live.CreatedAt)/(2*time.Minute)))
	}
	slices.SortFunc(queue, func(a, b fingerprintTask) int {
		if order := cmp.Compare(priority(a), priority(b)); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	for _, task := range queue {
		if capacity <= 0 {
			break
		}
		if busy[task.GroupID] {
			continue
		}
		busy[task.GroupID] = true
		capacity--
		task.ctx, task.cancel = context.WithTimeout(s.ctx, task.Total)
		task.covered = s.detections.progress(detectionKey{task.target(), true}).successes
		started := s.detections.now().UTC()
		task.live.StartedAt = &started
		task.live.Status = "running"
		s.fingerprintPending[task.ID] = task
		s.group.Go(func() { s.executeFingerprint(task) })
		s.signalWorkbench()
	}
	return next, nil
}

func (s *store) dispatchNextGeneration() bool {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return false
	}
	var next runTask
	running := 0
	for _, task := range s.pendingTasks {
		if task.live.Status == "running" {
			running++
			continue
		}
		if !task.finishing && (next.id == 0 || next.automatic && !task.automatic || next.automatic == task.automatic && task.id < next.id) {
			next = task
		}
	}
	if next.id == 0 || running >= s.pelicanSlots {
		return false
	}
	next.covered = s.detections.progress(next.detectionKey()).successes
	next.live.Status = "running"
	s.pendingTasks[next.id] = next
	s.group.Go(func() { s.completeRun(next) })
	s.signalWorkbench()
	return true
}

func (s *store) cancelGeneration(id int64) error {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	task, ok := s.pendingTasks[id]
	if !ok || task.finishing {
		return sql.ErrNoRows
	}
	task.cancel()
	task.live.CancelRequested = true
	s.pendingTasks[id] = task
	if task.live.Status == "queued" {
		// Do not wait for capacity to archive an unstarted cancellation.
		task.finishing = true
		s.pendingTasks[id] = task
		s.group.Go(func() { s.completeRun(task) })
	}
	s.signalWorkbench()
	return nil
}

func (s *store) localDetections() map[string]any {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	runs := make([]runView, 0, len(s.pendingTasks))
	for _, id := range slices.Sorted(maps.Keys(s.pendingTasks)) {
		runs = append(runs, s.pendingTasks[id].live)
	}
	fps := make([]fingerprintRunView, 0, len(s.fingerprintPending))
	for _, id := range slices.Sorted(maps.Keys(s.fingerprintPending)) {
		fps = append(fps, s.fingerprintPending[id].live)
	}
	return map[string]any{"runs": runs, "fingerprints": fps, "pelican_demands": s.pendingPelicanDemands()}
}
