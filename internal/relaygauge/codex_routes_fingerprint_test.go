package relaygauge

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCodexRouteFingerprintSnapshot(t *testing.T) {
	q := codexQualitySettings{Policy: qualityStrict, FingerprintEnabled: true}
	channels := make([]responsesRouteGroup, 300)
	for i := range channels {
		channels[i] = responsesRouteGroup{StationID: 1, GroupID: int64(i + 1), Position: i + 1, StationName: strings.Repeat("测<试>", 120), GroupName: "样本", Status: "available", Judgment: "pass", JudgedRunID: 7, Closures: []qualityClosure{{"fingerprint", 1, 42}}, FingerprintAvoiding: true, FingerprintRunID: 42}
	}
	channels[len(channels)-1].FingerprintAvoiding = false
	channels[len(channels)-1].Closures = nil
	choice, status := chooseCodexRoute(channels, q)
	raw := codexRouteReasonSnapshot(channels, q, choice, status)
	channels[0].FingerprintAvoiding = false
	var snap codexRouteSnapshot
	if len(raw) > 65535 || json.Unmarshal([]byte(raw), &snap) != nil || snap.Omitted == 0 || snap.Omitted+len(snap.Channels) != len(channels) || snap.SelectedGroupID != 300 || snap.Channels[len(snap.Channels)-1].GroupID != 300 {
		t.Fatal("snapshot must fit TEXT and preserve actual choice")
	}
	first := snap.Channels[0]
	if first.GroupID != 1 || !first.FingerprintAvoiding || first.FingerprintRunID != 42 || first.JudgedRunID != 7 || first.Impact != "质量限制" || !snap.FingerprintEnabled || snap.Policy != qualityStrict {
		t.Fatal("snapshot lost the decision evidence")
	}
}
