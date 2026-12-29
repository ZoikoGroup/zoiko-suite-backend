package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/close"
	"zoiko.io/general-ledger-svc/internal/domain"
)

// Linked corrections through POST /v1/postings/events (tracker TR-05d1; CTO directive ZS-FIN-CTO-003 Q8; SPEC_DEVIATIONS
// B34; migration 000044). The event is checked in full against the journal it corrects before anything is recorded, so a
// refused correction leaves no failed execution behind to block the close; the same checks run again in the posting
// transaction with the original locked, where only a race can fail them.

// sourceEventConflict reports whether a request reusing a source_event_id differs from the one that id first posted.
// Ordinary events keep their behaviour (the prior result, whatever the repeat says); a correction is compared in full.
func sourceEventConflict(existing *domain.PostingExecution, req domain.PostAccountingEventRequest) bool {
	var first domain.PostAccountingEventRequest
	captured := len(existing.RequestPayload) > 0 && json.Unmarshal(existing.RequestPayload, &first) == nil
	if req.Correction == nil && (!captured || first.Correction == nil) {
		return false
	}
	if !captured {
		return true
	}
	a, errA := json.Marshal(first)
	b, errB := json.Marshal(req)
	return errA != nil || errB != nil || string(a) != string(b)
}

// correctionLines resolves the requested lines: a mapping key to its account; a line with neither a mapping key nor a
// corrects_line_id is refused.
func (h *Handler) correctionLines(ctx context.Context, tenantID string, req domain.PostAccountingEventRequest) ([]domain.CorrectionLine, map[string]string, error) {
	out := make([]domain.CorrectionLine, len(req.Lines))
	trace := map[string]string{"correction_of": req.Correction.CorrectsJournalID}
	for i, l := range req.Lines {
		out[i] = domain.CorrectionLine{DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount, Description: l.Description}
		if l.CorrectsLineID != nil {
			out[i].CorrectsLineID = strings.TrimSpace(*l.CorrectsLineID)
		}
		if l.MappingKey != nil && *l.MappingKey != "" {
			m, err := h.store.GetCurrentAccountMapping(ctx, tenantID, *l.MappingKey)
			if err != nil {
				return nil, nil, domain.ErrPostingRuleAmbiguous
			}
			out[i].AccountCode = m.AccountCode
			trace[fmt.Sprintf("line_%d", i)] = "mapping_key:" + *l.MappingKey + " -> account_code:" + m.AccountCode +
				" (account_mapping_id:" + m.AccountMappingID + ")"
		} else if out[i].CorrectsLineID == "" {
			return nil, nil, domain.ErrCorrectionUnallocatedLine
		} else {
			trace[fmt.Sprintf("line_%d", i)] = "corrects_line_id:" + out[i].CorrectsLineID
		}
	}
	return out, trace, nil
}

func (h *Handler) planner(req domain.PostAccountingEventRequest, lines []domain.CorrectionLine) domain.CorrectionPlanner {
	return func(orig *domain.JournalHeader, origLines []domain.JournalLine, corrected map[string]domain.Amount) ([]domain.JournalLine, []domain.CorrectionAllocation, error) {
		return domain.PlanCorrection(orig, origLines, corrected, req.LegalEntityID, req.TransactionCurrency, req.PostingDate, req.Correction, lines)
	}
}

