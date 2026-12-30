package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/workload"
)

// The one ordinary event a workload may post (tracker TR-05b1; CTO directive ZS-FIN-CTO-003 Q12; SPEC_DEVIATIONS B36).
//
// treasury-svc posts a settled cross-entity transfer's journal without a person pressing a button (its resumer,
// TR-05b3). The workload port admits it as before (B35); here it is checked independently of the caller:
//
//   - entity: the workload action GL_TREASURY_TRANSFER_POST on the entity, in the envelope's tenant;
//   - what: exactly the transfer's two lines, a credit to TREASURY_TRANSFER_SOURCE and a debit to
//     TREASURY_TRANSFER_TARGET of the same amount, nothing else (no other mapping key, no third line); never a
//     soft-close override (a closed period is the Controller's, Q11);
//   - source event: the transfer's id, a canonical UUID: the same source event a person's posting of the same
//     transfer uses, so a journal already posted for it (by a person, or by an earlier attempt whose answer was lost)
//     is returned, never posted twice. A workload that finds an execution under that source gets it back only when
//     the execution posted the same transfer journal (same entity, currency, keys and amount); anything else is a
//     conflict, so the workload cannot read another source's posting by naming its id;
//   - lineage: who authorized what the posting carries out and the evidence it rests on, required and recorded with
//     the execution (Q12: "system-generated settlement records provider evidence and authorization lineage").

// actionTreasuryTransferPost is the workload action (access-control 000083).
const actionTreasuryTransferPost = "GL_TREASURY_TRANSFER_POST"

// workloadEventShape is the only ordinary event a workload posts: a credit to one mapping key and a debit to another,
// of the same amount.
type workloadEventShape struct {
	creditKey, debitKey string
}

var workloadEvents = map[string]workloadEventShape{
	"treasury-svc": {creditKey: "TREASURY_TRANSFER_SOURCE", debitKey: "TREASURY_TRANSFER_TARGET"},
}

// workloadReturnSource reports whether sourceEventID is in the namespace of the workload's corrections (B35).
func workloadReturnSource(caller workload.Caller, sourceEventID string) bool {
	prefix := workloadSourcePrefixes[caller.Workload]
	return prefix != "" && strings.HasPrefix(sourceEventID, prefix)
}

func canonicalUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == s
}

// amount reports the shape's amount when lines are exactly its two lines.
func (sh workloadEventShape) amount(lines []domain.PostingEventLineInput) (domain.Amount, bool) {
	if len(lines) != 2 {
		return "", false
	}
	var credit, debit *domain.PostingEventLineInput
	for i := range lines {
		l := &lines[i]
		if l.MappingKey == nil || l.CorrectsLineID != nil {
			return "", false
		}
		switch {
		case *l.MappingKey == sh.creditKey && credit == nil && l.DebitAmount.IsZero() && l.CreditAmount.Sign() > 0:
			credit = l
		case *l.MappingKey == sh.debitKey && debit == nil && l.CreditAmount.IsZero() && l.DebitAmount.Sign() > 0:
			debit = l
		default:
			return "", false
		}
	}
	if credit == nil || debit == nil || credit.CreditAmount.Rat().Cmp(debit.DebitAmount.Rat()) != 0 {
		return "", false
	}
	return credit.CreditAmount, true
}

// authorizeWorkloadEvent applies the rules above to a workload's ordinary event. It writes the refusal and returns
// false.
func (h *Handler) authorizeWorkloadEvent(w http.ResponseWriter, r *http.Request, caller workload.Caller, principalID string, req domain.PostAccountingEventRequest) bool {
	shape, ok := workloadEvents[caller.Workload]
	if !ok {
		writeError(w, http.StatusForbidden, "workload_scope", "this workload posts linked corrections only")
		return false
	}
	if req.OverrideSoftClose {
		writeError(w, http.StatusForbidden, "workload_scope", "a workload never overrides a soft close; a closed period is the Controller's decision")
		return false
	}
	if _, ok := shape.amount(req.Lines); !ok {
		writeError(w, http.StatusForbidden, "workload_scope",
			"this workload posts only its transfer's two lines: a credit to "+shape.creditKey+" and a debit to "+shape.debitKey+" of the same amount")
		return false
	}
	if !canonicalUUID(req.SourceEventID) {
		writeError(w, http.StatusForbidden, "workload_source", "this workload posts a transfer's journal only under the transfer's id (a UUID)")
		return false
	}
	if !domain.ValidPostingLineage(req.Lineage) {
		writeError(w, http.StatusBadRequest, "invalid_lineage", domain.ErrLineageInvalid.Error())
		return false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionTreasuryTransferPost); err != nil {
		h.writeAuthzErr(w, err)
		return false
	}
	return true
}

