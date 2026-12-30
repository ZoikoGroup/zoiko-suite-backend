package handler_test

// Tracker TR-05b3 (CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B51): what the posting resumer runs. A settled
// transfer is posted, paired and completed exactly as Execute would, as treasury's workload and in the resumer's name; a
// return pending on an outage is corrected again in the name of the person who ran it, once they are authorized again.
// Nothing runs for a tenant still forwarding a person's principal.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// tenantCheckingStore is the mock store, refusing an account read outside the transfer's tenant (a background job
// has no request to carry it) and, when stuck, leaving a paired transfer uncompleted.
type tenantCheckingStore struct {
	*mockStore
	tenants []string
	stuck   bool
}

func (s *tenantCheckingStore) GetBankAccount(ctx context.Context, id string) (*domain.BankAccount, error) {
	s.tenants = append(s.tenants, svcmiddleware.TenantFromContext(ctx))
	return s.mockStore.GetBankAccount(ctx, id)
}

func (s *tenantCheckingStore) CompleteSettledTransfer(ctx context.Context, tenantID, transferID string) (*domain.TreasuryTransfer, error) {
	if s.stuck {
		return s.transfers[transferID], nil
	}
	return s.mockStore.CompleteSettledTransfer(ctx, tenantID, transferID)
}

func tr05b3Resumer(s *mockStore, identity string) (*handler.Handler, *tenantCheckingStore, *workloadTransferClients) {
	ts := &tenantCheckingStore{mockStore: s}
	tc := &workloadTransferClients{identity: identity}
	h := newTestHandler(ts, &mockAuthz{allowed: true}, &mockClients{}, tc, nil, zap.NewNop(), defaultMockCurrency()).WithTransferLegs(tr05b2Legs())
	return h, ts, tc
}

func TestTR05b3_TheResumerPostsPairsAndCompletesASettledTransfer(t *testing.T) {
	s := newMockStore()
	tr05b2Settled(s)
	h, ts, tc := tr05b3Resumer(s, domain.CorrectionIdentityWorkload)
	if err := h.ResumeTransferPosting(context.Background(), "tenant-abc", "t1"); err != nil {
		t.Fatal(err)
	}
	if s.transfers["t1"].Status != domain.TransferCompleted || len(tc.journals) != 1 || len(tc.pairings) != 1 || tc.payments != 0 {
		t.Fatalf("status %s journals %v pairings %v payments %d", s.transfers["t1"].Status, tc.journals, tc.pairings, tc.payments)
	}
	if got := strings.Join(s.stepActors, ","); got != "ledger-posted:"+domain.PostingResumerActor+",intercompany-paired:"+domain.PostingResumerActor {
		t.Fatalf("step actors %s", got)
	}
	// The journal carries the transfer's people and evidence, never the resumer.
	if l := tc.lineages[0]; l == nil || len(l.Authorizations) != 4 || strings.Contains(fmt.Sprint(l), "system:") {
		t.Fatalf("lineage %+v", l)
	}
	if fmt.Sprint(ts.tenants) != "[tenant-abc tenant-abc]" {
		t.Fatalf("accounts read under tenants %v", ts.tenants)
	}
	// Run again: nothing is left, nothing is called.
	if err := h.ResumeTransferPosting(context.Background(), "tenant-abc", "t1"); err != nil || len(tc.journals) != 1 {
		t.Fatalf("again: %v, journals %v", err, tc.journals)
	}
}

// A transfer posted (or paired) by a person meanwhile is taken from where it is.
func TestTR05b3_TheResumerTakesOverFromWhereTheTransferIs(t *testing.T) {
	s := newMockStore()
	tr := tr05b2Settled(s)
	tr.Status, tr.SourceJournalID = domain.TransferLedgerPosted, "j-person"
	h, _, tc := tr05b3Resumer(s, domain.CorrectionIdentityWorkload)
	if err := h.ResumeTransferPosting(context.Background(), "tenant-abc", "t1"); err != nil {
		t.Fatal(err)
	}
	if len(tc.journals) != 0 || fmt.Sprint(tc.pairings) != "[j-person]" || tr.Status != domain.TransferCompleted {
		t.Fatalf("journals %v pairings %v status %s", tc.journals, tc.pairings, tr.Status)
	}
}

func TestTR05b3_NothingIsResumedForAForwardingTenant(t *testing.T) {
	s := newMockStore()
	tr05b2Settled(s)
	h, ts, tc := tr05b3Resumer(s, domain.CorrectionIdentityForwarded)
	err := h.ResumeTransferPosting(context.Background(), "tenant-abc", "t1")
	if !errors.Is(err, domain.ErrResumeNeedsWorkload) || len(tc.journals)+len(tc.pairings) != 0 || len(ts.tenants) != 0 ||
		s.transfers["t1"].Status != domain.TransferSubmitted {
		t.Fatalf("%v, journals %v pairings %v", err, tc.journals, tc.pairings)
	}
}

