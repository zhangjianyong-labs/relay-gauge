package relaygauge

import (
	"crypto/rand"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func qualityBrowserUpstream(t *testing.T, received chan<- string) http.HandlerFunc {
	return func(response http.ResponseWriter, request *http.Request) {
		if request.URL.String() == robotURL && request.Method == http.MethodPost {
			text := robotText(t, request, true)
			received <- text
			if strings.Contains(text, "通知测试") {
				fmt.Fprint(response, `{"code":19021,"msg":"fixture-signature"}`)
			} else {
				fmt.Fprint(response, `{"code":0}`)
			}
			return
		}
		if request.URL.Host != "primary.fixture.example" {
			t.Error("unexpected recovery upstream")
		}
		response.WriteHeader(http.StatusBadGateway)
	}
}

func checkQualityOverrideBrowser(t *testing.T, received <-chan string, output io.Writer) {
	admin, relay, db := testNodePair(t)
	pausedQualityTarget(t, admin, db)
	relay.close()
	relay = openQualityNode(t, db, "node-b")
	password := rand.Text()
	handler := newTestHandler(t, relay, password, false)
	var calls atomic.Int32
	useQualityUpstream(handler, func(host string) {
		if host != "primary" {
			t.Error("unexpected upstream")
		}
		calls.Add(1)
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	cmd := exec.CommandContext(t.Context(), os.Getenv("RELAYGAUGE_TEST_PYTHON"), "scripts/accept-quality-override.py", server.URL)
	cmd.Dir = "../.."
	cmd.Env = workbenchEnvironment()
	cmd.Stdin = strings.NewReader(password + "\n" + robotConfig)
	cmd.Stdout = output
	runBrowserCommand(t, cmd, "accept-quality-override.py")
	if calls.Load() != 1 {
		t.Fatalf("quality override upstream calls: %d", calls.Load())
	}
	if !strings.Contains(nextRobotText(t, received), "通知测试") {
		t.Fatal("expected a test message before enabling the subscription")
	}
	alert := nextRobotText(t, received)
	feed := reminderFeed(t, admin, 0)
	last := feed[len(feed)-1]
	if last.Event != "quality_paused" || !strings.Contains(alert, "因质量暂停转发") || !strings.HasSuffix(alert, server.URL+last.Link) || len(received) != 0 {
		t.Fatal("expected one signed robot message linking the same quality pause")
	}
}

func pausedQualityTarget(t *testing.T, admin *store, db *sql.DB) detectionTarget {
	t.Helper()
	group := saveCodexFixtureGroup(t, admin, "primary", qualityModel)
	saveCodexRoutePassingWork(t, admin, db, group, qualityModel)
	if err := admin.saveCodexModelChannels(qualityModel, []int64{group}); err != nil {
		t.Fatal(err)
	}
	work := saveCodexRouteTestWork(t, db, group, qualityModel, "2026-12-08T01:00:00Z")
	if err := admin.saveDetectionJudgment(work, "fail"); err != nil {
		t.Fatal(err)
	}
	routes, err := admin.listResponsesRoutes()
	if err != nil || len(routes) != 1 || routes[0].QualityStatus != "paused" {
		t.Fatalf("expected quality pause: %v", err)
	}
	return detectionTarget{routes[0].Channels[0].StationID, group, qualityModel}
}
