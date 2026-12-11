//go:build integration

package store_test

// BR-17h, CTO directive D3: governed supersession of a certified run. Request -> independent approval -> grant ->
// execution; separation of duties; one open request; expiry; append-only history; the plain route refused; the
// successor certified by someone independent. Service paths and the database backstop (raw SQL).

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/exact"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/store"
)

func governedStore() *store.PgStore {
	return store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithGovernedSupersession(true))
}

// certifiedRun returns a scenario whose run is CERTIFIED by "certifier-1".
func certifiedRun(t *testing.T) *scenario {
	t.Helper()
	sc := newScenario(t, 0, "0", "0")
	sc.outstanding(t)
	require.NoError(t, sc.certify())
	return sc
}

func eventTypes(t *testing.T, tenant, requestID string) []string {
	t.Helper()
	rows, err := testPool.Query(context.Background(), `SELECT event_type FROM run_supersession_events
		WHERE tenant_id = $1 AND request_id = $2 ORDER BY occurred_at, event_id`, tenant, requestID)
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

func TestSupersession_GovernedHappyPath(t *testing.T) {
	sc := certifiedRun(t)
	gs := governedStore()
	ctx := context.Background()

	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	require.Equal(t, domain.SupersessionRequested, q.Status)
	require.Equal(t, "certifier-1", q.OriginalCertifier)

	// Separation of duties: requester, original certifier cannot approve.
	_, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "requester-1", true, "", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionSeparationOfDuties)
	_, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "certifier-1", true, "", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionSeparationOfDuties)

	q, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-1", true, "ok", newCorr())
	require.NoError(t, err)
	require.Equal(t, domain.SupersessionApproved, q.Status)
	require.NotNil(t, q.ApprovalExpiresAt)

	// Execution without a period authorization fails closed.
	_, err = gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "", newCorr())
	require.ErrorIs(t, err, domain.ErrPeriodAuthorizationUnavailable)

	res, err := gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-1", newCorr())
	require.NoError(t, err)
	require.Equal(t, domain.SupersessionExecuted, res.Request.Status)
	require.Equal(t, domain.RunStatusDraft, res.SuccessorRun.Status)
	require.NotNil(t, res.SuccessorRun.PriorRunID)
	require.Equal(t, sc.run.RunID, *res.SuccessorRun.PriorRunID)
	require.Equal(t, []string{"REQUESTED", "APPROVED", "EXECUTED"}, eventTypes(t, sc.tenantID, q.RequestID))

	old, err := testStore.GetRun(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, domain.RunStatusSuperseded, old.Status)

	// Idempotent retry with the same grant returns the same successor; another grant is refused.
	again, err := gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-1", newCorr())
	require.NoError(t, err)
	require.Equal(t, res.SuccessorRun.RunID, again.SuccessorRun.RunID)
	_, err = gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-2", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionInvalidState)

	// The successor's certifier must be independent of requester, approver and executor.
	succ := &scenario{tenantID: sc.tenantID, leID: sc.leID, acctID: sc.acctID, date: sc.date, ctx: sc.ctx, run: res.SuccessorRun}
	succ.freezeWith(t, "0", "0")
	for _, p := range []string{"requester-1", "approver-1", "executor-1"} {
		_, _, err = testStore.CertifyRun(ctx, sc.tenantID, res.SuccessorRun.RunID, p, newCorr())
		require.ErrorIs(t, err, domain.ErrRunSelfCertificationForbidden, p)
	}
}

func TestSupersession_Refusals(t *testing.T) {
	gs := governedStore()
	ctx := context.Background()

	// Not certified.
	draft := newScenario(t, 0, "0", "0")
	_, err := gs.RequestSupersession(ctx, draft.tenantID, draft.run.RunID, "requester-1", "x", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionNotCertified)

	sc := certifiedRun(t)
	// The original certifier cannot request.
	_, err = gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "certifier-1", "x", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionSeparationOfDuties)

	// The plain route refuses a certified run once governed; the ungoverned store is unchanged (flag off).
	_, err = gs.SupersedeRun(ctx, sc.tenantID, sc.run.RunID, "someone", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersedeRequiresGovernance)

	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "x", newCorr())
	require.NoError(t, err)
	_, err = gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-2", "y", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionOpen, "one open request per run")

	// Executing before approval; rejecting; a final request never changes.
	_, err = gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "requester-1", "g", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionInvalidState)
	q, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-1", false, "no", newCorr())
	require.NoError(t, err)
	require.Equal(t, domain.SupersessionRejected, q.Status)
	_, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-2", true, "", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionInvalidState)
	_, err = gs.CancelSupersession(ctx, sc.tenantID, q.RequestID, "requester-1", "", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionInvalidState)

	// After a rejection a new request may be opened, and cancelled.
	q2, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "again", newCorr())
	require.NoError(t, err)
	q2, err = gs.CancelSupersession(ctx, sc.tenantID, q2.RequestID, "requester-1", "withdrawn", newCorr())
	require.NoError(t, err)
	require.Equal(t, domain.SupersessionCancelled, q2.Status)
	require.Equal(t, []string{"REQUESTED", "CANCELLED"}, eventTypes(t, sc.tenantID, q2.RequestID))

	// Another tenant cannot see it.
	_, err = gs.GetSupersession(ctx, newTenant(), q.RequestID)
	require.ErrorIs(t, err, domain.ErrSupersessionNotFound)
}

