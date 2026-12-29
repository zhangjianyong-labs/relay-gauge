package relaygauge

import (
	"encoding/json"
	"unicode/utf8"
)

// route_reason is an immutable TEXT field, also used by active requests.
// Versioned JSON distinguishes these snapshots from legacy plain-text reasons.
// Keep the prefix through the chosen channel within the TEXT budget.
type codexRouteSnapshot struct {
	Version            int                   `json:"version"`
	FingerprintEnabled bool                  `json:"fingerprint_enabled"`
	Status             string                `json:"status"`
	Reason             string                `json:"reason"`
	SelectedGroupID    int64                 `json:"selected_group_id,omitempty"`
	Channels           []responsesRouteGroup `json:"channels"`
	Omitted            int                   `json:"omitted,omitempty"`
}

func codexRouteReason(status string) string {
	switch status {
	case "paused":
		return "技术可用的渠道均已因质量问题关闭"
	case "unavailable":
		return "所有渠道技术不可用"
	default:
		return "按配置顺序使用首个技术可用且未关闭的渠道"
	}
}

func codexRouteReasonSnapshot(channels []responsesRouteGroup, fingerprintEnabled bool, choice responsesRouteGroup, status string) string {
	snapshot := codexRouteSnapshot{Version: 1, FingerprintEnabled: fingerprintEnabled, Status: status,
		Reason: codexRouteReason(status), SelectedGroupID: choice.GroupID}
	remaining := 65000
	if choice.Position > 0 {
		remaining -= routeSnapshotSize(routeSnapshotChannel(choice))
		channels = channels[:choice.Position]
	}
	for _, c := range channels {
		c = routeSnapshotChannel(c)
		if c.Position != choice.Position {
			size := routeSnapshotSize(c)
			if size > remaining {
				snapshot.Omitted++
				continue
			}
			remaining -= size
		}
		snapshot.Channels = append(snapshot.Channels, c)
	}
	data, _ := json.Marshal(snapshot)
	return string(data)
}

func routeSnapshotChannel(c responsesRouteGroup) responsesRouteGroup {
	c.StationName = routeSnapshotLabel(c.StationName)
	c.GroupName = routeSnapshotLabel(c.GroupName)
	c.FreezeReason = routeSnapshotLabel(c.FreezeReason)
	return c
}

func routeSnapshotSize(c responsesRouteGroup) int {
	data, _ := json.Marshal(c)
	return len(data) + 1 // include the JSON separator
}

func routeSnapshotLabel(name string) string {
	if len(name) <= 192 {
		return name
	}
	name = name[:192]
	for !utf8.ValidString(name) {
		name = name[:len(name)-1]
	}
	return name + "…"
}
