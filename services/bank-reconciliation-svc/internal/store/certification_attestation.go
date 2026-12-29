package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// writeCertificationAttestation records, in the certification transaction, the basis a certifier certified on (CTO directive
// D1.6): FINGERPRINT_VERIFIED when they sent the fingerprint of the preview they reviewed and the locked recomputation matched
// (a mismatch never reaches here), NO_FINGERPRINT otherwise. The database re-checks that it names the certificate's own certifier,
// manifest and fingerprint.
func writeCertificationAttestation(ctx context.Context, tx pgx.Tx, tenantID string, cert *domain.ReconciliationCertificate,
	fingerprintSupplied bool, fp string, runVersion int64, manifestSHA256 string) error {
	basis := domain.AttestationNoFingerprint
	if fingerprintSupplied {
		basis = domain.AttestationFingerprintVerified
	}
	_, err := tx.Exec(ctx, `INSERT INTO reconciliation_certification_attestations
		(certificate_id, tenant_id, run_id, attested_by, review_basis, fingerprint_version, fingerprint, run_version, manifest_sha256)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6, $7, $8, $9)`,
		cert.CertificateID, tenantID, *cert.RunID, cert.CertifiedByPrincipalID, string(basis), fingerprintVersion, fp, runVersion, manifestSHA256)
	return err
}

// GetCertificationAttestation returns the attestation of a run's certificate. A certificate issued before D1.6 has none.
func (s *PgStore) GetCertificationAttestation(ctx context.Context, tenantID, runID string) (*domain.CertificationAttestation, error) {
	var a domain.CertificationAttestation
	var at time.Time
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT certificate_id::text, run_id::text, attested_by, attested_at, review_basis, fingerprint_version,
				fingerprint, run_version, manifest_sha256
			FROM reconciliation_certification_attestations WHERE run_id = $1 AND tenant_id = $2::uuid`, runID, tenantID).
			Scan(&a.CertificateID, &a.RunID, &a.AttestedBy, &at, &a.ReviewBasis, &a.FingerprintVersion, &a.Fingerprint, &a.RunVersion, &a.ManifestSHA256)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrCertificationAttestationNotFound
		}
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	a.AttestedAt = at.UTC()
	return &a, nil
}
