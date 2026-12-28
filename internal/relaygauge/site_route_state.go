package relaygauge

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"time"

	"relaygauge/internal/routeprobe"
)

// config.mu orders selection changes, their persistence and settings commits.
// probes.mu protects the live maps. Never hold it across SQL or network I/O:
// a failed save must not prevent readers seeing a blocked route immediately.
type localEgress struct {
	siteEgress
	inputs    probeInputs
	saved     routeChoice
	uncertain bool
	retryAt   time.Time
}

type routeChoice struct {
	exit     string
	endpoint int64
}

func (e siteEgress) choice() routeChoice {
	if e.Blocked || e.Current == "" {
		return routeChoice{}
	}
	return routeChoice{e.Current, e.EndpointID}
}
func (l *localEgress) pending() bool {
	return !l.inputs.frozen && (l.uncertain || l.choice() != l.saved)
}

// Readers and workers must not share mutable slices with the health tracker.
// Event snapshots and admission lists are immutable once installed.
func (e siteEgress) clone() siteEgress {
	e.Routes = maps.Clone(e.Routes)
	for key, old := range e.Routes {
		r := *old
		r.Failures = slices.Clone(old.Failures)
		r.Groups = slices.Clone(old.Groups)
		r.Admitted = maps.Clone(old.Admitted)
		e.Routes[key] = &r
	}
	e.History = slices.Clone(e.History)
	e.EmergencyUsage = slices.Clone(e.EmergencyUsage)
	return e
}

func (c *nodeConfig) defaultEndpoint(id int64) int64 {
	if c.phase == "active" || c.phase == "frozen" {
		for _, ep := range c.endpoints[id] {
			if ep.Default {
				return ep.ID
			}
		}
	}
	return 0
}

func (c *nodeConfig) endpoint(station, id int64) (stationEndpoint, bool) {
	for _, ep := range c.endpoints[station] {
		if ep.ID == id {
			return ep, c.permitsEndpoint(ep)
		}
	}
	return stationEndpoint{}, false
}

func (l *localEgress) needsSeed(seed siteEgress) bool {
	return l == nil || seed.Version > l.Version || seed.Mode != l.Mode || seed.Locked != l.Locked ||
		seed.Locked && seed.SelectionVersion > l.SelectionVersion || seed.Mode == "fixed" && seed.Current != l.Current
}

// Reconcile a new generation before making it visible. Reading our own
// persisted selection on sync must not reset a live budget, ranking or job.
func (s *store) publishConfig(c *nodeConfig) {
	p := &s.probes
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	prior := s.config.current.Load()
	activating := prior != nil && prior.phase != "active" && prior.phase != "frozen" && c.phase == "active"
	sites := make(map[int64]*localEgress, len(c.stations))
	for id := range c.stations {
		site := p.sites[id]
		seed, configured := c.egress[id]
		if !configured {
			seed = siteEgress{StationID: id, Mode: "direct", State: routeprobe.State{Current: routeprobe.Direct, EndpointID: c.defaultEndpoint(id), Routes: map[string]*routeprobe.Route{}}}
		}
		if activating || site.needsSeed(seed) {
			site = &localEgress{siteEgress: seed.clone(), saved: seed.choice()}
			if site.Probe.Status == "running" && site.Next != 0 {
				site.Probe = routeprobe.ProbeStatus{Status: "cancelled", Reason: "服务重启导致任务中断"}
				site.Next = 0
			}
		}
		sites[id] = site
		before := site.choice()
		site.inputs.frozen = c.phase == "frozen"
		if site.Mode == "auto" {
			s.refreshProbeInputs(site, c, now)
			if site.inputs.compatibility != 0 && site.EndpointID == site.inputs.compatibility && site.Current != routeprobe.Direct && c.nodes[site.Current] == nil {
				site.Blocked = true
			}
		} else {
			if !site.Locked {
				site.EndpointID = c.defaultEndpoint(id)
			}
			_, valid := c.endpoint(id, site.EndpointID)
			missing := site.Current == "" || site.Current != routeprobe.Direct && c.nodes[site.Current] == nil
			site.Blocked = site.Locked && site.Blocked || missing || (c.phase == "active" || c.phase == "frozen") && !valid
		}
		if before != site.choice() && site.Mode != "auto" {
			site.SelectionVersion++
		}
		if j := p.jobs[id]; j != nil && (site.Mode != "auto" || site.inputs.frozen || site.Version != j.version || site.inputs.fingerprint != j.inputs.fingerprint) {
			j.cancel()
		}
	}
	p.sites = sites
	s.publishRouteConfig(prior, c)
	p.dirty = true
	p.wakeUp()
}

