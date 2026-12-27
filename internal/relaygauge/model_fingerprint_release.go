package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
)

// Membership survives restarts and lease loss. The existing active-node set
// also preserves required nodes during migration from a manually activated pack.
// A legacy readiness vote is never evidence for the bundled version.
func (s *store) registerFingerprintNode() error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		// Withdraw only this vote. The last consensus remains the evidence
		// boundary until another package is unanimously activated.
		if _, err := tx.ExecContext(ctx, `DELETE FROM model_fingerprint_builtin_ready WHERE node_id=?`, s.nodeID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `REPLACE INTO model_fingerprint_active_nodes(node_id,instance_id) VALUES (?,?)`, s.nodeID, s.instanceID)
		return err
	})
}

// Count only matching, live instances. An offline node stays in the denominator.
func (s *store) fingerprintReadiness(ctx context.Context, tx *sql.Tx, pkg fingerprintPackage, status *fingerprintPackageView) error {
	return tx.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(b.node_id)
 FROM model_fingerprint_active_nodes a LEFT JOIN model_fingerprint_builtin_ready b
 ON a.node_id=b.node_id AND a.instance_id=b.instance_id AND b.version=? AND b.digest=?
 AND (a.node_id<>? OR a.instance_id=?)
 AND IS_FREE_LOCK(CONCAT(CAST(? AS CHAR CHARACTER SET ascii),a.instance_id))=0`, pkg.Version, pkg.Digest, s.nodeID, s.instanceID, instanceLockPrefix).Scan(&status.Required, &status.Ready)
}

// A verified local catalog may still be ahead of the cluster. Pin the active
// binding through the caller's transaction before updating shared evidence.
// Live votes are a separate condition for admitting new work.
func fingerprintCatalogActive(ctx context.Context, tx *sql.Tx, pkg fingerprintPackage) (bool, error) {
	if len(pkg.Candidates) == 0 || !fingerprintVersion.MatchString(pkg.Version) {
		return false, nil
	}
	var active bool
	var err error
	if pkg.Digest == "" {
		// Synthetic runners have candidates but no installed package.
		err = tx.QueryRowContext(ctx, `SELECT enabled FROM model_fingerprint_control WHERE id=1 FOR SHARE`).Scan(&active)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT c.enabled AND EXISTS(SELECT 1 FROM model_fingerprint_releases r
 WHERE r.version=c.package_version COLLATE ascii_bin AND r.digest=c.package_digest AND r.activated AND NOT r.revoked AND r.version=? AND r.digest=?)
 FROM model_fingerprint_control c WHERE c.id=1 FOR SHARE`, pkg.Version, pkg.Digest).Scan(&active)
	}
	return active, err
}

func (s *store) readFingerprintRelease(ctx context.Context, tx *sql.Tx) (fingerprintPackageView, error) {
	pkg := s.fingerprintCatalog()
	active, err := fingerprintCatalogActive(ctx, tx, pkg)
	status := fingerprintPackageView{Enabled: active}
	if err != nil || pkg.Digest == "" {
		return status, err
	}
	status.Version, status.Digest = pkg.Version, pkg.Digest
	status.Models, status.Calibrated = pkg.Metadata, pkg.Calibrated
	err = s.fingerprintReadiness(ctx, tx, pkg, &status)
	status.Enabled = active && status.Required > 0 && status.Ready == status.Required
	return status, err
}

// Called with queueMu held, before opening an admission transaction. Keep the
// withdrawal separate so rejecting a submission cannot roll it back.
func (s *store) checkFingerprintCopy() bool {
	pkg := s.fingerprintPackage
	if pkg.Digest == "" || dubiaspackage.Verify(pkg.Directory, pkg.Digest, false) == nil {
		return true
	}
	s.withdrawFingerprintVote(pkg)
	return false
}

