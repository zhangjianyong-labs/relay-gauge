package relaygauge

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"relaygauge/internal/dubiaspackage"
	"relaygauge/internal/fingerprint"
)

type fingerprintReleaseControl struct {
	enabled bool
	revoked map[string]bool
}

func (c *fingerprintReleaseControl) load(ctx context.Context, tx *sql.Tx) error {
	if err := tx.QueryRowContext(ctx, "SELECT enabled FROM model_fingerprint_control WHERE id=1").Scan(&c.enabled); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT DISTINCT digest FROM model_fingerprint_releases WHERE revoked")
	if err != nil {
		return err
	}
	defer rows.Close()
	c.revoked = make(map[string]bool)
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			return err
		}
		c.revoked[digest] = true
	}
	return rows.Err()
}

func (s *store) readFingerprintRelease(_ context.Context, _ *sql.Tx) (fingerprintPackageView, error) {
	pkg := s.fingerprintCatalog()
	active, err := s.fingerprintCatalogActive(pkg)
	return fingerprintPackageView{Enabled: active, Version: pkg.Version, Digest: pkg.Digest, Models: pkg.Metadata, Calibrated: pkg.Calibrated}, err
}

func (s *store) fingerprintCatalogActive(pkg fingerprintPackage) (bool, error) {
	config, err := s.currentConfig()
	if err != nil {
		return false, err
	}
	return config.release.check(pkg) == nil, nil
}

// Called under queueMu. A damaged copy stays unavailable until verified again.
func (s *store) checkFingerprintCopy() bool {
	pkg := s.fingerprintPackage
	if pkg.Digest == "" || dubiaspackage.Verify(pkg.Directory, pkg.Digest, false) == nil {
		return true
	}
	s.invalidateFingerprintCopy(pkg)
	return false
}

func (s *store) invalidateFingerprintCopy(pkg fingerprintPackage) {
	// Frozen tasks can outlive a replacement copy of the same version.
	s.fingerprintCatalogMu.Lock()
	if s.fingerprintPackage.Directory == pkg.Directory {
		s.fingerprintPackage = fingerprintPackage{}
	}
	s.fingerprintCatalogMu.Unlock()
	for _, task := range s.fingerprintPending {
		if task.Package.Directory == pkg.Directory {
			s.stopFingerprintLocked(task, "模型指纹发布包复核失败。")
		}
	}
}

func (s *store) localFingerprintRelease(active fingerprintPackageView) (fingerprintPackage, fingerprintRunner) {
	pkg := s.fingerprintPackage
	if !active.Enabled || active.Version != pkg.Version || active.Digest != pkg.Digest {
		return fingerprintPackage{}, nil
	}
	if pkg.Digest == "" {
		return pkg, s.fingerprintRunner
	}
	return pkg, newFingerprintRunner(pkg.client(), s.validateFingerprintRelease, func() {
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		s.invalidateFingerprintCopy(pkg)
	})
}

func (s *store) fingerprintPackageStatus() fingerprintPackageView {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	if s.closed {
		return fingerprintPackageView{}
	}
	validCopy := s.checkFingerprintCopy()
	status, err := s.readFingerprintRelease(s.ctx, nil)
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

func lockFingerprintControl(ctx context.Context, tx *sql.Tx) (bool, error) {
	var enabled bool
	err := tx.QueryRowContext(ctx, "SELECT enabled FROM model_fingerprint_control WHERE id=1 FOR UPDATE").Scan(&enabled)
	return enabled, err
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
		// Serialize the immutable version binding with digest-wide revocations.
		// Do not publish a global active version or touch other nodes' evidence.
		if _, err := lockFingerprintControl(ctx, tx); err != nil {
			return err
		}
		var binding sql.NullString
		var revoked bool
		if err := tx.QueryRowContext(ctx, `SELECT
 (SELECT digest FROM model_fingerprint_releases WHERE version=?),
 EXISTS(SELECT 1 FROM model_fingerprint_releases WHERE revoked AND digest=?)`, pkg.Version, pkg.Digest).Scan(&binding, &revoked); err != nil {
			return err
		}
		if revoked || binding.Valid && binding.String != pkg.Digest {
			return validationError("内置特征库已撤销或版本绑定不一致。")
		}
		if binding.Valid {
			return nil
		}
		_, err := tx.ExecContext(ctx, "INSERT INTO model_fingerprint_releases(version,digest,nodes,activated) VALUES (?,?,'',1)", pkg.Version, pkg.Digest)
		return err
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

func (s *store) validateFingerprintRelease(task fingerprintTask) error {
	config, err := s.currentConfig()
	if err != nil {
		return err
	}
	if err := config.release.check(task.Package); err != nil {
		return err
	}
	return s.validateFingerprintTask(task)
}

func (c fingerprintReleaseControl) check(pkg fingerprintPackage) error {
	if c.revoked[pkg.Digest] {
		return validationError("模型指纹发布包已撤销。")
	}
	if !c.enabled {
		return validationError("模型指纹旁证已紧急停用。")
	}
	if len(pkg.Candidates) == 0 || !fingerprintVersion.MatchString(pkg.Version) {
		return errFingerprintDisabled
	}
	return nil
}

func (s *store) revokeFingerprintPackage(version string) error {
	if !fingerprintVersion.MatchString(version) {
		return validationError("发布包版本无效。")
	}
	return s.changeFingerprintRelease(version, false)
}

func (s *store) disableFingerprintPackage() error {
	return s.changeFingerprintRelease("", false)
}

func (s *store) resumeFingerprintPackage() error {
	return s.changeFingerprintRelease("", true)
}

// A named revocation affects only its digest; an emergency stop affects all
// versions. Publish only the requested change, never another node's settings.
func (s *store) changeFingerprintRelease(version string, enable bool) error {
	err := s.commitConfig(s.ctx, func(ctx context.Context, tx *sql.Tx, next *nodeConfig) error {
		enabled, err := lockFingerprintControl(ctx, tx)
		if err != nil {
			return err
		}
		if version == "" {
			if enabled != next.release.enabled && enabled != enable {
				return errConfigConflict
			}
			if enabled != enable {
				if _, err := tx.ExecContext(ctx, "UPDATE model_fingerprint_control SET enabled=? WHERE id=1", enable); err != nil {
					return err
				}
			}
			next.release.enabled = enable
			return nil
		}
		var digest string
		err = tx.QueryRowContext(ctx, "SELECT digest FROM model_fingerprint_releases WHERE version=?", version).Scan(&digest)
		if errors.Is(err, sql.ErrNoRows) {
			return validationError("发布包不存在。")
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE model_fingerprint_releases SET revoked=1 WHERE digest=? AND NOT revoked", digest); err != nil {
			return err
		}
		next.release.revoked = maps.Clone(next.release.revoked)
		next.release.revoked[digest] = true
		return nil
	})
	if err == nil {
		s.wakeScheduler()
	}
	return err
}