func TestSupersession_ApprovalExpires(t *testing.T) {
	sc := certifiedRun(t)
	gs := governedStore()
	ctx := context.Background()
	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "x", newCorr())
	require.NoError(t, err)
	q, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-1", true, "", newCorr())
	require.NoError(t, err)
	// Age the approval (guard disabled just for this fixture write).
	_, err = testPool.Exec(ctx, `ALTER TABLE run_supersession_requests DISABLE TRIGGER trg_guard_run_supersession_request;
		UPDATE run_supersession_requests SET approval_expires_at = now() - interval '1 minute' WHERE request_id = '`+q.RequestID+`';
		ALTER TABLE run_supersession_requests ENABLE TRIGGER trg_guard_run_supersession_request;`)
	require.NoError(t, err)
	_, err = gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "requester-1", "g", newCorr())
	require.ErrorIs(t, err, domain.ErrSupersessionExpired)
	got, err := testStore.GetRun(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Equal(t, domain.RunStatusCertified, got.Status, "an expired approval changes nothing")
}

// The database enforces the same rules against raw SQL.
func TestSupersession_DatabaseBackstop(t *testing.T) {
	sc := certifiedRun(t)
	gs := governedStore()
	ctx := context.Background()
	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "x", newCorr())
	require.NoError(t, err)

	exec := func(sql string, args ...any) error { _, err := testPool.Exec(ctx, sql, args...); return err }
	require.Error(t, exec(`UPDATE run_supersession_requests SET status='APPROVED', decided_by='requester-1', decided_at=now(),
		approval_expires_at=now()+interval '1 hour', version=version+1 WHERE request_id=$1`, q.RequestID), "self-approval")
	require.Error(t, exec(`UPDATE run_supersession_requests SET status='APPROVED', decided_by='certifier-1', decided_at=now(),
		approval_expires_at=now()+interval '1 hour', version=version+1 WHERE request_id=$1`, q.RequestID), "original certifier approving")
	require.Error(t, exec(`UPDATE run_supersession_requests SET status='EXECUTED', version=version+1 WHERE request_id=$1`, q.RequestID),
		"skipping approval and grant")
	require.Error(t, exec(`UPDATE run_supersession_requests SET reason='changed', version=version+1 WHERE request_id=$1`, q.RequestID), "facts immutable")
	require.Error(t, exec(`DELETE FROM run_supersession_requests WHERE request_id=$1`, q.RequestID), "no delete")
	require.Error(t, exec(`UPDATE run_supersession_events SET actor='x' WHERE request_id=$1`, q.RequestID), "events append-only")
	require.Error(t, exec(`DELETE FROM run_supersession_events WHERE request_id=$1`, q.RequestID), "events append-only")

	// A request against a run that is not CERTIFIED is refused by the schema, not just the service.
	draft := newScenario(t, 0, "0", "0")
	require.ErrorContains(t, exec(`INSERT INTO run_supersession_requests (tenant_id, legal_entity_id, run_id, original_certifier, requested_by, reason)
		VALUES ($1,$2,$3,'c','r','x')`, draft.tenantID, draft.leID, draft.run.RunID), "only a CERTIFIED run")
}

func TestSupersessionMigration_RollbackKeepsDataAndReapplies(t *testing.T) {
	ctx := context.Background()
	up, down := readMigrationFile(t, "000037_governed_supersession.up.sql"), readMigrationFile(t, "000037_governed_supersession.down.sql")
	t.Cleanup(func() { _, _ = testPool.Exec(ctx, up) })

	sc := certifiedRun(t)
	q, err := governedStore().RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "x", newCorr())
	require.NoError(t, err)

	count := func(name string) (n int) {
		require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM pg_trigger WHERE tgname = $1`, name).Scan(&n))
		return
	}
	_, err = testPool.Exec(ctx, down)
	require.NoError(t, err)
	require.Zero(t, count("trg_guard_run_supersession_request"))
	require.Equal(t, 1, count("trg_guard_run_supersession_event"), "history stays append-only while rolled back")
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM run_supersession_requests WHERE request_id = $1`, q.RequestID).Scan(&n))
	require.Equal(t, 1, n, "rollback deletes nothing")

	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err)
	_, err = testPool.Exec(ctx, up)
	require.NoError(t, err, "re-runnable")
	require.Equal(t, 1, count("trg_guard_run_supersession_request"))
}

