//go:build integration

package store_test

// Tracker PY-01, migration 000010: one approval pays once. A second live attempt for the same
// authorized payment (same source, authorization and payee) under a new idempotency key AND a new
// source_reference is refused, sequentially and concurrently, as the unprivileged application role.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/store"
)

func subjectReq(authID, payee string) domain.PrepareAttemptRequest {
	key := "k-" + uuid.NewString()
	return domain.PrepareAttemptRequest{
		LegalEntityID: uuid.NewString(), SourceReference: "src-" + key, PayerAccountRef: "acct-1", PayeeRef: payee,
		Amount: "10.50", Currency: "EUR", ExecutionDate: time.Now().Add(24 * time.Hour), PayerAccountVerified: true,
		IdempotencyKey: key, AuthorizationSource: domain.AuthorizationSourcePaymentAuthorization,
		AuthorizationID: authID, AuthorizationFingerprint: "sha256:p",
	}
}

func TestLiveAuthorizedSubject_OneApprovalPaysOnce(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	ctx := tctx(tenant)
	auth := "auth-" + uuid.NewString()

	first, err := st.PrepareAttempt(ctx, tenant, subjectReq(auth, "payee-1"), "maker", "corr")
	require.NoError(t, err)

	// Same authorized payment, new key, new source_reference: refused.
	_, err = st.PrepareAttempt(ctx, tenant, subjectReq(auth, "payee-1"), "maker", "corr")
	require.ErrorIs(t, err, domain.ErrAuthorizedSubjectInFlight)

	// The replay of the first (same key) is still the idempotent duplicate, not a refusal.
	replay := subjectReq(auth, "payee-1")
	replay.IdempotencyKey, replay.SourceReference = first.IdempotencyKey, "src-other-"+uuid.NewString()
	_, err = st.PrepareAttempt(ctx, tenant, replay, "maker", "corr")
	require.ErrorIs(t, err, domain.ErrDuplicateIdempotencyKey)

	// Another payee of the same AP-10 authorization is its own payment.
	_, err = st.PrepareAttempt(ctx, tenant, subjectReq(auth, "payee-2"), "maker", "corr")
	require.NoError(t, err)
	// So is the same payee under another authorization, and the same authorization in another tenant.
	_, err = st.PrepareAttempt(ctx, tenant, subjectReq("auth-"+uuid.NewString(), "payee-1"), "maker", "corr")
	require.NoError(t, err)
	other := uuid.NewString()
	_, err = st.PrepareAttempt(tctx(other), other, subjectReq(auth, "payee-1"), "maker", "corr")
	require.NoError(t, err)
	// Another source with the same id is another record.
	treasury := subjectReq(auth, "payee-1")
	treasury.AuthorizationSource = domain.AuthorizationSourceTreasury
	_, err = st.PrepareAttempt(ctx, tenant, treasury, "maker", "corr")
	require.NoError(t, err)

	// Still refused once the first was sent.
	_, err = st.BeginLegacySend(ctx, first.AttemptID, domain.StatusPrepared, "maker")
	require.NoError(t, err)
	_, err = st.MarkSubmitted(ctx, first.AttemptID, "PRV-1", "resp-1", "maker", "corr")
	require.NoError(t, err)
	_, err = st.PrepareAttempt(ctx, tenant, subjectReq(auth, "payee-1"), "maker", "corr")
	require.ErrorIs(t, err, domain.ErrAuthorizedSubjectInFlight)
}

func TestLiveAuthorizedSubject_RejectionOrCancellationFreesIt(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	ctx := tctx(tenant)
	auth := "auth-" + uuid.NewString()

	a, err := st.PrepareAttempt(ctx, tenant, subjectReq(auth, "payee-1"), "maker", "corr")
	require.NoError(t, err)
	_, err = st.CancelAttempt(ctx, a.AttemptID, "maker")
	require.NoError(t, err)
	b, err := st.PrepareAttempt(ctx, tenant, subjectReq(auth, "payee-1"), "maker", "corr")
	require.NoError(t, err, "a cancelled attempt paid nothing: the approval may be used")
	_, err = st.MarkRejected(ctx, b.AttemptID, "bank refused", "maker", "corr")
	require.NoError(t, err)
	_, err = st.PrepareAttempt(ctx, tenant, subjectReq(auth, "payee-1"), "maker", "corr")
	require.NoError(t, err, "a rejection before submission paid nothing either")
}

