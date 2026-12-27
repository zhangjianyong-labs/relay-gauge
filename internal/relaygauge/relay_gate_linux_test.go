package relaygauge

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"syscall"
	"testing"

	"relaygauge/internal/responses"
)

func TestRelayDeploymentGate(t *testing.T) {
	deploy, err := os.Open(fmt.Sprintf("/proc/%d/fd", os.Getpid()))
	if err != nil {
		t.Fatal(err)
	}
	defer deploy.Close()
	exclusive := func() error { return syscall.Flock(int(deploy.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) }
	h := new(benchmarkHandler)
	h.relays.localDrain = true
	for range 2 {
		if !h.relays.enter() {
			t.Fatal("relay admission failed")
		}
	}
	for range 2 {
		if err := exclusive(); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("busy gate: %v", err)
		}
		h.relays.leave()
	}
	if err := exclusive(); err != nil {
		t.Fatal(err)
	}
	other := new(benchmarkHandler)
	if !other.relays.enter() {
		t.Fatal("ordinary handler depends on the deployment lock")
	}
	other.relays.leave()
	authorized, lookedUp := 0, 0
	assertBusy := func() {
		t.Helper()
		if err := exclusive(); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("handler did not hold the gate: %v", err)
		}
	}
	h.responses = responses.NewProxy(func(string) error {
		authorized++
		assertBusy()
		return responses.ErrUnauthorized
	}, func(string, string) (responses.Upstream, error) {
		lookedUp++
		assertBusy()
		return responses.Upstream{}, responses.ErrUnauthorized
	}, nil)
	checkRoutes := func(want int) {
		t.Helper()
		for _, route := range []struct{ method, path string }{
			{http.MethodGet, "/v1/models"},
			{http.MethodPost, "/v1/responses"},
			{http.MethodPost, "/v1/chat/completions"},
		} {
			r := httptest.NewRequest(route.method, route.path, nil)
			r.Header.Set("Authorization", "Bearer fixture")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != want {
				t.Fatalf("%s: got %d, want %d", route.path, w.Code, want)
			}
		}
	}
	checkRoutes(http.StatusServiceUnavailable)
	if authorized != 0 || lookedUp != 0 {
		t.Fatal("request reached proxy during deployment")
	}
	if err := syscall.Flock(int(deploy.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	checkRoutes(http.StatusUnauthorized)
	if authorized != 2 || lookedUp != 1 {
		t.Fatal("proxy did not resume after deployment")
	}
	if err := exclusive(); err != nil {
		t.Fatal(err)
	}
}
