package relaygauge

import (
	"encoding/json"
	"unicode/utf8"
)

// route_reason is an immutable TEXT field, also used by active requests.
// Versioned JSON distinguishes these snapshots from legacy plain-text reasons.
// Preserve the prefix through the winner and the channel that explains a
// fingerprint fallback, even when it ranks later. On failure keep all channels.
type codexRouteSnapshot struct {
	Version                 int                   `json:"version"`
	Policy                  string                `json:"policy"`
	FingerprintEnabled      bool                  `json:"fingerprint_enabled"`
	Status                  string                `json:"status"`
	Reason                  string                `json:"reason"`
	SelectedGroupID         int64                 `json:"selected_group_id,omitempty"`
	FingerprintBasisGroupID int64                 `json:"fingerprint_basis_group_id,omitempty"`
	Channels                []responsesRouteGroup `json:"channels"`
	Omitted                 int                   `json:"omitted,omitempty"`
}

func codexRouteReason(q codexQualitySettings, status string) string {
	switch status {
	case "paused":
		return "质量限制未全部放行，严格模式暂停转发"
	case "unavailable":
		return "所有渠道技术不可用"
	case "override":
		return "所有生效限制均获临时放行，应急转发"
	case "fallback_single":
		return "单项质量限制仍生效，使用异常渠道兜底"
	case "fallback_double":
		return "人工与指纹双重异常，使用异常渠道兜底"
	}
	if q.Policy == qualityNotify {
		return "仅提醒，未改变选路；按原顺序使用技术可用渠道"
	}
	switch status {
	case "pass":
		return "优先使用人工过关且无生效指纹避让的渠道"
	case "unreviewed":
		return "历史渠道未评审，请尽快复测并评审"
	default:
		return "无人工过关渠道，按原顺序兜底转发"
	}
}

func codexRouteReasonSnapshot(channels []responsesRouteGroup, q codexQualitySettings, choice responsesRouteGroup, status string) string {
	snapshot := codexRouteSnapshot{Version: 1, Policy: q.Policy, FingerprintEnabled: q.FingerprintEnabled, Status: status,
		Reason: codexRouteReason(q, status), SelectedGroupID: choice.GroupID}
	if status == "fallback_single" || status == "fallback_double" {
		if choice.FingerprintAvoiding {
			snapshot.FingerprintBasisGroupID = choice.GroupID
		} else {
			for _, c := range channels {
				if c.Status == "available" && c.FingerprintAvoiding {
					snapshot.FingerprintBasisGroupID = c.GroupID
					break
				}
			}
		}
	}
	// Reserve space for the actual choice and the tier evidence before
	// spending the remaining TEXT budget on optional channels.
	remaining := 65000
	for _, c := range channels {
		if c.Position == choice.Position || c.GroupID == snapshot.FingerprintBasisGroupID {
			remaining -= routeSnapshotSize(routeSnapshotChannel(c))
		}
	}
	for _, c := range channels {
		basis := c.GroupID == snapshot.FingerprintBasisGroupID
		if choice.Position > 0 && c.Position > choice.Position && !basis {
			continue
		}
		c = routeSnapshotChannel(c)
		if !basis && c.Position != choice.Position {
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