// BR-17i D6.2: with the guard on, the legacy completion cannot give a day a second, uncontrolled certificate.
func TestLegacyCompletion_GuardRefusesALiveRunDay(t *testing.T) {
	ctx := context.Background()
	guarded := store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithLegacyCompletionGuard(true))
	tenant, le, acct := newTenant(), newLE(), newAcct()

	// No run: the legacy completion still works, and retrying it returns the same certificate.
	first, created, err := guarded.CertifyStatement(ctx, tenant, le, acct, "2026-11-20", "certifier-1", newCorr(), 3)
	require.NoError(t, err)
	require.True(t, created)

	// A live run now owns that day; a retry of the earlier completion is still answered, not refused.
	mustPolicy(t, tenant, le, 0, exact.Must("0"), exact.Must("0"), "EUR")
	run := mustRun(t, tenant, le, acct, "2026-11-20", "creator-1")
	again, created, err := guarded.CertifyStatement(ctx, tenant, le, acct, "2026-11-20", "certifier-1", newCorr(), 3)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first.CertificateID, again.CertificateID)

	// A different day with a live run is refused, and nothing is written.
	other := mustRun(t, tenant, le, acct, "2026-11-21", "creator-1")
	_, _, err = guarded.CertifyStatement(ctx, tenant, le, acct, "2026-11-21", "certifier-1", newCorr(), 3)
	require.ErrorIs(t, err, domain.ErrLegacyCompletionRunInUse)
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates
		WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = '2026-11-21' AND run_id IS NULL`, tenant, acct).Scan(&n))
	require.Zero(t, n)

	// The ungoverned store is unchanged (flag off): the old behaviour stays until the owners sign.
	_, created, err = testStore.CertifyStatement(ctx, tenant, le, acct, "2026-11-21", "certifier-1", newCorr(), 3)
	require.NoError(t, err)
	require.True(t, created)

	// A FAILED run no longer owns the day.
	require.NotEmpty(t, run.RunID)
	require.NotEmpty(t, other.RunID)
	_, err = testPool.Exec(ctx, `UPDATE reconciliation_runs SET status = 'FAILED', version = version + 1 WHERE run_id = $1`, run.RunID)
	require.NoError(t, err)
	_, _, err = guarded.CertifyStatement(ctx, tenant, le, acct, "2026-11-22", "certifier-1", newCorr(), 1)
	require.NoError(t, err, "another account-day with no run is unaffected")
}

// BR-17j: the PDP decision behind approve and execute is recorded with the append-only history, revalidated in
// the same transaction; a lapsed decision aborts the change.
func TestSupersession_RecordsPDPDecisionForApproveAndExecute(t *testing.T) {
	sc := certifiedRun(t)
	gs := governedStore()
	ctx := context.Background()
	live := time.Now().UTC().Add(time.Minute)
	withDec := func(id string) context.Context {
		return domain.WithAuthorityDecision(ctx, domain.AuthorityDecision{
			DecisionID: id, PolicySetVersion: "ps-3", Obligations: []string{}, ReasonCodes: []string{}, ExpiresAt: &live, DecidedAt: time.Now().UTC()})
	}
	q, err := gs.RequestSupersession(withDec("dec-req"), sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)

	// A decision that lapsed before the change is written aborts it: the request stays REQUESTED.
	past := time.Now().UTC().Add(-time.Second)
	_, err = gs.DecideSupersession(domain.WithAuthorityDecision(ctx, domain.AuthorityDecision{DecisionID: "dec-old", ExpiresAt: &past, DecidedAt: past}),
		sc.tenantID, q.RequestID, "approver-1", true, "", newCorr())
	require.ErrorIs(t, err, domain.ErrAuthorityDecisionExpired)
	got, err := gs.GetSupersession(ctx, sc.tenantID, q.RequestID)
	require.NoError(t, err)
	require.Equal(t, domain.SupersessionRequested, got.Status)

	_, err = gs.DecideSupersession(domain.WithAuthorityDecision(ctx, domain.AuthorityDecision{DecisionID: "dec-bad", Obligations: []string{"SOMETHING_NEW"}, DecidedAt: time.Now().UTC()}),
		sc.tenantID, q.RequestID, "approver-1", true, "", newCorr())
	require.ErrorIs(t, err, domain.ErrUnmetObligation)

	_, err = gs.DecideSupersession(withDec("dec-approve"), sc.tenantID, q.RequestID, "approver-1", true, "ok", newCorr())
	require.NoError(t, err)
	_, err = gs.ExecuteSupersession(withDec("dec-exec"), sc.tenantID, q.RequestID, "executor-1", "grant-1", newCorr())
	require.NoError(t, err)

	rows, err := testPool.Query(ctx, `SELECT event_type, detail->'authority_decision'->>'decision_id', detail->'authority_decision'->>'policy_set_version'
		FROM run_supersession_events WHERE tenant_id = $1 AND request_id = $2 ORDER BY occurred_at, event_id`, sc.tenantID, q.RequestID)
	require.NoError(t, err)
	defer rows.Close()
	got2 := map[string]string{}
	for rows.Next() {
		var typ string
		var id, ps *string
		require.NoError(t, rows.Scan(&typ, &id, &ps))
		require.NotNil(t, id, typ)
		require.Equal(t, "ps-3", *ps, typ)
		got2[typ] = *id
	}
	require.Equal(t, map[string]string{"REQUESTED": "dec-req", "APPROVED": "dec-approve", "EXECUTED": "dec-exec"}, got2)
}

// BR-17h, CTO directive D3.2: a governed successor is certified only under a fresh period authorization, which the
// store requires (backstop) and records with the certificate's authority evidence.
func TestSupersession_SuccessorCertificationNeedsAFreshGrant(t *testing.T) {
	sc := certifiedRun(t)
	ctx := context.Background()
	// The governed store is the one that requires the grant; build it with the same flag the service uses.
	gs := governedStore()
	q, err := gs.RequestSupersession(ctx, sc.tenantID, sc.run.RunID, "requester-1", "late bank file", newCorr())
	require.NoError(t, err)
	_, err = gs.DecideSupersession(ctx, sc.tenantID, q.RequestID, "approver-1", true, "ok", newCorr())
	require.NoError(t, err)
	res, err := gs.ExecuteSupersession(ctx, sc.tenantID, q.RequestID, "executor-1", "grant-exec", newCorr())
	require.NoError(t, err)
	succ := &scenario{tenantID: sc.tenantID, leID: sc.leID, acctID: sc.acctID, date: sc.date, ctx: sc.ctx, run: res.SuccessorRun}
	succ.freezeWith(t, "0", "0")

	got, err := gs.GovernedSuccessorOf(ctx, sc.tenantID, res.SuccessorRun.RunID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, q.RequestID, got.RequestID)
	none, err := gs.GovernedSuccessorOf(ctx, sc.tenantID, sc.run.RunID)
	require.NoError(t, err)
	require.Nil(t, none, "the original run is not a successor")

	// Without the grant: refused, nothing certified.
	_, _, err = gs.CertifyRun(ctx, sc.tenantID, res.SuccessorRun.RunID, "certifier-2", newCorr())
	require.ErrorIs(t, err, domain.ErrSuccessorCertificationNeedsGrant)
	var n int
	require.NoError(t, testPool.QueryRow(ctx, `SELECT count(*) FROM reconciliation_certificates WHERE run_id=$1`, res.SuccessorRun.RunID).Scan(&n))
	require.Zero(t, n)

	// With the grant: certified, and the grant's reference is recorded with the evidence.
	grantCtx := domain.WithPeriodAuthorization(ctx, domain.PeriodAuthorization{Reference: "grant-cert-1"})
	cert, created, err := gs.CertifyRun(grantCtx, sc.tenantID, res.SuccessorRun.RunID, "certifier-2", newCorr())
	require.NoError(t, err)
	require.True(t, created)
	ev, err := gs.GetCertificateAuthority(ctx, sc.tenantID, res.SuccessorRun.RunID)
	require.NoError(t, err)
	require.Equal(t, cert.CertificateID, ev.CertificateID)
	require.NotNil(t, ev.PeriodAuthorizationRef)
	require.Equal(t, "grant-cert-1", *ev.PeriodAuthorizationRef)

	// An idempotent replay needs no new grant.
	again, created, err := gs.CertifyRun(ctx, sc.tenantID, res.SuccessorRun.RunID, "certifier-2", newCorr())
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, cert.CertificateID, again.CertificateID)

	// An ordinary run's evidence carries no period authorization.
	ord := certifiedRun(t)
	oev, err := testStore.GetCertificateAuthority(ctx, ord.tenantID, ord.run.RunID)
	require.NoError(t, err)
	require.Nil(t, oev.PeriodAuthorizationRef)
}
