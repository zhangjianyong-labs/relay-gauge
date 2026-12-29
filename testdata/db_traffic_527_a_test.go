package relaygauge

import (
	"time"

	"relaygauge/internal/routeprobe"
)

// Captured from the actual write, emitted by routeFinish only after commit.
func publishedRoute(e *siteEgress) publication {
	r := publication{Published: e.Chosen && !e.Blocked && e.Probe.Status == "waiting",
		Completed: e.Probe.CompletedAt, Selection: e.SelectionVersion, Endpoint: e.EndpointID}
	if e.Current != routeprobe.Direct {
		if route := e.Routes[e.CurrentKey()]; route != nil {
			r.Proxy = route.Name
		} else {
			r.Published = false
		}
	}
	return r
}

func stopRoutes(w *trafficWorkload, rows []routeState) {
	for _, row := range rows {
		routeCheck(w.t, w.nodes[row.Node].workspace.configureEgress(egressInput{StationID: row.Station, Version: row.Version, Mode: "stop"}))
	}
}

func (p *probeScheduler) noteScan(at, next, hourDue time.Time, dirty, hourly bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scans = append(p.scans, routeScan{At: at.UnixMilli(), Next: next.UnixMilli(), HourDue: hourDue.UnixMilli(),
		Done: time.Now().UnixMilli(), Dirty: dirty, Hourly: hourly})
}

func checkArm(w *trafficWorkload, r *routeWindow, opening bool) {
	for i, h := range w.nodes {
		s := h.workspace
		select {
		case <-s.lost():
			w.t.Error("lost session")
		default:
		}
		p := &s.probes
		p.mu.Lock()
		scans := append([]routeScan(nil), p.scans...)
		p.mu.Unlock()
		if len(scans) == 0 {
			w.t.Fatal("missing queue scans")
		}
		if opening {
			if r.Plan.Scenario == "quiet" || r.Plan.Scenario == "workspace" {
				if age := time.Now().UnixMilli() - scans[len(scans)-1].At; age < 6000 || age > 15000 {
					w.t.Fatal("queue too close to boundary")
				}
			}
			continue
		}
		for len(scans) > 1 && scans[1].At < r.Start.UnixMilli() {
			scans = scans[1:]
		}
		end := r.Start.Add(time.Duration(r.Seconds * float64(time.Second))).UnixMilli()
		for len(scans) > 0 && scans[len(scans)-1].At > end {
			scans = scans[:len(scans)-1]
		}
		r.Scans[i] = scans
	}
}
