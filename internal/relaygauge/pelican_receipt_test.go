package relaygauge

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"relaygauge/internal/openai"
)

func TestPelicanLostTerminalMySQL(t *testing.T) {
	for _, scenario := range []string{"committed", "read failure", "rolled back"} {
		t.Run(scenario, func(t *testing.T) {
			checkPelicanReceipt(t, scenario)
		})
	}
}

func checkPelicanReceipt(t *testing.T, scenario string) {
	received := make(chan string, 8)
	mockRobot(t, func(w http.ResponseWriter, req *http.Request) {
		received <- robotText(t, req, true)
		io.WriteString(w, `{"code":0}`)
	})
	owner, fault, db := reminderFaultStore(t)
	peer := secondRelayTestStore(t, db)
	start := time.Now().UTC().Truncate(time.Second)
	setPelicanTestClock(t, start, owner)
	setReminderClock(t, owner, start)
	admin := robotAdmin(t, owner)
	admin(robotPath, robotConfig, 200)
	admin(subscriptionsPath, robotSubscription, 200)
	setCountThreshold(t, owner, 3)
	started, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	var calls atomic.Int32
	target := pelicanTestTarget(t, owner, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		writeGenerationStream(w, stubPreview)
	})
	// One success already covered, another while the first generation runs.
	owner.observeCodexSuccess(countBusinessRecord("covered", target))
	reviewBusinessRequest(t, owner, target, 400)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("missing first generation")
	}
	reviewBusinessRequest(t, owner, target, 200)
	wantWrites := int32(1)
	if scenario == "rolled back" {
		fault.rollback.Store(true)
		wantWrites++
	}
	// Lose the terminal COMMIT response on the owner, not the peer.
	fault.writes.Store(0)
	fault.reads.Store(0)
	fault.failRead.Store(scenario == "read failure")
	resume()
	work := waitPelicanWorks(t, peer, 1, "success")
	deadline := time.Now().Add(5 * time.Second)
	if scenario == "read failure" {
		// Let the first receipt check fail before reloading shared history.
		// A later confirmation must not increment this unread count again.
		for fault.failRead.Load() {
			if time.Now().After(deadline) {
				t.Fatal("missing receipt check")
			}
			time.Sleep(time.Millisecond)
		}
		if bell, err := owner.notificationSummary(); err != nil || bell.Unread != 1 {
			t.Fatalf("explicit refresh: unread=%d, err=%v", bell.Unread, err)
		}
	}
	for len(owner.localDetections()["runs"].([]runView)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("terminal did not release the local slot")
		}
		time.Sleep(time.Millisecond)
	}
	waitPelicanWorks(t, owner, 1, "success")

	// A repeated callback or another instance seeing the same success is
	// not a new commit. Neither may advance the shared or local revision.
	duplicate := runTask{id: work.ID, stationID: target.StationID, groupID: target.GroupID, model: target.Model, covered: 1}
	for _, entry := range []*store{owner, peer} {
		if err := entry.writeTaskRun(duplicate, "success", stubPreview, nil, openai.Metrics{}); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := owner.workChanges()
	if err != nil {
		t.Fatal(err)
	}
	state := changes.(map[string]any)
	bell := state["notifications"].(notificationSummary)
	if state["works"] != uint64(2) || bell.Unread != 1 || bell.Latest == 0 {
		t.Errorf("admission + terminal: works=%v, unread=%d, latest=%d", state["works"], bell.Unread, bell.Latest)
	}
	var versions int
	if err := db.QueryRow("SELECT works FROM workbench_versions WHERE id=1").Scan(&versions); err != nil {
		t.Fatal(err)
	}
	if fault.reads.Load() == 0 || fault.failRead.Load() {
		t.Error("lost commit was not checked")
	}
	if versions != 2 || calls.Load() != 1 || fault.writes.Load() != wantWrites {
		t.Errorf("works version=%d, generations=%d, notification writes=%d", versions, calls.Load(), fault.writes.Load())
	}

	reminderUse(t, owner, start.Add(time.Minute), target, "after")
	for range 2 {
		if err := owner.processReviewReminders(start.Add(15 * time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	items := reminderFeed(t, peer, 0)
	if len(items) != 2 || calls.Load() != 1 || fault.writes.Load() != wantWrites+1 {
		t.Fatalf("want only two rounds for the original work: notices=%d, generations=%d, writes=%d", len(items), calls.Load(), fault.writes.Load())
	}
	for i, item := range items {
		if item.Run.ID != work.ID || item.Event != "first" || item.Round != i+1 || !strings.HasSuffix(nextRobotText(t, received), item.Link) {
			t.Fatalf("missing or duplicate delivery for round %d", i+1)
		}
	}
	setPelicanTestClock(t, start.Add(15*time.Minute), owner)
	setCountThreshold(t, owner, 2)
	reviewBusinessRequest(t, owner, target, 400)
	waitPelicanWorks(t, owner, 1, "success") // The latest work is still pending review.
	setCountThreshold(t, owner, 3)
	if err := owner.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	// Exactly two successes remain. No immediate count trigger, then one
	// more success must trigger the next generation, not another first use.
	reviewBusinessRequest(t, owner, target, 400)
	waitPelicanWorks(t, owner, 1, "success")
	reviewBusinessRequest(t, owner, target, 200)
	next := waitPelicanWorks(t, peer, 2, "success")
	if !slices.Equal(next.PelicanReasons, []string{"count"}) || calls.Load() != 2 {
		t.Fatalf("next reasons=%v, generations=%d", next.PelicanReasons, calls.Load())
	}
	// Delivery is serial: a duplicate second round cannot precede the next work.
	items = reminderFeed(t, peer, items[1].ID)
	if len(items) != 1 || items[0].Run.ID != next.ID || !strings.HasSuffix(nextRobotText(t, received), items[0].Link) {
		t.Fatal("expected the new work immediately after the two original rounds")
	}
}
