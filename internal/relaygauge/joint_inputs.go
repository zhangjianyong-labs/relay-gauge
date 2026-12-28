package relaygauge

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/routeprobe"
)

// Detection demands use the same ordered channel configuration as forwarding.
// Include queued/running targets explicitly; a manual generation default is
// advisory only, never part of the admission test.
func probeTargets(ctx context.Context, tx *sql.Tx, station int64, groups []probeGroup, lock bool) ([]routeprobe.Target, error) {
	if groups != nil && len(groups) == 0 {
		return nil, nil
	}
	var raw []byte
	q := `SELECT routes_json FROM codex_model_routes WHERE id=1`
	if lock {
		q += " FOR SHARE"
	}
	if err := tx.QueryRowContext(ctx, q).Scan(&raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	channels, err := loadCodexRouteChannels(ctx, tx, raw)
	if err != nil {
		return nil, err
	}
	models := map[int64][]string{}
	for model, ids := range channels {
		for _, id := range ids {
			models[id] = append(models[id], model)
		}
	}
	// Migration snapshots the pre-existing routes before staggered probes start.
	allGroups := groups == nil
	manual := map[int64]string{}
	q = `SELECT g.id,COALESCE(d.default_model,g.model),COALESCE(t.model,'') FROM station_groups g
 LEFT JOIN station_group_generation_settings d ON d.group_id=g.id
 LEFT JOIN auto_pelican_settings s ON s.id=1 AND s.enabled=1
 LEFT JOIN auto_pelican_targets t ON s.id IS NOT NULL AND t.station_id=g.station_id AND t.group_id=g.id
 WHERE g.station_id=? AND g.active=1`
	if lock {
		q += " FOR SHARE"
	}
	rows, err := tx.QueryContext(ctx, q, station)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var fallback, model string
		if err := rows.Scan(&id, &fallback, &model); err != nil {
			return nil, err
		}
		if allGroups {
			groups = append(groups, probeGroup{id: id})
		}
		manual[id] = fallback
		if model != "" {
			models[id] = append(models[id], model)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return requiredTargets(groups, models, manual), nil
}

func requiredTargets(groups []probeGroup, models map[int64][]string, manual map[int64]string) []routeprobe.Target {
	var targets []routeprobe.Target
	anyRequired := false
	for _, g := range groups {
		used := models[g.id]
		slices.Sort(used)
		anyRequired = anyRequired || len(used) > 0
		targets = append(targets, routeprobe.Target{ID: g.id, Name: g.name, Manual: manual[g.id], Models: slices.Compact(used), Required: len(used) > 0})
	}
	if !anyRequired {
		for i := range targets {
			targets[i].Required = true
		}
	}
	return targets
}

func (c *nodeConfig) permitsEndpoint(ep stationEndpoint) bool {
	conn := c.connections[ep.StationID]
	return (c.phase == "active" || c.phase == "frozen") && ep.ID != 0 && ep.Enabled && ep.Authorized && ep.Verified && !ep.LegacyGeneration && ep.Status != "deleted" && ep.ConnectionID == conn.ID && ep.AccountID == conn.AccountID && (conn.ID == 0 || strings.TrimSpace(conn.AccountID) != "")
}

// Proxy IDs identify the transport, not its display name. Group credentials
// contribute only their sealed version to the comparison identity.
func (s *store) probeInputs(c *nodeConfig, id int64) probeInputs {
	st := c.stations[id]
	in := probeInputs{base: st.BaseURL, frozen: c.phase == "frozen", joint: c.phase == "active" || c.phase == "frozen", nodes: map[string]*proxysub.Node{routeprobe.Direct: nil}}
	h := sha256.New()
	fmt.Fprintf(h, "%q", in.base)
	manual := map[int64]string{}
	for _, gid := range groupOrder(st) {
		g := c.groups[gid]
		if !g.active || g.RelayUnavailable || g.key == "" || g.stationID != id {
			continue
		}
		in.groups = append(in.groups, probeGroup{gid, g.Name, g.key, in.base})
		manual[gid] = g.DefaultGenerationModel
		if manual[gid] == "" {
			manual[gid] = g.Model
		}
	}
	slices.SortFunc(in.groups, func(a, b probeGroup) int { return cmp.Compare(a.id, b.id) })
	for _, g := range in.groups {
		fmt.Fprintf(h, "|%d:%x", g.id, c.groups[g.id].credential)
	}
	if in.joint {
		conn := c.connections[id]
		fmt.Fprintf(h, "|joint:%d:%q", conn.ID, conn.AccountID)
		models := map[int64][]string{}
		for model, ids := range c.channels {
			for _, gid := range ids {
				models[gid] = append(models[gid], model)
			}
		}
		if c.auto.Enabled {
			for _, target := range s.probes.demands {
				if target.StationID == id {
					models[target.GroupID] = append(models[target.GroupID], target.Model)
				}
			}
		}
		in.targets = requiredTargets(in.groups, models, manual)
		in.endpoints = make(map[int64]stationEndpoint)
		for _, t := range in.targets {
			fmt.Fprintf(h, "|%d:%t:%q", t.ID, t.Required, t.Models)
		}
		// Keep demand identity separate from pool membership. An endpoint removal
		// cannot by itself invalidate a recent, independently verified backup.
		in.qualification = fmt.Sprintf("%x", h.Sum(nil))

		for _, ep := range c.endpoints[id] {
			if !c.permitsEndpoint(ep) {
				continue
			}
			if ep.Compatibility {
				in.compatibility = ep.ID
				fmt.Fprintf(h, "|compatibility:%d", ep.ID)
				continue
			}
			if !ep.ProbeAllowed {
				continue
			}
			in.endpoints[ep.ID] = ep
			fmt.Fprintf(h, "|%d:%q:%d", ep.ID, ep.BaseURL, ep.Version)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(c.nodes)) {
		in.nodes[key] = c.nodes[key]
		fmt.Fprintf(h, "|%s", key)
	}
	in.fingerprint = fmt.Sprintf("%x", h.Sum(nil))
	return in
}

func (in probeInputs) required() int {
	n := 0
	for _, t := range in.targets {
		if t.Required {
			n++
		}
	}
	return n
}

// Preserve existing traffic while first selection is pending. A rebuild may
// narrow this set but only local coverage evidence can expand it thereafter.
func retainedModels(prior map[int64][]string, targets []routeprobe.Target) map[int64][]string {
	out := map[int64][]string{}
	for _, t := range targets {
		for _, model := range t.Models {
			if prior == nil || slices.Contains(prior[t.ID], model) {
				out[t.ID] = append(out[t.ID], model)
			}
		}
	}
	return out
}

func compatibilityStatus() routeprobe.ProbeStatus {
	return routeprobe.ProbeStatus{Status: "compatibility", Phase: "单端点兼容模式", Reason: "保留原出口和端点，不参与联合选优"}
}

func (e *siteEgress) resetJoint(in probeInputs, now time.Time) {
	if in.compatibility != 0 && in.compatibility == e.EndpointID {
		e.Probe = compatibilityStatus()
		e.Next, e.Early = 0, false
		e.fingerprint = in.fingerprint
		return
	}
	if e.fingerprint != "" {
		e.Version++
		e.Log(now, "组合配置变化，等待重新核对覆盖")
	}
	sameDemand := e.fingerprint != "" && e.Qualification == in.qualification
	current := e.CurrentKey()
	previous := e.Routes[current]
	routes := map[string]*routeprobe.Route{}
	for _, ep := range in.endpoints {
		for id, node := range in.nodes {
			key := routeprobe.RouteKey(id, ep.ID)
			r := &routeprobe.Route{Name: "直连", EndpointID: ep.ID, EndpointName: ep.Name, EndpointURL: ep.BaseURL, Reason: "待轮换"}
			if r.EndpointName == "" {
				r.EndpointName = ep.BaseURL
			}
			if node != nil {
				r.Name = node.Name
			}
			if old := e.Routes[key]; old != nil {
				r.CopyHealth(old)
				r.Screened = old.Screened
				if sameDemand && e.Ranked(key, now) && fullyCovered(old, in.targets) {
					// Endpoint replacements have new IDs, as do changed proxy transports.
					old.Name, old.EndpointName, old.EndpointURL = r.Name, r.EndpointName, r.EndpointURL
					r = old
				} else if sameDemand && old.Missing {
					r.Missing, r.Reason = true, old.Reason
				}
			} else if ep.ID == e.EndpointID {
				r.CopyHealth(e.Routes[id])
			}
			if key == current {
				prior := previous
				if prior == nil {
					prior = e.Routes[id]
				}
				var admitted map[int64][]string
				if prior != nil {
					admitted = prior.Admitted
				}
				r.Admitted = retainedModels(admitted, in.targets)
			}
			routes[key] = r
		}
	}
	e.Routes = routes
	e.fingerprint, e.Qualification = in.fingerprint, in.qualification
	e.Comparison = routeprobe.Comparison{}
	e.Coverage = routeprobe.Coverage{}
	if !e.Probe.AwaitingMigrationProbe() {
		e.Next = 0
	}
	e.Decision = "等待完整比较"
	if routes[current] == nil && !e.Blocked {
		if previous != nil {
			previous.Removed = true
			routes[current] = previous // keep its name for the event only
		}
		e.Failover(now, "原组合不可用，重新核对合格备用")
		delete(routes, current)
	}
}

// A group waived only because every previous endpoint rejected its credential
// cannot automatically be waived on a different endpoint set.
func fullyCovered(r *routeprobe.Route, targets []routeprobe.Target) bool {
	for _, t := range targets {
		if t.Required && !slices.ContainsFunc(r.Groups, func(g routeprobe.Group) bool {
			return g.ID == t.ID && g.Required && g.Successes >= 2
		}) {
			return false
		}
	}
	return true
}
