package relaygauge

import (
	"cmp"
	"maps"
	"slices"
	"time"

	"relaygauge/internal/routeprobe"
)

func (s *store) egressView() (egressView, error) {
	p := &s.probes
	p.mu.Lock()
	defer p.mu.Unlock()
	c, err := s.currentConfig()
	if err != nil {
		return egressView{}, err
	}
	v := egressView{Sites: []siteEgress{}, Nodes: []proxyNodeView{}, Node: s.node + " · " + shortNodeID(s.nodeID)}
	names := map[string]string{routeprobe.Direct: "直连"}
	for _, id := range slices.Sorted(maps.Keys(c.nodes)) {
		n := c.nodes[id]
		names[id] = n.Name
		view := proxyNodeView{ID: id, Name: n.Name, Type: n.Type, Server: n.Server, Port: int(n.Port), TLS: n.TLS, Available: true}
		if n.VLESS != nil {
			view.Network = n.VLESS.Network
			view.Security = n.VLESS.Security
			view.Unencrypted = view.Security == "none"
		}
		v.Nodes = append(v.Nodes, view)
	}
	now := time.Now()
	for id, site := range p.sites {
		e := site.clone()
		e.Prune(now)
		e.StationName = c.stations[id].Name
		e.Probing = e.Mode == "auto" && e.Probe.Status != "compatibility" && (e.Next == 0 || e.Probe.Status == "running")
		for key, r := range e.Routes {
			r.Failures = slices.DeleteFunc(r.Failures, func(stamp int64) bool { return stamp < now.Add(-2*time.Minute).UnixMilli() })
			node, _ := routeprobe.SplitRouteKey(key)
			if name, ok := names[node]; ok {
				r.Name = name
			} else if !r.Removed {
				delete(e.Routes, key)
			}
		}
		if c.phase == "active" || c.phase == "frozen" {
			c.populateEgressView(&e, now)
		}
		e.BackupCount = countRanked(e, site.inputs.targets, now, 0)
		v.Sites = append(v.Sites, e)
	}
	slices.SortFunc(v.Sites, func(a, b siteEgress) int {
		return cmp.Or(cmp.Compare(a.StationName, b.StationName), cmp.Compare(a.StationID, b.StationID))
	})
	return v, nil
}

func countRanked(e siteEgress, targets []routeprobe.Target, now time.Time, excludeEndpoint int64) int {
	if e.Mode != "auto" || !e.Chosen {
		return 0
	}
	count := 0
	for key, r := range e.Routes {
		if key == e.CurrentKey() || !e.Ranked(key, now) {
			continue
		}
		if excludeEndpoint != 0 && (r.EndpointID == excludeEndpoint || !fullyCovered(r, targets)) {
			continue
		}
		count++
	}
	return count
}

func (c *nodeConfig) populateEgressView(e *siteEgress, now time.Time) {
	endpoints := c.endpoints[e.StationID]
	byID := make(map[int64]stationEndpoint, len(endpoints))
	for _, ep := range endpoints {
		if ep.Name == "" {
			ep.Name = ep.BaseURL
		}
		byID[ep.ID] = ep
		if ep.Default {
			e.DefaultEndpointID, e.DefaultEndpointName = ep.ID, ep.Name
		}
	}
	e.EndpointName = byID[e.EndpointID].Name
	for id, r := range e.Routes {
		_, ep := routeprobe.SplitRouteKey(id)
		endpoint, ok := byID[ep]
		if ep == 0 {
			delete(e.Routes, id)
			continue
		}
		if ok {
			r.EndpointName = endpoint.Name
		}
		// Keep historical details for a locked route, without advertising
		// scores of a disabled or revoked destination as a live ranking.
		if !ok || !endpoint.Enabled || !endpoint.Authorized || !endpoint.Verified || !endpoint.ProbeAllowed || endpoint.LegacyGeneration {
			r.Removed, r.Eligible = true, false
			r.Reason = "端点已退出候选，历史成绩仅供参考"
			continue
		}
		for i, g := range r.Groups {
			r.Groups[i].Stale = c.catalogs[[2]int64{ep, g.ID}].observed <= now.Add(-24*time.Hour).UnixMicro()
		}
		if r.Until != 0 {
			e.PausedCount++
		}
	}
	if _, err := c.routeSnapshot(*e); err != nil {
		e.Blocked = true
	}
}
