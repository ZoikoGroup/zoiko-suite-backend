package handler

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"sort"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/payroll-run-svc/internal/domain"
	"zoiko.io/payroll-run-svc/internal/store"
)

// ReadinessStore is the read-only surface the payment-readiness view needs.
type ReadinessStore interface {
	GetPayrollRun(ctx context.Context, id string) (*domain.PayrollRun, error)
	ListPayrollRunRefs(ctx context.Context, f store.RunRefFilter) ([]domain.PayrollRunRef, error)
	ListPaymentInstructions(ctx context.Context, f store.InstructionFilter) ([]domain.PaymentInstruction, error)
	CloseGateFor(ctx context.Context, legalEntityID, period string) (*domain.CloseGate, error)
}

type ReadinessHandler struct {
	store   ReadinessStore
	authz   AuthZClient
	log     *zap.Logger
	filings *FilingGate
}

// WithFilings adds statutory filings to the close gate this view reports.
func (h *ReadinessHandler) WithFilings(fg *FilingGate) *ReadinessHandler {
	h.filings = fg
	return h
}

func NewReadiness(st ReadinessStore, authz AuthZClient, log *zap.Logger) *ReadinessHandler {
	return &ReadinessHandler{store: st, authz: authz, log: log}
}

func RegisterReadinessRoutes(r chi.Router, h *ReadinessHandler) {
	r.Get("/v1/payroll/wfp/payment-readiness/{run_id}", h.Get)
}

const maxReadinessInstructions = 500

type CurrencyTotal struct {
	Currency         string `json:"currency"`
	InstructionCount int    `json:"instruction_count"`
	Amount           string `json:"amount"`
}

type InstructionSummary struct {
	Total int `json:"total"`
	// Truncated is true when more instructions may exist than were read; counts are then lower bounds.
	Truncated bool           `json:"truncated"`
	ByState   map[string]int `json:"by_state"`
	// BankingByStatus counts the Banking attempt status as the service recorded it.
	// A handoff is NOT settlement: settlement and finality belong to Banking.
	BankingByStatus map[string]int `json:"banking_by_status"`
	// ApprovalsMissing is the signatures still needed across VALIDATED instructions.
	ApprovalsMissing int `json:"approvals_missing"`
	// ByCurrency is never summed across currencies.
	ByCurrency []CurrencyTotal `json:"by_currency"`
}

type ReadinessRunRef struct {
	RunRefID        string `json:"run_ref_id"`
	AcceptanceState string `json:"acceptance_state"`
	PayrollPeriodID string `json:"payroll_period_id"`
	PayDate         string `json:"pay_date"`
}

type PaymentReadiness struct {
	PayrollRunID string `json:"payroll_run_id"`
	RunStatus    string `json:"run_status"`
	// Promoted is true when the run has been turned into a WFP result (a run-ref exists).
	Promoted     bool                `json:"promoted"`
	RunRef       *ReadinessRunRef    `json:"run_ref,omitempty"`
	Instructions *InstructionSummary `json:"instructions,omitempty"`
	// CloseGate is nil when the caller may not view it or the run is not promoted; CloseGateNote says why.
	CloseGate     *domain.CloseGate `json:"close_gate,omitempty"`
	CloseGateNote string            `json:"close_gate_note,omitempty"`
	Note          string            `json:"note"`
}

