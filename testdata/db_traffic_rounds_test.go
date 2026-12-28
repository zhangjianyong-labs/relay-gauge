package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"relaygauge/internal/routeprobe"
)

// Only installed in the isolated route binary. Count actual calls below the
// send checks and publish the round only after finishProbe returns successfully.
type routeSendCounts struct {
	headers, catalogs atomic.Int64
}

func (s *routeSendCounts) sent(catalog bool) {
	if catalog {
		s.catalogs.Add(1)
	} else {
		s.headers.Add(1)
	}
}

type routeRound struct {
	Node                                            int
	Station, Seq, Due, Started, Deadline, Committed int64
	Headers, Catalogs                               int64
	Emergency, Complete, Early                      bool
	Coverage                                        routeprobe.Coverage
}

type routeLog struct {
	sync.Mutex
	node   int
	rounds []routeRound
}

func (s *store) routeFinish(j *probeJob, result probeResult, now time.Time) error {
	if err := s.finishProbe(j, result, now); err != nil {
		return err
	}
	log := s.probes.routeLog
	log.Lock()
	defer log.Unlock()
	// nextJoint copied state before advancing Next. Compare that stored due
	// time and the actual job deadline with the independent replay plan.
	deadline, _ := j.ctx.Deadline()
	log.rounds = append(log.rounds, routeRound{
		Node: log.node, Station: j.station, Seq: j.seq, Started: j.started.UnixMilli(), Committed: time.Now().UnixMilli(),
		Due: j.state.Next, Deadline: deadline.UnixMilli(),
		Headers: j.samples.headers.Load(), Catalogs: j.samples.catalogs.Load(), Emergency: len(j.recovery) > 0,
		Complete: result.complete, Early: j.early, Coverage: result.coverage,
	})
	return nil
}

type routeState struct {
	Node                                                      int
	Station, Seq, Version, Started, Completed, Next, Endpoint int64
	Proxy, Status, Mode                                       string
	Size, Eligible                                            int
	Chosen, Blocked                                           bool
	Coverage                                                  routeprobe.Coverage
	Budget                                                    routeprobe.Budget
}

// Independent reads, outside the meter boundaries. Do not export raw snapshots.
func routeStates(w *trafficWorkload) []routeState {
	var out []routeState
	for index, h := range w.nodes {
		rows, err := w.check.Query("SELECT station_id,sequence_no,config_version,mode,snapshot FROM station_egress_settings WHERE node_id=? ORDER BY station_id", h.workspace.nodeID)
		routeCheck(w.t, err)
		for rows.Next() {
			r := routeState{Node: index}
			var raw []byte
			var e routeprobe.State
			routeCheck(w.t, rows.Scan(&r.Station, &r.Seq, &r.Version, &r.Mode, &raw))
			routeCheck(w.t, json.Unmarshal(raw, &e))
			r.Started, r.Completed, r.Status = e.Probe.StartedAt, e.Probe.CompletedAt, e.Probe.Status
			r.Next, r.Size, r.Coverage, r.Budget = e.Next, len(raw), e.Coverage, e.Budget
			r.Endpoint, r.Chosen, r.Blocked = e.EndpointID, e.Chosen, e.Blocked
			if e.Current != routeprobe.Direct {
				route := e.Routes[e.CurrentKey()]
				if route == nil {
					w.t.Fatal("missing selected combination")
				}
				r.Proxy = route.Name
			}
			for _, route := range e.Routes {
				if route.Eligible && !route.Removed && route.Until == 0 {
					r.Eligible++
				}
			}
			out = append(out, r)
		}
		routeCheck(w.t, rows.Err())
		rows.Close()
	}
	return out
}

// Move only the first due boundary and its accounting period, before the
// diagnostic window. Real timers, scheduler, budget and publication still run.
func advanceRoutes(w *trafficWorkload, states []routeState) int64 {
	advanced := time.Now()
	due := advanced.Add(2 * time.Second)
	for _, r := range states {
		s := w.nodes[r.Node].workspace
		routeCheck(w.t, s.transaction(func(ctx context.Context, tx *sql.Tx) error {
			e, err := s.readEgress(ctx, tx, r.Station, true)
			if err != nil {
				return err
			}
			e.Next = due.UnixMilli()
			e.RegularUntil = e.Next
			return s.writeEgress(ctx, tx, e)
		}))
		due = due.Add(time.Second)
	}
	for _, h := range w.nodes {
		h.workspace.probes.invalidate(false)
	}
	time.Sleep(300 * time.Millisecond)
	return advanced.UnixMilli()
}