// Work with nothing left to post is finished, not failed: completed, not yet settled, not cross-entity, or gone.
func TestTR05b3_NothingLeftToPostIsNotAFailure(t *testing.T) {
	for name, mod := range map[string]func(*domain.TreasuryTransfer){
		"completed":          func(tr *domain.TreasuryTransfer) { tr.Status = domain.TransferCompleted },
		"returned":           func(tr *domain.TreasuryTransfer) { tr.Status = domain.TransferReturned },
		"not settled":        func(tr *domain.TreasuryTransfer) { tr.SettledAt = nil },
		"same-entity":        func(tr *domain.TreasuryTransfer) { tr.IsCrossEntity = false },
		"approved, unsent":   func(tr *domain.TreasuryTransfer) { tr.Status = domain.TransferApproved },
		"authorized, unsent": func(tr *domain.TreasuryTransfer) { tr.Status = domain.TransferAuthorized },
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			mod(tr05b2Settled(s))
			h, ts, tc := tr05b3Resumer(s, domain.CorrectionIdentityWorkload)
			if err := h.ResumeTransferPosting(context.Background(), "tenant-abc", "t1"); err != nil {
				t.Fatal(err)
			}
			if len(tc.journals)+len(tc.pairings)+tc.payments != 0 || len(ts.tenants) != 0 {
				t.Fatalf("calls: journals %v pairings %v payments %d accounts %v", tc.journals, tc.pairings, tc.payments, ts.tenants)
			}
		})
	}
	s := newMockStore()
	h, _, _ := tr05b3Resumer(s, domain.CorrectionIdentityWorkload)
	if err := h.ResumeTransferPosting(context.Background(), "tenant-abc", "gone"); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("a missing transfer: %v", err)
	}
}

// What stops a resume leaves the transfer where it was and says why.
func TestTR05b3_WhatStopsAResumeHoldsTheTransfer(t *testing.T) {
	for name, c := range map[string]struct {
		setup  func(*mockStore, *tenantCheckingStore, *workloadTransferClients)
		want   error
		status string
	}{
		"the ledger refuses": {func(_ *mockStore, _ *tenantCheckingStore, tc *workloadTransferClients) {
			tc.postErr = fmt.Errorf("%w: 403 workload_scope", domain.ErrTransferLedgerRefused)
		}, domain.ErrTransferLedgerRefused, domain.TransferSubmitted},
		"intercompany refuses": {func(_ *mockStore, _ *tenantCheckingStore, tc *workloadTransferClients) {
			tc.pairErr = fmt.Errorf("%w: 403", domain.ErrTransferIntercompanyRefused)
		}, domain.ErrTransferIntercompanyRefused, domain.TransferLedgerPosted},
		"the accounts disagree with the flag": {func(s *mockStore, _ *tenantCheckingStore, _ *workloadTransferClients) {
			s.bankAccounts["tgt-2"].LegalEntityID = "ent-123"
		}, domain.ErrCrossEntityClassificationMismatch, domain.TransferSubmitted},
		"the source account is gone": {func(s *mockStore, _ *tenantCheckingStore, _ *workloadTransferClients) {
			delete(s.bankAccounts, "src-1")
		}, domain.ErrBankAccountNotFound, domain.TransferSubmitted},
		"the target account is gone": {func(s *mockStore, _ *tenantCheckingStore, _ *workloadTransferClients) {
			delete(s.bankAccounts, "tgt-2")
		}, domain.ErrBankAccountNotFound, domain.TransferSubmitted},
		"the store fails": {func(s *mockStore, _ *tenantCheckingStore, _ *workloadTransferClients) {
			s.getErr = errors.New("connection reset")
		}, domain.ErrStoreUnavailable, domain.TransferSubmitted},
		"the steps run and it is not completed": {func(_ *mockStore, ts *tenantCheckingStore, _ *workloadTransferClients) {
			ts.stuck = true
		}, domain.ErrPostingNotCompleted, domain.TransferIntercompanyPaired},
	} {
		t.Run(name, func(t *testing.T) {
			s := newMockStore()
			tr05b2Settled(s)
			h, ts, tc := tr05b3Resumer(s, domain.CorrectionIdentityWorkload)
			c.setup(s, ts, tc)
			err := h.ResumeTransferPosting(context.Background(), "tenant-abc", "t1")
			if !errors.Is(err, c.want) || s.transfers["t1"].Status != c.status {
				t.Fatalf("%v, status %s", err, s.transfers["t1"].Status)
			}
		})
	}
}

func tr05b3Return(t *testing.T, identity, reason string) (*handler.Handler, *tr05d3Fixture) {
	t.Helper()
	f := tr05d3Setup(t, false)
	f.c.identity = identity
	if reason != "" {
		f.rs.ret.Status, f.rs.ret.CorrectionPendingReason, f.rs.ret.CorrectionAttempts = domain.ReturnCorrectionPending, reason, 1
	}
	h := newTestHandler(f.s, f.az, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), realISOMinorUnits()).WithReturnCorrections(f.rs, f.c)
	return h, f
}

