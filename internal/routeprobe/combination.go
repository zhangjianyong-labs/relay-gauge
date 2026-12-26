package routeprobe

import (
	"strconv"
	"strings"
	"time"
)

// Only the ranking and health maps use composite keys. Current and the
// persistent proxy reference remain bare node IDs for old installations.
func RouteKey(node string, endpointID int64) string {
	if endpointID == 0 {
		return node
	}
	return node + "@" + strconv.FormatInt(endpointID, 10)
}
func SplitRouteKey(key string) (string, int64) {
	node, suffix, ok := strings.Cut(key, "@")
	if !ok {
		return key, 0
	}
	id, err := strconv.ParseInt(suffix, 10, 64)
	if err != nil || id <= 0 {
		return key, 0
	}
	return node, id
}
func (s State) CurrentKey() string { return RouteKey(s.Current, s.EndpointID) }

type Budget struct {
	Preset  string `json:"preset"`
	Minutes int    `json:"minutes"`
	Screen  int    `json:"screen"`
	Formal  int    `json:"formal"`
	Catalog int    `json:"catalog"`
}

func (b Budget) Period() time.Duration {
	if b.Minutes <= 0 {
		return Period
	}
	return time.Duration(b.Minutes) * time.Minute
}

type Coverage struct {
	Candidates int `json:"candidates"`
	Screened   int `json:"screened"`
	Compared   int `json:"compared"`
	Requests   int `json:"requests"`
	Required   int `json:"required"`
	Common     int `json:"common"`
}
