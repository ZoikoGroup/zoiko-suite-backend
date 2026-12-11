package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/banking"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/ledger"
)

// BR-03b1: multi-line match groups. These commands apply exactly the checks
// the single-line match paths do (every journal or transaction verified with
// its owner, the same authorization, maker-checker), over several lines at
// once; they are not a weaker route to a match.

// verifyGroupRefs verifies every counterpart of a group against its owner as
// the single-line paths do and returns each with the amount it contributes
// (its verified net cash movement on the lines' cash account, or the
// transaction's own amount). The group's totals are then compared exactly by
// the store. line is any one of the group's lines (they share entity, account,
// currency and cash account; the store enforces that).
func (h *Handler) verifyGroupRefs(ctx context.Context, line domain.StatementLine, principalID string, journalIDs, transactionIDs []string) ([]domain.MatchGroupRef, error) {
	var refs []domain.MatchGroupRef
	if len(transactionIDs) > 0 {
		if h.banking == nil {
			return nil, domain.ErrBankingConnectorUnavailable
		}
		for _, id := range transactionIDs {
			t, err := h.banking.GetCanonicalTransaction(ctx, line.TenantID, principalID, id)
			if err != nil {
				if errors.Is(err, banking.ErrTransactionNotFound) {
					return nil, domain.ErrCanonicalTransactionNotFound
				}
				return nil, domain.ErrBankingConnectorUnavailable
			}
			if t.Status != "NORMALIZED" || t.TenantID != line.TenantID || t.Currency != line.CurrencyCode {
				return nil, domain.ErrCanonicalVerificationFailed
			}
			refs = append(refs, domain.MatchGroupRef{RefType: domain.MatchRefCanonicalTxn, RefID: id, Amount: t.Amount})
		}
		return refs, nil
	}
	if line.GLCashAccountCode == nil || *line.GLCashAccountCode == "" {
		return nil, domain.ErrCashAccountUnknown
	}
	for _, id := range journalIDs {
		j, err := h.ledger.GetJournal(ctx, line.TenantID, id)
		if err != nil {
			if errors.Is(err, ledger.ErrJournalNotFound) {
				return nil, domain.ErrLedgerVerificationFailed
			}
			return nil, domain.ErrLedgerServiceUnavailable
		}
		if j.Status != "FINALIZED" || j.LegalEntityID != line.LegalEntityID {
			return nil, domain.ErrLedgerVerificationFailed
		}
		moved, touched := j.CashMovement(*line.GLCashAccountCode)
		if !touched {
			return nil, domain.ErrLedgerVerificationFailed
		}
		net, err := exact.FromRat(moved)
		if err != nil {
			return nil, domain.ErrLedgerVerificationFailed
		}
		refs = append(refs, domain.MatchGroupRef{RefType: domain.MatchRefJournal, RefID: id, Amount: net})
	}
	return refs, nil
}

func (h *Handler) writeMatchGroupErr(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, domain.ErrCashAccountUnknown):
		writeError(w, http.StatusUnprocessableEntity, "cash_account_unknown", err.Error())
	case errors.Is(err, domain.ErrLedgerVerificationFailed):
		writeError(w, http.StatusBadRequest, "ledger_verification_failed", err.Error())
	case errors.Is(err, domain.ErrCanonicalTransactionNotFound):
		writeError(w, http.StatusNotFound, "canonical_transaction_not_found", err.Error())
	case errors.Is(err, domain.ErrCanonicalVerificationFailed):
		writeError(w, http.StatusBadRequest, "canonical_verification_failed", err.Error())
	case errors.Is(err, domain.ErrLedgerServiceUnavailable):
		h.log.Error(op+": ledger verification unavailable; failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "ledger_service_unavailable", "")
	case errors.Is(err, domain.ErrBankingConnectorUnavailable):
		h.log.Error(op+": banking connector unavailable; failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "banking_connector_unavailable", "")
	case errors.Is(err, domain.ErrInvalidMatchGroupRequest), errors.Is(err, domain.ErrMatchGroupReasonInvalid):
		writeError(w, http.StatusBadRequest, "invalid_field", err.Error())
	case errors.Is(err, domain.ErrMatchGroupLinesIncompatible):
		writeError(w, http.StatusUnprocessableEntity, "match_group_lines_incompatible", err.Error())
	case errors.Is(err, domain.ErrMatchGroupTotalsDiffer):
		writeError(w, http.StatusUnprocessableEntity, "match_group_totals_differ", err.Error())
	case errors.Is(err, domain.ErrStatementLineNotFound):
		writeError(w, http.StatusNotFound, "statement_line_not_found", "")
	case errors.Is(err, domain.ErrMatchGroupNotFound):
		writeError(w, http.StatusNotFound, "match_group_not_found", "")
	case errors.Is(err, domain.ErrMatchSelfConfirmation):
		writeError(w, http.StatusForbidden, "self_confirmation_forbidden", err.Error())
	case errors.Is(err, domain.ErrCounterpartAlreadyMatched):
		writeError(w, http.StatusConflict, "counterpart_already_matched", err.Error())
	case errors.Is(err, domain.ErrMatchGroupMissing):
		h.log.Error(op+": match state inconsistent", zap.Error(err))
		writeError(w, http.StatusConflict, "match_state_inconsistent", err.Error())
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", err.Error())
	default:
		h.writeStoreErr(w, op, err)
	}
}

