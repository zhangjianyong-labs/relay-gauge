package relaygauge

import (
	"context"
	"testing"
)

// Switch only the synthetic scorer's version. Restarting or using a peer
// would also discard the streak, even if version isolation were broken.
func TestQualityReleaseStreakMySQL(t *testing.T) {
	node, _, db, target := fingerprintAutoFixture(t, func(context.Context, fingerprintTask) (fingerprintResult, error) {
		return syntheticFingerprint(false), nil
	})
	fpToggle(t, node, true)
	sample := fingerprintManualSampler(t, node, node, db, target)
	first := sample(1, 1)
	if first.Avoiding || first.Mismatches != 1 {
		t.Fatal("missing first suspicion")
	}
	node.queueMu.Lock()
	node.fingerprintCatalogMu.Lock()
	node.fingerprintPackage.Version = "replacement"
	node.fingerprintCatalogMu.Unlock()
	node.queueMu.Unlock()
	if row := fpOverview(t, node).Targets[0]; row.Mismatches != 0 || row.NextMS != 0 {
		t.Fatal("old streak or review survived release change")
	}
	second := sample(2, 1)
	if second.Avoiding || second.Mismatches != 1 {
		t.Fatal("different releases counted as consecutive mismatches on one node")
	}
	third := sample(3, 1)
	if !third.Avoiding || third.AffectingRunID == 0 || third.AffectingRunID != third.LastRunID {
		t.Fatal("same-release mismatches did not close the channel")
	}
	history, err := node.fingerprintHistory(fingerprintHistoryQuery{GroupID: target.GroupID, Model: target.Model})
	if err != nil || len(history.Runs) != 3 {
		t.Fatalf("expected three rounds: %v", err)
	}
	for i, version := range []string{"replacement", "replacement", "synthetic"} {
		if history.Runs[i].PackageVersion != version {
			t.Fatalf("wrong scoring release for round %d", 3-i)
		}
	}
}