func (h *ReadinessHandler) Get(w http.ResponseWriter, r *http.Request) {
	principal := strings.TrimSpace(r.Header.Get("X-Principal-Id"))
	if principal == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", string(domain.ErrIdentityMissing))
		return
	}
	runID := chi.URLParam(r, "run_id")
	if _, err := uuid.Parse(runID); err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "run_id must be a UUID")
		return
	}
	run, err := h.store.GetPayrollRun(r.Context(), runID)
	if errors.Is(err, domain.ErrPayrollRunNotFound) {
		writeError(w, http.StatusNotFound, "run_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("readiness: load run", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principal, run.LegalEntityID, actionPayView); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "forbidden", err.Error())
		} else {
			writeError(w, http.StatusServiceUnavailable, "authz_unavailable", err.Error())
		}
		return
	}

	out := PaymentReadiness{
		PayrollRunID: run.RunID, RunStatus: string(run.Status),
		Note: "Banking hand-off is not settlement: settlement and finality are read from payment-status-svc, which this view does not read.",
	}

	refs, err := h.store.ListPayrollRunRefs(r.Context(), store.RunRefFilter{PayrollRunID: run.RunID})
	if err != nil {
		h.log.Error("readiness: list run refs", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll store unavailable")
		return
	}
	ref := chooseRunRef(refs)
	if ref == nil {
		out.CloseGateNote = "The run has not been promoted to a payroll result, so there is nothing to pay or close yet."
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Promoted = true
	out.RunRef = &ReadinessRunRef{RunRefID: ref.RunRefID, AcceptanceState: ref.AcceptanceState, PayrollPeriodID: ref.PayrollPeriodID, PayDate: ref.PayDate}

	instrs, err := h.store.ListPaymentInstructions(r.Context(), store.InstructionFilter{
		RunRefID: ref.RunRefID, LegalEntityID: ref.LegalEntityID, Limit: maxReadinessInstructions,
	})
	if err != nil {
		h.log.Error("readiness: list instructions", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "payroll payment store unavailable")
		return
	}
	out.Instructions = summarizeInstructions(instrs)

	if err := h.authz.CheckAllowed(r.Context(), principal, ref.LegalEntityID, actionGateView); err != nil {
		if errors.Is(err, domain.ErrAuthorizationDenied) {
			out.CloseGateNote = "You are not permitted to view the close gate."
		} else {
			out.CloseGateNote = "Authorization could not be checked, so the close gate is not shown."
		}
	} else if g, gerr := h.store.CloseGateFor(r.Context(), ref.LegalEntityID, ref.PayrollPeriodID); gerr != nil {
		h.log.Error("readiness: close gate", zap.Error(gerr))
		out.CloseGateNote = "The close gate could not be read."
	} else {
		h.filings.Apply(r.Context(), strings.TrimSpace(r.Header.Get("X-Tenant-Id")), g)
		out.CloseGate = g
	}
	writeJSON(w, http.StatusOK, out)
}

// chooseRunRef prefers the ACCEPTED run-ref; otherwise the most recent version, so
// a rejected or superseded promotion is still reported rather than hidden.
func chooseRunRef(refs []domain.PayrollRunRef) *domain.PayrollRunRef {
	var best *domain.PayrollRunRef
	for i := range refs {
		r := &refs[i]
		if r.AcceptanceState == domain.AcceptanceAccepted {
			return r
		}
		if best == nil || r.SourceRunVersion > best.SourceRunVersion {
			best = r
		}
	}
	return best
}

func summarizeInstructions(in []domain.PaymentInstruction) *InstructionSummary {
	s := &InstructionSummary{
		Total: len(in), Truncated: len(in) >= maxReadinessInstructions,
		ByState: map[string]int{}, BankingByStatus: map[string]int{}, ByCurrency: []CurrencyTotal{},
	}
	type acc struct {
		n   int
		sum *big.Rat
	}
	cur := map[string]*acc{}
	for _, p := range in {
		s.ByState[p.State]++
		if p.BankingStatus != nil && *p.BankingStatus != "" {
			s.BankingByStatus[*p.BankingStatus]++
		}
		if p.State == domain.PayValidated && p.RequiredSignatures > p.SignaturesCollected {
			s.ApprovalsMissing += p.RequiredSignatures - p.SignaturesCollected
		}
		// Cancelled and superseded instructions are not payable and are left out of the totals.
		if p.State == domain.PayCancelled || p.State == domain.PaySuperseded {
			continue
		}
		a := cur[p.Currency]
		if a == nil {
			a = &acc{sum: new(big.Rat)}
			cur[p.Currency] = a
		}
		a.n++
		if amt, err := domain.ParseDecimal(p.Amount); err == nil {
			a.sum.Add(a.sum, amt)
		}
	}
	for c, a := range cur {
		s.ByCurrency = append(s.ByCurrency, CurrencyTotal{Currency: c, InstructionCount: a.n, Amount: domain.FormatDecimal(a.sum)})
	}
	sort.Slice(s.ByCurrency, func(i, j int) bool { return s.ByCurrency[i].Currency < s.ByCurrency[j].Currency })
	return s
}
