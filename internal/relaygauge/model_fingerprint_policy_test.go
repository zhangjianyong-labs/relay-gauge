package relaygauge

import (
	"slices"
	"testing"
	"time"
)

func TestFingerprintPolicyUsage(t *testing.T) {
	p := defaultFingerprintPolicy()
	var s fingerprintProgress
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	m := time.Minute.Milliseconds()
	s.observe(p, now, true)
	if p.Enabled || p.AllClients || p.validate() != nil || s != (fingerprintProgress{}) {
		t.Fatal("automatic checks must be opt-in")
	}
	p.Enabled = true
	if len(s.pending(p, now)) != 0 {
		t.Fatal("enabling scanned history")
	}
	s.observe(p, now, false)
	if !slices.Equal(s.pending(p, now), []string{fpFirst}) {
		t.Fatal("first selection")
	}
	s.scored(now, 0)
	for range 200 {
		s.observe(p, now, true)
	}
	if len(s.pending(p, now+15*m)) != 0 {
		t.Fatal("cooldown expiry created idle work")
	}
	s.observe(p, now+15*m, false)
	if !slices.Equal(s.pending(p, now+15*m), []string{fpCount}) {
		t.Fatal("did not retain count during cooldown")
	}
	if len(s.pending(p, now+46*m)) != 0 || s.Successes != 200 {
		t.Fatal("idle removal changed progress")
	}
	s.observe(p, now+120*m, false)
	if !slices.Equal(s.pending(p, now+120*m), []string{fpExpired, fpCount}) {
		t.Fatal("missing merged triggers")
	}
	s.observe(p, now+120*m, true)
	s.scored(now+120*m, 200)
	if s.Successes != 1 || s.WaitingMS != 0 {
		t.Fatal("lost concurrent increment")
	}
	now += 121 * m
	for _, delay := range []int64{5, 15, 30, 60, 60} {
		s.failed(now)
		if s.BackoffMS != now+delay*m || s.Successes != 1 || s.LastValidMS == 0 {
			t.Fatal("wrong technical backoff")
		}
		now = s.BackoffMS
		s.observe(p, now-1, false)
		if len(s.pending(p, now)) != 0 {
			t.Fatal("backoff must wait for another request")
		}
	}
	s.scored(now, 1)
	if s.Failures != 0 || s.BackoffMS != 0 {
		t.Fatal("successful check did not clear backoff")
	}
}

func TestFingerprintPolicyQuota(t *testing.T) {
	p := defaultFingerprintPolicy()
	q := fingerprintQuota{Used: 24, Ordinary: 24}
	if p.allowance(q, fpFirst) != "reserved" || p.allowance(q, fpReview) != "" || p.allowance(q, fpRecovery) != "" {
		t.Fatal("reserved capacity unavailable")
	}
	q.Target = 12
	if p.allowance(q, fpRecovery) != "target_limit" {
		t.Fatal("per-target limit ignored")
	}
	q.Used = 30
	if p.allowance(q, fpReview) != "daily_limit" {
		t.Fatal("global limit ignored")
	}
	boundary := time.Date(2026, 1, 1, 16, 0, 0, 0, time.UTC).UnixMilli()
	if fingerprintDay(boundary) != fingerprintDay(boundary-1)+1 || fingerprintDay(boundary) != fingerprintDay(boundary+8*time.Hour.Milliseconds()) {
		t.Fatal("wrong business day")
	}
}

func TestFingerprintContinuousEvidence(t *testing.T) {
	p := defaultFingerprintPolicy()
	p.Enabled = true
	now := int64(100000000)
	var s fingerprintProgress
	classify := func(probability float64, top string) string {
		var d fingerprintDecision
		d.classify(p, "gpt-5", fingerprintResult{Calibration: "calibrated", RequestedMatch: "exact", Questions: make([]fingerprintQuestion, 3), Ranking: []fingerprintCandidate{{ID: top, Probability: &probability}}})
		return d.Verdict
	}
	if classify(0.89999999999, "gpt-5") != "uncertain" || classify(0.89999999999, "other") != "uncertain" || classify(0.9, "gpt-5") != "match" {
		t.Fatal("rounded comparison")
	}
	s.apply(p, now, 1, "manual", classify(.9, "other"))
	if s.Avoiding || s.Mismatches != 1 || s.NextMS != now+5*fpMinute || len(s.reasons(p, now+4*fpMinute)) != 0 {
		t.Fatal("premature restriction or review")
	}
	s.apply(p, now+1, 2, "manual", "uncertain")
	if s.Mismatches != 1 || s.SinceMS != now || s.NextMS != now+5*fpMinute {
		t.Fatal("inconclusive result changed valid evidence")
	}
	s.apply(p, now+2, 3, "batch", classify(.95, "another"))
	if !s.Avoiding || s.AffectingRunID != 3 || s.NextMS != 0 {
		t.Fatal("expected closure without automatic recovery")
	}
	s.apply(p, now+3, 4, "manual", "match")
	s.apply(p, now+4, 5, "manual", "match")
	if !s.Avoiding || s.due() != 0 {
		t.Fatal("match reopened or scheduled closed channel")
	}
}
