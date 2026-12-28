// B 的页面和扩展触发路径；只装配到临时导出树。
package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

type localPage struct {
	Node                                 string
	Ready, Revision, Requests, Reviews   uint64
	LiveRevision, PeriodRevision, Prices uint64
	Subscribed, Independent              bool
	Authorized, Cursor, Latest, Judged   int64
	InitialQuotes                        int
	Rates                                []rateRead
	Desktop                              []desktopRead
}

type rateRead struct{ At, AsOf, RPM, TPM int64 }
type desktopRead struct{ At, After, Cursor int64 }

const desktopPath = "/api/notifications/browser"
const subscriptionPath = "/api/notifications/subscriptions"

func enableDesktop(w *trafficWorkload) {
	p := &routePages{w: w}
	p.read(0, newWebJSON(subscriptionPath, `{"channel":"browser","enabled":true,"events":["first"]}`))
}

func (p *routePages) get(i int, path string, refresh bool) []byte {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if refresh {
		req.Header.Set("Cache-Control", "no-cache")
	}
	return p.read(i, req)
}

func (p *routePages) subscribed(i int) bool {
	var settings map[string]notificationSubscription
	routeCheck(p.w.t, json.Unmarshal(p.get(i, subscriptionPath, false), &settings))
	return settings["browser"].Accepts("first")
}

func (p *routePages) loadPages() {
	w := p.w
	w.trafficGroup, w.generation.GroupID = 1, 2
	for i, h := range w.nodes {
		node := &p.Local[i]
		node.Node = h.workspace.nodeID
		node.Subscribed = p.subscribed(i)
		if !node.Subscribed {
			w.t.Fatal("missing desktop subscription")
		}
		var bell notificationSummary
		routeCheck(w.t, json.Unmarshal(p.get(i, "/api/notifications/summary", true), &bell))
		node.Latest, node.Judged = bell.Latest, bell.Judged
		// 初次授权无参数。即使没有通知，也必须取得真实的零游标。
		node.Cursor = p.desktopCursor(i, desktopPath)
		node.Authorized = time.Now().UnixMilli()
		if node.Cursor != bell.Latest || bell.Judged != 24 {
			w.t.Fatal("notification history not ready")
		}
		p.quotes[i] = p.primeQuotes(i)
		for _, path := range w.visits(1)[0] {
			if path != "/api/workbench/changes" {
				p.get(i, path, false)
			}
		}
		// 首次进入首页取历史；静置时只有 rates 定时刷新。
		for _, path := range []string{
			"/api/codex/overview/live?scope=current&minutes=5",
			"/api/codex/overview/period?scope=all&period=today&granularity=auto",
		} {
			name, _, _ := strings.Cut(path, "?")
			data := p.get(i, path, true)
			if !w.validRead(name, data, i) {
				w.t.Fatal("missing home history")
			}
			var home struct {
				Revision *uint64 `json:"request_revision"`
			}
			routeCheck(w.t, json.Unmarshal(data, &home))
			if home.Revision == nil {
				w.t.Fatal("missing home request revision")
			}
			if name == "/api/codex/overview/live" {
				node.LiveRevision = *home.Revision
			} else {
				node.PeriodRevision = *home.Revision
			}
		}
	}
}

func (p *routePages) recordChanges(i int) {
	const path = "/api/workbench/changes"
	data := p.get(i, path, false)
	var changes struct {
		Revision, Requests, Reviews, Prices *uint64
		Notifications                       *notificationSummary
		Fingerprints                        []fingerprintRunView
	}
	routeCheck(p.w.t, json.Unmarshal(data, &changes))
	node := &p.Local[i]
	if !p.w.validRead(path, data, i) || changes.Revision == nil || changes.Requests == nil || changes.Reviews == nil || changes.Prices == nil ||
		changes.Notifications == nil || changes.Notifications.Latest != node.Cursor || changes.Notifications.Judged != node.Judged ||
		changes.Fingerprints == nil || len(changes.Fingerprints) != 0 {
		p.w.t.Fatal("missing local page versions")
	}
	node.Prices = *changes.Prices
	node.Revision, node.Requests, node.Reviews = *changes.Revision, *changes.Requests, *changes.Reviews
	p.versions[i] = data
}

