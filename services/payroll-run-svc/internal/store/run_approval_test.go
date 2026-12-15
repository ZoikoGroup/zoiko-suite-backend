package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/store"
)

func receipt(run *domain.PayrollRun, hash, approver, decision, key string) domain.RunApprovalReceipt {
	return domain.RunApprovalReceipt{
		ReceiptID: uuid.NewString(), RunID: run.RunID, LegalEntityID: run.LegalEntityID, CalculationHash: hash,
		Decision: decision, ApproverID: approver, Reason: "checked", AmountBasis: domain.ApprovalAmountBasisNet,
		Amount: "80.00", Currency: "GBP", AccessDecisionID: "dec-" + key, DecisionBasis: "rbac", IdempotencyKey: key,
		RequestHash: strings.Repeat("0", 64),
	}
}

// Payroll run approval (ZS-PP-PAY-021-R P05): signatures bind to the exact calculation
// snapshot, the initiator and calculator cannot sign (in code and in the database), a
// replay adds nothing, receipts are append-only, and finalize needs the quorum.
func TestRunApproval_SnapshotMakerCheckerQuorumAndFinalize(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, "")
	s.SetRequiredRunApprovals(2)
	tenant, ctx := wfpTenant()
	cur := "GBP"

	run := newTestRun(tenant, "corr-approval-"+uuid.NewString()[:8])
	run.PaymentCurrency = &cur
	_, err := s.CreatePayrollRun(store.WithActor(ctx, "maker"), run)
	require.NoError(t, err)

	slips := []domain.PaySlip{{SlipID: uuid.NewString(), EmployeeID: uuid.NewString(), GrossPay: 100, TaxWithheld: 20, NetPay: 80, Currency: "GBP", EffectiveDate: "2026-02-05"}}
	require.NoError(t, s.SaveCalculatedResults(store.WithActor(ctx, "calc"), run.RunID, 100, 80, 20, 0, slips, nil))

	a, err := s.GetRunApprovals(ctx, run.RunID)
	require.NoError(t, err)
	assert.Equal(t, 1, a.CalculationVersion)
	assert.Len(t, a.CalculationHash, 64)
	assert.Equal(t, "maker", a.InitiatedBy)
	assert.Equal(t, "calc", a.CalculatedBy)
	h1 := a.CalculationHash

	// Finalize without signatures is refused.
	err = s.FinalizePayrollRun(ctx, run.RunID, nil)
	require.ErrorIs(t, err, domain.ErrApprovalsIncomplete)

	// The initiator and the calculator cannot sign (store check).
	_, _, _, err = s.RecordRunApproval(ctx, receipt(run, h1, "maker", "APPROVE", "k-m"), nil)
	require.ErrorIs(t, err, domain.ErrApprovalMakerChecker)
	_, _, _, err = s.RecordRunApproval(ctx, receipt(run, h1, "calc", "APPROVE", "k-c"), nil)
	require.ErrorIs(t, err, domain.ErrApprovalMakerChecker)

	// ... and the database refuses it even if the store is bypassed.
	_, err = pool.Exec(context.Background(), `INSERT INTO payroll_run_approvals (receipt_id, tenant_id, legal_entity_id, run_id,
		calculation_version, calculation_hash, decision, approver_id, reason, amount_basis, amount, currency,
		access_decision_id, decision_basis, idempotency_key, request_hash)
		VALUES ($1, $2, $3, $4, 1, $5, 'APPROVE', 'calc', 'x', 'NET_PAY', 80, 'GBP', 'd', 'b', 'k-db', 'h')`,
		uuid.NewString(), tenant, run.LegalEntityID, run.RunID, h1)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr), "%v", err)
	assert.Equal(t, "payroll_run_approvals_maker_checker", pgErr.ConstraintName)

	// A stale hash is refused.
	_, _, _, err = s.RecordRunApproval(ctx, receipt(run, strings.Repeat("f", 64), "c1", "APPROVE", "k-stale"), nil)
	require.ErrorIs(t, err, domain.ErrApprovalSnapshotStale)

	// One signature, then its replay (same key, same request): still one.
	r1, st, replayed, err := s.RecordRunApproval(ctx, receipt(run, h1, "c1", "APPROVE", "k-1"), nil)
	require.NoError(t, err)
	assert.False(t, replayed)
	assert.Equal(t, 1, st.Collected)
	again, st, replayed, err := s.RecordRunApproval(ctx, receipt(run, h1, "c1", "APPROVE", "k-1"), nil)
	require.NoError(t, err)
	assert.True(t, replayed)
	assert.Equal(t, r1.ReceiptID, again.ReceiptID)
	assert.Equal(t, 1, st.Collected)
	// The same signer with a new key on the same snapshot is a second signature: refused.
	_, _, _, err = s.RecordRunApproval(ctx, receipt(run, h1, "c1", "APPROVE", "k-1b"), nil)
	require.ErrorIs(t, err, domain.ErrApprovalAlreadySigned)

	// Receipts are append-only.
	_, err = pool.Exec(context.Background(), `UPDATE payroll_run_approvals SET reason = 'edited' WHERE receipt_id = $1`, r1.ReceiptID)
	require.Error(t, err)
	_, err = pool.Exec(context.Background(), `DELETE FROM payroll_run_approvals WHERE receipt_id = $1`, r1.ReceiptID)
	require.Error(t, err)

	// Recalculating makes a new snapshot: the old signature no longer counts.
	slips[0].SlipID = uuid.NewString()
	require.NoError(t, s.SaveCalculatedResults(store.WithActor(ctx, "calc"), run.RunID, 100, 80, 20, 0, slips, nil))
	a, err = s.GetRunApprovals(ctx, run.RunID)
	require.NoError(t, err)
	assert.Equal(t, 2, a.CalculationVersion)
	assert.NotEqual(t, h1, a.CalculationHash)
	assert.Equal(t, 0, a.Collected)
	assert.Len(t, a.Receipts, 1, "the old receipt stays on record")
	h2 := a.CalculationHash

	_, _, _, err = s.RecordRunApproval(ctx, receipt(run, h2, "c1", "APPROVE", "k-2"), nil)
	require.NoError(t, err)
	err = s.FinalizePayrollRun(ctx, run.RunID, nil)
	require.ErrorIs(t, err, domain.ErrApprovalsIncomplete, "one of two signers")
	_, st, _, err = s.RecordRunApproval(ctx, receipt(run, h2, "c2", "APPROVE", "k-3"), nil)
	require.NoError(t, err)
	assert.True(t, st.Complete)
	require.NoError(t, s.FinalizePayrollRun(ctx, run.RunID, nil))

	// A finalized run takes no more signatures.
	_, _, _, err = s.RecordRunApproval(ctx, receipt(run, h2, "c3", "APPROVE", "k-4"), nil)
	require.ErrorIs(t, err, domain.ErrApprovalNotAwaiting)
}

func TestRunApproval_ARejectionBlocksFinalizeUntilRecalculated(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, "")
	s.SetRequiredRunApprovals(1)
	tenant, ctx := wfpTenant()
	cur := "GBP"
	run := newTestRun(tenant, "corr-reject-"+uuid.NewString()[:8])
	run.PaymentCurrency = &cur
	_, err := s.CreatePayrollRun(store.WithActor(ctx, "maker"), run)
	require.NoError(t, err)
	require.NoError(t, s.SaveCalculatedResults(store.WithActor(ctx, "calc"), run.RunID, 100, 80, 20, 0, nil, nil))
	a, err := s.GetRunApprovals(ctx, run.RunID)
	require.NoError(t, err)

	_, _, _, err = s.RecordRunApproval(ctx, receipt(run, a.CalculationHash, "c1", "APPROVE", "k-1"), nil)
	require.NoError(t, err)
	_, st, _, err := s.RecordRunApproval(ctx, receipt(run, a.CalculationHash, "c2", "REJECT", "k-2"), nil)
	require.NoError(t, err)
	assert.True(t, st.Rejected)
	require.ErrorIs(t, s.FinalizePayrollRun(ctx, run.RunID, nil), domain.ErrApprovalRejected)
}
