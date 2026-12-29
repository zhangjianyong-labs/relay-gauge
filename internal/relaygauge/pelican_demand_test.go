package relaygauge

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestPelicanDemandDuringManualMySQL(t *testing.T) {
	for _, outcome := range []string{"success", "failure"} {
		t.Run(outcome, func(t *testing.T) {
			first, _ := openRelayTestStore(t)
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
				if calls.Add(1) == 1 {
					close(started)
					select {
					case <-release:
					case <-request.Context().Done():
						return
					}
					if outcome == "failure" {
						http.Error(response, "fixture", http.StatusBadGateway)
						return
					}
				}
				writeGenerationStream(response, "<html><svg>pelican</svg></html>")
			}))
			defer upstream.Close()
			defer first.close()
			saved, err := first.saveStation(StationInput{Name: "manual", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			station := saved.(stationView)
			target := detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}
			setPelicanTestRoutes(t, first, target)
			autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":1,"auto_pelican_retry_count":2`)
			if _, err := first.startDetectionRun(target); err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("manual did not start")
			}
			now := time.Now().Add(5*time.Minute + time.Second)
			if err := first.recordCodexRequest(responses.RequestRecord{ID: "during-manual", CodexCLI: true, StationID: target.StationID, GroupID: target.GroupID, Model: target.Model, Status: "success", StartedAt: now.Add(-time.Minute), FinishedAt: now.Add(-time.Second)}); err != nil {
				t.Fatal(err)
			}
			first.wakeScheduler()
			close(release)
			want := 1
			if outcome == "failure" {
				want = 2
			}
			for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				state, err := first.state()
				if err != nil {
					t.Fatal(err)
				}
				runs := state.(benchmarkState).Runs
				if len(runs) == want && runs[0].Status == "success" && calls.Load() == int32(want) && len(state.(benchmarkState).PelicanDemands) == 0 {
					if want == 2 && (runs[1].Status != "error" || !*runs[0].Automatic) {
						t.Fatal("manual failure should be followed by an automatic run")
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("runs=%d calls=%d want=%d", len(runs), calls.Load(), want)
				}
			}
		})
	}
}
