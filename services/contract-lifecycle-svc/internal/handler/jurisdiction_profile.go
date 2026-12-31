package handler

import (
	"context"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/jurisdictions"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// WithJurisdictionProfiles wires reads of the contract jurisdiction profile (CTO directive Q9). Without it a contract
// is reported with its separate jurisdiction fields empty and jurisdiction_review NOT_CHECKED.
func (h *Handler) WithJurisdictionProfiles(s store.JurisdictionProfileStore) *Handler {
	h.jprofiles = s
	return h
}

// profileOf loads the contract's profile (LEGACY / NOT_CHECKED when none is recorded or the store is not wired).
func (h *Handler) profileOf(ctx context.Context, contractID string) domain.JurisdictionProfile {
	if h.jprofiles == nil {
		return domain.LegacyJurisdictionProfile()
	}
	p, err := h.jprofiles.LoadJurisdictionProfile(ctx, contractID)
	if err != nil || p == nil {
		// An unreadable profile is reported as NOT_CHECKED; the store-level gate reads it itself and fails closed.
		return domain.LegacyJurisdictionProfile()
	}
	return *p
}

// attachJurisdiction fills c's separate jurisdiction fields, review state and warning from the stored profile.
func (h *Handler) attachJurisdiction(ctx context.Context, c *domain.Contract) {
	c.JurisdictionProfile = h.profileOf(ctx, c.ContractID)
	c.JurisdictionProfile.WithWarning(c.Jurisdiction)
}

// profileFromCreate validates the separate jurisdiction inputs of a create request. Any invalid shape is a 422.
func profileFromCreate(req *domain.CreateContractRequest) (domain.JurisdictionProfile, error) {
	p := domain.JurisdictionProfile{JurisdictionReview: domain.JurisdictionNotChecked,
		JurisdictionGate: domain.JurisdictionGateEnforced, Provenance: domain.ProvenanceNative}
	var err error
	if p.ForumJurisdiction, err = domain.NormalizeGeography("forum_jurisdiction", "invalid_forum_jurisdiction", req.ForumJurisdiction); err != nil {
		return p, err
	}
	if p.IncorporationJurisdiction, err = domain.NormalizeGeography("incorporation_jurisdiction", "invalid_incorporation_jurisdiction", req.IncorporationJurisdiction); err != nil {
		return p, err
	}
	if p.PerformanceLocation, err = domain.NormalizeGeography("performance_location", "invalid_performance_location", req.PerformanceLocation); err != nil {
		return p, err
	}
	if p.RegulatoryRegimes, err = domain.NormalizeRegimes(req.RegulatoryRegimes); err != nil {
		return p, err
	}
	if len(p.RegulatoryRegimes) == 0 {
		p.RegulatoryRegimes = nil
	}
	if p.UnresolvedJurisdictionRef, err = domain.NormalizeUnresolvedRef(req.JurisdictionUnresolvedRef); err != nil {
		return p, err
	}
	if p.UnresolvedJurisdictionRef != "" && req.Jurisdiction != "" {
		return p, &domain.JurisdictionFieldError{Code: "jurisdiction_conflict",
			Message: "jurisdiction_unresolved_ref is only for a jurisdiction that is not resolved to a code; do not send it with jurisdiction"}
	}
	if err := importSourceFromCreate(req); err != nil {
		return p, err
	}
	if req.ImportedExecutedInstrument {
		p.Provenance = domain.ProvenanceImportedUnverified
		p.ImportSourceReference = strings.TrimSpace(req.ImportSourceReference)
		p.ImportSourceSHA256 = req.ImportSourceSHA256
		if p.ImportSourceReference == "" {
			return p, &domain.JurisdictionFieldError{Code: "import_source_reference_required",
				Message: "import_source_reference is required to record an externally executed instrument as UNVERIFIED historical evidence"}
		}
	} else if strings.TrimSpace(req.ImportSourceReference) != "" {
		return p, &domain.JurisdictionFieldError{Code: "import_source_reference_required",
			Message: "import_source_reference is only valid with imported_executed_instrument"}
	}
	return p, nil
}

// patchProfile applies the separate jurisdiction inputs of an update request to the loaded profile.
func patchProfile(p domain.JurisdictionProfile, req *domain.UpdateContractRequest, governing string) (domain.JurisdictionProfile, error) {
	var err error
	if req.ForumJurisdiction != "" {
		if p.ForumJurisdiction, err = domain.NormalizeGeography("forum_jurisdiction", "invalid_forum_jurisdiction", req.ForumJurisdiction); err != nil {
			return p, err
		}
	}
	if req.IncorporationJurisdiction != "" {
		if p.IncorporationJurisdiction, err = domain.NormalizeGeography("incorporation_jurisdiction", "invalid_incorporation_jurisdiction", req.IncorporationJurisdiction); err != nil {
			return p, err
		}
	}
	if req.PerformanceLocation != "" {
		if p.PerformanceLocation, err = domain.NormalizeGeography("performance_location", "invalid_performance_location", req.PerformanceLocation); err != nil {
			return p, err
		}
	}
	if req.RegulatoryRegimes != nil {
		if p.RegulatoryRegimes, err = domain.NormalizeRegimes(*req.RegulatoryRegimes); err != nil {
			return p, err
		}
		if len(p.RegulatoryRegimes) == 0 {
			p.RegulatoryRegimes = nil
		}
	}
	if req.JurisdictionUnresolvedRef != "" {
		if p.UnresolvedJurisdictionRef, err = domain.NormalizeUnresolvedRef(req.JurisdictionUnresolvedRef); err != nil {
			return p, err
		}
	}
	if governing != "" && p.UnresolvedJurisdictionRef != "" && req.Jurisdiction != "" {
		// A resolved governing-law code replaces an unresolved reference.
		p.UnresolvedJurisdictionRef = ""
	}
	return p, nil
}

// writeJurisdictionFieldErr answers 422 for a syntactically invalid jurisdiction input. It reports whether err was one.
func writeJurisdictionFieldErr(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if fe, ok := err.(*domain.JurisdictionFieldError); ok {
		writeCoded(w, http.StatusUnprocessableEntity, fe.Code, fe.Message)
		return true
	}
	writeCoded(w, http.StatusUnprocessableEntity, "invalid_jurisdiction", err.Error())
	return true
}

// rulesDependencyDown answers 503 jurisdiction_rules_unavailable and returns true when a PROTECTED action needs the
// rules service for a contract's governing-law code and the service is configured but did not answer. It is never
// applied to drafting, and not to a LEGACY-gated contract (which the gate does not block).
func (h *Handler) rulesDependencyDown(w http.ResponseWriter, r *http.Request, c *domain.Contract, principalID string) bool {
	if c.Jurisdiction == "" || h.jprofiles == nil {
		return false
	}
	pr, ok := h.jurisdictions.(jurisdictions.Prober)
	if !ok || pr == nil {
		return false
	}
	if p := h.profileOf(r.Context(), c.ContractID); p.JurisdictionGate == domain.JurisdictionGateLegacy {
		return false
	}
	if pr.Reachable(r.Context(), middleware.GetTenantID(r.Context()), principalID, c.Jurisdiction) {
		return false
	}
	writeCoded(w, http.StatusServiceUnavailable, domain.CodeRulesUnavailable,
		"jurisdiction-rules-svc is unavailable; this protected action cannot proceed until the rules dependency answers")
	return true
}

// writeJurisdictionBlock answers a *domain.JurisdictionBlock with 422 and its stable code. It reports whether it did.
func writeJurisdictionBlock(w http.ResponseWriter, err error) bool {
	b, ok := err.(*domain.JurisdictionBlock)
	if !ok {
		if wrapped, is := unwrapBlock(err); is {
			b = wrapped
		} else {
			return false
		}
	}
	writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{
		"error": b.Reason, "code": b.Code, "action": b.Action, "jurisdiction_review": domain.JurisdictionNotChecked})
	return true
}

