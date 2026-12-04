package store_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/store"
)

// Real-Postgres test of the governed waiver of a liability exception (migration 000016).
// The result is received by p-1 and recognized by p-3 (see prepare and tryRecognize).

func TestWFP06_GovernedWaiverOfEmployerLiabilitiesNotComputed(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, "")
	tenant, ctx := wfpTenant()
	// No required employer class and no pension class: the result raises exactly
	// EMPLOYER_LIABILITIES_NOT_COMPUTED (waivable) and UNMAPPED_LIABILITY_CLASS (not waivable).
	registerClass(t, s, ctx, classReq(domain.KindEmployeeTax, "PAYE", "cp-hmrc", "TAX", domain.DueDayOfFollowingMonth, 22, "2026-01-01", false))
	mid := registerManifest(t, s, ctx)

	w := resultWorker(uuid.NewString())
	w.Components = []domain.ResultComponentInput{
		rcomp("BASE", "EARNING", "3000"), rcomp("HRA", "EARNING", "100.5"), rcomp("TAX", "EMPLOYEE_TAX", "600.10"), rcomp("PEN", "EMPLOYEE_PENSION", "100"),
	}
	w.EmployerLiabilities = "0"
	req := resultRequest(mid, "RUN-W", 1, w)
	req.EvidenceFlags = []string{domain.FlagPlaceholderTaxRate, domain.FlagEmployerLiabilitiesNotComputed}
	req.RunTotals.EmployerLiabilities = "0"
	res, err := s.ReceivePayrollResult(ctx, prepare(tenant, req), resultEvents(tenant))
	require.NoError(t, err)
	require.Equal(t, domain.ResultAccepted, res.Result.Outcome)

	got := recognize(t, s, ctx, tenant, res.Ref.RunRefID, nil, "2026-09-30")
	var enc, unmapped domain.LiabilityException
	for _, e := range got.Exceptions {
		switch e.Code {
		case domain.ExcEmployerNotComputed:
			enc = e
		case domain.ExcUnmappedClass:
			unmapped = e
		}
	}
	require.NotEmpty(t, enc.ExceptionID)
	require.NotEmpty(t, unmapped.ExceptionID)
	require.NotNil(t, enc.RaisedBy)
	assert.Equal(t, "p-3", *enc.RaisedBy, "the recognizer is the maker")

	blocks := func() map[string]string {
		g, err := s.CloseGateFor(ctx, "le-1", "2026-09")
		require.NoError(t, err)
		out := map[string]string{}
		for _, b := range g.Blockers {
			if b.Code == domain.GateOpenLiabException || b.Code == domain.GateWaivedLiabException {
				out[b.Subject] = "BLOCKER:" + b.Code
			}
		}
		for _, b := range g.Warnings {
			if b.Code == domain.GateWaivedLiabException {
				out[b.Subject] = "WARNING:" + b.Detail
			}
		}
		return out
	}
	assert.Equal(t, "BLOCKER:"+domain.GateOpenLiabException, blocks()[enc.ExceptionID])

	// Maker-checker: neither the raiser nor the receiver of the result may waive.
	_, err = s.WaiveLiabilityException(ctx, enc.ExceptionID, "p-3", "r", "e", liabEvents(tenant))
	assert.ErrorIs(t, err, domain.ErrLiabilityWaiverSoD)
	_, err = s.WaiveLiabilityException(ctx, enc.ExceptionID, "p-1", "r", "e", liabEvents(tenant))
	assert.ErrorIs(t, err, domain.ErrLiabilityWaiverSoD)
	// ... and the database refuses both too.
	_, err = pool.Exec(context.Background(), `UPDATE wfp_liability_exceptions SET state = 'WAIVED', resolution = 'WAIVED', resolved_at = now(),
		waived_by = 'p-3', waived_at = now(), waiver_reason = 'r', waiver_evidence_ref = 'e' WHERE exception_id = $1`, enc.ExceptionID)
	assert.Error(t, err, "the raiser cannot waive (CHECK)")
	_, err = pool.Exec(context.Background(), `UPDATE wfp_liability_exceptions SET state = 'WAIVED', resolution = 'WAIVED', resolved_at = now(),
		waived_by = 'p-1', waived_at = now(), waiver_reason = 'r', waiver_evidence_ref = 'e' WHERE exception_id = $1`, enc.ExceptionID)
	assert.Error(t, err, "the receiver cannot waive (trigger)")

	// A code off the allow-list is refused by code and by the database.
	_, err = s.WaiveLiabilityException(ctx, unmapped.ExceptionID, "p-5", "r", "e", liabEvents(tenant))
	assert.ErrorIs(t, err, domain.ErrLiabilityExceptionNotWaivable)
	_, err = pool.Exec(context.Background(), `UPDATE wfp_liability_exceptions SET state = 'WAIVED', resolution = 'WAIVED', resolved_at = now(),
		waived_by = 'p-5', waived_at = now(), waiver_reason = 'r', waiver_evidence_ref = 'e' WHERE exception_id = $1`, unmapped.ExceptionID)
	assert.Error(t, err, "wfp_exc_waivable")

	_, err = s.WaiveLiabilityException(ctx, uuid.NewString(), "p-5", "r", "e", liabEvents(tenant))
	assert.ErrorIs(t, err, domain.ErrLiabilityExceptionNotFound)

	// A third principal waives with evidence.
	waived, err := s.WaiveLiabilityException(ctx, enc.ExceptionID, "p-5", "employer liabilities are filed by the bureau", "TICKET-77", liabEvents(tenant))
	require.NoError(t, err)
	assert.Equal(t, domain.ExcWaived, waived.State)
	require.NotNil(t, waived.Resolution)
	assert.Equal(t, "WAIVED", *waived.Resolution)
	require.NotNil(t, waived.WaivedBy)
	assert.Equal(t, "p-5", *waived.WaivedBy)
	assert.NotNil(t, waived.WaivedAt)
	assert.NotNil(t, waived.ResolvedAt)
	require.NotNil(t, waived.WaiverEvidenceRef)
	assert.Equal(t, "TICKET-77", *waived.WaiverEvidenceRef)
	assert.Equal(t, 1, countType(t, rEventTypes(t, pool, tenant), domain.EventPayrollLiabilityExceptionWaived))

	_, err = s.WaiveLiabilityException(ctx, enc.ExceptionID, "p-6", "again", "T-78", liabEvents(tenant))
	assert.ErrorIs(t, err, domain.ErrLiabilityExceptionClosed, "WAIVED is terminal")

	// The gate no longer blocks on it, and lists it as a warning with the evidence.
	b := blocks()
	assert.Contains(t, b[enc.ExceptionID], "WARNING:"+domain.ExcEmployerNotComputed+": waived by p-5 (evidence TICKET-77)")
	assert.Equal(t, "BLOCKER:"+domain.GateOpenLiabException, b[unmapped.ExceptionID], "the non-waivable one still blocks")

	// Recognizing again (the flag is still on the result) does not reopen the waiver.
	createdBefore := countType(t, rEventTypes(t, pool, tenant), domain.EventPayrollReconExceptionCreated)
	again := recognize(t, s, ctx, tenant, res.Ref.RunRefID, nil, "2026-09-30")
	for _, e := range again.Exceptions {
		if e.ExceptionID == enc.ExceptionID {
			assert.Equal(t, domain.ExcWaived, e.State)
		}
	}
	assert.Equal(t, createdBefore, countType(t, rEventTypes(t, pool, tenant), domain.EventPayrollReconExceptionCreated))

	// The waiver is frozen evidence.
	for _, stmt := range []string{
		`UPDATE wfp_liability_exceptions SET waiver_reason = 'rewritten' WHERE exception_id = $1`,
		`UPDATE wfp_liability_exceptions SET waived_by = 'p-9' WHERE exception_id = $1`,
		`UPDATE wfp_liability_exceptions SET state = 'OPEN', resolution = NULL, resolved_at = NULL, waived_by = NULL, waived_at = NULL,
			waiver_reason = NULL, waiver_evidence_ref = NULL WHERE exception_id = $1`,
		`UPDATE wfp_liability_exceptions SET raised_by = 'p-9' WHERE exception_id = $1`,
		`DELETE FROM wfp_liability_exceptions WHERE exception_id = $1`,
	} {
		_, err := pool.Exec(context.Background(), stmt, enc.ExceptionID)
		assert.Error(t, err, stmt)
	}
	// Waiver fields cannot appear on an exception that is not WAIVED.
	_, err = pool.Exec(context.Background(), `UPDATE wfp_liability_exceptions SET waived_by = 'p-5' WHERE exception_id = $1`, unmapped.ExceptionID)
	assert.Error(t, err)
}