func (p *routePages) pollHome(i int) {
	var data struct {
		AsOf     time.Time `json:"as_of"`
		RPM, TPM *int64
	}
	at := time.Now()
	routeCheck(p.w.t, json.Unmarshal(p.get(i, "/api/codex/overview/rates?scope=current", false), &data))
	if data.RPM == nil || data.TPM == nil || data.AsOf.Before(at.Truncate(time.Microsecond)) || data.AsOf.After(time.Now()) {
		p.w.t.Fatal("missing or stale home rates")
	}
	node := &p.Local[i]
	node.Rates = append(node.Rates, rateRead{at.UnixMilli(), data.AsOf.UnixMilli(), *data.RPM, *data.TPM})
}

func (p *routePages) desktopCursor(i int, path string) int64 {
	var result struct {
		Independent bool
		Cursor      *int64
		Items       []desktopEvent
		More        *bool
	}
	routeCheck(p.w.t, json.Unmarshal(p.get(i, path, false), &result))
	if path == desktopPath {
		p.Local[i].Independent = result.Independent
	}
	if result.Independent != (path == desktopPath) || result.Cursor == nil || *result.Cursor < 0 || result.Items == nil || len(result.Items) != 0 || result.More == nil || *result.More {
		p.w.t.Fatal("unexpected desktop delivery")
	}
	return *result.Cursor
}

func (p *routePages) pollDesktop(i int) {
	node := &p.Local[i]
	after := node.Cursor
	path := fmt.Sprintf("%s?after=%d&subscriber=00000000-0000-4000-8000-%012d", desktopPath, after, i+1)
	sample := desktopRead{At: time.Now().UnixMilli(), After: after, Cursor: p.desktopCursor(i, path)}
	if sample.Cursor != after {
		p.w.t.Fatal("desktop cursor changed")
	}
	node.Desktop = append(node.Desktop, sample)
}

func routeAccount(plan routePlan) string {
	if routeProvider(plan) == browserNewAPIProvider {
		return browserAccountID("newapi", "42")
	}
	return "42"
}

func unchangedRouteQuote(task *quoteTask) quoteResult {
	result := quoteResult{ConnectionID: task.ConnectionID, TaskID: task.TaskID,
		AccountID: browserAccountID(task.SiteID, "42"), OfficialAccountID: "42"}
	value := float64(1)
	for j := range 3 {
		alias := fmt.Sprintf("group%d", j)
		result.Groups = append(result.Groups, browserRelayGroup{ID: alias, OfficialID: alias, Name: alias, Multiplier: &value})
	}
	return result
}

func (p *routePages) quote(i int) []byte {
	return p.read(i, newWebJSON("/api/relay/quotes/check", "{}"))
}

// 全量导入只初始化本机的核价时钟。另一节点按实际到期项领取，模拟站点只返回原价。
func (p *routePages) primeQuotes(i int) []byte {
	data := p.quote(i)
	var rows []quoteStatus
	routeCheck(p.w.t, json.Unmarshal(data, &rows))
	post := func(action string, input any) quoteOutcome {
		data, err := json.Marshal(input)
		routeCheck(p.w.t, err)
		var out quoteOutcome
		routeCheck(p.w.t, json.Unmarshal(p.read(i, newWebJSON("/api/relay/quotes/browser/"+action, string(data))), &out))
		return out
	}
	for _, q := range rows {
		if !q.Ready {
			continue
		}
		if q.Personal || !q.Overdue || q.Checked != 0 {
			p.w.t.Fatal("unexpected initial quote")
		}
		claim := post("claim", quoteRequest{ConnectionID: q.ConnectionID})
		if claim.Task == nil || claim.Task.ConnectionID != q.ConnectionID || claim.Task.Reason != "periodic" {
			p.w.t.Fatal("missing periodic quote")
		}
		out := post("finish", unchangedRouteQuote(claim.Task))
		if out.Verified != 3 || out.Changed != 0 || out.Failure != "" {
			p.w.t.Fatal("unexpected quote result")
		}
		p.Local[i].InitialQuotes++
	}
	if p.Local[i].InitialQuotes > 0 {
		data = p.get(i, "/api/relay/quotes/status", false)
		routeCheck(p.w.t, json.Unmarshal(data, &rows))
	}
	seen := map[int64]bool{}
	for _, q := range rows {
		if q.Ready || q.Running || q.Personal || q.Overdue || q.StationID <= 0 || q.Failure != "" ||
			q.Checked <= 0 || q.Due-q.Checked != quoteInterval || q.Verified <= 0 {
			p.w.t.Fatal("unexpected quote state")
		}
		seen[q.StationID] = true
	}
	if len(rows) != 4 || len(seen) != 4 {
		p.w.t.Fatal("missing browser stations")
	}
	return data
}

