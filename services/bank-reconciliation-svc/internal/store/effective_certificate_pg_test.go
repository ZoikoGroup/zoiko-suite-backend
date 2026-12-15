//go:build integration

package store_test

// BR-17h, CTO directive D3.3: the effective-certificate pointer. One per account-day; an amendment keeps the prior certificate
// as issued and marks the pointer AMENDMENT_PENDING; the successor's certification promotes it atomically.

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

type pointerRow struct {
	RunID, CertID, State string
	Successor, Request   *string
}

func pointerOf(t *testing.T, tenant, acct, date string) *pointerRow {
	t.Helper()
	var p pointerRow
	err := testPool.QueryRow(context.Background(), `SELECT run_id::text, certificate_id::text, state, successor_run_id::text, amendment_request_id::text
		FROM effective_run_certificates WHERE tenant_id=$1 AND bank_account_id=$2 AND statement_date=$3::date`, tenant, acct, date).
		Scan(&p.RunID, &p.CertID, &p.State, &p.Successor, &p.Request)
	if err != nil {
		return nil
	}
	return &p
}

func historyTypes(t *testing.T, tenant, acct, date string) []string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT event_type FROM effective_run_certificate_history
		WHERE tenant_id=$1 AND bank_account_id=$2 AND statement_date=$3::date ORDER BY occurred_at, event_id`, tenant, acct, date)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func TestEffectiveCertificate_GovernedAmendmentKeepsThePriorCertificateAndPromotesAtomically(t *testing.T) {
	ctx := context.Background()
	sc := certifiedRun(t)
	var priorCert string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT certificate_id::text FROM reconciliation_certificates WHERE run_id=$1`, sc.run.RunID).Scan(&priorCert))

	p := pointerOf(t, sc.tenantID, sc.acctID, sc.date)
	require.NotNil(t, p, "certifying creates the pointer")
	require.Equal(t, "EFFECTIVE", p.State)
	require.Equal(t, priorCert, p.CertID)
	require.Equal(t, sc.run.RunID, p.RunID)

	gs := governedStore()
	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	// A request alone changes nothing: the prior certificate stays effective.
	require.Equal(t, "EFFECTIVE", pointerOf(t, sc.tenantID, sc.acctID, sc.date).State)
	_, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-1", true, "ok", newCorr())
	require.NoError(t, err)
	require.Equal(t, "EFFECTIVE", pointerOf(t, sc.tenantID, sc.acctID, sc.date).State, "approval alone changes nothing")
	res, err := gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-exec", newCorr())
	require.NoError(t, err)

	// Executed: the prior certificate is named as issued, the amendment is pending, the successor and request are recorded.
	p = pointerOf(t, sc.tenantID, sc.acctID, sc.date)
	require.Equal(t, "AMENDMENT_PENDING", p.State)
	require.Equal(t, priorCert, p.CertID, "kept as issued")
	require.Equal(t, sc.run.RunID, p.RunID)
	require.NotNil(t, p.Successor)
	require.Equal(t, res.SuccessorRun.RunID, *p.Successor)
	require.NotNil(t, p.Request)
	require.Equal(t, q.RequestID, *p.Request)

	// The close-facing status says so and lists the pointer.
	status, err := gs.PeriodReconciliationStatus(ctx, sc.tenantID, sc.leID, "2020-01-01", "2030-12-31")
	require.NoError(t, err)
	var acct *domain.AccountReconciliationStatus
	for i := range status {
		if status[i].BankAccountID == sc.acctID {
			acct = &status[i]
		}
	}
	require.NotNil(t, acct)
	require.True(t, acct.AmendmentPending)
	require.Len(t, acct.EffectiveCertificates, 1)
	require.Equal(t, "AMENDMENT_PENDING", acct.EffectiveCertificates[0].State)

	// The successor certifies under a fresh grant: the pointer is promoted in the same transaction.
	succ := &scenario{tenantID: sc.tenantID, leID: sc.leID, acctID: sc.acctID, date: sc.date, ctx: sc.ctx, run: res.SuccessorRun}
	succ.freezeWith(t, "0", "0")
	grant := domain.WithPeriodAuthorization(ctx, domain.PeriodAuthorization{Reference: "grant-cert-1"})
	cert, created, err := gs.CertifyRun(grant, sc.tenantID, res.SuccessorRun.RunID, "certifier-2", newCorr())
	require.NoError(t, err)
	require.True(t, created)

	p = pointerOf(t, sc.tenantID, sc.acctID, sc.date)
	require.Equal(t, "EFFECTIVE", p.State)
	require.Equal(t, cert.CertificateID, p.CertID)
	require.Equal(t, res.SuccessorRun.RunID, p.RunID)
	require.Nil(t, p.Successor)
	require.Nil(t, p.Request)
	require.Equal(t, []string{"CERTIFIED", "AMENDMENT_STARTED", "PROMOTED"}, historyTypes(t, sc.tenantID, sc.acctID, sc.date))

	// The prior certificate is untouched and still readable as issued.
	var stillThere int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates WHERE certificate_id=$1::uuid AND run_id=$2`, priorCert, sc.run.RunID).Scan(&stillThere))
	require.Equal(t, 1, stillThere)
	var pointers int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM effective_run_certificates WHERE tenant_id=$1 AND bank_account_id=$2 AND statement_date=$3::date`,
		sc.tenantID, sc.acctID, sc.date).Scan(&pointers))
	require.Equal(t, 1, pointers, "at most one effective certificate per account-day")

	// The close-facing status no longer reports an amendment.
	status, err = gs.PeriodReconciliationStatus(ctx, sc.tenantID, sc.leID, "2020-01-01", "2030-12-31")
	require.NoError(t, err)
	for _, a := range status {
		if a.BankAccountID == sc.acctID {
			require.False(t, a.AmendmentPending)
			require.Equal(t, "EFFECTIVE", a.EffectiveCertificates[0].State)
		}
	}

	// Database backstop against any other writer.
	exec := func(sql string, args ...any) error { _, err := testPool.Exec(ctx, sql, args...); return err }
	require.Error(t, exec(`DELETE FROM effective_run_certificates WHERE tenant_id=$1`, sc.tenantID))
	require.Error(t, exec(`UPDATE effective_run_certificates SET version = version + 1 WHERE tenant_id=$1`, sc.tenantID), "EFFECTIVE -> EFFECTIVE on the same certificate")
	require.Error(t, exec(`UPDATE effective_run_certificates SET certificate_id=$2::uuid, version = version + 1 WHERE tenant_id=$1`, sc.tenantID, priorCert),
		"a promotion must name the CERTIFIED run's own certificate (the prior certificate belongs to the superseded run)")
	require.Error(t, exec(`UPDATE effective_run_certificates SET statement_date = statement_date + 1, version = version + 1 WHERE tenant_id=$1`, sc.tenantID), "scope immutable")
	require.Error(t, exec(`INSERT INTO effective_run_certificates (tenant_id, legal_entity_id, bank_account_id, statement_date, run_id, certificate_id, state)
		VALUES ($1,$2,$3,$4::date,$5,$6,'EFFECTIVE')`, sc.tenantID, sc.leID, sc.acctID, sc.date, sc.run.RunID, priorCert), "a second pointer for the account-day")
	require.Error(t, exec(`UPDATE effective_run_certificate_history SET actor='x' WHERE tenant_id=$1`, sc.tenantID))
	require.Error(t, exec(`DELETE FROM effective_run_certificate_history WHERE tenant_id=$1`, sc.tenantID))
}

