package handler

// Tracker TR-05d3 (CTO directive ZS-FIN-CTO-003 Q8-Q11; SPEC_DEVIATIONS B47): a verified transfer return becomes its
// accounting correction.
//
//   - POST .../returns/{returnID}/breakdown and .../breakdown/verify: the gross/net/fee breakdown of a return verified
//     before it was recorded with the evidence; one person records, another verifies.
//   - POST .../returns/{returnID}/correct: posts the linked general-ledger correction in the paying entity (the period
//     of the bank's value date), opens the paired intercompany correction and records its source leg, then RECONCILED.
//     Whatever stops it leaves the return CORRECTION_PENDING with a reason and emits transfer-return.correction-blocked;
//     running it again resumes (every downstream call is idempotent under treasury-return:<return_id>).
//   - GET /v1/treasury/return-corrections?legal_entity_id=: the recovery queue.
//
// TR-05d4c (Q12, SPEC_DEVIATIONS B48): the downstream calls go as treasury's own workload, naming the person running
// the correction as its accountable actor; a tenant still on the interim (TREASURY_WORKLOAD_FORWARD_TENANTS, or
// TREASURY_WORKLOAD_IDENTITY=off) forwards that person's principal. Each attempt's event says which
// (correction_identity). The person is authorized here first (TREASURY_RETURN_CORRECT on the paying entity).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// actionCorrectReturn gates running a return's correction, on the paying entity whose books it posts to.
const actionCorrectReturn = "TREASURY_RETURN_CORRECT"

// ReturnCorrectionStore is the store side of TR-05d3 — see internal/store/tr05d3_return_correction.go.
type ReturnCorrectionStore interface {
	RecordReturnBreakdown(ctx context.Context, p domain.RecordReturnBreakdownParams) (*domain.TransferReturn, error)
	VerifyReturnBreakdown(ctx context.Context, p domain.VerifyReturnBreakdownParams) (*domain.TransferReturn, error)
	GetTransferReturn(ctx context.Context, tenantID, transferID, returnID string) (*domain.TreasuryTransfer, *domain.TransferReturn, error)
	RecordReturnCorrectionOutcome(ctx context.Context, o domain.ReturnCorrectionOutcome) (*domain.TransferReturn, error)
	ListReturnCorrections(ctx context.Context, tenantID, legalEntityID string, limit int) ([]domain.TransferReturn, bool, error)
}

// ReturnCorrectionClients are the downstream calls of a correction — see internal/clients/tr05d3_return_correction.go.
type ReturnCorrectionClients interface {
	ResolvePostingPeriod(ctx context.Context, tenantID, legalEntityID string, date time.Time) (domain.PostingPeriod, error)
	FindReturnCorrectionJournal(ctx context.Context, tenantID, principalID, correlationID, ref string) (string, bool, error)
	GetLedgerJournal(ctx context.Context, tenantID, principalID, correlationID, journalID string) (*domain.LedgerJournal, error)
	PostReturnCorrection(ctx context.Context, tenantID, principalID, correlationID string, p *domain.ReturnCorrectionPosting) (string, error)
	OpenIntercompanyCorrection(ctx context.Context, tenantID, principalID, correlationID, entryID, ref string, principal domain.Decimal, reason, evidenceRef string) (string, error)
	RecordIntercompanySourceLeg(ctx context.Context, tenantID, principalID, correlationID, correctionID, journalID, evidenceRef string) error
	// ReturnCorrectionIdentity is how the tenant's corrections reach those services (TR-05d4c).
	ReturnCorrectionIdentity(tenantID string) string
}

// WithReturnCorrections wires TR-05d3. Without it the breakdown, correction and queue routes answer 503.
func (h *Handler) WithReturnCorrections(s ReturnCorrectionStore, c ReturnCorrectionClients) *Handler {
	h.returnCorrections, h.returnCorrectionClients = s, c
	return h
}

func (h *Handler) returnCorrectionsReady(w http.ResponseWriter) bool {
	if h.returnCorrections == nil || h.returnCorrectionClients == nil {
		writeError(w, http.StatusServiceUnavailable, "return_corrections_unavailable", "transfer return corrections are not configured")
		return false
	}
	return true
}

