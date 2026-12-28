package relaygauge

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPelicanChangedCooldownAfterFailedFirstUseMySQL(t *testing.T) {
	first, peer, _ := testNodePair(t)
	start := time.Date(2030, 1, 2, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, peer)
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, stubPreview)
	})
	setCountThreshold(t, first, 2)
	reviewBusinessRequest(t, first, target, 400)
	work := waitPelicanWorks(t, peer, 1, "success")
	if err := peer.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	setPelicanTestClock(t, start.Add(5*time.Minute), first, peer)
	reviewBusinessRequest(t, peer, target, 200)
	autoSettingsAPI(t, first, `,"auto_pelican_cooldown_minutes":7`)
	setPelicanTestClock(t, start.Add(7*time.Minute), first, peer)
	reviewBusinessRequest(t, first, target, 400)
	waitPelicanWorks(t, peer, 1, "success")
	reviewBusinessRequest(t, peer, target, 200)
	if !slices.Equal(waitPelicanWorks(t, first, 2, "success").PelicanReasons, []string{"count"}) {
		t.Fatal("expected count trigger seven minutes after generation, not after saving settings")
	}
}

func TestPelicanMaximumSlowdownMySQL(t *testing.T) {
	first, peer, database := testNodePair(t)
	start := time.Date(2030, 1, 2, 8, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, peer)
	target := pelicanTestTarget(t, first, func(response http.ResponseWriter, request *http.Request) {
		writeGenerationStream(response, stubPreview)
	})
	for count := 1; count <= 6; count++ {
		if _, err := first.startDetectionRun(target); err != nil {
			t.Fatal(err)
		}
		work := waitPelicanWorks(t, peer, count, "success")
		if err := peer.saveDetectionJudgment(work.ID, "pass"); err != nil {
			t.Fatal(err)
		}
	}
	autoSettingsAPI(t, first, `,"auto_pelican_enabled":true,"auto_pelican_request_threshold":4294967295`)
	if _, err := database.Exec(`UPDATE pelican_progress SET request_count=17179869178
		WHERE station_id=? AND group_id=? AND model=?`, target.StationID, target.GroupID, target.Model); err != nil {
		t.Fatal(err)
	}
	setPelicanTestClock(t, start.Add(15*time.Minute), first, peer)
	reviewBusinessRequest(t, peer, target, 200)
	waitPelicanWorks(t, first, 6, "success")
	reviewBusinessRequest(t, first, target, 200)
	if !slices.Equal(waitPelicanWorks(t, peer, 7, "success").PelicanReasons, []string{"count"}) {
		t.Fatal("expected one count trigger at 17,179,869,180 requests")
	}
}

func TestPelicanMergedSubscriptionsMySQL(t *testing.T) {
	received := make(chan string, 4)
	mockRecoveryGeneration(t, func(response http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.String() == robotURL:
			received <- robotText(t, request, true)
			fmt.Fprint(response, `{"code":0}`)
		case request.URL.Host == "merged.fixture.example":
			writeGenerationStream(response, stubPreview)
		default:
			t.Error("unexpected outbound request")
		}
	})
	first, second, _ := testNodePair(t)
	target := recoveryRelay(t, first, "https://merged.fixture.example", "merged", qualityModel)
	setPelicanTestRoutes(t, first, target)
	setCountThreshold(t, first, 1)
	start := time.Date(2030, 1, 2, 9, 0, 0, 0, time.UTC)
	setPelicanTestClock(t, start, first, second)
	admin := robotAdmin(t, first)
	admin(robotPath, robotConfig, 200)
	for _, channel := range []string{"feishu", "browser"} {
		admin(subscriptionsPath, fmt.Sprintf(`{"channel":%q,"enabled":true,"events":["count"]}`, channel), 200)
	}
	if _, err := first.startDetectionRun(target); err != nil {
		t.Fatal(err)
	}
	work := waitPelicanWorks(t, second, 1, "success")
	if err := second.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	reminderUse(t, second, start.Add(time.Minute), target, "in-cooldown")
	due := start.Add(2 * time.Hour)
	setPelicanTestClock(t, due, first, second)
	if err := first.pelicanChannelSelected(target); err != nil {
		t.Fatal(err)
	}
	waitPelicanWorks(t, second, 2, "success")
	var cursor int64
	for _, round := range []int{1, 2} {
		page, err := second.desktopNotifications(cursor)
		if err != nil || len(page.Items) != 1 || page.Items[0].Event != "count" || page.Items[0].Round != round {
			t.Fatalf("missing count subscription round %d: %+v %v", round, page, err)
		}
		cursor = page.Cursor
		if text := nextRobotText(t, received); !strings.Contains(text, "触发原因：请求量达标") || !strings.HasSuffix(text, fmt.Sprintf("#notification=%d", cursor)) {
			t.Fatalf("robot did not match count round %d", round)
		}
		if round == 1 {
			reminderUse(t, second, due.Add(time.Minute), target, "after-merged")
			if err := first.processReviewReminders(due.Add(15 * time.Minute)); err != nil {
				t.Fatal(err)
			}
		}
	}
}
