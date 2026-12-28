package relaygauge

import (
	"testing"
	"time"
)

func TestFingerprintPolicyUsage(t *testing.T) {
	p := defaultFingerprintPolicy()
	if p.Enabled || p.AllClients || p.ValidityMinutes != 120 || p.CooldownMinutes != 15 || p.SuccessThreshold != 200 || p.validate() != nil {
		t.Fatal("automatic defaults changed")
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
	s.apply(p, now, 1, classify(.9, "other"))
	if s.Avoiding || s.Mismatches != 1 || s.NextMS != now+5*fpMinute {
		t.Fatal("premature restriction or review")
	}
	s.apply(p, now+1, 2, "uncertain")
	if s.Mismatches != 1 || s.SinceMS != now || s.NextMS != now+5*fpMinute {
		t.Fatal("inconclusive result changed valid evidence")
	}
	s.apply(p, now+2, 3, classify(.95, "another"))
	if !s.Avoiding || s.AffectingRunID != 3 || s.NextMS != 0 {
		t.Fatal("expected closure without automatic recovery")
	}
	s.apply(p, now+3, 4, "match")
	s.apply(p, now+4, 5, "match")
	if !s.Avoiding || s.NextMS != 0 {
		t.Fatal("match reopened or scheduled closed channel")
	}
}
