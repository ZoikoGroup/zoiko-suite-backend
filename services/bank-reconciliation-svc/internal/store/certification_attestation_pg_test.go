//go:build integration

package store_test

// D1.6: the append-only record of who certified, when, on what basis, and the manifest it matched.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

func TestAttestation_VerifiedFingerprintIsRecordedWithTheManifestItMatched(t *testing.T) {
	sc := fpScenario(t)
	p := preview(t, sc)
	v := runVersion(t, sc.tenantID, sc.run.RunID)
	_, _, err := testStore.CertifyRun(domain.WithProtectedFingerprint(sc.ctx, p.ProtectedFingerprint), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)

	a, err := testStore.GetCertificationAttestation(sc.ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, "FINGERPRINT_VERIFIED", a.ReviewBasis)
	require.Equal(t, "certifier-1", a.AttestedBy)
	require.Equal(t, p.ProtectedFingerprint, a.Fingerprint)
	require.Equal(t, 1, a.FingerprintVersion)
	require.Equal(t, v, a.RunVersion, "the run version the certifier saw")
	require.False(t, a.AttestedAt.IsZero())
	m, err := testStore.GetCertificateManifest(sc.ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, m.ManifestSHA256, a.ManifestSHA256)
	require.Equal(t, m.CertificateID, a.CertificateID)
}

func TestAttestation_ACertificationWithoutAFingerprintSaysSo(t *testing.T) {
	sc := fpScenario(t)
	require.NoError(t, sc.certify())
	a, err := testStore.GetCertificationAttestation(sc.ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, "NO_FINGERPRINT", a.ReviewBasis, "recorded as certified without being bound to a reviewed snapshot")
	require.Regexp(t, hex64, a.Fingerprint, "the service's own recomputation is still stored")
}

func TestAttestation_RefusedCertificationLeavesNoAttestationAndUncertifiedRunHasNone(t *testing.T) {
	sc := fpScenario(t)
	_, err := testStore.GetCertificationAttestation(sc.ctx, sc.tenantID, sc.run.RunID)
	require.ErrorIs(t, err, domain.ErrCertificationAttestationNotFound)
	_, _, err = testStore.CertifyRun(domain.WithProtectedFingerprint(sc.ctx, "deadbeef"), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrFingerprintMismatch)
	var n int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM reconciliation_certification_attestations WHERE run_id = $1`, sc.run.RunID).Scan(&n))
	require.Zero(t, n)
}

func TestAttestation_IsAppendOnlyAndTenantScoped(t *testing.T) {
	sc := fpScenario(t)
	require.NoError(t, sc.certify())
	ctx := context.Background()
	_, err := testPool.Exec(ctx, `UPDATE reconciliation_certification_attestations SET attested_by = 'someone-else' WHERE run_id = $1`, sc.run.RunID)
	require.ErrorContains(t, err, "append-only")
	_, err = testPool.Exec(ctx, `DELETE FROM reconciliation_certification_attestations WHERE run_id = $1`, sc.run.RunID)
	require.ErrorContains(t, err, "append-only")

	other := fpScenario(t)
	_, err = testStore.GetCertificationAttestation(other.ctx, other.tenantID, sc.run.RunID)
	require.ErrorIs(t, err, domain.ErrCertificationAttestationNotFound, "another tenant cannot read it")
}

// The database refuses an attestation that is not the certificate's own: a different attestor, a different manifest digest or
// fingerprint, or one written without the account locks.
func TestAttestation_DatabaseRefusesAForgedOrUnlockedRow(t *testing.T) {
	sc := fpScenario(t)
	require.NoError(t, sc.certify())
	var cert, manifest, fp string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT certificate_id::text, manifest_sha256, protected_fingerprint FROM reconciliation_certificate_manifests WHERE run_id = $1`,
		sc.run.RunID).Scan(&cert, &manifest, &fp))
	ins := func(attestor, mf, f string) error {
		tx, err := testPool.Begin(context.Background())
		require.NoError(t, err)
		defer tx.Rollback(context.Background()) //nolint:errcheck
		_, err = tx.Exec(context.Background(), `INSERT INTO reconciliation_certification_attestations (certificate_id, tenant_id, run_id, attested_by, review_basis, fingerprint_version, fingerprint, run_version, manifest_sha256)
			SELECT $1::uuid, tenant_id, run_id, $2, 'NO_FINGERPRINT', 1, $4, 1, $3 FROM reconciliation_certificates WHERE certificate_id = $1::uuid`, cert, attestor, mf, f)
		return err
	}
	require.ErrorContains(t, ins("certifier-1", manifest, fp), "exclusive account", "a correct row without the locks is refused")
	require.ErrorContains(t, ins("somebody-else", manifest, fp), "certifier")
	require.ErrorContains(t, ins("certifier-1", "0000000000000000000000000000000000000000000000000000000000000000", fp), "manifest")
}
