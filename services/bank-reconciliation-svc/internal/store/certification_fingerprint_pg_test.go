//go:build integration

package store_test

// BR-13, CTO directive D1: the protected-field fingerprint. The preview, the check inside certify under the locks,
// the stored value, and the refusals, against the real store.

import (
	"context"
	"regexp"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

func fpScenario(t *testing.T) *scenario {
	sc := newScenario(t, 5, "1", "100000")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	return sc
}

func preview(t *testing.T, sc *scenario) *domain.CertificationPreview {
	t.Helper()
	p, err := testStore.PreviewCertification(sc.ctx, sc.tenantID, sc.run.RunID, "certifier-1")
	require.NoError(t, err)
	return p
}

func TestFingerprint_PreviewIsStableAndWritesNothing(t *testing.T) {
	sc := fpScenario(t)
	v := runVersion(t, sc.tenantID, sc.run.RunID)

	a, b := preview(t, sc), preview(t, sc)
	require.True(t, a.Eligible, "blockers: %v", a.Blockers)
	require.Regexp(t, hex64, a.ProtectedFingerprint)
	require.Equal(t, a.ProtectedFingerprint, b.ProtectedFingerprint, "same evidence, same digest")
	require.Equal(t, v, a.RunVersion, "the ETag the preview returns is the run's version")
	require.Equal(t, v, runVersion(t, sc.tenantID, sc.run.RunID), "a preview changes nothing")

	var certs int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM reconciliation_certificates WHERE run_id = $1`, sc.run.RunID).Scan(&certs))
	require.Zero(t, certs)
}

func TestFingerprint_CertifyBindsAndStoresIt(t *testing.T) {
	sc := fpScenario(t)
	p := preview(t, sc)

	ctx := domain.WithProtectedFingerprint(sc.ctx, p.ProtectedFingerprint)
	_, created, err := testStore.CertifyRun(ctx, sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)

	var col, text string
	var ver, schema int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT protected_fingerprint, fingerprint_version, schema_version,
		manifest_text::jsonb #>> '{protected_fingerprint,digest}' FROM reconciliation_certificate_manifests WHERE run_id = $1`, sc.run.RunID).
		Scan(&col, &ver, &schema, &text))
	require.Equal(t, p.ProtectedFingerprint, col)
	require.Equal(t, col, text, "the column is the value inside the hashed manifest text")
	require.Equal(t, 1, ver)
	require.Equal(t, 2, schema)

	// A certified run's preview says so, and is not eligible.
	after := preview(t, sc)
	require.False(t, after.Eligible)
	require.NotEmpty(t, after.Blockers)
}

func TestFingerprint_ChangedEvidenceIsRefusedWithNoSideEffect(t *testing.T) {
	sc := fpScenario(t)
	reviewed := preview(t, sc)

	// After review, a line is unmatched (still within the policy's tolerance, so the run stays certifiable).
	var lineID string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT pl.statement_line_id::text FROM reconciliation_population_lines pl
		JOIN reconciliation_runs r ON r.population_id = pl.population_id WHERE r.run_id = $1 LIMIT 1`, sc.run.RunID).Scan(&lineID))
	require.NoError(t, testStore.UnmatchWithReason(sc.ctx, sc.tenantID, lineID, "mismatch found", "matcher-1"))

	current := preview(t, sc)
	require.True(t, current.Eligible, "blockers: %v", current.Blockers)
	require.NotEqual(t, reviewed.ProtectedFingerprint, current.ProtectedFingerprint, "a changed child state changes the digest")

	before := claimRows(t, sc.tenantID)
	_, _, err := testStore.CertifyRun(domain.WithProtectedFingerprint(sc.ctx, reviewed.ProtectedFingerprint), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrFingerprintMismatch)
	var certs int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM reconciliation_certificates WHERE run_id = $1`, sc.run.RunID).Scan(&certs))
	require.Zero(t, certs, "no certificate on a mismatch")
	var status string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT status FROM reconciliation_runs WHERE run_id = $1`, sc.run.RunID).Scan(&status))
	require.NotEqual(t, "CERTIFIED", status)
	require.Equal(t, before, claimRows(t, sc.tenantID))

	// The refreshed digest is accepted.
	_, created, err := testStore.CertifyRun(domain.WithProtectedFingerprint(sc.ctx, current.ProtectedFingerprint), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)
}

func TestFingerprint_MalformedClaimIsAMismatchNotAnError(t *testing.T) {
	sc := fpScenario(t)
	for _, bad := range []string{"not-a-digest", "0000", "A" + string(make([]byte, 0))} {
		_, _, err := testStore.CertifyRun(domain.WithProtectedFingerprint(sc.ctx, bad), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
		require.ErrorIs(t, err, domain.ErrFingerprintMismatch, "%q", bad)
	}
}

func TestFingerprint_RequiredModeRefusesAnUnboundCertification(t *testing.T) {
	sc := fpScenario(t)
	strict := store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithRequireCertificationFingerprint(true))
	_, _, err := strict.CertifyRun(sc.ctx, sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrFingerprintRequired)

	// The default (not required) still certifies without one, so existing callers keep working until the flag is on.
	_, created, err := testStore.CertifyRun(sc.ctx, sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)
	var fp *string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT protected_fingerprint FROM reconciliation_certificate_manifests WHERE run_id = $1`, sc.run.RunID).Scan(&fp))
	require.NotNil(t, fp, "even an unbound certification records the fingerprint of the evidence it certified")
}

