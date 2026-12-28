package relaygauge

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/routeprobe"
)

type probeGroup struct {
	id                 int64
	name, key, baseURL string
}
type probeInputs struct {
	compatibility                    int64
	joint, frozen                    bool
	endpoints                        map[int64]stationEndpoint
	targets                          []routeprobe.Target
	base, fingerprint, qualification string
	groups                           []probeGroup
	nodes                            map[string]*proxysub.Node
}

func (e *siteEgress) resetInputs(in probeInputs, now time.Time) {
	if in.joint {
		e.resetJoint(in, now)
		return
	}
	if e.fingerprint != "" {
		e.Version++
		e.Log(now, "配置取消 · 分组、凭据或候选变化，重新探测")
	}
	for id, r := range e.Routes {
		if _, ok := in.nodes[id]; !ok {
			e.Log(now, "候选移除 · "+r.Name)
			r.Removed = true
			r.Score, r.Header, r.Tested = 0, 0, 0
			r.Groups = nil
			r.Reason = "候选已移除"
		}
	}
	if _, ok := in.nodes[e.Current]; !ok {
		e.Failover(now, "原节点不可用")
	}
	for id, n := range in.nodes {
		name := "直连"
		if n != nil {
			name = n.Name
		}
		r := &routeprobe.Route{Name: name}
		if prev := e.Routes[id]; prev != nil {
			r.Until, r.RecoveryFailed, r.Failures = prev.Until, prev.RecoveryFailed, prev.Failures
		}
		e.Routes[id] = r
	}
	e.fingerprint = in.fingerprint
	e.Next = 0
	e.Decision = ""
}

type probeJob struct {
	db                    *store
	state                 routeprobe.State
	regular               routeprobe.Budget
	early                 bool
	started               time.Time
	limit                 int
	priority              int
	ctx                   context.Context
	cancel                context.CancelFunc
	station, version, seq int64
	recovery              []string
	current               string
	inputs                probeInputs
	paused                map[string]bool
	progress              func(string, int, int)
}
type probeScheduler struct {
	demands          map[int64]detectionTarget // config.mu, indexed by local automatic run
	sites            map[int64]*localEgress
	retry            map[int64]time.Time
	mu               sync.Mutex
	jobs             map[int64]*probeJob
	wake             chan struct{}
	dirty            bool
	headers, catalog probeSlots
	traffic          map[trafficKey]*trafficWindow
	// Optional local test transport, installed before enabling any probes.
	transport func(*proxysub.Node) http.RoundTripper
}

func (p *probeScheduler) init() {
	p.wake = make(chan struct{}, 1)
	p.jobs = make(map[int64]*probeJob)
	p.traffic = make(map[trafficKey]*trafficWindow)
}
func (p *probeScheduler) wakeUp() { signalBackground(p.wake) }

func (p *probeScheduler) invalidate(_ bool) {
	p.mu.Lock()
	p.dirty = true
	p.mu.Unlock()
	p.wakeUp()
}