// The retry is the person's correction: authorized again for them, sent naming them, recorded as the resumer's attempt
// accountable to them.
func TestTR05b3_AReturnIsRetriedInItsPersonsName(t *testing.T) {
	h, f := tr05b3Return(t, domain.CorrectionIdentityWorkload, domain.PendingGLUnavailable)
	out, err := h.RetryReturnCorrection(context.Background(), "tenant-abc", "tr-1", "ret-1", "controller-1")
	if err != nil || out.Status != domain.ReturnReconciled {
		t.Fatalf("%+v %v", out, err)
	}
	if fmt.Sprint(f.az.checks) != "[controller-1|ent-a|TREASURY_RETURN_CORRECT]" {
		t.Fatalf("authorization %v", f.az.checks)
	}
	if len(f.c.principals) != 1 || !f.c.principals["controller-1"] {
		t.Fatalf("named downstream %v", f.c.principals)
	}
	o := f.rs.outcomes[0]
	if o.ActorPrincipalID != domain.PostingResumerActor || o.AccountableActorID != "controller-1" || o.Accountable() != "controller-1" ||
		o.CorrectionIdentity != domain.CorrectionIdentityWorkload || o.TenantID != "tenant-abc" {
		t.Fatalf("outcome %+v", o)
	}
	// Failing again is recorded the same way, pending.
	h, f = tr05b3Return(t, domain.CorrectionIdentityWorkload, domain.PendingWorkloadIdentityUnavailable)
	f.c.postErr = fmt.Errorf("%w: identity-context", domain.ErrWorkloadIdentityUnavailable)
	out, err = h.RetryReturnCorrection(context.Background(), "tenant-abc", "tr-1", "ret-1", "controller-1")
	if err != nil || out.Status != domain.ReturnCorrectionPending || out.CorrectionPendingReason != domain.PendingWorkloadIdentityUnavailable ||
		f.rs.outcomes[0].ActorPrincipalID != domain.PostingResumerActor {
		t.Fatalf("%+v %v %+v", out, err, f.rs.outcomes)
	}
}

func TestTR05b3_AReturnIsNotRetriedWithoutItsPersonOrTheWorkload(t *testing.T) {
	for name, c := range map[string]struct {
		identity, reason, actor string
		deny                    bool
		status                  string
		want                    error
	}{
		"a forwarding tenant":       {domain.CorrectionIdentityForwarded, domain.PendingGLUnavailable, "controller-1", false, "", domain.ErrResumeNeedsWorkload},
		"no person":                 {domain.CorrectionIdentityWorkload, domain.PendingGLUnavailable, " ", false, "", domain.ErrNoAccountableActor},
		"a system actor":            {domain.CorrectionIdentityWorkload, domain.PendingGLUnavailable, "system:other", false, "", domain.ErrNoAccountableActor},
		"the person may not":        {domain.CorrectionIdentityWorkload, domain.PendingGLUnavailable, "controller-1", true, "", domain.ErrAuthorizationDenied},
		"a reason a person handles": {domain.CorrectionIdentityWorkload, domain.PendingPeriodClosed, "controller-1", false, domain.ReturnCorrectionPending, nil},
		"a refusal":                 {domain.CorrectionIdentityWorkload, domain.PendingGLRefused, "controller-1", false, domain.ReturnCorrectionPending, nil},
		"verified, never attempted": {domain.CorrectionIdentityWorkload, "", "controller-1", false, domain.ReturnVerified, nil},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := tr05b3Return(t, c.identity, c.reason)
			if c.deny {
				f.az.deny["ent-a"] = true
			}
			out, err := h.RetryReturnCorrection(context.Background(), "tenant-abc", "tr-1", "ret-1", c.actor)
			if !errors.Is(err, c.want) || (c.want == nil && out.Status != c.status) {
				t.Fatalf("%+v %v", out, err)
			}
			if len(f.c.calls) != 0 || len(f.rs.outcomes) != 0 {
				t.Fatalf("calls %v outcomes %v", f.c.calls, f.rs.outcomes)
			}
			if c.want != domain.ErrAuthorizationDenied && c.want != nil && len(f.az.checks) != 0 {
				t.Fatalf("authorized before refusing: %v", f.az.checks)
			}
		})
	}
	h, f := tr05b3Return(t, domain.CorrectionIdentityWorkload, domain.PendingGLUnavailable)
	f.rs.ret.Status, f.rs.ret.CorrectionPendingReason = domain.ReturnReconciled, ""
	if out, err := h.RetryReturnCorrection(context.Background(), "tenant-abc", "tr-1", "ret-1", "controller-1"); err != nil ||
		out.Status != domain.ReturnReconciled || len(f.rs.outcomes) != 0 {
		t.Fatalf("reconciled meanwhile: %+v %v", out, err)
	}
	if _, err := h.RetryReturnCorrection(context.Background(), "tenant-abc", "tr-1", "ret-other", "controller-1"); !errors.Is(err, domain.ErrTransferReturnNotFound) {
		t.Fatalf("an unknown return: %v", err)
	}
	unwired := newTestHandler(newMockStore(), f.az, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), realISOMinorUnits())
	if _, err := unwired.RetryReturnCorrection(context.Background(), "tenant-abc", "tr-1", "ret-1", "controller-1"); err == nil {
		t.Fatal("retried with corrections not configured")
	}
}