// workloadMayReplay reports whether a workload's ordinary event may be answered with the execution already recorded
// under its source event: only one that posted the same transfer journal.
func workloadMayReplay(caller workload.Caller, existing *domain.PostingExecution, req domain.PostAccountingEventRequest) bool {
	shape, ok := workloadEvents[caller.Workload]
	if !ok || existing.Kind != domain.PostingExecutionKindEvent || len(existing.RequestPayload) == 0 ||
		existing.LegalEntityID != req.LegalEntityID {
		return false
	}
	var prior domain.PostAccountingEventRequest
	if err := json.Unmarshal(existing.RequestPayload, &prior); err != nil || prior.Correction != nil ||
		prior.LegalEntityID != req.LegalEntityID || prior.TransactionCurrency != req.TransactionCurrency {
		return false
	}
	was, ok1 := shape.amount(prior.Lines)
	now, ok2 := shape.amount(req.Lines)
	return ok1 && ok2 && was.Rat().Cmp(now.Rat()) == 0
}

// workloadExecutionReadAllowed authorizes a workload's read of a posting execution (GET /v1/postings/by-source): its
// own correction's under GL_TREASURY_RETURN_CORRECT (B35); a transfer's under either workload action, because both
// the return correction (which reads the journal it corrects) and the transfer posting read it.
func (h *Handler) workloadExecutionReadAllowed(ctx context.Context, caller workload.Caller, principalID, sourceEventID, entity string) error {
	if workloadReturnSource(caller, sourceEventID) {
		return h.authz.CheckAllowed(ctx, principalID, entity, actionTreasuryReturnCorrect)
	}
	err := h.authz.CheckAllowed(ctx, principalID, entity, actionTreasuryTransferPost)
	if err == nil || !errors.Is(err, domain.ErrAuthorizationDenied) {
		return err
	}
	return h.authz.CheckAllowed(ctx, principalID, entity, actionTreasuryReturnCorrect)
}

// sourceExecutionKind is the kind of the posting execution that wrote the journal under its source event, "" when
// none did.
func (h *Handler) sourceExecutionKind(ctx context.Context, header *domain.JournalHeader) (string, error) {
	if header.SourceEventID == nil || *header.SourceEventID == "" {
		return "", nil
	}
	exec, err := h.store.GetPostingExecutionBySource(ctx, header.TenantID, *header.SourceEventID)
	switch {
	case errors.Is(err, domain.ErrPostingExecutionNotFound):
		return "", nil
	case err != nil:
		return "", err
	case exec.JournalID != nil && *exec.JournalID == header.JournalID:
		return exec.Kind, nil
	}
	return "", nil
}

// executionReadAllowed authorizes GET /v1/postings/by-source: a person under GL_POSTING_VIEW as before, a workload by
// workloadExecutionReadAllowed.
func (h *Handler) executionReadAllowed(ctx context.Context, principalID, sourceEventID, entity string) error {
	caller, ok := workload.FromContext(ctx)
	if !ok {
		return h.authz.CheckAllowed(ctx, principalID, entity, actionPostingView)
	}
	return h.workloadExecutionReadAllowed(ctx, caller, principalID, sourceEventID, entity)
}

// workloadOf is the workload a request came from, nil for a person.
func workloadOf(ctx context.Context) *string {
	if c, ok := workload.FromContext(ctx); ok {
		return &c.Workload
	}
	return nil
}

// workloadReplayRefused reports whether a workload's ordinary event must not be answered with existing (a person's
// request, and a correction, keep their own replay rules).
func workloadReplayRefused(ctx context.Context, existing *domain.PostingExecution, req domain.PostAccountingEventRequest) bool {
	caller, ok := workload.FromContext(ctx)
	return ok && req.Correction == nil && !workloadMayReplay(caller, existing, req)
}