func TestLiveAuthorizedSubject_ConcurrentPreparesHaveOneWinner(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	ctx := tctx(tenant)
	auth := "auth-" + uuid.NewString()

	var wg sync.WaitGroup
	var mu sync.Mutex
	won, refused := 0, 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := st.PrepareAttempt(ctx, tenant, subjectReq(auth, "payee-1"), "maker", "corr")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, domain.ErrAuthorizedSubjectInFlight):
				refused++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, 1, won)
	require.Equal(t, 7, refused)

	var live int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM payment_initiation_attempts
		WHERE tenant_id = $1 AND authorization_id = $2`, tenant, auth).Scan(&live))
	require.Equal(t, 1, live)
}

// An attempt with no authorization source (rows from before PY-01) is outside the guard.
func TestLiveAuthorizedSubject_LegacyRowsUnaffected(t *testing.T) {
	st := app(t)
	tenant := uuid.NewString()
	ctx := tctx(tenant)
	for i := 0; i < 2; i++ {
		r := subjectReq("", "payee-1")
		r.AuthorizationSource = ""
		_, err := st.PrepareAttempt(ctx, tenant, r, "maker", "corr")
		require.NoError(t, err)
	}
}

// The up migration refuses, by name, to build the index over existing duplicates, and the down drops it.
func TestMigration000010(t *testing.T) {
	ctx := context.Background()
	up, err := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", "000010_live_authorized_subject.up.sql"))
	require.NoError(t, err)
	down, err := os.ReadFile(filepath.Join("..", "..", "deployments", "migrations", "000010_live_authorized_subject.down.sql"))
	require.NoError(t, err)

	tx, err := testPool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(ctx) }()
	_, err = tx.Exec(ctx, string(down))
	require.NoError(t, err)
	// Two live attempts for one authorized payment, as could exist before the guard.
	tenant, auth := uuid.NewString(), "auth-"+uuid.NewString()
	for i := 0; i < 2; i++ {
		_, err = tx.Exec(ctx, `INSERT INTO payment_initiation_attempts (attempt_id, tenant_id, legal_entity_id, source_reference,
			authorization_fingerprint, authorization_id, authorization_source, payer_account_ref, payee_ref, amount, currency,
			execution_date, payment_reference, payer_account_verified, idempotency_key, status, created_by_principal_id)
			VALUES (gen_random_uuid(), $1, gen_random_uuid(), $2, 'fp', $3, 'PAYMENT_AUTHORIZATION_SVC', 'a', 'p', 1, 'EUR', now(), '', true, $4, 'PREPARED', 'm')`,
			tenant, "src-"+uuid.NewString(), auth, "k-"+uuid.NewString())
		require.NoError(t, err)
	}
	_, err = tx.Exec(ctx, `SAVEPOINT before_up`)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(up))
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot apply 000010")
	_, err = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT before_up`)
	require.NoError(t, err)

	// Once one is resolved, the index builds.
	_, err = tx.Exec(ctx, `UPDATE payment_initiation_attempts SET status = 'CANCELLED'
		WHERE attempt_id = (SELECT attempt_id FROM payment_initiation_attempts WHERE authorization_id = $1 LIMIT 1)`, auth)
	require.NoError(t, err)
	_, err = tx.Exec(ctx, string(up))
	require.NoError(t, err)
	var exists bool
	require.NoError(t, tx.QueryRow(ctx, `SELECT to_regclass('uq_payment_initiation_attempts_live_authorized_subject') IS NOT NULL`).Scan(&exists))
	require.True(t, exists)
}

var _ = store.NewPgStore
