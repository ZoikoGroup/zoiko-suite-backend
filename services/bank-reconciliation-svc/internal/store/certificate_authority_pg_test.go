//go:build integration

package store_test

// BR-17j, CTO directive D1: the authority and independence evidence recorded with every certificate.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

func authorityFixture(t *testing.T, date string) (tenantID string, run *domain.ReconciliationRun) {
	t.Helper()
	ctx := context.Background()
	tenantID = newTenant()
	run = mustRun(t, tenantID, newLE(), newAcct(), date, "creator-1")
	line := freezeLines(t, tenantID, run, "USD", "100")[0]
	require.NoError(t, testStore.ProposeMatch(ctx, tenantID, line, uuid.New().String(), "maker-1"))
	_, err := testStore.ConfirmMatch(ctx, tenantID, line, "checker-1")
	require.NoError(t, err)
	return tenantID, run
}

func TestCertificateAuthority_RecordsDecisionAndSoD(t *testing.T) {
	ctx := context.Background()
	tenantID, run := authorityFixture(t, "2026-01-31")
	exp := time.Now().UTC().Add(5 * time.Minute)
	dec := domain.AuthorityDecision{
		DecisionID: "dec-42", DecisionBasis: "ROLE_GRANT", PolicySetVersion: "ps-7",
		Obligations: []string{"RECORD_HIGH_RISK_EVIDENCE"}, ReasonCodes: []string{"GRANT_MATCHED"},
		ExpiresAt: &exp, DecidedAt: time.Now().UTC(),
	}
	cert, created, err := testStore.CertifyRun(domain.WithAuthorityDecision(ctx, dec), tenantID, run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)

	ev, err := testStore.GetCertificateAuthority(ctx, tenantID, run.RunID)
	require.NoError(t, err)
	require.Equal(t, cert.CertificateID, ev.CertificateID)
	require.Equal(t, "certifier-1", ev.Certifier)
	require.Equal(t, "PASSED", ev.SoDResult)
	require.True(t, ev.DecisionCaptured)
	require.NotNil(t, ev.Decision)
	require.Equal(t, "dec-42", ev.Decision.DecisionID)
	require.Equal(t, "ps-7", ev.Decision.PolicySetVersion)
	require.Equal(t, "ROLE_GRANT", ev.Decision.DecisionBasis)
	require.Equal(t, []string{"RECORD_HIGH_RISK_EVIDENCE"}, ev.Decision.Obligations)
	require.Equal(t, []string{"GRANT_MATCHED"}, ev.Decision.ReasonCodes)
	require.WithinDuration(t, exp, *ev.Decision.ExpiresAt, time.Second)
	// The preparer set the certifier was tested against: creator, freezer, maker and checker, sorted, never the certifier.
	require.Equal(t, []string{"checker-1", "creator-1", "freezer-1", "maker-1"}, ev.PreparersChecked)
	require.NotContains(t, ev.PreparersChecked, "certifier-1")
	require.Greater(t, ev.RunVersion, int64(0))

	// Idempotent replay returns the same certificate and writes no second evidence row.
	again, created, err := testStore.CertifyRun(domain.WithAuthorityDecision(ctx, dec), tenantID, run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, cert.CertificateID, again.CertificateID)
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM certificate_authority_evidence WHERE run_id=$1`, run.RunID).Scan(&n))
	require.Equal(t, 1, n)

	// Append-only, and the SoD outcome cannot be falsified by raw SQL.
	exec := func(sql string, args ...any) error { _, err := testPool.Exec(ctx, sql, args...); return err }
	require.Error(t, exec(`UPDATE certificate_authority_evidence SET certifier='x' WHERE run_id=$1`, run.RunID))
	require.Error(t, exec(`DELETE FROM certificate_authority_evidence WHERE run_id=$1`, run.RunID))
}

func TestCertificateAuthority_NoDecisionIsRecordedAsNotCaptured(t *testing.T) {
	ctx := context.Background()
	tenantID, run := authorityFixture(t, "2026-02-28")
	_, _, err := testStore.CertifyRun(ctx, tenantID, run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	ev, err := testStore.GetCertificateAuthority(ctx, tenantID, run.RunID)
	require.NoError(t, err)
	require.False(t, ev.DecisionCaptured)
	require.Nil(t, ev.Decision)
	require.Equal(t, "PASSED", ev.SoDResult)
}

func TestCertificateAuthority_ExpiredDecisionRefusedAndNothingWritten(t *testing.T) {
	ctx := context.Background()
	tenantID, run := authorityFixture(t, "2026-03-31")
	past := time.Now().UTC().Add(-time.Second)
	dec := domain.AuthorityDecision{DecisionID: "dec-old", ExpiresAt: &past, DecidedAt: past.Add(-time.Minute)}
	_, _, err := testStore.CertifyRun(domain.WithAuthorityDecision(ctx, dec), tenantID, run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrAuthorityDecisionExpired)

	var certs, evid int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates WHERE run_id=$1`, run.RunID).Scan(&certs))
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM certificate_authority_evidence WHERE run_id=$1`, run.RunID).Scan(&evid))
	require.Zero(t, certs, "a refused certification leaves no certificate")
	require.Zero(t, evid)

	// The run is still certifiable with a live decision.
	live := time.Now().UTC().Add(time.Minute)
	_, created, err := testStore.CertifyRun(domain.WithAuthorityDecision(ctx, domain.AuthorityDecision{DecisionID: "dec-new", ExpiresAt: &live, DecidedAt: time.Now().UTC()}),
		tenantID, run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	require.True(t, created)
}

func TestCertificateAuthority_UnknownObligationRefused(t *testing.T) {
	ctx := context.Background()
	tenantID, run := authorityFixture(t, "2026-04-30")
	dec := domain.AuthorityDecision{DecisionID: "dec-x", Obligations: []string{"SOMETHING_NEW"}, DecidedAt: time.Now().UTC()}
	_, _, err := testStore.CertifyRun(domain.WithAuthorityDecision(ctx, dec), tenantID, run.RunID, "certifier-1", newCorr())
	require.ErrorIs(t, err, domain.ErrUnmetObligation)
}

func TestCertificateAuthority_BackstopRefusesCertifierInPreparerSet(t *testing.T) {
	ctx := context.Background()
	tenantID, run := authorityFixture(t, "2026-05-31")
	_, _, err := testStore.CertifyRun(ctx, tenantID, run.RunID, "certifier-1", newCorr())
	require.NoError(t, err)
	var certID string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT certificate_id FROM reconciliation_certificates WHERE run_id=$1`, run.RunID).Scan(&certID))
	// A second evidence row for the same certificate, or one listing the certifier as preparer, is impossible.
	_, err = testPool.Exec(ctx, `INSERT INTO certificate_authority_evidence (certificate_id, tenant_id, run_id, certifier, run_version,
		decision_captured, sod_result, preparers_checked, certified_at) VALUES ($1,$2,$3,'c',1,false,'PASSED','["c"]',now())`,
		uuid.New(), tenantID, run.RunID)
	require.Error(t, err)
	_, err = testPool.Exec(ctx, `INSERT INTO certificate_authority_evidence (certificate_id, tenant_id, run_id, certifier, run_version,
		decision_captured, sod_result, preparers_checked, certified_at) VALUES ($1,$2,$3,'c',1,false,'FAILED','[]',now())`,
		certID, tenantID, run.RunID)
	require.Error(t, err)
}

func TestCertificateAuthority_NotFoundForUncertifiedRun(t *testing.T) {
	tenantID, run := authorityFixture(t, "2026-06-30")
	_, err := testStore.GetCertificateAuthority(context.Background(), tenantID, run.RunID)
	require.ErrorIs(t, err, domain.ErrCertificateAuthorityNotFound)
}
