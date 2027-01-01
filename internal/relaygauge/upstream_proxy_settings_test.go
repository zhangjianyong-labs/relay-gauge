package relaygauge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/relaytransport"
)

func TestValidateUpstreamProxyURL(t *testing.T) {
	for _, test := range []struct {
		value string
		valid bool
	}{
		{"", true},
		{" http://127.0.0.1:7890 ", true},
		{"http://proxy.example:8080", true},
		{"https://proxy.example:8080", false},
		{"http://user:password@proxy.example:8080", false},
		{"http://proxy.example:8080/path", false},
	} {
		_, err := validateUpstreamProxyURL(test.value)
		if (err == nil) != test.valid {
			t.Errorf("validateUpstreamProxyURL(%q) error = %v", test.value, err)
		}
	}
}

type closeTrackingRoundTripper struct {
	closedIdle atomic.Int32
}

func (transport *closeTrackingRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func (transport *closeTrackingRoundTripper) CloseIdleConnections() {
	transport.closedIdle.Add(1)
}

func TestProxyTransportCacheBoundsEntriesAndRecyclesIdleConnections(t *testing.T) {
	cache := newProxyTransportCache(2)
	created := make(map[string]*closeTrackingRoundTripper)
	get := func(key string) http.RoundTripper {
		t.Helper()
		transport, err := cache.getOrCreate(key, func() (http.RoundTripper, error) {
			createdTransport := &closeTrackingRoundTripper{}
			created[key] = createdTransport
			return createdTransport, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return transport
	}

	firstSnapshot := get("http:first")
	get("relay:second")
	get("http:third")

	if cache.len() != 2 {
		t.Fatalf("cache entries = %d, want 2", cache.len())
	}
	if got := created["http:first"].closedIdle.Load(); got != 1 {
		t.Fatalf("evicted transport idle close count = %d, want 1", got)
	}
	request, _ := http.NewRequest(http.MethodGet, "https://target.example/path", nil)
	if _, err := firstSnapshot.RoundTrip(request); err != nil {
		t.Fatalf("evicted snapshot request error = %v", err)
	}
	cache.retireExcept("third")
	if got := created["relay:second"].closedIdle.Load(); got != 1 {
		t.Fatalf("retired transport idle close count = %d, want 1", got)
	}
	if got := created["http:third"].closedIdle.Load(); got != 0 {
		t.Fatalf("current transport idle close count = %d, want 0", got)
	}
}

func TestStationTransportSnapshotFailsClosedAndPassesThroughByDefault(t *testing.T) {
	direct, err := stationTransportSnapshot(false, "", true)
	if err != nil || direct != safeRelayTransport {
		t.Fatalf("default station transport = %T, %v", direct, err)
	}
	missing, err := stationTransportSnapshot(true, "", true)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodGet, "https://target.example/path", nil)
	if _, err := missing.RoundTrip(request); !errors.Is(err, relaytransport.ErrProxyNotConfigured) {
		t.Fatalf("enabled station without address error = %v", err)
	}
	proxy, err := stationTransportSnapshot(true, "http://127.0.0.1:1", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proxy.RoundTrip(request); !errors.Is(err, relaytransport.ErrProxyUnavailable) {
		t.Fatalf("unreachable proxy error = %v", err)
	}
}

func TestProxyBindingsPersistPerNodeAndStationMySQL(t *testing.T) {
	type attempt struct{ proxy, host string }
	requests := make(chan attempt, 1)
	proxy := func(name string) string {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				t.Error("expected a CONNECT request")
			}
			select {
			case requests <- attempt{name, r.Host}:
			default:
				t.Error("unexpected additional proxy request")
			}
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	// A direct request must remain on loopback even if the binding regresses.
	origin := func() string {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("direct request bypassed the proxy")
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(server.Close)
		return server.Listener.Addr().String()
	}
	oldHost, newHost := origin(), origin()
	a, b, db := testNodePair(t)
	a.node, b.node = "A local node", "B local node"
	station := StationInput{Name: "proxy fixture", BaseURL: "https://" + oldHost + "/v1",
		Groups: []GroupInput{{Name: "default", Model: "gpt-5", APIKey: "fixture", Multiplier: 1}}}
	created, err := a.saveStationGroups(station)
	if err != nil {
		t.Fatal(err)
	}
	site := created.(stationView)
	other, err := a.saveStationGroups(sharedStationInput(1))
	if err != nil {
		t.Fatal(err)
	}
	second := other.(stationView).ID
	bind := func(node *store, name string, id int64) string {
		t.Helper()
		view, err := node.createProxyEndpoint(proxyEndpointInput{Name: name, URL: proxy(name)})
		if err != nil || len(view.Nodes) != 1 {
			t.Fatalf("proxy endpoint count=%d, err=%v", len(view.Nodes), err)
		}
		proxyID := view.Nodes[0].ID
		if err := node.configureEgress(egressInput{StationID: id, Mode: "fixed", ProxyID: proxyID}); err != nil {
			t.Fatal(err)
		}
		return proxyID
	}
	bindings := func(node *store, first, other bool) {
		t.Helper()
		list := configClient(t, node)(configURL, "", 200).Stations
		if len(list) != 2 || list[0].UseUpstreamProxy != first || list[1].UseUpstreamProxy != other {
			t.Fatalf("%s: unexpected station bindings", node.nodeID)
		}
	}
	received := func(name, host string) {
		t.Helper()
		select {
		case got := <-requests:
			if got != (attempt{name, host}) {
				t.Fatalf("expected %s to connect to %s, got %v", name, host, got)
			}
		default:
			t.Fatal("request did not reach the expected proxy")
		}
	}
	relay := func(node *store, stationID int64, name string) {
		t.Helper()
		transport, err := node.stationTransport(stationID, true)
		if err != nil {
			t.Fatal(err)
		}
		request, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://target.example/path", nil)
		if _, err := transport.RoundTrip(request); !errors.Is(err, relaytransport.ErrProxyUnavailable) {
			t.Fatalf("%s: bound request error = %v", name, err)
		}
		received(name, "target.example:443")
	}
	bind(a, "proxy A", site.ID)
	bindings(a, true, false)
	relay(a, site.ID, "proxy A")
	if _, err := a.saveWorkspaceSettings("", detectionTimeoutSettings{Total: 6 * time.Minute, Idle: time.Minute}, nil); err != nil {
		t.Fatal(err)
	}
	configClient(t, b)(syncURL, "{}", 200)
	settings, err := b.workspaceSettings()
	if err != nil || settings.ProxyURL != "" || settings.NodeName != "B local node" {
		t.Fatalf("node B workspace settings: %v", err)
	}
	bindings(b, false, false)
	proxyID := bind(b, "proxy B", second)
	bindings(b, false, true)
	relay(b, second, "proxy B")
	if err := b.configureEgress(egressInput{StationID: site.ID, Mode: "fixed", ProxyID: proxyID}); err != nil {
		t.Fatal(err)
	}

	runs := 0
	detect := func(node *store, name, host string) {
		t.Helper()
		ids, err := node.startDetectionRun(detectionTarget{site.ID, site.Groups[0].ID, "gpt-5"})
		if err != nil || len(ids) != 1 {
			t.Fatalf("detection admission: %v", err)
		}
		runs++
		if work := waitPelicanWorks(t, node, runs, "error"); work.ID != ids[0] {
			t.Fatal("wrong detection result")
		}
		received(name, host)
	}
	update := func(host string) {
		t.Helper()
		station.ID = &site.ID
		station.Groups[0].ID = site.Groups[0].ID
		station.BaseURL = "https://" + host + "/v1"
		if _, err := a.saveStationGroups(station); err != nil {
			t.Fatal(err)
		}
		bindings(a, true, false)
	}
	update(newHost)
	detect(a, "proxy A", newHost)
	detect(b, "proxy B", oldHost)
	configClient(t, b)(syncURL, "{}", 200)
	detect(b, "proxy B", newHost)
	update(oldHost)
	b.close()
	b = openQualityNode(t, db, b.nodeID)
	bindings(b, true, true)
	detect(b, "proxy B", oldHost)
	configClient(t, a)(syncURL, "{}", 200)
	detect(a, "proxy A", oldHost)

	if _, err := db.Exec("DELETE FROM stations WHERE id=?", site.ID); err != nil {
		t.Fatal(err)
	}
	var remaining, unrelated int
	if err := db.QueryRow("SELECT COUNT(CASE WHEN station_id=? THEN 1 END),COUNT(CASE WHEN station_id=? AND node_id=? AND current_proxy_node_id=? THEN 1 END) FROM station_egress_settings", site.ID, second, b.nodeID, proxyID).Scan(&remaining, &unrelated); err != nil || remaining != 0 || unrelated != 1 {
		t.Fatalf("deleted station bindings=%d, unrelated bindings=%d, err=%v", remaining, unrelated, err)
	}
}

func TestSiteEgressDefaultsDirectAndIgnoresLegacyBindingMySQL(t *testing.T) {
	db := newTestDatabase(t)
	key := []byte("01234567890123456789012345678901")
	target := enrollTestDatabase(t, db, key)
	store, err := startTestStore(t, db, target, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.close)
	created, err := store.saveStationGroups(StationInput{
		Name: "legacy binding fixture", BaseURL: "https://relay.example/v1",
		Groups: []GroupInput{{Name: "default", Model: "gpt-5", APIKey: "sample-secret", Multiplier: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	stationID := created.(stationView).ID
	proxy, err := store.createProxyEndpoint(proxyEndpointInput{Name: "old binding", URL: "http://127.0.0.1:7890"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO station_proxy_bindings(node_id, station_id, proxy_node_id) VALUES(?, ?, ?)`,
		store.nodeID, stationID, proxy.Nodes[0].ID); err != nil {
		t.Fatal(err)
	}
	snap, err := store.stationTransport(stationID, true)
	if err != nil || snap != safeRelayTransport {
		t.Fatalf("legacy binding overrode direct: %T, %v", snap, err)
	}
}
