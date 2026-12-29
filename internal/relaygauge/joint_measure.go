package relaygauge

import (
	"sync"
	"time"

	"relaygauge/internal/routeprobe"
)

type jointTask struct {
	key     string
	group   int64 // zero is the unauthenticated header phase
	samples []sample
}

// A worker owns the entire triple. Per-job gates are also per-station gates:
// the scheduler never runs two rounds for one station at the same time.
func (p *probeScheduler) triples(j *probeJob, tasks []*jointTask) bool {
	if len(tasks) == 0 {
		return true
	}
	stationLimit, endpointLimit := 10, 5
	if tasks[0].group != 0 {
		stationLimit, endpointLimit = 5, 3
	}
	credentials := map[int64]string{}
	for _, g := range j.inputs.groups {
		credentials[g.id] = g.key
	}
	endpointSlots := map[int64]chan struct{}{}
	groupSlots := map[int64]chan struct{}{}
	for _, task := range tasks {
		_, id := routeprobe.SplitRouteKey(task.key)
		if endpointSlots[id] == nil {
			endpointSlots[id] = make(chan struct{}, endpointLimit)
		}
		if task.group != 0 && groupSlots[task.group] == nil {
			groupSlots[task.group] = make(chan struct{}, 2)
		}
	}
	run := func(task *jointTask) {
		_, id := routeprobe.SplitRouteKey(task.key)
		if slot := groupSlots[task.group]; slot != nil {
			slot <- struct{}{}
			defer func() { <-slot }()
		}
		gate := endpointSlots[id]
		gate <- struct{}{}
		defer func() { <-gate }()
		for range 3 {
			if j.ctx.Err() != nil {
				return
			}
			x := p.requestSample(j, task.key, credentials[task.group], "", task.group)
			if !x.attempted {
				return
			}
			task.samples = append(task.samples, x)
		}
	}
	queue := make(chan *jointTask)
	var wg sync.WaitGroup
	for range min(stationLimit, len(tasks)) {
		wg.Go(func() {
			for task := range queue {
				run(task)
			}
		})
	}
	for _, task := range tasks {
		if j.ctx.Err() != nil {
			break
		}
		queue <- task
	}
	close(queue)
	wg.Wait()
	for _, task := range tasks {
		if len(task.samples) != 3 {
			return false
		}
	}
	return j.ctx.Err() == nil
}

func (j *probeJob) screenPool() map[string]*routeprobe.Route {
	// Without a working route, an exhausted emergency allowance must not
	// restrict the ordinary fallback to previously ranked combinations.
	if !j.early || j.state.Blocked {
		return j.state.Routes
	}
	pool := map[string]*routeprobe.Route{}
	for key, r := range j.state.Routes {
		if key == j.current || r.PendingCoverage || j.state.Ranked(key, j.started) {
			pool[key] = r
		}
	}
	return pool
}

func (p *probeScheduler) measureJoint(j *probeJob) probeResult {
	out := probeResult{routes: map[string]*routeprobe.Route{}, health: map[string]bool{}, recovered: map[string]int{}, status: "changed", reason: "探测配置变化，未完成本轮"}
	var required, optional []routeprobe.Target
	for _, t := range j.inputs.targets {
		if t.Required {
			required = append(required, t)
		} else {
			optional = append(optional, t)
		}
	}
	out.coverage.Required = len(required)
	if len(required) == 0 {
		out.status, out.reason = "unavailable", "没有可用必要分组"
		return out
	}
	if len(j.recovery) != 0 {
		p.emergencyCatalogs(j, &out, required)
		return out
	}
	b := j.regular
	pool := j.screenPool()
	for key, old := range pool {
		if !j.paused[key] {
			out.coverage.Candidates++
		}
		out.routes[key] = &routeprobe.Route{EndpointID: old.EndpointID, EndpointName: old.EndpointName, EndpointURL: old.EndpointURL, Name: old.Name, Screened: old.Screened, Reason: "待轮换"}
	}
	if out.coverage.Candidates == 0 {
		out.status, out.reason = "unavailable", "没有获授权且可探测的组合"
		return out
	}
	if j.early && out.coverage.Candidates < 2 && !j.state.Blocked {
		out.status, out.reason = "unavailable", "没有近期合格对照"
		return out
	}
	preview := b.Preview(out.coverage.Candidates, len(required), len(optional))
	if preview.Insufficient {
		out.status, out.reason = "budget", "常规探测名额或目录预算不足，无法完整比较必要分组"
		return out
	}
	keys := routeprobe.ScreenRoutes(pool, j.current, b.Screen)
	tasks := make([]*jointTask, 0, len(keys))
	for _, key := range keys {
		tasks = append(tasks, &jointTask{key: key})
	}
	out.coverage.Screened = len(keys)
	if !p.triples(j, tasks) {
		return out
	}
	headers := map[string]time.Duration{}
	for _, task := range tasks {
		r := out.routes[task.key]
		r.ScreenAttempted = true
		r.Screened = j.started.UnixMilli()
		r.Reason = "初筛未通过"
		var good []time.Duration
		for _, s := range task.samples {
			if s.elapsed > 0 {
				good = append(good, s.elapsed)
			}
		}
		if median, ok := routeprobe.GroupScore(good); ok {
			headers[task.key] = median
			r.Header = median
			r.Reason = "仅初筛，等待正式名额"
		}
	}
	selected := routeprobe.FormalRoutes(headers, j.current, preview.Combinations, j.state.Rotation)
	if len(selected) == 0 {
		out.status, out.reason = "unavailable", "没有有效初筛样本"
		return out
	}
	out.coverage.Compared = len(selected)
	// Use remaining allowance for the same ordinary groups on all finalists.
	usable := b.Preview(len(selected), len(required), len(optional))
	targets := required
	for i := range usable.Optional {
		targets = append(targets, optional[(int(j.state.Rotation)+i)%len(optional)])
	}
	tasks = nil
	for _, target := range targets {
		for _, key := range selected {
			tasks = append(tasks, &jointTask{key: key, group: target.ID})
		}
	}
	if j.progress != nil {
		j.progress("必要分组与模型覆盖", 0, len(tasks))
	}
	complete := p.triples(j, tasks)
	for _, task := range tasks {
		out.coverage.Requests += len(task.samples)
	}
	if !complete {
		return out
	}
	j.scoreCatalogs(&out, targets, tasks)
	return out
}