// writeCorrectionErr answers a refused correction; false when err is not one.
func writeCorrectionErr(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, domain.ErrCorrectionOriginalNotFound):
		writeError(w, http.StatusNotFound, "journal_not_found", err.Error())
	case errors.Is(err, domain.ErrSourceEventConflict):
		writeError(w, http.StatusConflict, "source_event_conflict", err.Error())
	case errors.Is(err, domain.ErrCorrectionOriginalNotPosted):
		writeError(w, http.StatusConflict, "correction_original_not_posted", err.Error())
	case errors.Is(err, domain.ErrCorrectionExceedsResidual):
		writeError(w, http.StatusConflict, "correction_exceeds_residual", err.Error())
	case errors.Is(err, domain.ErrCorrectionNotExact):
		writeError(w, http.StatusUnprocessableEntity, "correction_not_exact_reversal", err.Error())
	case errors.Is(err, domain.ErrCorrectionIsExact):
		writeError(w, http.StatusUnprocessableEntity, "correction_is_exact_reversal", err.Error())
	case errors.Is(err, domain.ErrCorrectionScopeMismatch):
		writeError(w, http.StatusUnprocessableEntity, "correction_scope_mismatch", err.Error())
	case errors.Is(err, domain.ErrCorrectionDateBeforeOrig):
		writeError(w, http.StatusUnprocessableEntity, "correction_date_before_original", err.Error())
	case errors.Is(err, domain.ErrCorrectionLineUnknown), errors.Is(err, domain.ErrCorrectionLineSide),
		errors.Is(err, domain.ErrCorrectionNothingReversed), errors.Is(err, domain.ErrCorrectionUnallocatedLine),
		errors.Is(err, domain.ErrCorrectionUnbalanced):
		writeError(w, http.StatusUnprocessableEntity, "invalid_correction_line", err.Error())
	case errors.Is(err, domain.ErrPostingRuleAmbiguous):
		writeError(w, http.StatusUnprocessableEntity, "posting_rule_ambiguous", err.Error())
	default:
		return false
	}
	return true
}

