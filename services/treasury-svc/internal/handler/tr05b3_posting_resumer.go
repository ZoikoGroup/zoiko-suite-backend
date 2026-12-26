package handler

// Tracker TR-05b3 (CTO directive ZS-FIN-CTO-003 Q12, ZS-FIN-CTO-002 T8; SPEC_DEVIATIONS B51): what the posting resumer
// (internal/postingresumer) asks of the handler. The same steps a person's Execute and correct take, run as treasury's
// own workload and only for a tenant on it: the resumer has no person whose principal it could forward.

import (
	"context"
	"fmt"
	"strings"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// ResumeTransferPosting posts, pairs and completes a settled cross-entity transfer, as Execute would after settlement,
// with the transfer's lineage and no accountable person (B50 3); its ledger-posted and intercompany-paired events name
// domain.PostingResumerActor. nil when the transfer is COMPLETED or has nothing left to post (it moved on meanwhile);
// otherwise what stopped it, for domain.ClassifyResume. It never submits a payment: only a settled transfer is resumed.
func (h *Handler) ResumeTransferPosting(ctx context.Context, tenantID, transferID string) error {
	ctx = svcmiddleware.WithTenant(ctx, tenantID)
	if h.transferClients.TransferPostingIdentity(tenantID) != domain.CorrectionIdentityWorkload {
		return domain.ErrResumeNeedsWorkload
	}
	transfer, err := h.store.GetTreasuryTransfer(ctx, tenantID, transferID)
	if err != nil {
		return err
	}
	if !domain.PostingOutstanding(transfer) {
		return nil
	}
	src, err := h.resumerAccount(ctx, transfer.SourceBankAccountID)
	if err != nil {
		return err
	}
	tgt, err := h.resumerAccount(ctx, transfer.TargetBankAccountID)
	if err != nil {
		return err
	}
	// As Execute: the accounts' entities, not the stored flag, decide the saga.
	if (src.LegalEntityID != tgt.LegalEntityID) != transfer.IsCrossEntity {
		return domain.ErrCrossEntityClassificationMismatch
	}
	correlationID := transfer.CorrelationID
	if correlationID == "" {
		correlationID = transfer.TransferID
	}
	transfer, err = h.advanceCrossEntity(ctx, tenantID, domain.PostingResumerActor, correlationID, transfer, src, tgt)
	if err != nil {
		return err
	}
	if transfer.Status != domain.TransferCompleted {
		return fmt.Errorf("%w: transfer %s is %s", domain.ErrPostingNotCompleted, transfer.TransferID, transfer.Status)
	}
	return nil
}

func (h *Handler) resumerAccount(ctx context.Context, id string) (*domain.BankAccount, error) {
	acct, err := h.store.GetBankAccount(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("%w: bank account %s: %v", domain.ErrStoreUnavailable, id, err)
	}
	if acct == nil {
		return nil, fmt.Errorf("%w: %s", domain.ErrBankAccountNotFound, id)
	}
	return acct, nil
}

// RetryReturnCorrection runs a return's correction again, in accountableActor's name, when it is pending on an outage
// (domain.ReturnPendingRetryable). The person is the one who last ran it (correction_accountable_by): they decided the
// correction; the resumer only repeats it once the outage clears. They must still hold TREASURY_RETURN_CORRECT on the
// paying entity, asked of authorization-svc now (a person whose grant was withdrawn is not acted for). The attempt is
// recorded as made by domain.PostingResumerActor and accountable to that person. The return as it now stands, or what
// stopped the retry before an attempt (no person, a forwarding tenant, the person's authorization).
func (h *Handler) RetryReturnCorrection(ctx context.Context, tenantID, transferID, returnID, accountableActor string) (*domain.TransferReturn, error) {
	if h.returnCorrections == nil || h.returnCorrectionClients == nil {
		return nil, fmt.Errorf("%w: transfer return corrections are not configured", domain.ErrStoreUnavailable)
	}
	ctx = svcmiddleware.WithTenant(ctx, tenantID)
	if strings.TrimSpace(accountableActor) == "" || domain.IsSystemActor(accountableActor) {
		return nil, domain.ErrNoAccountableActor
	}
	if h.returnCorrectionClients.ReturnCorrectionIdentity(tenantID) != domain.CorrectionIdentityWorkload {
		return nil, domain.ErrResumeNeedsWorkload
	}
	t, ret, err := h.returnCorrections.GetTransferReturn(ctx, tenantID, transferID, returnID)
	if err != nil {
		return nil, err
	}
	if ret.Status != domain.ReturnCorrectionPending || !domain.ReturnPendingRetryable(ret.CorrectionPendingReason) {
		// Reconciled, or waiting for a person: nothing for the resumer to do (the queue already says which).
		return ret, nil
	}
	// The return's entity is the paying entity (database guard, migration 000031), the one CorrectTransferReturn
	// authorizes on.
	if err := h.authz.CheckAllowed(ctx, accountableActor, ret.LegalEntityID, actionCorrectReturn); err != nil {
		return nil, err
	}
	o := h.attemptReturnCorrection(ctx, tenantID, accountableActor, domain.ReturnCorrectionRef(ret.ReturnID), t, ret)
	o.ActorPrincipalID, o.AccountableActorID = domain.PostingResumerActor, accountableActor
	return h.returnCorrections.RecordReturnCorrectionOutcome(ctx, o)
}
