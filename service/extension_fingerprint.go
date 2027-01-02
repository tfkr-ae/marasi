package service

import (
	"context"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// verifiedExtensionDataFingerprinter is implemented by *db.Repository to
// verify a rig's live document bodies and attachment BLOBs directly against
// disk bytes at trust boundaries (project open and approval) without trusting
// cached body_sha256 / data_sha256 columns inside an untrusted project file.
type verifiedExtensionDataFingerprinter interface {
	VerifyExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (v2 string, v1 string, hashesStale bool, err error)
	SyncExtensionDataFingerprint(ctx context.Context, id uuid.UUID) (string, error)
}

func unwrapVerifiedExtensionDataFingerprinter(repo marasi.RepositoryProvider) (verifiedExtensionDataFingerprinter, bool) {
	if repo == nil {
		return nil, false
	}
	if wrapped, ok := repo.(*eventLogRepository); ok {
		repo = wrapped.RepositoryProvider
	}
	verifier, ok := repo.(verifiedExtensionDataFingerprinter)
	return verifier, ok
}

// verifyExtensionDataFingerprint computes a rig's data fingerprint directly
// from stored document bodies and attachment BLOBs. It returns both the v2
// fingerprint and legacy v1 fingerprint so pre-upgrade marasi.db trust records
// migrate seamlessly without false imported_data_changed.
func (lifecycle *ProjectLifecycle) verifyExtensionDataFingerprint(ctx context.Context, repo marasi.RepositoryProvider, installationID uuid.UUID) (v2 string, v1 string, hashesStale bool, err error) {
	if repo == nil {
		empty := domain.EmptyExtensionDataFingerprint()
		return empty, empty, false, nil
	}
	if verifier, ok := unwrapVerifiedExtensionDataFingerprinter(repo); ok {
		return verifier.VerifyExtensionDataFingerprint(ctx, installationID)
	}
	fp, err := repo.ComputeExtensionDataFingerprint(ctx, installationID)
	return fp, fp, false, err
}

// syncExtensionDataFingerprint verifies live document bodies and attachment
// BLOBs, repairs any stale or NULL cached SHA-256 columns in the project DB,
// and returns the canonical v2 data fingerprint.
func (lifecycle *ProjectLifecycle) syncExtensionDataFingerprint(ctx context.Context, repo marasi.RepositoryProvider, installationID uuid.UUID) (string, error) {
	if repo == nil {
		return domain.EmptyExtensionDataFingerprint(), nil
	}
	if verifier, ok := unwrapVerifiedExtensionDataFingerprinter(repo); ok {
		return verifier.SyncExtensionDataFingerprint(ctx, installationID)
	}
	return repo.ComputeExtensionDataFingerprint(ctx, installationID)
}
