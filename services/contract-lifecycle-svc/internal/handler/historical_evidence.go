package handler

import (
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// ZS-LEG-DEC-055 L17: restricted intake and independent review of historical execution evidence. It is deliberately
// NOT part of the execution commands: a contract with no approved signing authority profile stays refused for those
// (422 authority_profile_required), and nothing here moves the contract, claims valid execution or satisfies a gate.
const (
	actionHistoricalIntake = "CONTRACT_HISTORICAL_EVIDENCE_INTAKE"
	actionHistoricalReview = "CONTRACT_HISTORICAL_EVIDENCE_REVIEW"
	// actionHistoricalRead guards the quarantine list (reading UNVERIFIED, quarantined evidence is restricted too).
	actionHistoricalRead = "CONTRACT_HISTORICAL_EVIDENCE_READ"
)

// WithHistoricalEvidence wires the historical-evidence routes. Without it they are not mounted.
func (h *Handler) WithHistoricalEvidence(s store.HistoricalEvidenceStore) *Handler {
	h.hist = s
	return h
}

func registerHistoricalEvidence(r chi.Router, h *Handler) {
	r.Get("/{id}/historical-evidence", h.ListHistoricalEvidence)
	r.Post("/{id}/historical-evidence", h.IntakeHistoricalEvidence)
	r.Post("/{id}/historical-evidence/{evidence_id}/review", withMandatoryExpectedVersion(h.ReviewHistoricalEvidence))
}

func (h *Handler) writeHistoricalErr(w http.ResponseWriter, what string, err error) {
	var he *domain.HistoricalError
	switch {
	case errors.As(err, &he):
		writeCoded(w, he.Status, he.Code, he.Message)
	case errors.Is(err, domain.ErrHistoricalEvidenceNotFound):
		writeCoded(w, http.StatusNotFound, "historical_evidence_not_found", err.Error())
	default:
		h.writeLifecycleErr(w, what, err)
	}
}

func (h *Handler) IntakeHistoricalEvidence(w http.ResponseWriter, r *http.Request) {
	var req domain.IntakeHistoricalEvidenceRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(today()); err != nil {
		h.writeHistoricalErr(w, "", err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, actionHistoricalIntake)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.SubmittedBy) {
		return
	}
	check := ""
	if ck := h.checkVaultRef(r.Context(), principalID, r.Header.Get("X-Correlation-ID"), req.DocumentRef, req.DocumentSHA256); ck != nil {
		if refuseMismatch(w, []*domain.ReferenceCheck{ck}) {
			return
		}
		if ck.Status == domain.RefVerified && req.DocumentSHA256 != "" {
			check = "VERIFIED"
		}
	}
	e, err := h.hist.IntakeHistoricalEvidence(r.Context(), c.ContractID, req, check, auditOf(r, principalID))
	if err != nil {
		h.writeHistoricalErr(w, "failed to record historical evidence", err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

func (h *Handler) ReviewHistoricalEvidence(w http.ResponseWriter, r *http.Request) {
	var req domain.ReviewHistoricalEvidenceRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		h.writeHistoricalErr(w, "", err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, actionHistoricalReview)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.ReviewedBy) {
		return
	}
	if !canonicalHuman(r, principalID) {
		writeCoded(w, http.StatusForbidden, domain.CodeHistoricalEvidenceNotHuman, "historical evidence is reviewed by a canonical human principal, not a workload or delegated account")
		return
	}
	e, err := h.hist.ReviewHistoricalEvidence(r.Context(), c.ContractID, chi.URLParam(r, "evidence_id"), req, auditOf(r, principalID))
	if err != nil {
		h.writeHistoricalErr(w, "failed to review historical evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, e)
}

// ListHistoricalEvidence is the quarantine list; it needs its own read permission.
func (h *Handler) ListHistoricalEvidence(w http.ResponseWriter, r *http.Request) {
	_, c, ok := h.contractFor(w, r, actionHistoricalRead)
	if !ok {
		return
	}
	es, err := h.hist.ListHistoricalEvidence(r.Context(), c.ContractID)
	if err != nil {
		h.writeHistoricalErr(w, "failed to list historical evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"evidence": es, "total": len(es), "notice": domain.HistoricalNotice})
}
