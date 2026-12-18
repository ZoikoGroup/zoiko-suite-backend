//go:build integration

package store_test

// Tracker PY-03 (payment-initiation-adapter A5, BNK-06 manual resolution, BNK-07 SoD): resolving an ambiguous
// attempt records the evidence and who asserted it, publishes the spec's outcome event (once, in the same
// transaction), and the database itself refuses a resolution without evidence or by the payment's creator.
// Run as the unprivileged application role, so row-level security and the CHECKs are really in force.

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/store"
)

// py03Ambiguous returns an attempt created by "maker" and left PENDING_UNKNOWN.
func py03Ambiguous(t *testing.T, st *store.PgStore, tenant string) *domain.PaymentInitiationAttempt {
	t.Helper()
	a := newBound(t, st, tenant)
	a, err := st.MarkPendingUnknown(tctx(tenant), a.AttemptID, "maker", "corr-amb")
	require.NoError(t, err)
	require.Equal(t, domain.StatusPendingUnknown, a.Status)
	return a
}

// py03Payload is the payload of the only outbox event of that suffix for the attempt.
func py03Payload(t *testing.T, tenant, attemptID, suffix string) map[string]any {
	t.Helper()
	require.Equal(t, 1, outboxCount(t, tenant, attemptID, suffix), "exactly one %s event", suffix)
	var raw string
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT convert_from(payload, 'UTF8') FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE $3`,
		tenant, attemptID, "%"+suffix).Scan(&raw))
	var p map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &p), raw)
	if data, ok := p["data"].(map[string]any); ok {
		return data
	}
	return p
}

func TestPY03_ResolvedAsSubmittedPublishesTheOutcomeWithItsEvidence(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	got, err := st.ResolveAmbiguous(tctx(tenant), a.AttemptID, domain.ResolveAmbiguousRequest{
		ResolvedStatus: domain.StatusSubmitted, Note: "provider query shows it accepted",
		EvidenceRef: "query-provider:result-9", ProviderRef: "PRV-123",
	}, "ops-resolver", "corr-resolve")
	require.NoError(t, err)
	assert.Equal(t, domain.StatusSubmitted, got.Status)
	assert.Equal(t, "query-provider:result-9", got.ResolutionEvidenceRef)
	assert.Equal(t, "ops-resolver", got.ResolvedByPrincipalID)
	assert.Equal(t, "PRV-123", got.ProviderRequestID)
	assert.NotNil(t, got.ResolvedAt)
	assert.NotNil(t, got.SubmittedAt, "a payment resolved as submitted has a submission time")

	// What is stored is what is read back.
	cur, err := st.FindAttempt(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	assert.Equal(t, got.ResolutionEvidenceRef, cur.ResolutionEvidenceRef)
	assert.Equal(t, got.ResolvedByPrincipalID, cur.ResolvedByPrincipalID)

	// payment-status-svc learns the outcome from the spec's own event, marked as a manual assertion.
	p := py03Payload(t, tenant, a.AttemptID, ".submitted")
	assert.Equal(t, "MANUAL", p["resolution"])
	assert.Equal(t, "query-provider:result-9", p["evidence_ref"])
	assert.Equal(t, "PRV-123", p["provider_ref"])
	assert.Equal(t, 0, outboxCount(t, tenant, a.AttemptID, ".rejected"))

	evs, err := st.ListEvents(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	var resolved int
	for _, e := range evs {
		if e.EventType == domain.EventAmbiguousResolved {
			resolved++
			assert.Equal(t, "ops-resolver", e.ActorPrincipalID)
		}
	}
	assert.Equal(t, 1, resolved, "the internal history records the resolution once")

	// Terminal: a second resolution, of either outcome, is refused and publishes nothing.
	_, err = st.ResolveAmbiguous(tctx(tenant), a.AttemptID, domain.ResolveAmbiguousRequest{
		ResolvedStatus: domain.StatusRejectedBeforeSubmission, Note: "n", EvidenceRef: "e",
	}, "ops-resolver", "corr-2")
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	assert.Equal(t, 1, outboxCount(t, tenant, a.AttemptID, ".submitted"))
	assert.Equal(t, 0, outboxCount(t, tenant, a.AttemptID, ".rejected"))
}

func TestPY03_ResolvedAsRejectedPublishesTheRejection(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	got, err := st.ResolveAmbiguous(tctx(tenant), a.AttemptID, domain.ResolveAmbiguousRequest{
		ResolvedStatus: domain.StatusRejectedBeforeSubmission, Note: "provider has no record of it",
		EvidenceRef: "provider-ticket:4711",
	}, "ops-resolver", "corr-resolve")
	require.NoError(t, err)
	assert.Equal(t, domain.StatusRejectedBeforeSubmission, got.Status)
	assert.Equal(t, "provider has no record of it", got.RejectionReason)
	assert.Empty(t, got.ProviderRequestID, "a payment that was never submitted has no provider reference")
	assert.Nil(t, got.SubmittedAt)

	p := py03Payload(t, tenant, a.AttemptID, ".rejected")
	assert.Equal(t, "MANUAL", p["resolution"])
	assert.Equal(t, "provider-ticket:4711", p["evidence_ref"])
	assert.Equal(t, "provider has no record of it", p["reason"])
	assert.Equal(t, 0, outboxCount(t, tenant, a.AttemptID, ".submitted"))
}

func TestPY03_TheCreatorCannotResolve(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	_, err := st.ResolveAmbiguous(tctx(tenant), a.AttemptID, domain.ResolveAmbiguousRequest{
		ResolvedStatus: domain.StatusSubmitted, Note: "n", EvidenceRef: "e", ProviderRef: "PRV-1",
	}, "maker", "corr")
	require.ErrorIs(t, err, domain.ErrResolverIsCreator)

	cur, err := st.FindAttempt(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	assert.Equal(t, domain.StatusPendingUnknown, cur.Status, "nothing changed")
	assert.Equal(t, 0, outboxCount(t, tenant, a.AttemptID, ".submitted"), "and nothing was published")
}

// The CHECKs hold for any writer, not only this store: a raw UPDATE that skips the evidence or lets the
// creator resolve is refused.
func TestPY03_TheDatabaseRefusesAResolutionWithoutEvidenceOrByTheCreator(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	ctx := tctx(tenant)

	for name, c := range map[string]struct {
		set        string
		constraint string
	}{
		"no evidence":      {`resolution_evidence_ref = '', resolved_by_principal_id = 'ops'`, "payment_attempts_resolution_has_evidence"},
		"blank evidence":   {`resolution_evidence_ref = '   ', resolved_by_principal_id = 'ops'`, "payment_attempts_resolution_has_evidence"},
		"no resolver":      {`resolution_evidence_ref = 'e', resolved_by_principal_id = ''`, "payment_attempts_resolution_has_evidence"},
		"creator resolves": {`resolution_evidence_ref = 'e', resolved_by_principal_id = 'maker'`, "payment_attempts_resolver_not_creator"},
	} {
		a := py03Ambiguous(t, st, tenant)
		_, err := testPool.Exec(ctx, `UPDATE payment_initiation_attempts SET status = 'SUBMITTED', resolved_at = now(), `+c.set+
			` WHERE attempt_id = $1`, a.AttemptID)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr), "%s: want a constraint violation, got %v", name, err)
		assert.Equal(t, "23514", pgErr.Code, name)
		assert.Equal(t, c.constraint, pgErr.ConstraintName, name)
	}
}

func TestPY03_ConcurrentResolutionsHaveOneWinnerAndOneEvent(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	var wg sync.WaitGroup
	var mu sync.Mutex
	won, refused := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := domain.ResolveAmbiguousRequest{ResolvedStatus: domain.StatusSubmitted, Note: "n", EvidenceRef: "e", ProviderRef: "PRV-1"}
			if i%2 == 1 {
				req = domain.ResolveAmbiguousRequest{ResolvedStatus: domain.StatusRejectedBeforeSubmission, Note: "n", EvidenceRef: "e"}
			}
			_, err := st.ResolveAmbiguous(tctx(tenant), a.AttemptID, req, "ops-resolver", "corr")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, domain.ErrInvalidTransition):
				refused++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	require.Equal(t, 1, won, "exactly one resolution wins")
	require.Equal(t, 7, refused)
	assert.Equal(t, 1, outboxCount(t, tenant, a.AttemptID, ".submitted")+outboxCount(t, tenant, a.AttemptID, ".rejected"),
		"one outcome event, never one of each")
}

// Tenant isolation: another tenant cannot resolve the attempt (it does not see it).
func TestPY03_AnotherTenantCannotResolve(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	_, err := st.ResolveAmbiguous(tctx(uuid.NewString()), a.AttemptID, domain.ResolveAmbiguousRequest{
		ResolvedStatus: domain.StatusSubmitted, Note: "n", EvidenceRef: "e", ProviderRef: "PRV-1",
	}, "ops-resolver", "corr")
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
	cur, err := st.FindAttempt(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	assert.Equal(t, domain.StatusPendingUnknown, cur.Status)
}

// Migration 000011 rolls back and re-applies, and re-applying succeeds over attempts resolved before it
// existed (no evidence, NOT VALID). Done inside a rolled-back transaction so the shared schema is untouched.
func TestPY03_MigrationRollsBackAndReappliesOverLegacyResolutions(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)

	up, err := os.ReadFile("../../deployments/migrations/000011_ambiguous_resolution_evidence.up.sql")
	require.NoError(t, err)
	down, err := os.ReadFile("../../deployments/migrations/000011_ambiguous_resolution_evidence.down.sql")
	require.NoError(t, err)

	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err, "down")
	var cols int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'payment_initiation_attempts'
		AND column_name IN ('resolution_evidence_ref', 'resolved_by_principal_id')`).Scan(&cols))
	require.Equal(t, 0, cols)

	// A resolution as the code before PY-03 wrote it: no evidence, no resolver.
	_, err = tx.Exec(ctx, `UPDATE payment_initiation_attempts SET status = 'SUBMITTED', resolved_at = now(),
		ambiguous_resolution_note = 'legacy' WHERE attempt_id = $1`, a.AttemptID)
	require.NoError(t, err)

	_, err = tx.Exec(ctx, string(up))
	require.NoError(t, err, "up must not fail over legacy resolutions")
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'payment_initiation_attempts'
		AND column_name IN ('resolution_evidence_ref', 'resolved_by_principal_id')`).Scan(&cols))
	require.Equal(t, 2, cols)
	var validated int
	require.NoError(t, tx.QueryRow(ctx, `SELECT count(*) FROM pg_constraint WHERE conname IN
		('payment_attempts_resolution_has_evidence', 'payment_attempts_resolver_not_creator') AND NOT convalidated`).Scan(&validated))
	assert.Equal(t, 2, validated, "both checks are NOT VALID: legacy rows kept, new writes checked")
}

// Recovery: the resolution, its history row and its outcome event are one transaction. If the event cannot be
// written (here a trigger refuses this attempt's outbox row), nothing of the resolution survives, so it is never
// resolved without downstream hearing of it; once the fault is gone the same request succeeds and publishes once.
func TestPY03_AFailedEventWriteRollsTheResolutionBack(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	a := py03Ambiguous(t, st, tenant)
	ctx := context.Background()

	_, err := testPool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION py03_fail_outbox() RETURNS trigger AS $$
		BEGIN
			IF NEW.aggregate_id = '`+a.AttemptID+`' THEN RAISE EXCEPTION 'py03: outbox unavailable'; END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER py03_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION py03_fail_outbox();`)
	require.NoError(t, err)
	dropped := false
	drop := func() {
		if !dropped {
			_, err := testPool.Exec(ctx, `DROP TRIGGER IF EXISTS py03_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS py03_fail_outbox();`)
			require.NoError(t, err)
			dropped = true
		}
	}
	t.Cleanup(drop)

	req := domain.ResolveAmbiguousRequest{ResolvedStatus: domain.StatusSubmitted, Note: "n", EvidenceRef: "e", ProviderRef: "PRV-1"}
	_, err = st.ResolveAmbiguous(tctx(tenant), a.AttemptID, req, "ops-resolver", "corr")
	require.ErrorIs(t, err, domain.ErrStoreUnavailable)

	cur, err := st.FindAttempt(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	assert.Equal(t, domain.StatusPendingUnknown, cur.Status)
	assert.Nil(t, cur.ResolvedAt)
	assert.Empty(t, cur.ResolutionEvidenceRef)
	evs, err := st.ListEvents(tctx(tenant), a.AttemptID)
	require.NoError(t, err)
	for _, e := range evs {
		assert.NotEqual(t, domain.EventAmbiguousResolved, e.EventType, "no history row for a resolution that did not happen")
	}

	drop()
	_, err = st.ResolveAmbiguous(tctx(tenant), a.AttemptID, req, "ops-resolver", "corr")
	require.NoError(t, err)
	assert.Equal(t, 1, outboxCount(t, tenant, a.AttemptID, ".submitted"))
}
