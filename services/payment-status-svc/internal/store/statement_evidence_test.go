//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/payment-status-svc/internal/domain"
	"zoiko.io/payment-status-svc/internal/middleware"
	"zoiko.io/payment-status-svc/internal/store"
)

// stmtFixture is one tenant with one recorded payment and its BNK-06 subject.
type stmtFixture struct {
	ctx     context.Context
	tenant  string
	payment *domain.PaymentExecutionState
	subject domain.AttemptSubject
}

func newStmtFixture(t *testing.T) stmtFixture {
	t.Helper()
	tenant := uuid.NewString()
	ctx := middleware.WithTenant(context.Background(), tenant)
	src := "src-" + uuid.NewString()
	p := recordFinalityPayment(t, ctx, tenant, src)
	sub := domain.AttemptSubject{
		TenantID: tenant, AttemptID: "att-" + uuid.NewString(), LegalEntityID: p.LegalEntityID, SourceReference: src,
		EndToEndID: "e2e-" + uuid.NewString(), ProviderRef: p.ProviderRequestID, Amount: "1250.4000", Currency: "GBP",
		PayerAccountRef: "acct-" + uuid.NewString(),
	}
	require.NoError(t, testStore.RecordAttemptSubject(ctx, sub))
	return stmtFixture{ctx: ctx, tenant: tenant, payment: p, subject: sub}
}

// line is a statement transaction that exactly matches the fixture's payment.
func (f stmtFixture) line() domain.StatementTransaction {
	return domain.StatementTransaction{
		TenantID: f.tenant, LegalEntityID: f.payment.LegalEntityID, TransactionID: "txn-" + uuid.NewString(),
		StatementID: "st-" + uuid.NewString(), StatementLineID: "line-" + uuid.NewString(), BankAccountID: f.subject.PayerAccountRef,
		TransactionDate: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC), Amount: "-1250.4", Currency: "gbp", RawReference: f.subject.EndToEndID,
	}
}

func (f stmtFixture) state(t *testing.T) *domain.PaymentExecutionState {
	t.Helper()
	p, err := testStore.FindPayment(f.ctx, f.payment.PaymentID)
	require.NoError(t, err)
	return p
}

func (f stmtFixture) apply(t *testing.T, l domain.StatementTransaction) (string, string) {
	t.Helper()
	out, pid, err := testStore.ApplyStatementTransaction(f.ctx, l, "corr-"+l.StatementLineID)
	require.NoError(t, err)
	return out, pid
}

func matchCount(t *testing.T, tenant string) int {
	t.Helper()
	var n int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM statement_payment_matches WHERE tenant_id = $1`, tenant).Scan(&n))
	return n
}

func outboxTypes(t *testing.T, tenant, paymentID string) []string {
	t.Helper()
	var out []string
	for _, e := range outboxEventsFor(t, context.Background(), tenant, paymentID) {
		out = append(out, e.eventType)
	}
	return out
}

func TestStatementEvidence_SettlesAnUnfinishedPayment(t *testing.T) {
	f := newStmtFixture(t)
	l := f.line()
	out, pid := f.apply(t, l)
	require.Equal(t, domain.MatchSettled, out)
	require.Equal(t, f.payment.PaymentID, pid)

	p := f.state(t)
	require.Equal(t, domain.StatusSettled, p.Status)
	require.Equal(t, domain.FinalitySourceStatement, p.FinalitySource)
	require.Equal(t, domain.StatementMappingVersion, p.MappingVersion)
	require.False(t, p.HasOpenConflict)

	var cmd, bankRef, evRef, source, idem string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT command, bank_reference, evidence_reference, finality_source, idempotency_key
		FROM payment_finality_evidence WHERE payment_id = $1`, p.PaymentID).Scan(&cmd, &bankRef, &evRef, &source, &idem))
	require.Equal(t, domain.CommandConfirmSettlement, cmd)
	require.Equal(t, l.RawReference, bankRef)
	require.Equal(t, "bank-statement-line:"+l.StatementLineID, evRef)
	require.Equal(t, "STATEMENT", source)
	require.Equal(t, "statement-line:"+l.StatementLineID, idem)

	require.Contains(t, outboxTypes(t, f.tenant, p.PaymentID), "com.zoikosuite.banking.payment-execution-state.settled")

	// BNK-05's settlement-alias lookup finds a statement settlement by the bank's reference.
	aliases, err := testStore.LookupSettlementAliases(f.ctx, p.LegalEntityID, l.RawReference)
	require.NoError(t, err)
	require.Len(t, aliases, 1)
	require.Equal(t, p.PaymentID, aliases[0].PaymentID)

	// The same line again (redelivery, re-normalization) is a no-op.
	out, _ = f.apply(t, l)
	require.Equal(t, store.StatementDuplicate, out)
	require.Equal(t, 1, matchCount(t, f.tenant))
}