// RecordTransferReturnBreakdown handles POST /v1/treasury/transfers/{transferID}/returns/{returnID}/breakdown.
func (h *Handler) RecordTransferReturnBreakdown(w http.ResponseWriter, r *http.Request) {
	if !h.returnCorrectionsReady(w) {
		return
	}
	var req struct {
		NetCreditedAmount domain.Decimal `json:"net_credited_amount"`
		FeeWithheldAmount domain.Decimal `json:"fee_withheld_amount"`
		FeeBearer         string         `json:"fee_bearer"`
		EvidenceRef       string         `json:"evidence_ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionResolveTransfer)
	if !ok {
		return
	}
	if !h.validBreakdownAmounts(w, r, req.NetCreditedAmount, req.FeeWithheldAmount, transfer.CurrencyCode) {
		return
	}
	out, err := h.returnCorrections.RecordReturnBreakdown(r.Context(), domain.RecordReturnBreakdownParams{
		TenantID: svcmiddleware.TenantFromContext(r.Context()), TransferID: transfer.TransferID, ReturnID: chi.URLParam(r, "returnID"),
		Breakdown: domain.ReturnBreakdown{NetCreditedAmount: req.NetCreditedAmount, FeeWithheldAmount: req.FeeWithheldAmount,
			FeeBearer: req.FeeBearer, EvidenceRef: req.EvidenceRef},
		ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// validBreakdownAmounts checks the breakdown's amounts are money in the transfer's currency: a positive net and a
// stated fee of zero or more. Both are required: an unknown fee is never taken as 0.
func (h *Handler) validBreakdownAmounts(w http.ResponseWriter, r *http.Request, net, fee domain.Decimal, currencyCode string) bool {
	netRat, err := domain.ValidatePositiveMoney(net)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_amount", "net_credited_amount must be a positive amount")
		return false
	}
	if fee == "" {
		writeError(w, http.StatusBadRequest, "invalid_amount", "fee_withheld_amount is required (0 when the bank withheld nothing)")
		return false
	}
	feeRat, err := domain.ValidateNonNegativeMoney(fee)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_amount", "fee_withheld_amount must be zero or a positive amount")
		return false
	}
	return h.validateCurrencyPrecision(w, r, netRat, currencyCode) && h.validateCurrencyPrecision(w, r, feeRat, currencyCode)
}

// VerifyTransferReturnBreakdown handles POST /v1/treasury/transfers/{transferID}/returns/{returnID}/breakdown/verify.
// The body names the breakdown_version the verifier reviewed.
func (h *Handler) VerifyTransferReturnBreakdown(w http.ResponseWriter, r *http.Request) {
	if !h.returnCorrectionsReady(w) {
		return
	}
	var req struct {
		BreakdownVersion int `json:"breakdown_version"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.BreakdownVersion < 1 {
		writeError(w, http.StatusBadRequest, "missing_field", "breakdown_version (the recording reviewed) is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	transfer, _, _, ok := h.loadAuthorizedTransfer(w, r, principalID, actionResolveTransfer)
	if !ok {
		return
	}
	out, err := h.returnCorrections.VerifyReturnBreakdown(r.Context(), domain.VerifyReturnBreakdownParams{
		TenantID: svcmiddleware.TenantFromContext(r.Context()), TransferID: transfer.TransferID, ReturnID: chi.URLParam(r, "returnID"),
		BreakdownVersion: req.BreakdownVersion, ActorPrincipalID: principalID,
	})
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// CorrectTransferReturn handles POST /v1/treasury/transfers/{transferID}/returns/{returnID}/correct. 200 with the
// return: RECONCILED, or CORRECTION_PENDING with correction_pending_reason. A RECONCILED return is answered as it is.
func (h *Handler) CorrectTransferReturn(w http.ResponseWriter, r *http.Request) {
	if !h.returnCorrectionsReady(w) {
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	tenantID := svcmiddleware.TenantFromContext(ctx)
	transfer, err := h.store.GetTreasuryTransfer(ctx, tenantID, chi.URLParam(r, "transferID"))
	if err != nil {
		h.writeTransferErr(w, err)
		return
	}
	src, _, ok := h.transferAccounts(w, r, transfer.SourceBankAccountID, transfer.TargetBankAccountID)
	if !ok {
		return
	}
	// The correction posts only to the paying entity's books; the receiving entity's leg is its own.
	if err := h.authz.CheckAllowed(ctx, principalID, src.LegalEntityID, actionCorrectReturn); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	t, ret, err := h.returnCorrections.GetTransferReturn(ctx, tenantID, transfer.TransferID, chi.URLParam(r, "returnID"))
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	if ret.Status == domain.ReturnReconciled {
		writeJSON(w, http.StatusOK, ret)
		return
	}
	if !domain.CanCorrectReturn(ret.Status) {
		writeError(w, http.StatusConflict, "invalid_transition", fmt.Sprintf("return %s is %s; only a VERIFIED or CORRECTION_PENDING return is corrected", ret.ReturnID, ret.Status))
		return
	}
	correlationID := r.Header.Get("X-Correlation-ID")
	if correlationID == "" {
		correlationID = domain.ReturnCorrectionRef(ret.ReturnID)
	}
	out, err := h.returnCorrections.RecordReturnCorrectionOutcome(ctx, h.attemptReturnCorrection(ctx, tenantID, principalID, correlationID, t, ret))
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// attemptReturnCorrection runs what is left of the correction and says how far it got. Steps already recorded (the
// journal, the intercompany correction) are not repeated.
func (h *Handler) attemptReturnCorrection(ctx context.Context, tenantID, principalID, correlationID string, t *domain.TreasuryTransfer, ret *domain.TransferReturn) domain.ReturnCorrectionOutcome {
	o := domain.ReturnCorrectionOutcome{TenantID: tenantID, TransferID: t.TransferID, ReturnID: ret.ReturnID, ActorPrincipalID: principalID,
		CorrectionJournalID: ret.CorrectionJournalID, IntercompanyCorrectionID: ret.IntercompanyCorrectionID}
	failed := func(err error) domain.ReturnCorrectionOutcome {
		o.PendingReason, o.PendingDetail = domain.PendingReasonFor(err), err.Error()
		return o
	}
	if reason, detail := domain.ReturnCorrectionBlocker(t, ret); reason != "" {
		o.PendingReason, o.PendingDetail = reason, detail
		return o
	}
	if !t.IsCrossEntity {
		// A same-entity transfer posted no journal, and with no fee there is nothing to correct.
		return o
	}
	c := h.returnCorrectionClients
	o.CorrectionIdentity = c.ReturnCorrectionIdentity(tenantID)
	if o.CorrectionJournalID == "" {
		journalID, err := h.postReturnCorrection(ctx, tenantID, principalID, correlationID, t, ret)
		if err != nil {
			return failed(err)
		}
		o.CorrectionJournalID = journalID
	}
	evidenceRef := domain.ReturnCorrectionEvidenceRef(ret)
	if o.IntercompanyCorrectionID == "" {
		id, err := c.OpenIntercompanyCorrection(ctx, tenantID, principalID, correlationID, t.IntercompanyEntryID,
			domain.ReturnCorrectionRef(ret.ReturnID), ret.ReturnedAmount, domain.ReturnCorrectionReason(ret), evidenceRef)
		if err != nil {
			return failed(err)
		}
		o.IntercompanyCorrectionID = id
	}
	if err := c.RecordIntercompanySourceLeg(ctx, tenantID, principalID, correlationID, o.IntercompanyCorrectionID, o.CorrectionJournalID, evidenceRef); err != nil {
		return failed(err)
	}
	return o
}

// postReturnCorrection posts the linked correction in the period of the bank's value date (Q11). A period that refuses
// it is never swapped for another; only a correction general-ledger-svc already posted under the return's identity
// (posted, then the period closed before it was recorded here) is taken instead.
func (h *Handler) postReturnCorrection(ctx context.Context, tenantID, principalID, correlationID string, t *domain.TreasuryTransfer, ret *domain.TransferReturn) (string, error) {
	c := h.returnCorrectionClients
	ref := domain.ReturnCorrectionRef(ret.ReturnID)
	orig, err := c.GetLedgerJournal(ctx, tenantID, principalID, correlationID, t.SourceJournalID)
	if err != nil {
		return "", err
	}
	valueDate, err := time.Parse("2006-01-02", ret.ValueDate)
	if err != nil {
		return "", fmt.Errorf("%w: the return's value date %q", domain.ErrAccountingPeriodNotOpen, ret.ValueDate)
	}
	period, err := c.ResolvePostingPeriod(ctx, tenantID, ret.LegalEntityID, valueDate)
	if err == nil && !period.PostingAllowed {
		err = fmt.Errorf("%w: period %s is %s (%s)", domain.ErrAccountingPeriodNotOpen, period.Key, period.State, period.Reason)
	}
	if errors.Is(err, domain.ErrAccountingPeriodNotOpen) {
		journalID, found, ferr := c.FindReturnCorrectionJournal(ctx, tenantID, principalID, correlationID, ref)
		if ferr != nil {
			return "", ferr
		}
		if found {
			return journalID, nil
		}
		return "", err
	}
	if err != nil {
		return "", err
	}
	plan, err := domain.PlanReturnCorrection(t, ret, orig, period)
	if err != nil {
		return "", err
	}
	journalID, err := c.PostReturnCorrection(ctx, tenantID, principalID, correlationID, plan)
	if errors.Is(err, domain.ErrLedgerSourceEventConflict) {
		// general-ledger-svc already holds this return's correction from an earlier attempt whose answer never got
		// here, sent by another person or the other way (TR-05d4c: the request names its accountable actor, so it
		// differs). It is this return's correction (its source event is the return's own): taken, never posted twice.
		existing, found, ferr := c.FindReturnCorrectionJournal(ctx, tenantID, principalID, correlationID, ref)
		if ferr != nil {
			return "", ferr
		}
		if found {
			return existing, nil
		}
	}
	return journalID, err
}

// ListReturnCorrections handles GET /v1/treasury/return-corrections?legal_entity_id=&limit=: the paying entity's
// verified returns not yet corrected and those pending, with why.
func (h *Handler) ListReturnCorrections(w http.ResponseWriter, r *http.Request) {
	if !h.returnCorrectionsReady(w) {
		return
	}
	entity := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	if entity == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id is required")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1000 {
			writeError(w, http.StatusBadRequest, "invalid_field", "limit is 1 to 1000")
			return
		}
		limit = n
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	list, truncated, err := h.returnCorrections.ListReturnCorrections(r.Context(), svcmiddleware.TenantFromContext(r.Context()), entity, limit)
	if err != nil {
		h.writeTransferReturnErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"returns": list, "truncated": truncated})
}