func unwrapBlock(err error) (*domain.JurisdictionBlock, bool) {
	for err != nil {
		if b, ok := err.(*domain.JurisdictionBlock); ok {
			return b, true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return nil, false
		}
		err = u.Unwrap()
	}
	return nil, false
}

// JurisdictionGate reports, for one protected action, whether jurisdiction blocks it. Other services that own a
// regulatory submission or a legal-deadline certification ask this before acting. 200 always carries allowed.
func (h *Handler) JurisdictionGate(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	action := strings.ToUpper(strings.TrimSpace(r.URL.Query().Get("action")))
	if !domain.ValidJurisdictionAction(action) {
		writeCoded(w, http.StatusBadRequest, "invalid_action",
			"action must be one of APPROVE, SEND_FOR_SIGNATURE, EXECUTE, REGULATORY_SUBMISSION, LEGAL_DEADLINE_CERTIFICATION")
		return
	}
	c, err := h.store.GetContract(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to get contract", err)
		return
	}
	p := h.profileOf(r.Context(), c.ContractID)
	required := false
	if action == domain.ActionApprove && h.jprofiles != nil {
		if req, err := h.jprofiles.JurisdictionPolicyRequired(r.Context(), c.ContractID); err == nil {
			required = req
		} else {
			h.writeLifecycleErr(w, "failed to read review policy", err)
			return
		}
	}
	p.WithWarning(c.Jurisdiction)
	out := map[string]interface{}{"contract_id": c.ContractID, "action": action, "allowed": true,
		"jurisdiction_review": p.JurisdictionReview, "jurisdiction_gate": p.JurisdictionGate, "provenance": p.Provenance}
	if p.JurisdictionWarning != "" {
		out["jurisdiction_warning"] = p.JurisdictionWarning
	}
	// REGULATORY_SUBMISSION and LEGAL_DEADLINE_CERTIFICATION are not commands of this service, so a LEGACY contract is
	// not exempt from them: nothing legacy ever relied on them being open.
	pp := p
	if action == domain.ActionRegulatorySubmission || action == domain.ActionLegalDeadlineCertified {
		pp.JurisdictionGate = domain.JurisdictionGateEnforced
	}
	if b := domain.EvaluateJurisdictionGate(pp, action, required); b != nil {
		out["allowed"], out["code"], out["reason"] = false, b.Code, b.Reason
	}
	if out["allowed"] == true && c.Jurisdiction != "" {
		if pr, ok := h.jurisdictions.(jurisdictions.Prober); ok && pr != nil && h.jprofiles != nil &&
			!pr.Reachable(r.Context(), middleware.GetTenantID(r.Context()), principalID, c.Jurisdiction) {
			writeCoded(w, http.StatusServiceUnavailable, domain.CodeRulesUnavailable,
				"jurisdiction-rules-svc is unavailable; this protected action cannot proceed until the rules dependency answers")
			return
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// WithImportScanner declares that a malware scanner is configured for imported instruments. No implementation exists
// or is wired in this service; with a scanner an import is created NOT_SCANNED, without one NOT_CONFIGURED. Nothing
// here records a scan result: that needs a Legal/Security design decision, so an import stays quarantined.
func (h *Handler) WithImportScanner(s domain.Scanner) *Handler {
	h.importScanner = s
	return h
}

// importScanStatus is the scan status a newly imported instrument starts with.
func (h *Handler) importScanStatus() string {
	if h.importScanner == nil {
		return domain.ScanNotConfigured
	}
	return domain.ScanNotScanned
}
