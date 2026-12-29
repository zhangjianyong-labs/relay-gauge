package relaygauge

import (
	"net/http"

	"relaygauge/internal/responses"
)

type detectionRequestIDTransport struct {
	task           *runTask
	next           http.RoundTripper
	expectedHeader string
	groupKey       string
	id             string
}

func (t *detectionRequestIDTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if t.task != nil && t.task.owner != nil {
		if err := t.task.owner.recheckPelican(request.Context(), nil, *t.task); err != nil {
			if request.Body != nil {
				request.Body.Close()
			}
			return nil, err
		}
	}
	response, err := t.next.RoundTrip(request)
	if response != nil {
		t.id = responses.CaptureUpstreamRequest(response, t.expectedHeader, "", t.groupKey).ID
	}
	return response, err
}
