package relaygauge

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/responses"
)

func TestAutoPelicanGeneratesHistoryAndNotificationMySQL(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		retries    int
		failures   int32
		wantCalls  int32
		wantStatus string
		waitFirst  bool
		manual     bool
		disable    bool
		reopen     bool
	}{
		{name: "first success", wantCalls: 1, wantStatus: "success"},
		{name: "no retry", failures: 1, wantCalls: 1, wantStatus: "error"},
		{name: "recover", retries: 3, failures: 2, wantCalls: 3, wantStatus: "success", waitFirst: true},
		{name: "exhausted", retries: 2, failures: 3, wantCalls: 3, wantStatus: "error"},
		{name: "maximum", retries: 10, failures: 11, wantCalls: 11, wantStatus: "error"},
		{name: "timeout", retries: 1, failures: 2, wantCalls: 2, wantStatus: "timeout"},
		{name: "disabled during attempt", retries: 2, failures: 1, wantCalls: 1, wantStatus: "error", waitFirst: true, disable: true},
		{name: "disabled and reopened during attempt", retries: 2, failures: 1, wantCalls: 1, wantStatus: "error", waitFirst: true, disable: true, reopen: true},
		{name: "manual", retries: 2, failures: 1, wantCalls: 1, wantStatus: "error", manual: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			parallelDatabaseTest(t)
			s, _ := openRelayTestStore(t)
			var calls atomic.Int32
			started := make(chan struct{}, 1)
			resume := make(chan struct{}, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := calls.Add(1)
				if attempt <= scenario.failures {
					if attempt == 1 && scenario.waitFirst {
						w.Header().Set("X-Request-Id", "fixture-interrupted")
						w.Header().Set("Content-Type", "text/event-stream")
						fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
						w.(http.Flusher).Flush()
						started <- struct{}{}
						select {
						case <-resume:
						case <-r.Context().Done():
						}
						return
					}
					status := http.StatusBadGateway
					if scenario.wantStatus == "timeout" {
						status = http.StatusGatewayTimeout
					}
					http.Error(w, "fixture failure", status)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<html><svg>pelican</svg></html>\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
			}))
			defer upstream.Close()
			defer close(resume)
			saved, err := s.saveStation(StationInput{Name: "automatic", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
			if err != nil {
				t.Fatal(err)
			}
			station := saved.(stationView)
			target := detectionTarget{station.ID, station.Groups[0].ID, station.Model}
			setPelicanTestRoutes(t, s, target)
			autoSettingsAPI(t, s, fmt.Sprintf(`,"auto_pelican_enabled":true,"auto_pelican_retry_count":%d`, scenario.retries))
			if scenario.manual {
				if _, err := s.startDetectionRun(detectionTarget{station.ID, station.Groups[0].ID, station.Model}); err != nil {
					t.Fatal(err)
				}
			} else if err := s.pelicanChannelSelected(target); err != nil {
				t.Fatal(err)
			}
			var previousStart int64
			if scenario.waitFirst {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("first attempt did not start")
				}
				if scenario.disable {
					autoSettingsAPI(t, s, `,"auto_pelican_enabled":false`)
					if scenario.reopen {
						autoSettingsAPI(t, s, `,"auto_pelican_enabled":true`)
					}
				} else if scenario.waitFirst {
					for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
						state, err := s.state()
						if err != nil {
							t.Fatal(err)
						}
						runs := state.(benchmarkState).Runs
						if len(runs) == 1 && runs[0].Metrics != nil {
							previousStart = runs[0].Metrics.StartedAtMS
							break
						}
						if time.Now().After(deadline) {
							t.Fatal("missing first attempt progress")
						}
					}
				}
				resume <- struct{}{}
			}
			for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(20 * time.Millisecond) {
				state, err := s.state()
				if err != nil {
					t.Fatal(err)
				}
				runs := state.(benchmarkState).Runs
				if len(runs) == 1 && runs[0].Status != "running" && runs[0].Status != "queued" {
					if calls.Load() != scenario.wantCalls || runs[0].Status != scenario.wantStatus {
						t.Fatalf("calls %d, status %s", calls.Load(), runs[0].Status)
					}
					if previousStart != 0 && (runs[0].Metrics == nil || runs[0].Metrics.StartedAtMS <= previousStart || runs[0].UpstreamRequestID != "") {
						t.Fatal("retry retained previous attempt metrics")
					}
					page, err := s.notifications(0, 0)
					if err != nil || len(page.Items) != 1 || page.Items[0].Run.ID != runs[0].ID || page.Items[0].Run.Status != scenario.wantStatus {
						t.Fatal("expected one notification matching the final run status")
					}
					if !scenario.manual && scenario.wantStatus == "success" && page.Items[0].Event != "first" {
						t.Fatal("first-use notification lost its original trigger")
					}
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("history size %d, calls %d", len(runs), calls.Load())
				}
			}
		})
	}
}

func TestAutoPelicanSerializesAndDeduplicatesModelsMySQL(t *testing.T) {
	s, _ := openRelayTestStore(t)
	started := make(chan string, 8)
	release := make(chan struct{}, 8)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return
		}
		started <- body.Model
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"<html><svg>pelican</svg></html>\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n")
	}))
	defer upstream.Close()
	defer s.close()
	saved, err := s.saveStation(StationInput{Name: "serial", BaseURL: upstream.URL, Model: "gpt-5", APIKey: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	station := saved.(stationView)
	now := time.Now().UTC().Add(5*time.Minute + time.Second)
	record := func(id, model string, at time.Time) {
		t.Helper()
		if err := s.recordCodexRequest(responses.RequestRecord{ID: id, CodexCLI: true, StationID: station.ID, GroupID: station.Groups[0].ID, Model: model, Status: "success", StartedAt: at.Add(-time.Second), FinishedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	setPelicanTestRoutes(t, s, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5"}, detectionTarget{station.ID, station.Groups[0].ID, "gpt-5-mini"})
	setCountThreshold(t, s, 1)
	record("serial-1", "gpt-5", now.Add(-time.Second))
	record("serial-2", "gpt-5-mini", now.Add(-time.Second))
	s.wakeScheduler()
	select {
	case model := <-started:
		if model != "gpt-5" {
			t.Fatalf("first model %s", model)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first did not start")
	}
	select {
	case model := <-started:
		t.Fatalf("parallel model %s", model)
	case <-time.After(100 * time.Millisecond):
	}
	record("serial-3", "gpt-5", now.Add(5*time.Minute-time.Second))
	record("serial-4", "gpt-5-mini", now.Add(5*time.Minute-time.Second))
	s.wakeScheduler()
	release <- struct{}{}
	select {
	case model := <-started:
		if model != "gpt-5-mini" {
			t.Fatalf("second model %s", model)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second did not start")
	}
	release <- struct{}{}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		state, err := s.state()
		if err != nil {
			t.Fatal(err)
		}
		runs := state.(benchmarkState).Runs
		if len(runs) == 2 && runs[0].Status == "success" && runs[1].Status == "success" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("runs %+v", runs)
		}
	}
	select {
	case model := <-started:
		t.Fatalf("duplicate model %s", model)
	case <-time.After(200 * time.Millisecond):
	}
}