// Called with queueMu held. A frozen runner can outlive a replacement copy,
// including a freshly verified directory with the same version and digest.
func (s *store) withdrawFingerprintVote(pkg fingerprintPackage) {
	if s.fingerprintPackage.Directory != pkg.Directory {
		return
	}
	if err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM model_fingerprint_builtin_ready WHERE node_id=? AND instance_id=? AND version=? AND digest=?`, s.nodeID, s.instanceID, pkg.Version, pkg.Digest)
		return err
	}); err != nil {
		slog.Warn("fingerprint.readiness_withdrawal_failed", "event", "fingerprint.readiness_withdrawal_failed")
	}
}

func (s *store) localFingerprintRelease(active fingerprintPackageView) (fingerprintPackage, fingerprintRunner) {
	pkg := s.fingerprintPackage
	if !active.Enabled || len(pkg.Candidates) == 0 || !fingerprintVersion.MatchString(pkg.Version) {
		return fingerprintPackage{}, nil
	}
	if pkg.Digest == "" {
		return pkg, s.fingerprintRunner
	}
	if active.Version != pkg.Version || active.Digest != pkg.Digest {
		return fingerprintPackage{}, nil
	}
	return pkg, newFingerprintRunner(pkg.client(), s.validateFingerprintRelease, func() {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		s.withdrawFingerprintVote(pkg)
	})
}

func (s *store) fingerprintPackageStatus() fingerprintPackageView {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed {
		return fingerprintPackageView{}
	}
	validCopy := s.checkFingerprintCopy()
	var status fingerprintPackageView
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var err error
		status, err = s.readFingerprintRelease(ctx, tx)
		return err
	})
	if err != nil {
		return fingerprintPackageView{}
	}
	_, runner := s.localFingerprintRelease(status)
	status.Enabled = validCopy && runner != nil
	return status
}

func (pkg fingerprintPackage) client() fingerprint.Client {
	return fingerprint.Client{Executable: pkg.executable, PackageDir: pkg.Directory, PackageDigest: pkg.Digest}
}

func verifyFingerprintRelease(ctx context.Context, pkg fingerprintPackage) (fingerprintPackage, error) {
	invalid := validationError("模型指纹发布包未通过独立校验。")
	if pkg.client().Verify(ctx) != nil {
		return fingerprintPackage{}, invalid
	}
	data, err := os.ReadFile(filepath.Join(pkg.Directory, dubiaspackage.QuestionsName))
	var questions []fingerprintChallenge
	if err != nil || json.Unmarshal(data, &questions) != nil || !slices.Equal(questions, fingerprintChallenges) {
		return fingerprintPackage{}, invalid
	}
	candidates, calibrated, err := fingerprint.PackageCandidates(pkg.Directory)
	if err != nil {
		return fingerprintPackage{}, invalid
	}
	metadata, err := fingerprint.PackageCandidateMetadata(pkg.Directory)
	if err != nil || len(metadata) != len(candidates) {
		return fingerprintPackage{}, invalid
	}
	pkg.Metadata = make([]fingerprintCandidateMetadata, len(metadata))
	for index, candidate := range metadata {
		if candidate.ID != candidates[index] {
			return fingerprintPackage{}, invalid
		}
		pkg.Metadata[index] = fingerprintCandidateMetadata(candidate)
	}
	pkg.Candidates, pkg.Calibrated = candidates, calibrated
	return pkg, nil
}

// Verification runs outside the queue and database locks: an SDK self-test must
// never prevent cancellation, ordinary relay traffic or shutdown.
func (s *store) verifyFingerprintBuiltin(pkg fingerprintPackage) error {
	s.fingerprintVerifyMu.Lock()
	defer s.fingerprintVerifyMu.Unlock()
	if !fingerprintVersion.MatchString(pkg.Version) {
		return validationError("内置特征库版本无效。")
	}
	verified, err := verifyFingerprintRelease(s.ctx, pkg)
	if err != nil {
		return err
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	err = s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		var current bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_active_nodes WHERE node_id=? AND instance_id=?)`, s.nodeID, s.instanceID).Scan(&current); err != nil {
			return err
		}
		if !current {
			return validationError("节点实例已变化。")
		}
		if _, err := tx.ExecContext(ctx, `REPLACE INTO model_fingerprint_builtin_ready(node_id,instance_id,version,digest) VALUES (?,?,?,?)`, s.nodeID, s.instanceID, pkg.Version, pkg.Digest); err != nil {
			return err
		}
		var status fingerprintPackageView
		if err := s.fingerprintReadiness(ctx, tx, pkg, &status); err != nil {
			return err
		}
		if status.Ready != status.Required || status.Required == 0 {
			return nil
		}
		// Bind a version to its digest only after consensus. Never overwrite a
		// historical binding, resurrect a revoked digest, or undo an emergency stop.
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_releases(version,digest,nodes) VALUES (?,?,'')`, pkg.Version, pkg.Digest); err != nil {
			return err
		}
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM model_fingerprint_releases WHERE version=? AND digest=? AND NOT revoked AND NOT EXISTS(SELECT 1 FROM model_fingerprint_releases WHERE revoked AND digest=?))`, pkg.Version, pkg.Digest, pkg.Digest).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return validationError("内置特征库已撤销或版本绑定不一致。")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_releases SET activated=1,nodes='' WHERE version=?`, pkg.Version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_control SET package_version=?,package_digest=? WHERE id=1`, pkg.Version, pkg.Digest); err != nil {
			return err
		}
		return reconcileFingerprintPackage(ctx, tx, verified)
	})
	if err == nil {
		s.fingerprintCatalogMu.Lock()
		s.fingerprintPackage = verified
		s.fingerprintCatalogMu.Unlock()
		signalBackground(s.schedulerWake)
		signalBackground(s.feishuWake)
	}
	return err
}

