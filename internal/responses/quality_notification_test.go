package responses_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"relaygauge/internal/logging"
	"relaygauge/internal/responses"
)

func TestQualityNotificationFailurePhase(t *testing.T) {
	for _, tc := range []struct {
		name      string
		lookupErr error
		status    int
		phase     string
	}{
		{"fallback", nil, http.StatusOK, "notify_quality_fallback"},
		{"paused", responses.ErrQualityUnavailable, http.StatusServiceUnavailable, "notify_quality_paused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			t.Cleanup(func() { slog.SetDefault(previous) })
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))

			failure := errors.New("synthetic notification detail")
			proxy := responses.NewProxy(func(string) error { return nil }, func(_, _ string) (responses.Upstream, error) {
				upstream := responses.Upstream{NotificationErr: failure}
				if tc.lookupErr == nil {
					upstream.BaseURL = "https://fixture.example/v1"
					upstream.GroupID = 7
				}
				return upstream, tc.lookupErr
			}, roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"status":"completed"}`)),
				}, nil
			}))
			var requestID string
			proxy.SetRecorder(func(record responses.RequestRecord) error {
				requestID = record.ID
				return nil
			})
			w := httptest.NewRecorder()
			ctx := logging.WithRequestID(t.Context(), "http-fixture")
			proxy.ServeHTTP(w, responsesRequest(ctx, `{"model":"gpt-5"}`))
			if w.Code != tc.status {
				t.Fatalf("HTTP %d, want %d", w.Code, tc.status)
			}
			if strings.Contains(logs.String(), failure.Error()) || strings.Contains(w.Body.String(), failure.Error()) {
				t.Fatal("notification error detail leaked")
			}
			var fields map[string]any
			if err := json.Unmarshal(logs.Bytes(), &fields); err != nil {
				t.Fatalf("expected one warning: %v", err)
			}
			if fields["event"] != "codex.quality_notification_failed" || fields["level"] != "WARN" || fields["error_type"] == nil ||
				requestID == "" || fields["request_id"] != requestID || fields["http_request_id"] != "http-fixture" {
				t.Fatal("missing notification warning metadata or request correlation")
			}
			if fields["storage_phase"] != tc.phase {
				t.Errorf("storage_phase = %v, want %s", fields["storage_phase"], tc.phase)
			}
		})
	}
}