func TestFingerprint_RetryReturnsTheOriginalCertificate(t *testing.T) {
	sc := fpScenario(t)
	p := preview(t, sc)
	ctx := domain.WithProtectedFingerprint(sc.ctx, p.ProtectedFingerprint)
	first, created, err := testStore.CertifyRun(ctx, sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)
	// The evidence has not changed but the run now is certified: the retry must return the original, not a mismatch.
	again, created, err := testStore.CertifyRun(ctx, sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.CertificateID, again.CertificateID)
}

func TestFingerprint_PreviewReportsBlockersAndGivesNoFingerprint(t *testing.T) {
	sc := newScenario(t, 0, "0", "0")
	sc.freezeAndMatch(t, book(bookItem(sc.j1, "5000"), bookItem(sc.j2, "-1200")))
	var lineID string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT pl.statement_line_id::text FROM reconciliation_population_lines pl
		JOIN reconciliation_runs r ON r.population_id = pl.population_id WHERE r.run_id = $1 LIMIT 1`, sc.run.RunID).Scan(&lineID))
	require.NoError(t, testStore.UnmatchWithReason(sc.ctx, sc.tenantID, lineID, "bad match", "matcher-1"))

	p := preview(t, sc)
	require.False(t, p.Eligible)
	require.NotEmpty(t, p.Blockers)
	require.Empty(t, p.ProtectedFingerprint, "nothing certifiable to bind to")
}

func TestFingerprint_PreviewDoesNotBlockWriters(t *testing.T) {
	sc := fpScenario(t)
	// Hold a preview's snapshot open while a writer proceeds: a preview takes no account lock, so the writer is
	// never answered "busy".
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	tx, err := conn.BeginTx(context.Background(), pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	require.NoError(t, err)
	defer tx.Rollback(context.Background()) //nolint:errcheck
	_, err = tx.Exec(context.Background(), `SELECT count(*) FROM statement_lines`)
	require.NoError(t, err)

	p := preview(t, sc)
	require.True(t, p.Eligible)
	var lineID string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT pl.statement_line_id::text FROM reconciliation_population_lines pl
		JOIN reconciliation_runs r ON r.population_id = pl.population_id WHERE r.run_id = $1 LIMIT 1`, sc.run.RunID).Scan(&lineID))
	require.NoError(t, testStore.UnmatchWithReason(sc.ctx, sc.tenantID, lineID, "writer proceeds", "matcher-1"))
}

func TestFingerprintMigration_RollbackKeepsEvidenceAndReapplies(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000035_certification_fingerprint.up.sql"), readMigrationFile(t, "000035_certification_fingerprint.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })
	sc := fpScenario(t)
	p := preview(t, sc)
	_, _, err := testStore.CertifyRun(domain.WithProtectedFingerprint(sc.ctx, p.ProtectedFingerprint), sc.tenantID, sc.run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)

	_, err = testPool.Exec(ctx, down)
	require.NoError(t, err, "the down migration runs cleanly")
	// The manifest, with the fingerprint inside its hashed text, is untouched and still verifies.
	m, err := testStore.GetCertificateManifest(sc.ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Contains(t, m.ManifestText, p.ProtectedFingerprint)

	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "the up migration applies again")
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "and is re-runnable")
}