func (s *store) resumeFingerprintPackage() error {
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_control SET enabled=1 WHERE id=1`)
		return err
	})
	if err == nil {
		signalBackground(s.schedulerWake)
	}
	return err
}

// Admission already froze the runner and package. Another node losing its
// vote must not interrupt sampling, but cancellation, stop and revocation do.
func frozenFingerprintAllowed(ctx context.Context, tx *sql.Tx, task fingerprintTask) (bool, error) {
	var valid bool
	err := tx.QueryRowContext(ctx, `SELECT c.enabled
 AND NOT EXISTS(SELECT 1 FROM model_fingerprint_cancel_requests WHERE run_id=?)
 AND (?='' OR EXISTS(SELECT 1 FROM model_fingerprint_releases r
 WHERE r.version=? AND r.digest=? AND r.activated AND NOT r.revoked))
 FROM model_fingerprint_control c WHERE c.id=1`, task.ID, task.Package.Digest, task.Package.Version, task.Package.Digest).Scan(&valid)
	return valid, err
}

func (s *store) validateFingerprintRelease(task fingerprintTask) error {
	if err := s.validateFingerprintTask(task); err != nil {
		return err
	}
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		valid, err := frozenFingerprintAllowed(ctx, tx, task)
		if err != nil {
			return err
		}
		if !valid {
			return validationError("模型指纹发布包已停用或撤销。")
		}
		return nil
	})
}

func (s *store) revokeFingerprintPackage(version string) error {
	if !fingerprintVersion.MatchString(version) {
		return validationError("发布包版本无效。")
	}
	return s.stopFingerprintRelease(version, "模型指纹发布包已撤销。")
}

func (s *store) disableFingerprintPackage() error {
	return s.stopFingerprintRelease("", "模型指纹旁证已紧急停用。")
}

func (s *store) stopFingerprintRelease(version, reason string) error {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed || s.ctx.Err() != nil {
		return errStoreUnavailable
	}
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockGenerationScheduler(ctx, tx); err != nil {
			return err
		}
		if version != "" {
			var digest string
			if err := tx.QueryRowContext(ctx, `SELECT digest FROM model_fingerprint_releases WHERE version=?`, version).Scan(&digest); err != nil {
				return validationError("发布包不存在。")
			}
			if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_releases SET revoked=1 WHERE digest=?`, digest); err != nil {
				return err
			}
		} else if _, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_control SET enabled=0,updated_at=CURRENT_TIMESTAMP(3) WHERE id=1`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM model_fingerprint_ready`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_stops(run_id,reason)
 SELECT id,? FROM model_fingerprint_runs WHERE status IN ('queued','running') AND (?='' OR package_version COLLATE ascii_bin IN (SELECT version FROM model_fingerprint_releases WHERE revoked)) AND NOT EXISTS(SELECT 1 FROM model_fingerprint_cancel_requests WHERE run_id=model_fingerprint_runs.id)`, reason, version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT IGNORE INTO model_fingerprint_cancel_requests(run_id) SELECT id FROM model_fingerprint_runs JOIN model_fingerprint_stops ON run_id=id WHERE status='running'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE model_fingerprint_runs JOIN model_fingerprint_stops ON run_id=id SET status='error',error=reason,finished_at=CURRENT_TIMESTAMP(3) WHERE status='queued'`)
		return err
	})
	if err == nil && version == "" {
		clear(s.fingerprintPending)
		for _, cancel := range s.fingerprintCancels {
			cancel()
		}
	}
	s.wakeScheduler()
	return err
}