// The plain route (governance off) supersedes a certified run too: the pointer still says AMENDMENT_PENDING, with no request,
// and the successor's certification promotes it.
func TestEffectiveCertificate_PlainSupersedeMarksPendingAndPromotes(t *testing.T) {
	ctx := context.Background()
	sc := certifiedRun(t)
	succ, err := testStore.SupersedeRun(ctx, sc.tenantID, sc.run.RunID, "operator-1", newCorr())
	require.NoError(t, err)
	p := pointerOf(t, sc.tenantID, sc.acctID, sc.date)
	require.Equal(t, "AMENDMENT_PENDING", p.State)
	require.Nil(t, p.Request)
	require.Equal(t, succ.RunID, *p.Successor)

	s2 := &scenario{tenantID: sc.tenantID, leID: sc.leID, acctID: sc.acctID, date: sc.date, ctx: sc.ctx, run: succ}
	s2.freezeWith(t, "0", "0")
	cert, _, err := testStore.CertifyRun(ctx, sc.tenantID, succ.RunID, "certifier-2", newCorr())
	require.NoError(t, err)
	p = pointerOf(t, sc.tenantID, sc.acctID, sc.date)
	require.Equal(t, "EFFECTIVE", p.State)
	require.Equal(t, cert.CertificateID, p.CertID)
}

// A run that was never certified has no certificate, so superseding it creates no pointer.
func TestEffectiveCertificate_UncertifiedSupersedeCreatesNoPointer(t *testing.T) {
	ctx := context.Background()
	sc := newScenario(t, 0, "0", "0")
	_, err := testStore.SupersedeRun(ctx, sc.tenantID, sc.run.RunID, "operator-1", newCorr())
	require.NoError(t, err)
	require.Nil(t, pointerOf(t, sc.tenantID, sc.acctID, sc.date))
}