func TestStatementEvidence_MatchesByProviderReferenceToo(t *testing.T) {
	f := newStmtFixture(t)
	l := f.line()
	l.RawReference = f.subject.ProviderRef
	out, _ := f.apply(t, l)
	require.Equal(t, domain.MatchSettled, out)
}

func TestStatementEvidence_ConfirmsASettledPayment_ThenFlagsADuplicateDebit(t *testing.T) {
	f := newStmtFixture(t)
	_, _, _, err := testStore.ConfirmSettlement(f.ctx, f.payment.PaymentID, confirmSettlementRequest(), "reviewer-1", "idem-"+uuid.NewString(), "corr")
	require.NoError(t, err)

	out, _ := f.apply(t, f.line())
	require.Equal(t, domain.MatchConfirmed, out)
	p := f.state(t)
	require.Equal(t, "MANUAL_CONFIRMATION", p.FinalitySource, "a confirmation does not rewrite the finality basis")
	require.False(t, p.HasOpenConflict)

	// A second, different line for the same payment: the bank debited it twice.
	out, _ = f.apply(t, f.line())
	require.Equal(t, domain.MatchConflict, out)
	p = f.state(t)
	require.True(t, p.HasOpenConflict)
	require.Contains(t, p.ConflictReason, "duplicate debit")
	require.Equal(t, domain.StatusSettled, p.Status)

	// A third line while that exception is open is held, nothing more.
	out, _ = f.apply(t, f.line())
	require.Equal(t, domain.MatchHeld, out)
	require.Equal(t, 3, matchCount(t, f.tenant))
}

func TestStatementEvidence_MismatchRaisesAStatementConflict(t *testing.T) {
	cases := map[string]func(*domain.StatementTransaction){
		"amount":   func(l *domain.StatementTransaction) { l.Amount = "-1250.39" },
		"currency": func(l *domain.StatementTransaction) { l.Currency = "EUR" },
		"account":  func(l *domain.StatementTransaction) { l.BankAccountID = "acct-other" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newStmtFixture(t)
			l := f.line()
			mutate(&l)
			out, pid := f.apply(t, l)
			require.Equal(t, domain.MatchConflict, out)
			require.Equal(t, f.payment.PaymentID, pid)
			p := f.state(t)
			require.Equal(t, domain.StatusPrepared, p.Status, "a contradiction never settles")
			require.True(t, p.HasOpenConflict)
			require.Contains(t, p.ConflictReason, name)

			types := outboxTypes(t, f.tenant, p.PaymentID)
			require.Contains(t, types, "com.zoikosuite.banking.payment-execution-state.statement-conflict-raised")
			require.NotContains(t, types, "com.zoikosuite.banking.payment-execution-state.conflict-raised",
				"bank-reconciliation-svc's conflict feed names its own lines; it must not get banking-connector-svc's")

			var raw string
			require.NoError(t, testPool.QueryRow(context.Background(), `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
				WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = 'com.zoikosuite.banking.payment-execution-state.statement-conflict-raised'`,
				f.tenant, p.PaymentID).Scan(&raw))
			var env struct {
				Data map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal([]byte(raw), &env))
			require.Equal(t, l.StatementLineID, env.Data["bank_statement_line_id"])
			require.Equal(t, l.Amount, env.Data["statement_amount"])
			require.Equal(t, "2026-12-10", env.Data["statement_transaction_date"])
		})
	}
}

