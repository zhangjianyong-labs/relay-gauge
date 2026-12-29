package relaygauge

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"relaygauge/internal/proxysub"
)

func TestPriceFetchRequiresProxy(t *testing.T) {
	if _, err := fetchPrices(t.Context(), nil); err == nil {
		t.Fatal("missing proxy accepted")
	}
	if _, err := fetchPrices(t.Context(), failingRoundTripper{err: errors.New("private-proxy-detail")}); err == nil || strings.Contains(err.Error(), "private-proxy-detail") {
		t.Fatalf("proxy failure not sanitized: %v", err)
	}
	seen := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Method + " " + r.Host
		w.WriteHeader(407)
	}))
	defer server.Close()
	transport, err := stationNodeTransportSnapshot(&proxysub.Node{ID: server.URL, Type: "http-external", ProxyURL: server.URL}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fetchPrices(t.Context(), transport); err == nil {
		t.Fatal("proxy rejection was ignored")
	}
	select {
	case got := <-seen:
		if got != "CONNECT developers.openai.com:443" {
			t.Fatal(got)
		}
	default:
		t.Fatal("missing proxy connection")
	}
}

func TestPriceProxyClaimsMySQL(t *testing.T) {
	a, b, _ := testNodePair(t)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	for _, s := range []*store{a, b} {
		attempts := make(chan bool, 2)
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts <- r.Method == http.MethodConnect && r.Host == "developers.openai.com:443"
			<-release
			w.WriteHeader(http.StatusProxyAuthRequired)
		}))
		t.Cleanup(proxy.Close)
		view, err := s.createProxyEndpoint(proxyEndpointInput{Name: "fixture", URL: proxy.URL})
		if err != nil {
			t.Fatal(err)
		}
		call := priceClient(t, s)
		// The first node can check manually with automation disabled. The
		// second must retain its first retry after binding a new proxy.
		if s == a {
			call("/schedule", `{"enabled":false,"time":"03:00"}`, 200)
		} else {
			at := time.Now().UTC().Add(10 * time.Hour).Format("15:04")
			call("/schedule", `{"enabled":true,"time":"`+at+`"}`, 200)
		}
		call("/proxy", `{"proxy_node_id":"`+view.Nodes[0].ID+`","sync":true}`, 200)
		select {
		case ok := <-attempts:
			if !ok {
				t.Fatal("unexpected price target")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing independent price check")
		}
		if !call("", "", 200).Running {
			t.Fatal("missing local running state")
		}
		call("/sync", "{}", 400)
	}
	unblock()
	for _, s := range []*store{a, b} {
		call := priceClient(t, s)
		deadline := time.Now().Add(3 * time.Second)
		page := call("", "", 200)
		for page.Running && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			page = call("", "", 200)
		}
		if page.Running || page.Error == "" || s == a && page.Next != "" {
			t.Fatal("unexpected status after failed manual check")
		}
		if s == b {
			next, err := time.Parse(time.RFC3339Nano, page.Next)
			if err != nil || time.Until(next) < 9*time.Minute || time.Until(next) > 10*time.Minute {
				t.Fatal("first retry must be in ten minutes")
			}
		}
	}
}
