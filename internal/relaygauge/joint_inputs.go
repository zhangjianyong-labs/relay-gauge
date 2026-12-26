package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"slices"
	"time"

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
	return targets, nil
}

func (s *store) jointInputs(ctx context.Context, tx *sql.Tx, id int64, lock bool, in *probeInputs, h hash.Hash) error {
	if !in.joint {
		return nil
	}
	list, err := s.stationEndpoints(ctx, tx, id, lock)
	if err != nil {
		return err
	}
	conn, account, err := s.endpointBinding(ctx, tx, id)
	if err != nil {
		return err
	}
	in.endpoints = make(map[int64]stationEndpoint)
	fmt.Fprintf(h, "|joint:%d:%q", conn, account)
	in.targets, err = probeTargets(ctx, tx, id, in.groups, lock)
	if err != nil {
		return err
	}
	for _, t := range in.targets {
		fmt.Fprintf(h, "|%d:%t:%q", t.ID, t.Required, t.Models)
	}
	// Keep demand identity separate from pool membership. An endpoint removal
	// cannot by itself invalidate a recent, independently verified backup.
	in.qualification = fmt.Sprintf("%x", h.Sum(nil))
	for _, ep := range list {
		if ep.Compatibility && ep.Enabled && ep.Authorized && ep.Verified && !ep.LegacyGeneration && ep.ConnectionID == conn && ep.AccountID == account {
			in.compatibility = ep.ID
			fmt.Fprintf(h, "|compatibility:%d", ep.ID)
		}
		if !ep.Enabled || !ep.Authorized || !ep.Verified || !ep.ProbeAllowed || ep.LegacyGeneration || ep.Compatibility || ep.ConnectionID != conn || ep.AccountID != account {
			continue
		}
		in.endpoints[ep.ID] = ep
		// Display names and provenance are not part of route identity. A job
		// still checks the endpoint revision before each send and at publication.
		fmt.Fprintf(h, "|%d:%q", ep.ID, ep.BaseURL)
	}
	return nil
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

// Only membership matters to coverage. A reorder does not change the set
// of models that must be confirmed, and unrelated stations stay asleep.
func invalidateProbeDemand(ctx context.Context, tx *sql.Tx, before, after []int64) error {
	var changed []int64
	for _, id := range before {
		if !slices.Contains(after, id) {
			changed = append(changed, id)
		}
	}
	for _, id := range after {
		if !slices.Contains(before, id) {
			changed = append(changed, id)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	data, err := json.Marshal(changed)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE station_egress_settings e JOIN endpoint_migration m ON m.id=1 AND m.phase='active'
 JOIN station_groups g ON g.station_id=e.station_id JOIN JSON_TABLE(?, '$[*]' COLUMNS (gid BIGINT PATH '$')) d ON g.id=d.gid
 SET e.due_at=-1 WHERE e.mode='auto'`, string(data))
	return err
}