// 只用内存节点走真实处理器，不触发首次授权、数据库或站点请求。
func checkPageHandlers(t *testing.T) {
	w := &trafficWorkload{t: t}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := &routePages{w: w, cancel: cancel}
	for i, id := range []string{"node-a", "node-b"} {
		s := &store{nodeID: id}
		h := newHandler(s, false)
		s.ctx = t.Context()
		w.nodes[i] = h
		w.cookies[i] = &http.Cookie{Name: sessionCookie, Value: h.createSession()}
		c := &nodeConfig{notifications: map[string]notificationSubscription{"browser": {Enabled: true, Events: []string{"first"}}},
			stations: map[int64]stationView{}, groups: map[int64]nodeGroup{}, connections: map[int64]relayConnection{}, quoteSites: map[int64]quoteSite{}}
		for n := int64(1); n <= 4; n++ {
			origin := fmt.Sprintf("https://site%d.fixture.example", n-1)
			c.connections[n] = relayConnection{ID: n, StationID: n, Revision: 1, Provider: browserNewAPIProvider,
				AccountID: routeAccount(routePlan{Scenario: "workspace"}), PanelURL: origin, BaseURL: origin + "/v1"}
			c.quoteSites[n] = quoteSite{station: n}
			station := stationView{Name: fmt.Sprintf("site%d", n-1)}
			for j := range 3 {
				g := groupView{ID: 3*n + int64(j), Multiplier: 1}
				c.groups[g.ID] = nodeGroup{groupView: g, connectionID: n, stableID: true, remoteID: fmt.Sprintf("group%d", j),
					quote: sql.NullFloat64{Float64: 1, Valid: true}}
				station.Groups = append(station.Groups, g)
			}
			c.stations[n] = station
		}
		s.config.current.Store(c)
		for n := int64(1); n <= 4; n++ {
			job, claim, err := s.claimQuote(quoteRequest{ConnectionID: n}, false, "offline")
			if err != nil || job == nil || claim.Task == nil {
				t.Fatal("missing offline claim")
			}
			out, err := s.applyQuote(ctx, job, unchangedRouteQuote(claim.Task))
			if err != nil || out.Failure != "" || out.Verified != 3 || out.Changed != 0 {
				t.Fatal("invalid offline quote")
			}
			s.endQuote(job, out, 0)
		}
		p.quotes[i] = p.primeQuotes(i)
		if !p.subscribed(i) {
			t.Fatal("subscription not accepted")
		}
		s.workbench.bell.Latest = 7
		p.Local[i].Cursor = 7
		tokens := int64(144)
		s.observeCodexSuccess(responses.RequestRecord{FinishedAt: time.Now().Add(-2 * time.Minute), TotalTokens: &tokens})
		for range i + 1 {
			s.observeCodexSuccess(responses.RequestRecord{FinishedAt: time.Now(), TotalTokens: &tokens})
			s.workbench.advance(&s.workbench.requests)
		}
	}
	p.subscribe(ctx)
	// 仅离线测试压缩四拍；实际入口不改变到期时刻。
	p.next = time.Now().Add(-45 * time.Second)
	p.watch(time.Now(), 1)
	page := p.close()
	for i, node := range page.Local {
		if !page.Unchanged[i] || node.Ready != uint64(i+1) || node.Revision != node.Ready || node.Requests != node.Ready ||
			len(page.Changes[i]) != 2 || len(page.Quotes[i]) != 1 || len(node.Desktop) != 1 || node.Desktop[0].Cursor != 7 || len(node.Rates) != 4 {
			t.Fatal("missing local page work")
		}
		for _, rate := range node.Rates {
			if rate.RPM != int64(i+1) || rate.TPM != rate.RPM*144 {
				t.Fatal("wrong local rate")
			}
		}
	}
}