// The conflict the trigger used to make impossible: the bank shows the money left a REJECTED payment.
func TestStatementEvidence_DebitOnARejectedPayment_IsAConflict_AndCanBeClosedKeepingRejected(t *testing.T) {
	f := newStmtFixture(t)
	_, _, _, err := testStore.RecordRejection(f.ctx, f.payment.PaymentID, recordRejectionRequest(), "reviewer-1", "idem-"+uuid.NewString(), "corr")
	require.NoError(t, err)

	out, _ := f.apply(t, f.line())
	require.Equal(t, domain.MatchConflict, out)
	p := f.state(t)
	require.Equal(t, domain.StatusRejected, p.Status)
	require.Equal(t, "MANUAL_REJECTION", p.FinalitySource)
	require.True(t, p.HasOpenConflict)
	require.Contains(t, p.ConflictReason, "REJECTED")

	// Closing it keeping REJECTED keeps the finality basis too.
	p, err = testStore.ResolveConflict(f.ctx, f.payment.PaymentID, domain.ResolveConflictRequest{FinalStatus: domain.StatusRejected, Reason: "bank reversed the debit"}, "reviewer-2", "corr")
	require.NoError(t, err)
	require.Equal(t, domain.StatusRejected, p.Status)
	require.Equal(t, "MANUAL_REJECTION", p.FinalitySource)
	require.False(t, p.HasOpenConflict)

	// The trigger still freezes the status and finality basis of a terminal payment.
	_, err = testPool.Exec(context.Background(), `UPDATE payment_execution_states SET status = 'SETTLED' WHERE payment_id = $1`, p.PaymentID)
	require.Error(t, err)
	_, err = testPool.Exec(context.Background(), `UPDATE payment_execution_states SET finality_source = 'STATEMENT' WHERE payment_id = $1`, p.PaymentID)
	require.Error(t, err)
	// Resolving it to another status is still refused (SPEC_DEVIATIONS A11's remaining half).
	_, err = testPool.Exec(context.Background(), `UPDATE payment_execution_states SET has_open_conflict = true WHERE payment_id = $1`, p.PaymentID)
	require.NoError(t, err)
	_, err = testStore.ResolveConflict(f.ctx, f.payment.PaymentID, domain.ResolveConflictRequest{FinalStatus: domain.StatusSettled, Reason: "x"}, "reviewer-2", "corr")
	require.ErrorIs(t, err, domain.ErrInvalidTransition)
}

func TestStatementEvidence_NoMatchUnlinkedAmbiguous(t *testing.T) {
	f := newStmtFixture(t)

	// An unknown reference is not ours: nothing written.
	l := f.line()
	l.RawReference = "SALARY-OR-ANYTHING"
	out, _ := f.apply(t, l)
	require.Equal(t, store.StatementNoMatch, out)
	// Another legal entity's line never matches this one's attempt.
	l = f.line()
	l.LegalEntityID = uuid.NewString()
	out, _ = f.apply(t, l)
	require.Equal(t, store.StatementNoMatch, out)
	// An empty reference never matches an attempt with an empty reference field.
	l = f.line()
	l.RawReference = "  "
	out, _ = f.apply(t, l)
	require.Equal(t, store.StatementNoMatch, out)
	require.Equal(t, 0, matchCount(t, f.tenant))

	// A subject whose payment was never recorded: UNLINKED, kept.
	orphan := domain.AttemptSubject{TenantID: f.tenant, AttemptID: "att-orphan", LegalEntityID: f.payment.LegalEntityID, SourceReference: "src-orphan",
		EndToEndID: "e2e-orphan", Amount: "5", Currency: "GBP", PayerAccountRef: "acct-1"}
	require.NoError(t, testStore.RecordAttemptSubject(f.ctx, orphan))
	l = f.line()
	l.RawReference = "e2e-orphan"
	out, pid := f.apply(t, l)
	require.Equal(t, domain.MatchUnlinked, out)
	require.Empty(t, pid)

	// The orphan has no provider reference: an empty line reference must not match that empty field.
	for _, ref := range []string{"", " "} {
		l = f.line()
		l.RawReference = ref
		out, _ = f.apply(t, l)
		require.Equal(t, store.StatementNoMatch, out, "reference %q", ref)
	}

	// Two attempts sharing a reference: AMBIGUOUS, nothing settled.
	for _, a := range []string{"att-x1", "att-x2"} {
		require.NoError(t, testStore.RecordAttemptSubject(f.ctx, domain.AttemptSubject{TenantID: f.tenant, AttemptID: a, LegalEntityID: f.payment.LegalEntityID,
			SourceReference: f.subject.SourceReference, EndToEndID: "e2e-shared", Amount: "1250.4", Currency: "GBP", PayerAccountRef: f.subject.PayerAccountRef}))
	}
	l = f.line()
	l.RawReference = "e2e-shared"
	out, _ = f.apply(t, l)
	require.Equal(t, domain.MatchAmbiguous, out)
	require.Equal(t, domain.StatusPrepared, f.state(t).Status)
	require.Equal(t, 2, matchCount(t, f.tenant))
}

func TestStatementEvidence_TenantIsolation(t *testing.T) {
	f := newStmtFixture(t)
	other := uuid.NewString()
	l := f.line()
	l.TenantID = other
	out, _, err := testStore.ApplyStatementTransaction(middleware.WithTenant(context.Background(), other), l, "corr")
	require.NoError(t, err)
	require.Equal(t, store.StatementNoMatch, out, "another tenant's line never reaches this tenant's payment")
	require.Equal(t, domain.StatusPrepared, f.state(t).Status)
}

