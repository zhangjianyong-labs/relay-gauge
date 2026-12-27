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
	if !s.Avoiding || s.AffectingRunID != 3 || s.PlanLimit != 4 || s.NextMS != now+2+30*fpMinute {
		t.Fatal("missing avoidance")
	}
	s.PlanUsed = 1
	s.apply(p, now+3, 4, fpRecovery, "mismatch")
	if s.NextMS != now+3+60*fpMinute {
		t.Fatal("first recovery backoff")
	}
	s.PlanUsed++
	s.apply(p, now+4, 5, fpRecovery, "match")
	if !s.Avoiding || s.Matches != 1 || s.NextMS != now+4+5*fpMinute {
		t.Fatal("missing quick confirmation")
	}
	s.PlanUsed++
	s.apply(p, now+5, 6, fpRecovery, "mismatch")
	if s.Matches != 0 || s.NextMS != now+5+120*fpMinute {
		t.Fatal("lost backoff staircase")
	}
	s.apply(p, now+6, 7, "manual", "match")
	s.PlanUsed++
	if s.apply(p, now+7, 8, fpRecovery, "match") != "recovered" || s.Avoiding || s.NextMS != 0 {
		t.Fatal("exhausted before assessing last result")
	}
	s.apply(p, now+8, 9, "batch", "mismatch")
	s.apply(p, now+8+24*60*fpMinute, 10, "manual", "mismatch")
	if s.Mismatches != 1 || s.Avoiding {
		t.Fatal("expired evidence contributed")
	}
	s.reconcileVersion("replacement")
	if s.Mismatches != 0 || s.NextMS != 0 {
		t.Fatal("old version evidence persisted")
	}
}
func TestFingerprintRecoveryBoundaries(t *testing.T) {
	p := defaultFingerprintPolicy()
	p.Enabled = true
	var s fingerprintProgress
	s.apply(p, 1, 1, fpFirst, "mismatch")
	s.NextMS = 0
	s.apply(p, 2, 2, fpReview, "error")
	if s.Mismatches != 1 || s.due() != 0 {
		t.Fatal("review failure retried")
	}
	s.scored(3, 0)
	s.apply(p, 3, 3, "manual", "mismatch")
	s.apply(p, 4, 4, "manual", "match")
	s.reconcileVersion("new")
	if !s.Avoiding || s.Matches != 0 || s.NextMS != 4+30*fpMinute {
		t.Fatal("version reset released avoidance or kept fast confirmation")
	}
	s.PlanUsed++
	s.apply(p, 5, 5, fpRecovery, "error")
	if !s.Avoiding || s.NextMS != 5+5*fpMinute {
		t.Fatal("technical recovery delay")
	}
	s.apply(p, 6, 6, "manual", "uncertain")
	s.apply(p, 7, 7, "batch", "error")
	if s.NextMS != 5+5*fpMinute {
		t.Fatal("manual inconclusive result changed recovery plan")
	}
	s.PlanUsed = s.PlanLimit
	if s.apply(p, 8, 8, fpRecovery, "match") != "exhausted" || !s.Avoiding || s.due() != 0 {
		t.Fatal("exhausted plan rearmed")
	}
	if s.apply(p, 9, 9, "batch", "match") != "recovered" {
		t.Fatal("manual match did not release exhausted plan")
	}
}
