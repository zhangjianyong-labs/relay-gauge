package relaygauge

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"
)

type reviewReminder struct {
	id                  int64
	target              qualityKey
	generated, firstUse time.Time
}

// All pending works share one interval. Registration order is therefore
// deadline order even after an interval change. Index by target so that a
// successful relay only visits matching works.
type reviewSchedule struct {
	mu       sync.Mutex
	now      func() time.Time
	wake     chan struct{}
	timer    *time.Timer
	pending  []*reviewReminder
	byTarget map[qualityKey][]*reviewReminder
}

func (q *reviewSchedule) reschedule(enabled bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !enabled {
		if q.timer != nil {
			q.timer.Stop()
		}
		q.pending = nil
		q.byTarget = nil
		return
	}
	signalBackground(q.wake)
}

func (s *store) scheduleReviewReminder(task runTask) {
	q := &s.reviews
	q.mu.Lock()
	defer q.mu.Unlock()
	c, err := s.currentConfig()
	if err != nil || !c.reminders.Enabled {
		return
	}
	combo := detectionTarget{StationID: task.stationID, GroupID: task.groupID, Model: task.model}
	target := c.groups[task.groupID].qualityKey(combo, "manual")
	work := &reviewReminder{id: task.id, target: target, generated: q.now()}
	if q.byTarget == nil {
		q.byTarget = make(map[qualityKey][]*reviewReminder)
	}
	q.byTarget[target] = append(q.byTarget[target], work)
	q.pending = append(q.pending, work)
	if len(q.pending) == 1 {
		signalBackground(q.wake)
	}
}

func (s *store) observeReviewActivity(target detectionTarget, finished time.Time) {
	q := &s.reviews
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.byTarget) == 0 {
		return
	}
	c, err := s.currentConfig()
	if err != nil {
		return
	}
	for _, work := range q.byTarget[c.groups[target.GroupID].qualityKey(target, "manual")] {
		if finished.After(work.generated) {
			// Keep the earliest qualifying completion so shortening the
			// interval never counts use outside the new window.
			work.firstUse = earlier(work.firstUse, finished)
		}
	}
}

func (s *store) runReviewReminders() {
	defer s.reviews.reschedule(false)
	q := &s.reviews
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-q.wake:
		}
		if err := s.processReviewReminders(time.Time{}); err != nil {
			slog.Warn("notification.reminder_failed", "event", "notification.reminder_failed")
		}
	}
}

// Serialize setting changes with the decision to consume one deadline.
// Never hold the activity lock during SQL or wait for config under it.
func (s *store) processReviewReminders(now time.Time) error {
	for {
		s.config.mu.Lock()
		id := s.takeReviewReminder(now)
		if id == 0 {
			s.config.mu.Unlock()
			return nil
		}
		// Like a route alert, this transaction creates at most one notification.
		// Reconcile a lost COMMIT receipt by its allocated ID. Retry the full
		// eligibility check once only if no insert could have committed.
		write := func(ctx context.Context, tx *sql.Tx) error {
			return notifyReviewReminder(ctx, tx, id)
		}
		pending, err := s.writeRouteAlert(0, write)
		if err != nil && pending == 0 && s.ctx.Err() == nil {
			_, err = s.writeRouteAlert(0, write)
		}
		s.config.mu.Unlock()
		if err != nil {
			signalBackground(s.reviews.wake)
			return err
		}
	}
}

func (s *store) takeReviewReminder(now time.Time) int64 {
	q := &s.reviews
	q.mu.Lock()
	defer q.mu.Unlock()
	c, err := s.currentConfig()
	if err != nil || !c.reminders.Enabled {
		return 0
	}
	if now.IsZero() {
		now = q.now()
	}
	for len(q.pending) > 0 {
		work := q.pending[0]
		due := work.generated.Add(time.Duration(c.reminders.IntervalMinutes) * time.Minute)
		if due.After(now) {
			if q.timer == nil {
				q.timer = time.AfterFunc(due.Sub(now), func() { signalBackground(q.wake) })
			} else {
				q.timer.Reset(due.Sub(now))
			}
			return 0
		}
		q.pending[0] = nil
		q.pending = q.pending[1:]
		matching := q.byTarget[work.target]
		matching[0] = nil
		if len(matching) == 1 {
			delete(q.byTarget, work.target)
		} else {
			q.byTarget[work.target] = matching[1:]
		}
		if !work.firstUse.IsZero() && !work.firstUse.After(due) {
			return work.id
		}
	}
	return 0
}