// Only local publication changes the candidate set. A timer wake never reads SQL.
func (s *store) probeQueue() ([]int64, error) {
	p := &s.probes
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, err := s.currentConfig(); err != nil {
		return nil, err
	}
	var ids []int64
	for id, site := range p.sites {
		if site.Mode == "auto" || site.pending() {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	for id, j := range p.jobs {
		if site := p.sites[id]; site == nil || site.Mode != "auto" {
			j.cancel()
		}
	}
	return ids, nil
}

// One pending deadline per station. Advancing it at launch (not completion)
// folds arbitrarily many missed periods into one refresh. Recovery may preempt
// a long running round but never overlaps another group on this station.
func (s *store) scheduleProbes() {
	defer s.group.Done()
	p := &s.probes
	var workers sync.WaitGroup
	defer workers.Wait()
	var next time.Time
	runBackground(s.ctx, p.wake, func() (time.Time, error) {
		now := time.Now()
		p.mu.Lock()
		dirty := p.dirty
		p.dirty = false
		p.mu.Unlock()
		if !dirty && now.Before(next) {
			return next, nil
		}
		ids, err := s.probeQueue()
		if err != nil {
			next = time.Time{}
			return next, err
		}
		next = time.Time{}
		p.mu.Lock()
		for k, w := range p.traffic {
			if now.Sub(w.last) > 10*time.Minute {
				delete(p.traffic, k)
			}
		}
		p.mu.Unlock()
		for _, id := range ids {
			if s.ctx.Err() != nil {
				return time.Time{}, s.ctx.Err()
			}
			j, deadline, probeErr := s.nextProbe(id, now)
			next = earlier(next, deadline)
			if probeErr != nil {
				err = errors.Join(err, probeErr)
				slog.Warn("egress.schedule_failed", "event", "egress.schedule_failed", "station", id)
				continue
			}
			if j == nil {
				continue
			}
			workers.Go(func() {
				defer j.cancel()
				result := p.measure(j)
				if j.ctx.Err() == nil {
					if err := s.finishProbe(j, result, time.Now()); err != nil {
						slog.Warn("egress.publish_failed", "event", "egress.publish_failed", "station", id)
						_ = s.markProbeStatus(j, "failed", "保存探测结果失败")
					}
				} else {
					status, reason := "cancelled", "探测任务被取消"
					if errors.Is(j.ctx.Err(), context.DeadlineExceeded) {
						status, reason = "timeout", "已达到本轮时间上限，保留原排名"
					}
					if s.ctx.Err() != nil {
						reason = "服务重启导致任务中断"
					}
					_ = s.markProbeStatus(j, status, reason)
				}
				p.mu.Lock()
				delete(p.jobs, id)
				p.mu.Unlock()
				p.invalidate(false)
			})
		}
		if err != nil {
			p.mu.Lock()
			p.dirty = true
			p.mu.Unlock()
		}
		return next, err
	})
}
func (s *store) nextProbe(id int64, now time.Time) (*probeJob, time.Time, error) {
	s.config.mu.Lock()
	defer s.config.mu.Unlock()
	p := &s.probes
	p.mu.Lock()
	site := p.sites[id]
	if _, err := s.currentConfig(); err != nil || site == nil {
		p.mu.Unlock()
		return nil, time.Time{}, err
	}
	job, deadline := s.planProbe(&site.siteEgress, site.inputs, p.jobs[id], now)
	p.mu.Unlock()
	if err := s.persistChoice(site, now); err != nil {
		slog.Warn("egress.save_failed", "station", id)
	}
	if job != nil {
		if job.inputs.joint {
			job.ctx, job.cancel = context.WithDeadline(s.ctx, job.started.Add(job.state.Budget.Period()*4/5))
		} else {
			job.ctx, job.cancel = context.WithCancel(s.ctx)
		}
	}
	// pending reads the live route, including a value copy of probe progress.
	p.mu.Lock()
	if site.pending() {
		deadline = earlier(deadline, site.retryAt)
	}
	if job != nil {
		p.jobs[id] = job
	}
	p.mu.Unlock()
	return job, deadline, nil
}

func (s *store) planProbe(e *siteEgress, in probeInputs, active *probeJob, now time.Time) (*probeJob, time.Time) {
	e.Prune(now)
	if e.Mode != "auto" || in.frozen {
		if active != nil {
			active.cancel()
		}
		return nil, time.Time{}
	}
	if in.joint {
		return s.nextJoint(e, in, active, now)
	}
	var job *probeJob
	var deadline time.Time
	id := e.StationID
	paused := map[string]bool{}
	var recovery []string
	for key, r := range e.Routes {
		if r.Until != 0 {
			paused[key] = true
			if r.Until > now.UnixMilli() {
				deadline = earlier(deadline, time.UnixMilli(r.Until))
			}
			if r.Until <= now.UnixMilli() {
				recovery = append(recovery, key)
			}
		}
	}
	if active != nil {
		if active.version != e.Version || len(recovery) > 0 && len(active.recovery) == 0 {
			active.cancel()
			e.Next = 0
		}
	} else if len(recovery) > 0 || e.Next <= now.UnixMilli() {
		e.seq++

		if len(recovery) == 0 {
			// Stagger the first periodic deadline by up to 15s, then use
			// a full five-minute cadence without accumulating jitter.
			stagger := time.Duration(0)
			if e.seq == 1 {
				stagger = time.Duration((id*7919)%15000) * time.Millisecond
			}
			e.Next = now.Add(routeprobe.Period - stagger).UnixMilli()
		}
		job = &probeJob{db: s, state: routeprobe.State{SelectionVersion: e.SelectionVersion}, station: id, version: e.Version, seq: e.seq, recovery: recovery, current: e.Current, inputs: in, paused: paused}
		phase, total := "公开 HTTPS 初筛", len(in.nodes)
		if len(recovery) > 0 {
			phase, total = "恢复验证", len(recovery)
		}
		nowMS := now.UnixMilli()
		e.Probe = routeprobe.ProbeStatus{Status: "running", Phase: phase, StartedAt: nowMS, UpdatedAt: nowMS, Total: total}
		job.progress = func(phase string, done, total int) {
			_ = s.updateProbeProgress(id, job.version, job.seq, phase, done, total)
		}
		if len(recovery) == 0 {
			job.priority = 1
			if e.Chosen && e.Routes[e.Current] != nil && e.Routes[e.Current].Tested > now.Add(-4*time.Minute).UnixMilli() {
				job.priority = 2
			}
		}
		if e.Blocked {
			job.current = ""
		}
	}
	if e.Next > now.UnixMilli() {
		deadline = earlier(deadline, time.UnixMilli(e.Next))
	}

	return job, deadline
}

func (s *store) finishProbe(j *probeJob, result probeResult, now time.Time) error {
	s.config.mu.Lock()
	defer s.config.mu.Unlock()
	p := &s.probes
	p.mu.Lock()
	site := p.sites[j.station]
	if _, err := s.currentConfig(); err != nil || site == nil {
		p.mu.Unlock()
		return err
	}
	e := &site.siteEgress
	if j.ctx.Err() != nil || site.inputs.frozen || e.Mode != "auto" || j.version != e.Version || j.seq != e.seq || e.Probe.Status != "running" {
		p.mu.Unlock()
		return nil
	}
	if j.inputs.joint {
		s.finishJoint(e, j, site.inputs, result, now)
	} else {
		finishLegacy(e, j, result, now)
	}
	p.mu.Unlock()
	return s.persistChoice(site, now)
}
func finishLegacy(e *siteEgress, j *probeJob, result probeResult, now time.Time) {
	if e.SelectionVersion != j.state.SelectionVersion || e.fingerprint != j.inputs.fingerprint {
		e.Probe.Status = "changed"
		return
	}
	if len(j.recovery) > 0 {
		for id, count := range result.recovered {
			e.Recover(id, count, now)
		}
	} else {
		for id, r := range e.Routes {
			if (r.Until != 0) != j.paused[id] {
				e.Next = 0
				e.Probe.Status = "changed"
				return
			}
		}
		e.Apply(now, result.routes, result.health, result.complete)
	}
	e.Probe.Status = "waiting"
	e.Probe.Phase = "已完成"
	e.Probe.Done = e.Probe.Total
	e.Probe.UpdatedAt = now.UnixMilli()
	e.Probe.CompletedAt = now.UnixMilli()
	e.Probe.Error = ""
	e.Probe.Reason = "等待下一轮探测"
}
