package relaygauge

import (
	"net/http"
	"slices"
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
	if err := first.saveDetectionJudgment(work.ID, "pass"); err != nil {
		t.Fatal(err)
	}
	setPelicanTestClock(t, start.Add(5*time.Minute), first, peer)
	reviewBusinessRequest(t, first, target, 200)
	autoSettingsAPI(t, first, `,"auto_pelican_cooldown_minutes":7`)
	setPelicanTestClock(t, start.Add(7*time.Minute), first, peer)
	reviewBusinessRequest(t, first, target, 400)
	waitPelicanWorks(t, peer, 1, "success")
	reviewBusinessRequest(t, first, target, 200)
	if !slices.Equal(waitPelicanWorks(t, first, 2, "success").PelicanReasons, []string{"count"}) {
		t.Fatal("expected count trigger seven minutes after generation, not after saving settings")
	}
}
