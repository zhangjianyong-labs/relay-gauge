package relaygauge

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/proxysub"
	"relaygauge/internal/routeprobe"
)

// Even tests with a synthetic transport go through the real send fence.
func publishTestProbe(j *probeJob) {
	s := &store{ctx: j.ctx}
	s.probes.init()
	station := stationView{ID: j.station, BaseURL: j.inputs.base}
	groups := make(map[int64]nodeGroup)
	for _, g := range j.inputs.groups {
		view := groupView{ID: g.id, Name: g.name}
		station.Groups = append(station.Groups, view)
		groups[g.id] = nodeGroup{groupView: view, stationID: j.station, active: true, key: g.key}
	}
	nodes := make(map[string]*proxysub.Node)
	for id, n := range j.inputs.nodes {
		if n != nil {
			nodes[id] = n
		}
	}
	if j.current == "" {
		j.current = routeprobe.Direct
	}
	seed := siteEgress{StationID: j.station, Mode: "auto", State: routeprobe.State{Current: j.current, Routes: map[string]*routeprobe.Route{}}}
	s.publishConfig(&nodeConfig{stations: map[int64]stationView{j.station: station}, groups: groups, nodes: nodes, egress: map[int64]siteEgress{j.station: seed}})
	j.db, j.inputs = s, s.probes.sites[j.station].inputs
	s.probes.jobs[j.station] = j
}

func TestProbeSendRequiresPublishedPermission(t *testing.T) {
	const base = "https://probe.fixture.example/v1"
	j := &probeJob{ctx: t.Context(), station: 1, current: "direct", inputs: probeInputs{
		base: base, groups: []probeGroup{{1, "one", "fixture", base}}, nodes: map[string]*proxysub.Node{"proxy": {ID: "proxy"}},
	}}
	publishTestProbe(j)
	original, err := j.db.currentConfig()
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"none", "pending", "rotated", "removed", "unavailable"} {
		next := *original
		switch change {
		case "pending":
			next.status.Pending = true
		case "rotated":
			g := next.groups[1]
			g.key = "replacement"
			next.groups = map[int64]nodeGroup{1: g}
		case "removed":
			next.nodes = nil
		case "unavailable":
			next.groups = nil
		}
		sent := false
		j.db.config.current.Store(original)
		j.db.probes.transport = func(*proxysub.Node) http.RoundTripper {
			// Change permission after request construction, before RoundTrip.
			j.db.config.current.Store(&next)
			return relayTestTransport(func(*http.Request) (*http.Response, error) {
				sent = true
				return &http.Response{StatusCode: 401, Body: http.NoBody}, nil
			})
		}
		j.db.probes.requestSample(j, "proxy", "fixture", base, 1)
		if sent != (change == "none") {
			t.Errorf("change=%s sent=%v", change, sent)
		}
	}
}

