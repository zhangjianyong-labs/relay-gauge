package relaygauge

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func recoveryRelay(t *testing.T, entry *store, baseURL, name string, models ...string) detectionTarget {
	t.Helper()
	connection, err := entry.saveRelayConnection(relayConnection{Provider: "newapi", PanelURL: baseURL,
		BaseURL: baseURL, Name: name, AccountID: name, Session: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	group, err := entry.saveRelayGroup(t.Context(), relayGroupInput{ConnectionID: connection.ID, Revision: connection.Revision,
		RemoteID: name, RemoteKeyID: name, Name: name, Model: models[0], Models: models, APIKey: "fixture", Multiplier: 1, StableID: true})
	if err != nil {
		t.Fatal(err)
	}
	connection, err = entry.loadRelayConnection(connection.ID)
	if err != nil {
		t.Fatal(err)
	}
	return detectionTarget{connection.StationID, group.ID, models[0]}
}

func mockRecoveryGeneration(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	previous := safeRelayTransport
	safeRelayTransport = relayTestTransport(func(request *http.Request) (*http.Response, error) {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response.Result(), nil
	})
	t.Cleanup(func() { safeRelayTransport = previous })
}
