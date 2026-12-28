// The runner overlays this file into dbtraffic for the frozen binary only.
package dbtraffic

import (
	"runtime"
	"strings"
)

// Attribute a physical operation once at start, not at each Read (which may
// run after the caller has returned). Keep the independent SQL label intact.
func routeLabels(label Label) Label {
	label.Stage = "other"
	if label.Business == "connection" {
		label.Stage = "connection"
		return label
	}
	if label.Business == "unattributed" {
		label.Stage = "unattributed"
	}
	var stack [48]uintptr
	frames := runtime.CallersFrames(stack[:runtime.Callers(2, stack[:])])
	for {
		frame, more := frames.Next()
		if name, ok := strings.CutPrefix(frame.Function, "relaygauge/internal/relaygauge."); ok {
			if i := strings.LastIndex(name, ")."); i >= 0 {
				name = name[i+2:]
			}
			name, _, _ = strings.Cut(name, ".")
			switch name {
			case "readEgress", "writeEgress", "probeInputsForNode", "loadProxyNodeByID":
				if label.Detail == "" {
					label.Detail = name
				}
				if name == "probeInputsForNode" && label.Business == "proxy" {
					label.Detail = "proxyPool"
				}
			case "scheduleProxySubscriptions":
				label.Stage = "subscription"
			case "instanceTick":
				label.Stage = "peer"
			case "checkLeaseLocked":
				label.Stage = "lease"
			case "responsesUpstream":
				label.Stage = "candidate"
			case "checkRelaySend":
				label.Stage = "before_send"
			case "observeTrip":
				label.Stage = "observe"
			case "codexRouteHealthObserver":
				label.Stage = "health"
			case "authorizeCodexKey":
				label.Stage = "auth"
			case "recordCodexRequest":
				label.Stage = "request"
				if label.Detail == "routeSnapshot" || label.Detail == "routeReason" {
					label.Stage = "route_record"
				}
			case "probeQueue":
				label.Stage = "queue"
			case "nextProbe":
				label.Stage = "schedule"
			case "checkSend":
				label.Stage = "sample"
			case "updateProbeProgress", "markProbeStatus":
				label.Stage = "progress"
			case "finishProbe":
				label.Stage = "publish"
			case "pruneQueue", "pruneSite":
				label.Stage = "maintenance"
				if name == "pruneQueue" {
					label.Detail = "hourly"
				}
			}
		}
		if !more {
			return label
		}
	}
}

// Only refine writes already attributed to recordCodexRequest. These exact
// statement prefixes distinguish the route fields from unrelated history.
func routeStatement(query string) string {
	switch {
	case strings.HasPrefix(query, "insert into codex_relay_request_routes\n"):
		return "routeReason"
	case strings.HasPrefix(query, "insert into codex_relay_request_stations "),
		strings.HasPrefix(query, "insert into codex_relay_request_egress "),
		strings.HasPrefix(query, "insert into codex_relay_request_egress\n"),
		strings.HasPrefix(query, "insert into codex_request_endpoints "):
		return "routeSnapshot"
	}
	return ""
}