// ── POST /v1/match-groups ────────────────────────────────────────────────────
//
// Proposes a multi-line group (the maker step): two or more statement lines of
// one account and day against one or more journals or canonical transactions,
// every one used in full. Every counterpart is verified as a single-line match
// would be; the totals must agree exactly; the lines go PENDING_CONFIRMATION
// together. Another principal then confirms or rejects it as a whole.
func (h *Handler) ProposeMatchGroup(w http.ResponseWriter, r *http.Request) {
	var req domain.ProposeMatchGroupRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if len(req.StatementLineIDs) < 2 || len(req.StatementLineIDs) > domain.MaxMatchGroupLines ||
		(len(req.JournalIDs) == 0) == (len(req.TransactionIDs) == 0) ||
		len(req.JournalIDs) > domain.MaxMatchJournals || len(req.TransactionIDs) > domain.MaxMatchJournals {
		h.writeMatchGroupErr(w, "ProposeMatchGroup", domain.ErrInvalidMatchGroupRequest)
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	var first *domain.StatementLine
	checked := map[string]bool{}
	for _, id := range req.StatementLineIDs {
		l, err := h.store.GetStatementLine(r.Context(), strings.TrimSpace(id))
		if err != nil {
			h.writeStoreErr(w, "ProposeMatchGroup", err)
			return
		}
		if l == nil {
			writeError(w, http.StatusNotFound, "statement_line_not_found", "")
			return
		}
		if first == nil {
			first = l
		}
		if !checked[l.LegalEntityID] {
			if err := h.authz.CheckAllowed(r.Context(), principalID, l.LegalEntityID, actionMatch); err != nil {
				h.writeAuthzErr(w, err)
				return
			}
			checked[l.LegalEntityID] = true
		}
	}
	refs, err := h.verifyGroupRefs(r.Context(), *first, principalID, req.JournalIDs, req.TransactionIDs)
	if err != nil {
		h.writeMatchGroupErr(w, "ProposeMatchGroup", err)
		return
	}
	g, err := h.store.ProposeMatchGroup(r.Context(), tenantID, req.StatementLineIDs, refs, principalID)
	if err != nil {
		h.writeMatchGroupErr(w, "ProposeMatchGroup", err)
		return
	}
	writeJSON(w, http.StatusCreated, g)
}

// groupDecision is the shared prelude of confirm, reject and reverse: the
// group's entity is authorized for the match action, as for a single line.
func (h *Handler) groupDecision(w http.ResponseWriter, r *http.Request) (tenantID, principalID string, g *domain.MatchGroup, ok bool) {
	if tenantID, ok = h.requireTenant(w, r); !ok {
		return
	}
	if principalID, ok = h.requirePrincipal(w, r); !ok {
		return
	}
	var err error
	g, err = h.store.GetMatchGroup(r.Context(), tenantID, chi.URLParam(r, "match_group_id"))
	if err != nil {
		h.writeMatchGroupErr(w, "match group decision", err)
		return "", "", nil, false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, g.LegalEntityID, actionMatch); err != nil {
		h.writeAuthzErr(w, err)
		return "", "", nil, false
	}
	return tenantID, principalID, g, true
}

// ── POST /v1/match-groups/{id}/confirm ───────────────────────────────────────
//
// The checker step (a principal other than the proposer). The counterparts are
// verified again against their owners, as ConfirmMatch does for a single line:
// "it was once true" is not enough. All lines become MATCHED together.
func (h *Handler) ConfirmMatchGroup(w http.ResponseWriter, r *http.Request) {
	tenantID, principalID, g, ok := h.groupDecision(w, r)
	if !ok {
		return
	}
	if g.Status == domain.MatchGroupProposed {
		if err := h.reverifyGroup(r.Context(), g, principalID); err != nil {
			h.writeMatchGroupErr(w, "ConfirmMatchGroup", err)
			return
		}
	}
	out, err := h.store.ConfirmMatchGroup(r.Context(), tenantID, g.MatchGroupID, principalID)
	if err != nil {
		h.writeMatchGroupErr(w, "ConfirmMatchGroup", err)
		return
	}
	setETag(w, out.Version)
	writeJSON(w, http.StatusOK, out)
}

// reverifyGroup checks the group's counterparts still verify, with the same
// amounts the group recorded.
func (h *Handler) reverifyGroup(ctx context.Context, g *domain.MatchGroup, principalID string) error {
	if len(g.BankItems) == 0 || len(g.BookItems) == 0 {
		return domain.ErrMatchGroupMissing
	}
	line, err := h.store.GetStatementLine(ctx, g.BankItems[0].StatementLineID)
	if err != nil {
		return err
	}
	if line == nil {
		return domain.ErrStatementLineNotFound
	}
	var journals, txns []string
	for _, b := range g.BookItems {
		if b.RefType == domain.MatchRefJournal {
			journals = append(journals, b.RefID)
		} else {
			txns = append(txns, b.RefID)
		}
	}
	refs, err := h.verifyGroupRefs(ctx, *line, principalID, journals, txns)
	if err != nil {
		return err
	}
	recorded := map[string]exact.Decimal{}
	for _, b := range g.BookItems {
		recorded[b.RefType+"|"+strings.ToLower(b.RefID)] = b.Amount
	}
	for _, r := range refs {
		if want, ok := recorded[r.RefType+"|"+strings.ToLower(r.RefID)]; !ok || want.Cmp(r.Amount) != 0 {
			return domain.ErrLedgerVerificationFailed
		}
	}
	return nil
}

func (h *Handler) groupReasonCommand(w http.ResponseWriter, r *http.Request, op string,
	do func(tenantID, groupID, principalID, reason string) (*domain.MatchGroup, error)) {
	var req domain.MatchGroupDecisionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason")
		return
	}
	if len(req.Reason) > 500 {
		writeError(w, http.StatusBadRequest, "invalid_field", "reason must be 500 characters or fewer")
		return
	}
	tenantID, principalID, g, ok := h.groupDecision(w, r)
	if !ok {
		return
	}
	out, err := do(tenantID, g.MatchGroupID, principalID, req.Reason)
	if err != nil {
		h.writeMatchGroupErr(w, op, err)
		return
	}
	setETag(w, out.Version)
	writeJSON(w, http.StatusOK, out)
}

// ── POST /v1/match-groups/{id}/reject ────────────────────────────────────────
//
// Rejects a proposed group with a reason: every line returns to the exception
// queue, the counterparts are released, the group is kept.
func (h *Handler) RejectMatchGroup(w http.ResponseWriter, r *http.Request) {
	h.groupReasonCommand(w, r, "RejectMatchGroup", func(tenantID, groupID, principalID, reason string) (*domain.MatchGroup, error) {
		return h.store.RejectMatchGroup(r.Context(), tenantID, groupID, principalID, reason)
	})
}

// ── POST /v1/match-groups/{id}/reverse ───────────────────────────────────────
//
// Reverses a confirmed group with a reason (an unmatch of the whole group).
func (h *Handler) ReverseMatchGroup(w http.ResponseWriter, r *http.Request) {
	h.groupReasonCommand(w, r, "ReverseMatchGroup", func(tenantID, groupID, principalID, reason string) (*domain.MatchGroup, error) {
		return h.store.ReverseMatchGroup(r.Context(), tenantID, groupID, principalID, reason)
	})
}
