package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
)

func TestWorkbenchTabsReconnectWithoutDatabaseReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Both pools start empty: even an unsuccessful SQL attempt needs a connection.
		connector := new(timeoutConnector)
		s := &store{ctx: t.Context(), db: sql.OpenDB(connector), rankingDB: sql.OpenDB(connector)}
		defer s.db.Close()
		defer s.rankingDB.Close()
		s.config.current.Store(&nodeConfig{})
		s.rates.observe(time.Now().Add(-45*time.Second), codexOverviewTokens(23))
		h := newHandler(nil, false)
		h.workspace = s
		session := &http.Cookie{Name: sessionCookie, Value: h.createSession()}

		open := func(ctx context.Context) *httptest.ResponseRecorder {
			r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/workbench/events", nil)
			r.AddCookie(session)
			w := httptest.NewRecorder()
			go h.ServeHTTP(w, r)
			return w
		}
		get := func(path string, out any) {
			t.Helper()
			w := callWeb(h, httptest.NewRequest(http.MethodGet, path, nil), session)
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), out) != nil {
				t.Fatalf("%s: HTTP %d or invalid JSON", path, w.Code)
			}
		}
		check := func(revision, requests uint64, rpm int64, tpm json.Number) {
			t.Helper()
			synctest.Wait()
			for range 2 { // Each tab reads the same node snapshot.
				var changes struct{ Revision, Requests uint64 }
				var rates codexRates
				get("/api/workbench/changes", &changes)
				get("/api/codex/overview/rates?scope=current", &rates)
				if changes.Revision != revision || changes.Requests != requests || rates.RPM != rpm || rates.TPM != tpm {
					t.Fatalf("revision=%d requests=%d RPM/TPM=%d/%s", changes.Revision, changes.Requests, rates.RPM, rates.TPM)
				}
			}
		}

		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		second, disconnect := context.WithCancel(ctx)
		defer disconnect()
		a, b := open(ctx), open(second)
		check(0, 0, 1, "23")
		time.Sleep(15 * time.Second)
		check(0, 0, 1, "23")

		disconnect()
		synctest.Wait()
		// One completion while the second tab is offline, then an unrelated update.
		s.rates.observe(time.Now(), codexOverviewTokens(5))
		s.workbench.advance(&s.workbench.requests)
		reconnected := open(ctx)
		check(1, 1, 2, "28")
		s.signalWorkbench()
		check(2, 1, 2, "28")
		time.Sleep(15 * time.Second)
		check(2, 1, 1, "5")

		stop()
		synctest.Wait()
		event := func(name string, revision int) string {
			return fmt.Sprintf("event: %s\ndata: %d\n\n", name, revision)
		}
		first := event("ready", 0) + event("heartbeat", 0)
		last := event("change", 2) + event("heartbeat", 2)
		if !a.Flushed || !b.Flushed || !reconnected.Flushed || b.Body.String() != first ||
			a.Body.String() != first+event("change", 1)+last || reconnected.Body.String() != event("ready", 1)+last {
			t.Fatal("missing or repeated workbench events across tab reconnect")
		}
		if calls := connector.calls.Load(); calls != 0 {
			t.Fatalf("workbench attempted %d database connections", calls)
		}
	})
}
