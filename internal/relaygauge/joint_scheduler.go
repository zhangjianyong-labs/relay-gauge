package relaygauge

import (
	"context"
	"database/sql"
	"time"

	"relaygauge/internal/routeprobe"
)

func (s *store) nextJoint(e *siteEgress, in probeInputs, active *probeJob, now time.Time) (*probeJob, time.Time) {
	if in.frozen || in.compatibility != 0 && in.compatibility == e.EndpointID {
		if active != nil {
			active.cancel()
		}
		return nil, time.Time{}
	}
	if active != nil {
		if active.version != e.Version || len(active.recovery) == 0 && e.EmergencyDue == 0 && (e.ContrastKey != "" || e.Blocked) {
			active.cancel()
		}
		e.Early = false
		return nil, time.Time{}
	}
	if e.Probe.AwaitingMigrationProbe() && e.Next > now.UnixMilli() {
		return nil, time.UnixMilli(e.Next)
	}
	budget, _ := e.Budget.Resolve()
	e.Budget = budget
	recovery, limit, deadline := e.PlanEmergency(now, in.required())
	due := e.Next <= now.UnixMilli()
	if !due {
		deadline = earlier(deadline, time.UnixMilli(e.Next))
	}
	if len(recovery) == 0 && !due && !e.Early {
		return nil, deadline
	}
	e.seq++
	key := e.CurrentKey()
	if r := e.Routes[key]; e.Blocked || r == nil || r.Until != 0 || r.Removed {
		key = ""
	}
	j := &probeJob{db: s, started: now, station: e.StationID, version: e.Version, seq: e.seq, current: key, inputs: in, state: e.State, paused: map[string]bool{}, recovery: recovery, limit: limit}
	for key, r := range e.Routes {
		if r.Until != 0 {
			j.paused[key] = true
		}
	}
	phase, total := "紧急目录核对", len(recovery)
	if len(recovery) == 0 {
		j.early = !due
		e.Early = false
		j.regular = e.ReserveRegular(now)
		if due {
			e.Next = e.RegularUntil
			deadline = earlier(deadline, time.UnixMilli(e.Next))
			e.Rotation++
		}
		j.priority = 1
		phase, total = "公开 HTTPS 初筛", min(j.regular.Screen, len(e.Routes)-len(j.paused))
	}
	e.Probe = routeprobe.ProbeStatus{Status: "running", Phase: phase, StartedAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(), Total: total}
	j.progress = func(phase string, done, total int) {
		_ = s.updateProbeProgress(j.station, j.version, j.seq, phase, done, total)
	}
	return j, deadline
}

func sameProbeSnapshot(j *probeJob, e *siteEgress, in probeInputs) bool {
	if in.fingerprint != j.inputs.fingerprint || e.SelectionVersion != j.state.SelectionVersion || e.CurrentKey() != j.state.CurrentKey() {
		return false
	}
	for id, ep := range in.endpoints {
		if j.inputs.endpoints[id].Version != ep.Version {
			return false
		}
	}
	for key, r := range e.Routes {
		if (r.Until != 0) != j.paused[key] {
			return false
		}
	}
	return true
}

func (s *store) finishJoint(ctx context.Context, tx *sql.Tx, e *siteEgress, j *probeJob, in probeInputs, out probeResult, now time.Time) (bool, error) {
	if in.frozen {
		return false, nil
	}
	if !sameProbeSnapshot(j, e, in) {
		out = probeResult{status: "changed", reason: "配置或路线变化，丢弃旧结果"}
		if in.fingerprint != j.inputs.fingerprint {
			e.inputsChanged = true
		}
	} else if len(j.recovery) > 0 {
		if out.complete {
			s.finishEmergency(e, j, out, now)
		}
	} else {
		e.Early = false
		e.SettleRegular(j.regular, out.coverage)
		e.Coverage = out.coverage
		if out.complete && out.coverage.Common > 0 {
			for key, r := range out.routes {
				if old := e.Routes[key]; old != nil && old.Missing && !r.Eligible && !r.Missing {
					r.Missing = true
					r.Reason = "缺少必要模型，待完整复验"
				}
			}
			e.Apply(now, out.routes, out.health, true)
		} else {
			// Preserve the last comparable scores and comparison. Confirmed loss
			// of a required model revokes eligibility even without a replacement.
			for key, r := range out.routes {
				old := e.Routes[key]
				if old == nil || old.Until != 0 {
					continue
				}
				if r.Missing || old.Score == 0 && !old.Missing && r.Screened > old.Screened {
					r.CopyHealth(old)
					r.Admitted = old.Admitted
					e.Routes[key] = r
				} else {
					old.Screened = r.Screened
				}
			}
			if out.complete {
				e.ObserveRound(out.health, now)
				if r := e.Routes[e.CurrentKey()]; r != nil && r.Missing && !e.Blocked {
					e.Failover(now, "当前组合缺少必要模型")
				}
			}
		}
	}
	var changed bool
	if out.complete {
		var err error
		changed, err = s.publishCatalogs(ctx, tx, j, out)
		if err != nil {
			return false, err
		}
	}
	phase := "未完成"
	if out.complete {
		phase = "已完成"
		e.Probe.Done = e.Probe.Total
	}
	e.Probe.Status, e.Probe.Phase, e.Probe.Reason = out.status, phase, out.reason
	e.Probe.UpdatedAt, e.Probe.CompletedAt = now.UnixMilli(), now.UnixMilli()
	if j.ctx.Err() != nil {
		return false, j.ctx.Err()
	}
	return changed, s.writeEgress(ctx, tx, *e)
}
