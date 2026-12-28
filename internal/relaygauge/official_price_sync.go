package relaygauge

import (
	"log/slog"
	"sync"
	"time"

	"relaygauge/internal/logging"
)

type priceRuntime struct {
	mu                        sync.Mutex
	plan                      priceSchedule
	next                      time.Time
	failures                  int
	running, filling, pending bool
	last, message, fillError  string
	counts                    map[string]priceCounts
}

func nextPriceCheck(now time.Time, at string, failures int) time.Time {
	t := now.In(time.FixedZone("CST", 8*3600))
	clock, _ := time.Parse("15:04", at)
	next := time.Date(t.Year(), t.Month(), t.Day(), clock.Hour(), clock.Minute(), 0, 0, t.Location()).UTC()
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	if failures >= 1 && failures <= 3 {
		retry := now.Add([]time.Duration{10 * time.Minute, time.Hour, 6 * time.Hour}[failures-1])
		if retry.Before(next) {
			return retry
		}
	}
	return next
}

func (c *nodeConfig) priceProxyReady() bool {
	return c.priceProxy.Available && c.nodes[c.priceProxy.ID] != nil
}

func (c *nodeConfig) effectivePriceSchedule() priceSchedule {
	plan := c.priceSchedule
	plan.Enabled = plan.Enabled && c.priceProxyReady()
	return plan
}

// The list only previews the deadline. A reader with an older configuration
// must never move a timer or discard a pending retry.
func (p *priceRuntime) preview(plan priceSchedule, now time.Time) time.Time {
	if !plan.Enabled || p.running {
		return time.Time{}
	}
	if plan == p.plan && !p.next.IsZero() {
		return p.next
	}
	return nextPriceCheck(now, plan.Time, 0)
}

// Caller holds mu. A wake without a schedule change preserves the deadline,
// including a retry or a check that has already become due.
func (p *priceRuntime) deadline(c *nodeConfig, now time.Time) time.Time {
	plan := c.effectivePriceSchedule()
	if plan != p.plan {
		p.plan, p.failures, p.next = plan, 0, time.Time{}
	}
	if p.running {
		return time.Time{}
	}
	p.next = p.preview(plan, now)
	return p.next
}

func (s *store) schedulePrices() {
	defer s.group.Done()
	s.requestPriceBackfill()
	for s.ctx.Err() == nil {
		var tick <-chan time.Time
		var timer *time.Timer
		if c, err := s.currentConfig(); err == nil {
			p := &s.priceState
			p.mu.Lock()
			due := p.deadline(c, time.Now())
			p.mu.Unlock()
			if !due.IsZero() {
				timer = time.NewTimer(time.Until(due))
				tick = timer.C
			}
		}
		select {
		case <-s.ctx.Done():
		case <-s.priceWake:
		case <-tick:
			_ = s.configurePrices(nil, false)
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// A nil binding with manual=false is the timer path. Reserve a local slot
// before "save and check" so a busy response never changes the binding.
func (s *store) configurePrices(binding *string, manual bool) error {
	if binding != nil && !manual {
		err := s.savePriceProxy(*binding)
		s.wakePrices()
		return err
	}
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	p := &s.priceState
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return validationError("已有核查正在进行，请稍后重试。")
	}
	if !manual {
		if due := p.deadline(c, time.Now()); due.IsZero() || due.After(time.Now()) {
			p.mu.Unlock()
			return nil
		}
	}
	if binding == nil && !c.priceProxyReady() || binding != nil && *binding == "" {
		p.mu.Unlock()
		return validationError("请先为当前服务配置可用的核查代理。")
	}
	p.running = true
	p.mu.Unlock()
	if binding != nil {
		if err = s.savePriceProxy(*binding); err != nil {
			p.mu.Lock()
			p.running = false
			p.mu.Unlock()
			s.wakePrices()
			return err
		}
	}
	s.workbench.advance(&s.workbench.prices)
	s.group.Go(func() {
		err := s.checkPrices(manual)
		now := time.Now()
		p.mu.Lock()
		p.running = false
		current, configErr := s.currentConfig()
		p.next = time.Time{}
		if configErr == nil {
			plan := current.effectivePriceSchedule()
			if manual || p.plan != plan {
				p.failures = 0
			}
			p.plan = plan
		}
		if err != nil {
			p.failures++
			p.message = "核查失败，请检查代理和官方价格来源，或同步配置后重试。"
		} else {
			p.failures, p.last, p.message = 0, priceTime(now), ""
		}
		if configErr == nil && p.plan.Enabled {
			p.next = nextPriceCheck(now, p.plan.Time, p.failures)
			if p.next.Equal(nextPriceCheck(now, p.plan.Time, 0)) {
				p.failures = 0
			}
		}
		p.mu.Unlock()
		if err != nil && s.ctx.Err() == nil {
			logPriceError(err)
		}
		s.wakePrices()
		s.workbench.advance(&s.workbench.prices)
	})
	return nil
}

func logPriceError(err error) {
	slog.Warn("official_price.task_failed", append([]any{"event", "official_price.task_failed"}, logging.ErrorMetadata(err)...)...)
}

func (s *store) checkPrices(manual bool) error {
	c, err := s.currentConfig()
	if err != nil {
		return err
	}
	if !c.priceProxyReady() || !manual && !c.priceSchedule.Enabled {
		return errConfigConflict
	}
	transport, err := stationNodeTransportSnapshot(c.nodes[c.priceProxy.ID], false)
	if err != nil {
		return err
	}
	rates, err := fetchPrices(s.ctx, transport)
	if err != nil {
		return err
	}
	return s.observePrices(c, rates, priceTime(time.Now()))
}