// precheckCorrection runs every check against the journal as it is now, and the account restrictions, before anything
// is recorded. Reports the resolved lines and trace, or false after writing the response.
func (h *Handler) precheckCorrection(w http.ResponseWriter, r *http.Request, tenantID, principalID string, req domain.PostAccountingEventRequest) ([]domain.CorrectionLine, map[string]string, bool) {
	ctx := r.Context()
	lines, trace, err := h.correctionLines(ctx, tenantID, req)
	if err != nil {
		writeCorrectionErr(w, err)
		return nil, nil, false
	}
	orig, origLines, err := h.store.GetJournal(ctx, req.Correction.CorrectsJournalID)
	if err != nil {
		h.log.Error("correction: could not read the journal to correct", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return nil, nil, false
	}
	if orig == nil || orig.TenantID != tenantID { // the store reads in the request's tenant; this is the second wall
		writeCorrectionErr(w, domain.ErrCorrectionOriginalNotFound)
		return nil, nil, false
	}
	_, residuals, _, err := h.store.JournalCorrections(ctx, tenantID, orig.JournalID)
	if err != nil {
		h.log.Error("correction: could not read the journal's corrections", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return nil, nil, false
	}
	corrected := make(map[string]domain.Amount, len(residuals))
	for _, res := range residuals {
		corrected[res.JournalLineID] = res.Corrected
	}
	planned, _, err := h.planner(req, lines)(orig, origLines, corrected)
	if err != nil {
		writeCorrectionErr(w, err)
		return nil, nil, false
	}
	check := domain.CreateJournalRequest{TenantID: tenantID, LegalEntityID: req.LegalEntityID, FiscalPeriod: req.FiscalPeriod}
	for _, l := range planned {
		check.Lines = append(check.Lines, domain.CreateJournalLineInput{AccountCode: l.AccountCode, DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount})
	}
	if !h.checkAccountRestrictions(w, r, check, principalID) {
		return nil, nil, false
	}
	return lines, trace, true
}

// correctionHeader is the correcting journal: posted (FINALIZED) in the posting transaction, never through the draft
// workflow, with an idempotency key derived from the source event so it can never resolve to another journal.
// correction_kind stays empty: it classifies why a journal is corrected (ERROR_CORRECTION, ESTIMATE_CHANGE, ...), which
// the posting event does not say; EXACT_REVERSAL / ADJUSTMENT is recorded on the journal_corrections link.
func correctionHeader(tenantID, principalID string, req domain.PostAccountingEventRequest) *domain.JournalHeader {
	sourceEventID, corrects := req.SourceEventID, req.Correction.CorrectsJournalID
	reason, kind := req.Correction.CorrectionReason, req.Correction.CorrectionType
	journalType := domain.JournalTypeAdjustment
	if kind == domain.CorrectionTypeExactReversal {
		journalType = domain.JournalTypeReversal
	}
	return &domain.JournalHeader{
		JournalID: uuid.NewString(), TenantID: tenantID, LegalEntityID: req.LegalEntityID, FiscalPeriod: req.FiscalPeriod,
		Status: domain.JournalStatusFinalized, Description: req.Description, CreatedByPrincipalID: principalID,
		PostedByPrincipalID: &principalID, CorrelationID: "posting-correction:" + req.SourceEventID, SourceEventID: &sourceEventID,
		JournalType: journalType, TransactionDate: req.DocumentDate, PostingDate: req.PostingDate, CurrencyCode: req.TransactionCurrency,
		CorrectionOfJournalID: &corrects, ReversalReason: &reason, EvidenceRefs: []string{req.Correction.EvidenceRef},
		SoftCloseOverrideReason: &req.SoftCloseOverrideReason, ApprovalStatus: domain.ApprovalStatusPosted,
	}
}

// commitCorrection posts the correcting journal in one transaction (store.PostCorrectionJournal).
func (h *Handler) commitCorrection(ctx context.Context, tenantID, principalID string, req domain.PostAccountingEventRequest, lines []domain.CorrectionLine) (string, error) {
	c := req.Correction
	journalID, _, err := h.store.PostCorrectionJournal(ctx, tenantID, correctionHeader(tenantID, principalID, req), &domain.JournalCorrection{
		CorrectsJournalID: c.CorrectsJournalID, CorrectionType: c.CorrectionType, CorrectionReason: c.CorrectionReason,
		EvidenceRef: c.EvidenceRef, SourceEventID: req.SourceEventID, CreatedByPrincipalID: principalID,
		AccountableActorID: accountableActor(principalID, c), CreatedByWorkload: callerWorkload(ctx),
	}, h.planner(req, lines))
	return journalID, err
}

// postCorrection is PostAccountingEvent for an event that carries a correction, after the event's own checks, the
// authorization and the duplicate check.
func (h *Handler) postCorrection(w http.ResponseWriter, r *http.Request, tenantID, principalID string, req domain.PostAccountingEventRequest) {
	ctx := r.Context()
	if err := h.closeClient.CheckPeriodOpenAt(ctx, tenantID, periodRefForEvent(req)); err != nil {
		if !errors.Is(err, domain.ErrSoftCloseOverrideRequired) {
			h.writePeriodErr(w, err)
			return
		}
		if !h.checkSoftCloseOverride(w, r, req.OverrideSoftClose, req.SoftCloseOverrideReason, principalID, req.LegalEntityID) {
			return
		}
	}
	lines, trace, ok := h.precheckCorrection(w, r, tenantID, principalID, req)
	if !ok {
		return
	}
	traceJSON, _ := json.Marshal(trace)
	requestPayload, err := json.Marshal(req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "request_not_recordable", err.Error())
		return
	}
	sourceEventID := req.SourceEventID
	exec := &domain.PostingExecution{
		ExecutionID: uuid.NewString(), TenantID: tenantID, LegalEntityID: req.LegalEntityID, Kind: domain.PostingExecutionKindEvent,
		SourceEventID: &sourceEventID, Status: domain.PostingExecutionStatusSubmitted, CalculationTrace: string(traceJSON),
		CorrelationID: req.CorrelationID, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: principalID, RequestPayload: requestPayload,
		CreatedByWorkload: workloadOf(ctx), // tracker TR-05b1
	}
	if err := h.store.CreatePostingExecution(ctx, exec); err != nil {
		h.log.Error("correction: failed to record posting execution", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	journalID, err := h.commitCorrection(ctx, tenantID, principalID, req, lines)
	if err != nil {
		h.failExecution(ctx, tenantID, exec.ExecutionID, err)
		if !writeCorrectionErr(w, err) {
			h.writePostingCommitErr(w, err)
		}
		return
	}
	now := time.Now().UTC()
	if err := h.store.MarkPostingExecutionCommitted(ctx, tenantID, exec.ExecutionID, journalID, now); err != nil {
		h.log.Error("correction posted but the posting execution could not be marked COMMITTED",
			zap.String("execution_id", exec.ExecutionID), zap.String("journal_id", journalID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "execution_not_recorded",
			"the correcting journal IS finalized ("+journalID+"), but the posting execution could not be marked COMMITTED.")
		return
	}
	exec.Status, exec.JournalID, exec.CommittedAt = domain.PostingExecutionStatusCommitted, &journalID, &now
	writeJSON(w, http.StatusCreated, exec)
}

// writePostingCommitErr answers a failure of the posting transaction that is not a correction refusal.
func (h *Handler) writePostingCommitErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrUnbalancedJournal):
		writeError(w, http.StatusUnprocessableEntity, "unbalanced_journal", err.Error())
	case errors.Is(err, domain.ErrPeriodLocked), errors.Is(err, domain.ErrPeriodHardClosed), errors.Is(err, domain.ErrCloseJournalsOnly):
		h.writePeriodErr(w, err)
	default:
		h.log.Error("correction: posting transaction failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
	}
}

func periodRefForEvent(req domain.PostAccountingEventRequest) close.PeriodRef {
	return close.PeriodRef{LegalEntityID: req.LegalEntityID, PeriodName: req.FiscalPeriod, PostingDate: req.PostingDate}
}

// GetJournalCorrections is GET /v1/journals/{journal_id}/corrections: the journal's linked corrections and what remains
// to be corrected of each of its lines.
func (h *Handler) GetJournalCorrections(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionPostingView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	corrections, residuals, found, err := h.store.JournalCorrections(r.Context(), tenantID, journalID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"journal_id": journalID, "currency_code": header.CurrencyCode,
		"corrections": corrections, "lines": residuals})
}

// replayCorrection is ReprocessFailedPosting for a correction whose posting transaction failed (it is all-or-nothing, so
// no correcting journal exists): the captured request is checked and posted again, against the journal as it is now.
func (h *Handler) replayCorrection(w http.ResponseWriter, r *http.Request, tenantID, principalID string, exec *domain.PostingExecution, req domain.PostAccountingEventRequest) (string, bool) {
	ctx := r.Context()
	if err := h.closeClient.CheckPeriodOpenAt(ctx, tenantID, periodRefForEvent(req)); err != nil {
		if !errors.Is(err, domain.ErrSoftCloseOverrideRequired) ||
			!h.checkSoftCloseOverride(w, r, req.OverrideSoftClose, req.SoftCloseOverrideReason, principalID, req.LegalEntityID) {
			h.failExecution(ctx, tenantID, exec.ExecutionID, err)
			if !errors.Is(err, domain.ErrSoftCloseOverrideRequired) {
				h.writePeriodErr(w, err)
			}
			return "", false
		}
	}
	lines, _, ok := h.precheckCorrection(w, r, tenantID, principalID, req)
	if !ok {
		h.failExecution(ctx, tenantID, exec.ExecutionID, errors.New("reprocess: the correction no longer passes its checks"))
		return "", false
	}
	journalID, err := h.commitCorrection(ctx, tenantID, principalID, req, lines)
	if err != nil {
		h.failExecution(ctx, tenantID, exec.ExecutionID, err)
		if !writeCorrectionErr(w, err) {
			h.writePostingCommitErr(w, err)
		}
		return "", false
	}
	return journalID, true
}