func TestStatementEvidence_SubjectRules(t *testing.T) {
	f := newStmtFixture(t)
	// A repeat is a no-op, even with different facts: the first subject stands.
	again := f.subject
	again.Amount = "1"
	require.NoError(t, testStore.RecordAttemptSubject(f.ctx, again))
	var amount string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT amount::text FROM payment_attempt_subjects WHERE tenant_id = $1 AND attempt_id = $2`,
		f.tenant, f.subject.AttemptID).Scan(&amount))
	require.Equal(t, "1250.4000", amount)

	// More than four decimals is kept exactly, never rounded.
	precise := f.subject
	precise.AttemptID, precise.Amount = "att-precise", "0.00001"
	require.NoError(t, testStore.RecordAttemptSubject(f.ctx, precise))
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT amount::text FROM payment_attempt_subjects WHERE tenant_id = $1 AND attempt_id = 'att-precise'`,
		f.tenant).Scan(&amount))
	require.Equal(t, "0.00001", amount)

	bad := []func(*domain.AttemptSubject){
		func(s *domain.AttemptSubject) { s.Amount = "0" },
		func(s *domain.AttemptSubject) { s.Amount = "-5" },
		func(s *domain.AttemptSubject) { s.Amount = "abc" },
		func(s *domain.AttemptSubject) { s.LegalEntityID = "le-1" },
		func(s *domain.AttemptSubject) { s.EndToEndID, s.ProviderRef = "", "" },
		func(s *domain.AttemptSubject) { s.Currency = "" },
	}
	for i, mutate := range bad {
		s := f.subject
		s.AttemptID = "att-bad-" + uuid.NewString()
		mutate(&s)
		require.ErrorIs(t, testStore.RecordAttemptSubject(f.ctx, s), domain.ErrInvalidSubject, "case %d", i)
	}

	// The tables are append-only.
	_, err := testPool.Exec(context.Background(), `UPDATE payment_attempt_subjects SET amount = 2 WHERE tenant_id = $1`, f.tenant)
	require.Error(t, err)
	f.apply(t, f.line())
	_, err = testPool.Exec(context.Background(), `DELETE FROM statement_payment_matches WHERE tenant_id = $1`, f.tenant)
	require.Error(t, err)
}

func TestStatementEvidence_InvalidLineIsNotAnOutage(t *testing.T) {
	f := newStmtFixture(t)
	l := f.line()
	l.Amount = "abc" // the handler refuses this first; the store must not take it for an outage either
	_, _, err := testStore.ApplyStatementTransaction(f.ctx, l, "corr")
	require.ErrorIs(t, err, domain.ErrInvalidSubject)
	require.NotErrorIs(t, err, domain.ErrStoreUnavailable)
	// Everything rolled back: no exception raised, nothing recorded.
	require.False(t, f.state(t).HasOpenConflict)
	require.Equal(t, 0, matchCount(t, f.tenant))

	// A legal entity that is not a UUID is refused as invalid, not retried.
	l = f.line()
	l.LegalEntityID = "not-a-uuid"
	_, _, err = testStore.ApplyStatementTransaction(f.ctx, l, "corr")
	require.ErrorIs(t, err, domain.ErrInvalidSubject)
}

// Two deliveries of the same line at once: exactly one decides it.
func TestStatementEvidence_ConcurrentRedelivery(t *testing.T) {
	f := newStmtFixture(t)
	l := f.line()
	var wg sync.WaitGroup
	outs := make([]string, 6)
	errs := make([]error, 6)
	for i := range outs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outs[i], _, errs[i] = testStore.ApplyStatementTransaction(f.ctx, l, "corr")
		}(i)
	}
	wg.Wait()
	settled := 0
	for i := range outs {
		require.NoError(t, errs[i])
		if outs[i] == domain.MatchSettled {
			settled++
		} else {
			require.Equal(t, store.StatementDuplicate, outs[i])
		}
	}
	require.Equal(t, 1, settled)
	var n int
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT count(*) FROM payment_finality_evidence WHERE payment_id = $1`, f.payment.PaymentID).Scan(&n))
	require.Equal(t, 1, n)
}

// Two different lines for one payment at once: one settles, the other is a duplicate-debit conflict.
func TestStatementEvidence_ConcurrentDifferentLines(t *testing.T) {
	f := newStmtFixture(t)
	a, b := f.line(), f.line()
	var wg sync.WaitGroup
	var outA, outB string
	var errA, errB error
	wg.Add(2)
	go func() { defer wg.Done(); outA, _, errA = testStore.ApplyStatementTransaction(f.ctx, a, "corr") }()
	go func() { defer wg.Done(); outB, _, errB = testStore.ApplyStatementTransaction(f.ctx, b, "corr") }()
	wg.Wait()
	require.NoError(t, errA)
	require.NoError(t, errB)
	require.ElementsMatch(t, []string{domain.MatchSettled, domain.MatchConflict}, []string{outA, outB})
}
