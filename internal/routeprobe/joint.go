package routeprobe

import (
	"slices"
	"time"
)

// Models is the complete set in use, not a list of alternatives.
type Target struct {
	ID       int64
	Name     string
	Required bool
	Models   []string
	Manual   string
}

type CatalogSample struct {
	Latency time.Duration
	Models  []string
	Reason  string
	Status  int
}
type Catalogs map[int64][]CatalogSample
type Ranking struct {
	Routes    map[string]*Route
	Common    int
	Confirmed map[string]map[int64][]string
}

func evaluate(target Target, samples []CatalogSample) Group {
	g := Group{ID: target.ID, Name: target.Name, Required: target.Required}
	var times []time.Duration
	manualMissing := 0
	missing := map[string]int{}
	for _, s := range samples {
		if s.Latency <= 0 || len(s.Models) == 0 {
			if s.Reason != "" {
				g.Reason = s.Reason
			}
			continue
		}
		if target.Manual != "" && !slices.Contains(s.Models, target.Manual) {
			manualMissing++
		}
		covers := true
		for _, model := range target.Models {
			if !slices.Contains(s.Models, model) {
				missing[model]++
				covers = false
			}
		}
		if covers {
			times = append(times, s.Latency)
		}
	}
	for _, model := range target.Models {
		if missing[model] >= 2 {
			g.Missing = append(g.Missing, model)
		}
	}
	g.Successes = len(times)
	g.Score, _ = GroupScore(times)
	switch {
	case len(g.Missing) > 0:
		g.Reason = "确认缺少在用模型"
	case len(missing) > 0:
		g.Reason = "模型缺项待核对"
	case manualMissing >= 2:
		g.Reason = "手动检测默认模型缺失"
	case g.Successes == 2:
		g.Reason = "目录波动，2 次成功"
	case g.Successes == 1:
		g.Reason = "仅 1 次成功，供参考"
	case g.Successes == 0 && g.Reason == "":
		g.Reason = "无有效目录"
	}
	return g
}

// Directory agreement is about the entire set, independent of display order.
func directory(samples []CatalogSample) (confirmed []string, changed bool) {
	var seen [][]string
	for _, sample := range samples {
		if sample.Latency <= 0 || len(sample.Models) == 0 {
			continue
		}
		models := slices.Clone(sample.Models)
		slices.Sort(models)
		for _, prior := range seen {
			if slices.Equal(prior, models) {
				confirmed = models
			} else {
				changed = true
			}
		}
		seen = append(seen, models)
	}
	return
}

func sharedError(id int64, endpointCount int, samples map[string]Catalogs) int {
	seen := map[int64]bool{}
	status := 0
	for key, groups := range samples {
		_, endpoint := SplitRouteKey(key)
		if len(groups[id]) != 3 {
			return 0
		}
		for _, sample := range groups[id] {
			if sample.Status != 401 && sample.Status != 429 || status != 0 && status != sample.Status {
				return 0
			}
			status = sample.Status
		}
		seen[endpoint] = true
	}
	if len(seen) != endpointCount || len(seen) == 0 {
		return 0
	}
	return status
}

// RankJoint accepts only this round's evidence. Filter by coverage before
// intersecting group IDs, so a disqualified route never sets the denominator.
func RankJoint(targets []Target, endpointCount int, samples map[string]Catalogs) Ranking {
	out := Ranking{Routes: make(map[string]*Route), Confirmed: make(map[string]map[int64][]string)}
	shared := map[int64]int{}
	for _, t := range targets {
		shared[t.ID] = sharedError(t.ID, endpointCount, samples)
	}
	candidates := 0
	for key, catalogs := range samples {
		r := &Route{Eligible: true}
		out.Confirmed[key] = make(map[int64][]string)
		for _, t := range targets {
			g := evaluate(t, catalogs[t.ID])
			models, changed := directory(catalogs[t.ID])
			g.Changed = changed
			if len(models) > 0 {
				out.Confirmed[key][t.ID] = models
			}
			switch shared[t.ID] {
			case 401:
				g.Reason = "全部端点凭据错误，本轮排除"
			case 429:
				g.Reason = "全部端点限流，暂停分组测速"
			}
			r.Groups = append(r.Groups, g)
			if shared[t.ID] == 401 {
				continue
			}
			if g.Required && (len(catalogs[t.ID]) != 3 || g.Successes < 2) {
				r.Eligible = false
				r.Missing = r.Missing || len(g.Missing) > 0
				r.Reason = "必要分组样本不足"
				if r.Missing {
					r.Reason = "缺少必要模型"
				}
			}
		}
		if r.Eligible {
			candidates++
		}
		out.Routes[key] = r
	}
	if candidates == 0 {
		return out
	}
	for i := range targets {
		common := true
		for _, r := range out.Routes {
			if r.Eligible && r.Groups[i].Successes < 2 {
				common = false
				break
			}
		}
		if !common {
			continue
		}
		out.Common++
		for _, r := range out.Routes {
			if r.Eligible {
				r.Groups[i].Common = true
				r.Score += r.Groups[i].Score
			}
		}
	}
	for _, r := range out.Routes {
		if !r.Eligible {
			continue
		}
		if out.Common == 0 {
			r.Eligible = false
			r.Reason = "没有共同有效分组"
			continue
		}
		r.Score /= time.Duration(out.Common)
		r.Admitted = map[int64][]string{}
		for i, g := range r.Groups {
			if g.Required && g.Successes >= 2 {
				r.Admitted[g.ID] = targets[i].Models
			}
		}
	}
	return out
}

// NetworkRecovery uses one complete triple, never successes pooled across
// groups. A rejected credential or rate limit is not a failed network test.
func (groups Catalogs) NetworkRecovery() (best int, measured bool) {
	for _, samples := range groups {
		if len(samples) != 3 {
			continue
		}
		n, rejected := 0, false
		for _, x := range samples {
			if x.Latency > 0 {
				n++
			}
			if x.Status == 429 || x.Status == 401 || x.Status == 403 {
				rejected = true
			}
		}
		if !rejected || n >= 2 {
			best, measured = max(best, n), true
		}
	}
	return
}