// A contrast first gets one complete triple per route. Spend the remaining
// emergency allowance only on combinations whose entire coverage fits.
func (p *probeScheduler) emergencyCatalogs(j *probeJob, out *probeResult, targets []routeprobe.Target) {
	var tasks []*jointTask
	for _, key := range j.recovery {
		if 3*(len(tasks)+1) <= j.limit {
			tasks = append(tasks, &jointTask{key: key, group: targets[0].ID})
		}
	}
	if !p.triples(j, tasks) {
		return
	}
	for _, first := range tasks {
		// Try another group if the first is throttled. Keep coverage separate:
		// even a successful alternate cannot waive an unverified group.
		task := first
		for i := 1; i <= len(targets); i++ {
			count, usable := (routeprobe.Catalogs{task.group: task.catalog()}).NetworkRecovery()
			if usable {
				out.recovered[task.key] = count
			}
			if i == len(targets) || 3*(len(tasks)+1) > j.limit {
				break
			}
			if usable {
				if count >= 2 && (len(tasks)+len(targets)-i)*3 <= j.limit {
					start := len(tasks)
					for _, t := range targets[i:] {
						tasks = append(tasks, &jointTask{key: first.key, group: t.ID})
					}
					if !p.triples(j, tasks[start:]) {
						return
					}
				}
				break
			}
			task = &jointTask{key: first.key, group: targets[i].ID}
			tasks = append(tasks, task)
			if !p.triples(j, []*jointTask{task}) {
				return
			}
		}
	}
	out.coverage.Requests = 3 * len(tasks)
	j.scoreCatalogs(out, targets, tasks)
}

func (task *jointTask) catalog() []routeprobe.CatalogSample {
	var samples []routeprobe.CatalogSample
	for _, x := range task.samples {
		samples = append(samples, routeprobe.CatalogSample{Models: x.models, Latency: x.elapsed, Reason: x.reason, Status: x.status})
	}
	return samples
}

func (j *probeJob) scoreCatalogs(out *probeResult, targets []routeprobe.Target, tasks []*jointTask) {
	data := map[string]routeprobe.Catalogs{}
	good := map[int64]bool{}
	for _, task := range tasks {
		if data[task.key] == nil {
			data[task.key] = routeprobe.Catalogs{}
		}
		data[task.key][task.group] = task.catalog()
		for _, x := range task.samples {
			if x.elapsed > 0 {
				good[task.group] = true
				out.health[task.key] = true
			}
		}
	}
	for _, task := range tasks {
		if out.health[task.key] {
			continue
		}
		faults := 0
		for _, x := range task.samples {
			if x.fault || x.uncertain && good[task.group] {
				faults++
			}
		}
		if faults == 3 {
			out.health[task.key] = false
		}
	}
	for key, groups := range data {
		if len(groups) != len(targets) {
			delete(data, key)
		}
	}
	ranked := routeprobe.RankJoint(targets, len(j.inputs.endpoints), data)
	out.coverage.Compared = len(ranked.Routes)
	out.coverage.Common = ranked.Common
	out.confirmed = ranked.Confirmed
	now := time.Now().UnixMilli()
	for key, r := range ranked.Routes {
		initial := out.routes[key]
		if initial == nil {
			initial = j.state.Routes[key]
		}
		r.Name, r.EndpointName, r.EndpointID = initial.Name, initial.EndpointName, initial.EndpointID
		r.EndpointURL = initial.EndpointURL
		r.ScreenAttempted = initial.ScreenAttempted
		r.Header, r.Screened, r.Tested = initial.Header, initial.Screened, now
		out.routes[key] = r
	}
	markCatalogDisputes(*out)
	out.complete = true
	out.status = "waiting"
	out.reason = "等待下一轮探测"
	if ranked.Common == 0 {
		out.reason = "缺少合格组合或共同有效分组，未更新排名"
	}
}