// Persist the working pair, not the probe round. The last pair is retained
// while blocked to identify a lock and to display the unavailable route.
func (e siteEgress) checkpoint() siteEgress {
	state := routeprobe.State{Current: e.Current, EndpointID: e.EndpointID, Blocked: e.Blocked, Locked: e.Locked, Budget: e.Budget,
		Chosen: e.Chosen, SelectionVersion: e.SelectionVersion, LastSwitch: e.LastSwitch, LastNormalAt: e.LastNormalAt, Routes: map[string]*routeprobe.Route{}}
	if r := e.Routes[e.CurrentKey()]; r != nil && r.Admitted != nil {
		state.Routes[e.CurrentKey()] = &routeprobe.Route{Admitted: r.Admitted}
	}
	e.State = state
	e.fingerprint = ""
	return e
}

// Called with config.mu held. On an ambiguous result, read only this row
// before retrying; never replay an older choice over a more recent one.
func (s *store) persistChoice(site *localEgress, now time.Time) error {
	p := &s.probes
	p.mu.Lock()
	if !site.pending() || now.Before(site.retryAt) {
		p.mu.Unlock()
		return nil
	}
	e := site.checkpoint()
	p.mu.Unlock()
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := allowEndpointWrites(ctx, tx); err != nil {
			return err
		}
		if site.uncertain {
			// Compare the physical checkpoint, not today's default endpoint.
			var current siteEgress
			err := tx.QueryRowContext(ctx, `SELECT COALESCE(current_proxy_node_id,'direct'),blocked,
 COALESCE(JSON_EXTRACT(CONVERT(snapshot USING utf8mb4),'$.endpoint_id'),0)
 FROM station_egress_settings WHERE node_id=? AND station_id=? FOR UPDATE`, s.nodeID, e.StationID).Scan(&current.Current, &current.Blocked, &current.EndpointID)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == nil && current.choice() == e.choice() {
				return nil
			}
		}
		return writeNodeEgress(ctx, tx, s.nodeID, e)
	})
	p.mu.Lock()
	defer p.mu.Unlock()
	site.uncertain = err != nil
	if err == nil {
		site.saved = e.choice()
		site.retryAt = time.Time{}
	} else {
		site.retryAt = time.Now().Add(5 * time.Second)
		p.dirty = true
		p.wakeUp()
	}
	return err
}

// Automatic jobs are local, even when nodes share configuration. Publish
// demand only after admission and remove it on release. Never wait for SQL
// while holding either a queue transaction or the probe map lock.
func (s *store) setProbeDemand(task runTask, active bool) {
	s.config.mu.Lock()
	defer s.config.mu.Unlock()
	p := &s.probes
	if active {
		if p.demands == nil {
			p.demands = make(map[int64]detectionTarget)
		}
		p.demands[task.id] = detectionTarget{StationID: task.stationID, GroupID: task.groupID, Model: task.model}
	} else {
		delete(p.demands, task.id)
	}
	c, err := s.currentConfig()
	if err != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	site := p.sites[task.stationID]
	if site != nil && site.Mode == "auto" && site.inputs.joint {
		s.refreshProbeInputs(site, c, time.Now())
	}
}

func (s *store) refreshProbeInputs(site *localEgress, c *nodeConfig, now time.Time) {
	site.inputs = s.probeInputs(c, site.StationID)
	if site.inputs.frozen || site.fingerprint == site.inputs.fingerprint {
		return
	}
	site.resetInputs(site.inputs, now)
	p := &s.probes
	if j := p.jobs[site.StationID]; j != nil {
		j.cancel()
	}
	p.dirty = true
	p.wakeUp()
}
