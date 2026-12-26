package routeprobe

import (
	"cmp"
	"slices"
	"time"
)

// ScreenRoutes gives at most half the pool to incumbents and known winners.
// Sort each endpoint's queue oldest first (zero is new), then interleave queues.
func ScreenRoutes(routes map[string]*Route, current string, limit int) []string {
	var pool, preferred, selected []string
	for key, r := range routes {
		if r.Removed || r.Until != 0 {
			continue
		}
		if key == current {
			selected = append(selected, key)
			continue
		}
		pool = append(pool, key)
		node, _ := SplitRouteKey(key)
		if node == Direct || r.Score > 0 {
			preferred = append(preferred, key)
		}
	}
	if len(pool)+len(selected) <= limit {
		return append(selected, pool...)
	}
	older := func(a, b string) int {
		return cmp.Or(cmp.Compare(routes[a].Screened, routes[b].Screened), cmp.Compare(a, b))
	}
	slices.SortFunc(preferred, func(a, b string) int {
		sa, sb := routes[a].Score, routes[b].Score
		if sa == 0 {
			sa = time.Hour
		}
		if sb == 0 {
			sb = time.Hour
		}
		return cmp.Or(cmp.Compare(sa, sb), older(a, b))
	})
	used := map[string]bool{}
	for _, key := range preferred {
		if len(selected) >= limit/2 {
			break
		}
		selected = append(selected, key)
		used[key] = true
	}
	slices.SortFunc(pool, older)
	counts := map[int64]int{}
	depth := map[string]int{}
	for _, key := range pool {
		if !used[key] {
			_, id := SplitRouteKey(key)
			depth[key] = counts[id]
			counts[id]++
		}
	}
	slices.SortStableFunc(pool, func(a, b string) int { return cmp.Compare(depth[a], depth[b]) })
	for _, key := range pool {
		if len(selected) >= limit {
			break
		}
		if !used[key] {
			selected = append(selected, key)
		}
	}
	return selected
}

// FormalRoutes always counts the control against the cap. Header latency
// decides only admission; even a sub-500ms route must wait its turn.
func FormalRoutes(headers map[string]time.Duration, current string, limit int, round int64) []string {
	var order, selected []string
	if current != "" && limit > 0 {
		selected = append(selected, current)
	}
	for key := range headers {
		order = append(order, key)
	}
	slices.SortFunc(order, func(a, b string) int { return cmp.Or(cmp.Compare(headers[a], headers[b]), cmp.Compare(a, b)) })
	winners := map[int64]string{}
	var endpoints []int64
	for _, key := range order {
		_, id := SplitRouteKey(key)
		if _, ok := winners[id]; ok {
			continue
		}
		winners[id] = key
		if key != current {
			endpoints = append(endpoints, id)
		}
	}
	slices.Sort(endpoints)
	for i := range endpoints {
		if len(selected) >= limit {
			return selected
		}
		selected = append(selected, winners[endpoints[(int(round)+i)%len(endpoints)]])
	}
	for _, key := range order {
		if len(selected) >= limit {
			break
		}
		if !slices.Contains(selected, key) {
			selected = append(selected, key)
		}
	}
	return selected
}