func TestProbeNodeCapsEveryAttemptAndUsesSeparateConnections(t *testing.T) {
	var active, maxActive, requests atomic.Int32
	var mu sync.Mutex
	seen := map[string]int{}
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := active.Add(1)
		for old := maxActive.Load(); n > old && !maxActive.CompareAndSwap(old, n); old = maxActive.Load() {
		}
		requests.Add(1)
		mu.Lock()
		seen[r.Header.Get("Authorization")] = 1
		mu.Unlock()
		time.Sleep(15 * time.Millisecond)
		active.Add(-1)
		w.Header().Set("Connection", "close")
		if r.Header.Get("Authorization") == "" {
			w.WriteHeader(204)
			return
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"gpt-5"}]}`)
	}))
	defer upstream.Close()
	parsed, _ := url.Parse(upstream.URL)
	base := &probeJob{ctx: t.Context(), station: 1, inputs: probeInputs{base: "https://api.example.com/v1", nodes: map[string]*proxysub.Node{"direct": nil, "proxy": {ID: "proxy"}}, groups: []probeGroup{{1, "one", "one", "https://api.example.com/v1"}, {2, "two", "two", "https://api.example.com/v1"}}}}
	transport := upstream.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // test certificate only
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, parsed.Host)
	}
	p := probeScheduler{transport: func(*proxysub.Node) http.RoundTripper { return transport }}
	jobs := make([]*probeJob, 4)
	var wg sync.WaitGroup
	for i := range jobs {
		jobs[i] = &probeJob{ctx: base.ctx, station: int64(i + 1), inputs: base.inputs, priority: 1}
		publishTestProbe(jobs[i])
		wg.Go(func() { p.measure(jobs[i]) })
	}
	wg.Wait()
	if requests.Load() != 4*(2*3+2*2*3) {
		t.Fatalf("requests=%d", requests.Load())
	}
	if maxActive.Load() > probeLimit || maxActive.Load() < 2 {
		t.Fatalf("concurrency=%d", maxActive.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 3 {
		t.Fatalf("credentials=%v", seen)
	}
}

func TestProbeRouteFailureStopsAfterThreeAndRecoversPerGroup(t *testing.T) {
	var requests atomic.Int32
	p := probeScheduler{transport: func(n *proxysub.Node) http.RoundTripper {
		return relayTestTransport(func(r *http.Request) (*http.Response, error) {
			if n != nil {
				requests.Add(1)
				return nil, &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New("closed")}
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"gpt-5"}]}`))}, nil
		})
	}}
	ctx := t.Context()
	j := &probeJob{ctx: ctx, station: 1, current: "proxy", inputs: probeInputs{base: "https://site.example/v1", nodes: map[string]*proxysub.Node{"direct": nil, "proxy": {ID: "proxy"}}, groups: []probeGroup{{1, "one", "key", "https://site.example/v1"}, {2, "two", "key", "https://site.example/v1"}}}}
	publishTestProbe(j)
	result := p.measure(j)
	if requests.Load() != 6 {
		t.Fatalf("failed route sent %d requests, want three per group", requests.Load())
	}
	if result.health["proxy"] || !result.health["direct"] {
		t.Fatalf("health=%v", result.health)
	}
}

func TestProbeSlotsReturnGrantWhenWaiterCancels(t *testing.T) {
	var slots probeSlots
	for range probeLimit {
		if !slots.acquire(t.Context(), 1, 1) {
			t.Fatal("slot")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan bool, 1)
	go func() { done <- slots.acquire(ctx, 2, 1) }()
	deadline := time.Now().Add(time.Second)
	for {
		slots.mu.Lock()
		n := len(slots.waiting)
		slots.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if <-done {
		t.Fatal("cancelled waiter got a slot")
	}
	if slots.used != probeLimit {
		t.Fatalf("slots=%d", slots.used)
	}
}

func TestProxyNodeRequestLimitIsHard(t *testing.T) {
	var slots probeSlots
	var concurrent atomic.Int32
	var wg sync.WaitGroup
	ctx := t.Context()
	for i := 0; i < 80; i++ {
		wg.Go(func() {
			if !slots.acquire(ctx, 1, 1) {
				return
			}
			n := concurrent.Add(1)
			if n > probeLimit {
				t.Errorf("active=%d", n)
			}
			time.Sleep(time.Millisecond)
			concurrent.Add(-1)
			slots.release()
		})
	}
	wg.Wait()
}

func TestProbeBaseValidationRejectsUnsafeTarget(t *testing.T) {
	p := probeScheduler{transport: func(*proxysub.Node) http.RoundTripper { t.Fatal("unsafe request reached transport"); return nil }}
	for _, base := range []string{"http://public.example/v1", "https://127.0.0.1/v1", "https://localhost/v1"} {
		j := &probeJob{ctx: t.Context(), inputs: probeInputs{base: base}}
		if result := p.sample(j, "direct", "", base); result.elapsed != 0 {
			t.Fatalf("accepted %s", base)
		}
	}
}
