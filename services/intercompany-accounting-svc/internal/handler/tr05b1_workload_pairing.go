package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
	"zoiko.io/intercompany-accounting-svc/internal/workload"
)

// What a workload may pair (tracker TR-05b1; CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B19).
//
// treasury-svc pairs a settled cross-entity transfer's journal without a person pressing a button (its resumer,
// TR-05b3). The workload port admits it to POST /v1/intercompany/entries (B18's port); here it is checked
// independently of the caller:
//
//   - entities: the workload action INTERCOMPANY_TREASURY_TRANSFER_PAIR on both the source and the target entity, in
//     the envelope's tenant (a person needs INTERCOMPANY_ENTRY_CREATE on the source entity, as before);
//   - journal: general-ledger-svc says an accounting event posted it (source_execution_kind EVENT, GL B36) under a
//     transfer's id (a canonical UUID), it is not a correction, and it is the source entity's; a manual journal, even
//     one carrying a source id, is not the workload's ("reject ... manual journal access");
//   - replay: a pair already recorded for the journal is the workload's answer only when it pairs the same entities,
//     amount and currency; anything else is a conflict, so the workload cannot read another pair by naming its journal;
//   - writer: the pair records the workload that created it (created_by_workload, migration 000014).

// actionTreasuryTransferPair is the workload action (access-control 000084).
const actionTreasuryTransferPair = "INTERCOMPANY_TREASURY_TRANSFER_PAIR"

// eventExecution is general-ledger-svc's source_execution_kind for a journal an accounting event posted.
const eventExecution = "EVENT"

func canonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// workloadOf is the workload a request came from, nil for a person.
func workloadOf(ctx context.Context) *string {
	if c, ok := workload.FromContext(ctx); ok {
		return &c.Workload
	}
	return nil
}

// authorizeEntryCreate authorizes POST /v1/intercompany/entries. It writes the refusal and returns false.
func (h *Handler) authorizeEntryCreate(w http.ResponseWriter, r *http.Request, principalID string, req domain.CreateEntryRequest) bool {
	ctx := r.Context()
	if _, ok := workload.FromContext(ctx); !ok {
		if err := h.authz.CheckAllowed(ctx, principalID, req.SourceLegalEntityID, actionCreateEntry); err != nil {
			h.writeAuthzErr(w, err)
			return false
		}
		return true
	}
	for _, entity := range []string{req.SourceLegalEntityID, req.TargetLegalEntityID} {
		if err := h.authz.CheckAllowed(ctx, principalID, entity, actionTreasuryTransferPair); err != nil {
			h.writeAuthzErr(w, err)
			return false
		}
	}
	return true
}

// workloadEntryReplayRefused reports whether a workload must not be answered with the pair already recorded for the
// journal: one pairing other entities, another amount or another currency.
func workloadEntryReplayRefused(ctx context.Context, existing *domain.IntercompanyEntry, req domain.CreateEntryRequest, amount domain.Decimal) bool {
	if _, ok := workload.FromContext(ctx); !ok {
		return false
	}
	was, err1 := existing.Amount.Rat()
	now, err2 := amount.Rat()
	return err1 != nil || err2 != nil || was.Cmp(now) != 0 ||
		existing.SourceLegalEntityID != req.SourceLegalEntityID || existing.TargetLegalEntityID != req.TargetLegalEntityID ||
		existing.CurrencyCode != req.CurrencyCode
}

// workloadJournalPairable applies the journal rule to a workload's new pair (a person's is unchanged). It writes the
// refusal and returns false.
func (h *Handler) workloadJournalPairable(w http.ResponseWriter, r *http.Request, tenantID string, req domain.CreateEntryRequest) bool {
	if _, ok := workload.FromContext(r.Context()); !ok {
		return true
	}
	j, err := h.ledger.GetJournal(r.Context(), tenantID, req.SourceJournalID)
	switch {
	case errors.Is(err, domain.ErrEntryNotFound):
		writeError(w, http.StatusForbidden, "workload_scope", "a workload pairs only a journal an accounting event posted")
		return false
	case err != nil:
		h.log.Error("workload pairing: the source journal could not be read from general-ledger-svc")
		writeError(w, http.StatusServiceUnavailable, "gl_query_failed", err.Error())
		return false
	case j.SourceExecutionKind != eventExecution || j.SourceEventID == nil || !canonicalUUID(*j.SourceEventID) ||
		j.CorrectionOfJournalID != nil || j.LegalEntityID != req.SourceLegalEntityID:
		writeError(w, http.StatusForbidden, "workload_scope",
			"a workload pairs only a transfer's journal: posted by an accounting event under the transfer's id, not a correction, the source entity's")
		return false
	}
	return true
}
