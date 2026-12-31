package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/authz"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/esign"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// SignatureEvidenceClient reads the signing state of a contract from the
// e-signature service.
type SignatureEvidenceClient interface {
	ContractSignatureStatus(ctx context.Context, tenantID, principalID, legalEntityID, contractID string) (*esign.Status, error)
}

// gateInput is what the caller supplies to the gate besides the contract.
type gateInput struct {
	// Signatory is the platform principal signing for the entity.
	Signatory string
	// DocumentHash, when given, must equal the hash sealed in the completion
	// evidence of the envelope that completed the contract.
	DocumentHash string
	// Principal is the authenticated caller, used to read the e-signature service.
	Principal string
	// Correlation is the caller's correlation id, forwarded to the services the gate reads.
	Correlation string
}

// WithSignatureEvidence wires the completed-signature check. Round 2 Q13: this check always blocks. A contract with no
// completed envelope cannot be executed, and no setting turns the check advisory; the required parameter is kept for
// callers but is ignored (it was the CONTRACT_REQUIRE_COMPLETED_SIGNATURE=false bypass).
func (h *Handler) WithSignatureEvidence(c SignatureEvidenceClient, _ bool) *Handler {
	h.esign = c
	h.esignRequired = true
	return h
}

// SignerAuthorityClient asks whether a named principal may sign a contract of
// a given value for a legal entity. Implementations fail closed: any error that
// is not a clear denial means the answer could not be had.
type SignerAuthorityClient interface {
	CheckSignerAuthority(ctx context.Context, signatoryID, legalEntityID string, amount float64, currency string, requireLimit bool) error
}

// Action types for the deviation routes.
const (
	actionDeviationRaise = "CONTRACT_DEVIATION_RAISE"
	actionDeviationClear = "CONTRACT_DEVIATION_CLEAR"
)

// WithSignerAuthority wires the signatory-authority check into the execution
// gate. Round 2 Q13: a signatory with no applicable authority limit is always a refusal rather than a pass (the
// requireLimit parameter is kept for callers but ignored; it was the CONTRACT_SIGNER_REQUIRE_AUTHORITY_LIMIT=false
// bypass). Without a client the gate cannot clear a contract: the check reports UNAVAILABLE and execution is refused.
func (h *Handler) WithSignerAuthority(c SignerAuthorityClient, _ bool) *Handler {
	h.signer = c
	h.signerRequireLimit = true
	return h
}

// evaluateGate runs every execution-gate check for the contract and returns the
// full verdict. Nothing short-circuits: the caller sees every blocker at once.
//
// The gate is what makes "no contract becomes active without governed approval
// and signatory validation" true at the execution step:
//
//	contract_approved    the contract is APPROVED (approve itself needs a granted
//	                     governance decision and a second person)
//	signature_sent       signature was requested
//	deviations_cleared   no deviation is open or rejected
//	signatory_authority  the named signatory holds CONTRACT_SIGN and is within
//	                     their authority limit for the contract value
//
//	signature_completed  an e-signature envelope bound to the contract is SIGNED
//	                     with sealed completion evidence. Advisory (reported, not
//	                     blocking) unless CONTRACT_REQUIRE_COMPLETED_SIGNATURE is on.
//
//	evidence_manifest    evidence-manifest-svc holds a sealed legal evidence manifest for the
//	                     contract that covers the signed artifact digest (T49). Advisory unless
//	                     CONTRACT_REQUIRE_EVIDENCE_MANIFEST is on; when required, an error, timeout,
//	                     ready=false or unreachable service blocks, with the service's reason codes.
func (h *Handler) evaluateGate(ctx context.Context, c *domain.Contract, in gateInput) *domain.ExecutionReadiness {
	signatoryID := in.Signatory
	out := &domain.ExecutionReadiness{ContractID: c.ContractID, SignatoryPrincipalID: signatoryID}

	// 1. Approval.
	if c.Status == domain.ContractStatusApproved {
		out.Checks = append(out.Checks, domain.ExecutionCheck{Code: domain.CheckContractApproved, Status: domain.CheckPass})
	} else {
		out.Checks = append(out.Checks, domain.ExecutionCheck{
			Code: domain.CheckContractApproved, Status: domain.CheckBlocked,
			Detail: fmt.Sprintf("contract is %s, not APPROVED", c.Status),
		})
	}

	// 2. Signature requested.
	if c.SignatureStatus == domain.SignatureStatusSent || c.SignatureStatus == domain.SignatureStatusPartiallySigned {
		out.Checks = append(out.Checks, domain.ExecutionCheck{Code: domain.CheckSignatureSent, Status: domain.CheckPass})
	} else {
		out.Checks = append(out.Checks, domain.ExecutionCheck{
			Code: domain.CheckSignatureSent, Status: domain.CheckBlocked,
			Detail: fmt.Sprintf("signature status is %s; signature has not been sent", c.SignatureStatus),
		})
	}

	// 3. Deviations.
	out.Checks = append(out.Checks, h.deviationCheck(ctx, c.ContractID))

	// 4. Signatory authority.
	out.Checks = append(out.Checks, h.signatoryCheck(ctx, c, signatoryID))

	// 5. Completed e-signature (advisory unless enforcement is configured).
	out.Checks = append(out.Checks, h.signatureCheck(ctx, c, in))

	// 6. Sealed legal evidence manifest (advisory unless CONTRACT_REQUIRE_EVIDENCE_MANIFEST is on).
	out.Checks = append(out.Checks, h.contractManifestCheck(ctx, c, in))

	// 7. Execution policy (Q11, mandatory and never advisory): no APPROVED policy for this contract type x jurisdiction x
	// PROVIDER_ESIGN blocks, and a formality the provider path cannot evidence is never waived.
	out.Checks = append(out.Checks, h.executionPolicyCheck(ctx, c))

	// 8. Authority sufficiency (Q7): a covering APPROVED signing authority profile cannot be satisfied on the provider
	// path, which carries no signer capacity; with none, the check is advisory unless REQUIRE_AUTHORITY_PROFILE is on.
	out.Checks = append(out.Checks, h.authorityProfileCheck(ctx, c))

	if h.ext != nil {
		if links, err := h.ext.ListClauseLinks(ctx, c.ContractID, false); err == nil {
			n := domain.HighRiskClauseCount(links)
			out.HighRiskClauseCount = &n
		}
	}

	out.Ready = true
	for _, ck := range out.Checks {
		if ck.Status != domain.CheckPass && !ck.Advisory {
			out.Ready = false
		}
	}
	return out
}

// signatureCheck reads whether a completed signing envelope is bound to the
// contract. It is advisory unless h.esignRequired. The check passes only on
// SIGNED plus sealed completion evidence; a document hash supplied by the
// caller must match the hash sealed in that evidence.
func (h *Handler) signatureCheck(ctx context.Context, c *domain.Contract, in gateInput) domain.ExecutionCheck {
	ck := domain.ExecutionCheck{Code: domain.CheckSignatureCompleted, Advisory: !h.esignRequired}
	if h.esign == nil {
		ck.Status, ck.Detail = domain.CheckUnavailable, "no e-signature service is configured"
		return ck
	}
	st, err := h.esign.ContractSignatureStatus(ctx, middleware.GetTenantID(ctx), in.Principal, c.LegalEntityID, c.ContractID)
	if err != nil {
		ck.Status, ck.Detail = domain.CheckUnavailable, "the e-signature service could not be reached, so completion could not be confirmed"
		return ck
	}
	done := st.CompletedEnvelope()
	if done == nil {
		ck.Status = domain.CheckBlocked
		ck.Detail = fmt.Sprintf("no completed e-signature envelope is bound to this contract (%d envelope(s) found)", len(st.Envelopes))
		return ck
	}
	if in.DocumentHash != "" && !strings.EqualFold(in.DocumentHash, done.CompletedArtifactHash) {
		ck.Status = domain.CheckBlocked
		ck.Detail = "document_hash does not match the hash sealed in the completion evidence"
		return ck
	}
	ck.Status = domain.CheckPass
	return ck
}

func (h *Handler) deviationCheck(ctx context.Context, contractID string) domain.ExecutionCheck {
	devs, err := h.store.ListDeviations(ctx, contractID)
	if err != nil {
		return domain.ExecutionCheck{Code: domain.CheckDeviationsCleared, Status: domain.CheckUnavailable, Detail: "deviations could not be read"}
	}
	blocking := 0
	for _, d := range devs {
		if d.Status.Blocks() {
			blocking++
		}
	}
	if blocking > 0 {
		return domain.ExecutionCheck{
			Code: domain.CheckDeviationsCleared, Status: domain.CheckBlocked,
			Detail: fmt.Sprintf("%d deviation(s) are open or rejected", blocking),
		}
	}
	return domain.ExecutionCheck{Code: domain.CheckDeviationsCleared, Status: domain.CheckPass}
}

func (h *Handler) signatoryCheck(ctx context.Context, c *domain.Contract, signatoryID string) domain.ExecutionCheck {
	if signatoryID == "" {
		return domain.ExecutionCheck{
			Code: domain.CheckSignatoryAuthority, Status: domain.CheckNotEvaluated,
			Detail: "signatory_principal_id was not given, so signing authority was not checked",
		}
	}
	if h.signer == nil {
		return domain.ExecutionCheck{
			Code: domain.CheckSignatoryAuthority, Status: domain.CheckUnavailable,
			Detail: "no signer-authority checker is configured",
		}
	}
	err := h.signer.CheckSignerAuthority(ctx, signatoryID, c.LegalEntityID, c.TotalValue, c.Currency, h.signerRequireLimit)
	switch {
	case err == nil:
		return domain.ExecutionCheck{Code: domain.CheckSignatoryAuthority, Status: domain.CheckPass}
	case errors.Is(err, authz.ErrAuthorizationDenied):
		detail := "signatory is not authorized to sign a contract of this value"
		var denied *authz.SignerDeniedError
		if errors.As(err, &denied) && denied.Basis != "" {
			detail += " (" + denied.Basis + ")"
		}
		return domain.ExecutionCheck{Code: domain.CheckSignatoryAuthority, Status: domain.CheckBlocked, Detail: detail}
	default:
		return domain.ExecutionCheck{
			Code: domain.CheckSignatoryAuthority, Status: domain.CheckUnavailable,
			Detail: "authorization service could not be reached, so signing authority could not be confirmed",
		}
	}
}

// writeGateRefusal answers a failed gate: 503 when a check could not be made
// (fail closed, and retryable), 422 when a check was made and refused.
func writeGateRefusal(w http.ResponseWriter, r *domain.ExecutionReadiness) {
	status, code, msg := http.StatusUnprocessableEntity, "execution_blocked", "contract cannot be executed: one or more gate checks did not pass"
	if r.Unavailable() {
		status, code, msg = http.StatusServiceUnavailable, "execution_gate_unavailable", "execution gate could not be evaluated, so execution was refused"
	} else {
		// A blocked execution policy carries its own stable code (execution_policy_required, execution_formalities_unmet).
		for _, ck := range r.Checks {
			if ck.Code == domain.CheckExecutionPolicy && ck.Status == domain.CheckBlocked && len(ck.Reasons) > 0 {
				code = ck.Reasons[0]
			}
		}
	}
	writeJSON(w, status, map[string]interface{}{"error": msg, "code": code, "readiness": r})
}

// ExecutionReadiness reports every gate check for a contract without changing
// anything, so the console can show why execution is blocked before anyone
// clicks. The signatory comes from ?signatory_principal_id=; without it the
// signing-authority check reports NOT_EVALUATED.
//
// Evaluating a signatory asks authorization-svc for a decision about them, and
// that decision is recorded there like any other.
func (h *Handler) ExecutionReadiness(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	c, err := h.store.GetContract(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to get contract", err)
		return
	}
	hash, err := domain.NormalizeDocumentHash(r.URL.Query().Get("document_hash"))
	if err != nil {
		writeCoded(w, http.StatusBadRequest, "invalid_document_hash", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, h.evaluateGate(r.Context(), c, gateInput{
		Signatory:    r.URL.Query().Get("signatory_principal_id"),
		DocumentHash: hash,
		Principal:    r.Header.Get("X-Principal-Id"),
		Correlation:  r.Header.Get("X-Correlation-ID"),
	}))
}

// RaiseDeviation records a departure from standard clause language against a
// contract. It blocks execution until cleared by someone else.
func (h *Handler) RaiseDeviation(w http.ResponseWriter, r *http.Request) {
	contractID := chi.URLParam(r, "id")

	var req domain.RaiseDeviationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Description == "" {
		writeError(w, http.StatusBadRequest, "description is required")
		return
	}
	if req.RiskLevel == "" {
		req.RiskLevel = domain.DeviationRiskMedium
	}
	if !req.RiskLevel.Valid() {
		writeError(w, http.StatusBadRequest, "risk_level must be LOW, MEDIUM, HIGH or CRITICAL")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RaisedBy) {
		return
	}
	existing, err := h.store.GetContract(r.Context(), contractID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, actionDeviationRaise); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	d := &domain.Deviation{
		ContractID:      contractID,
		ClauseID:        req.ClauseID,
		DeviationRuleID: req.DeviationRuleID,
		Description:     req.Description,
		RiskLevel:       req.RiskLevel,
	}
	if err := h.store.CreateDeviation(r.Context(), d, auditOf(r, principalID)); err != nil {
		h.writeLifecycleErr(w, "failed to raise deviation", err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

// ListDeviations returns every deviation raised against the contract.
func (h *Handler) ListDeviations(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	contractID := chi.URLParam(r, "id")
	if _, err := h.store.GetContract(r.Context(), contractID); err != nil {
		h.writeLifecycleErr(w, "failed to get contract", err)
		return
	}
	devs, err := h.store.ListDeviations(r.Context(), contractID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to list deviations", err)
		return
	}
	if devs == nil {
		devs = []domain.Deviation{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"deviations": devs, "total": len(devs)})
}

// decideDeviation builds the handler for one decision. Clear and reject need
// CONTRACT_DEVIATION_CLEAR; withdraw is the raiser's own act and needs
// CONTRACT_DEVIATION_RAISE. The segregation-of-duties rules are enforced by the
// store under lock.
func (h *Handler) decideDeviation(decision domain.DeviationDecision) http.HandlerFunc {
	action := actionDeviationClear
	if decision == domain.DeviationDecisionWithdraw {
		action = actionDeviationRaise
	}
	return func(w http.ResponseWriter, r *http.Request) {
		contractID := chi.URLParam(r, "id")
		deviationID := chi.URLParam(r, "deviation_id")

		// The body is optional (a note); an empty body is not an error.
		var req domain.DecideDeviationRequest
		if r.ContentLength != 0 {
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeError(w, http.StatusBadRequest, "invalid request body")
				return
			}
		}

		principalID, ok := h.requirePrincipal(w, r)
		if !ok {
			return
		}
		if !requireActor(w, principalID, req.DecidedBy) {
			return
		}
		existing, err := h.store.GetContract(r.Context(), contractID)
		if err != nil {
			h.writeLifecycleErr(w, "failed to fetch contract", err)
			return
		}
		if err := h.authz.CheckAllowed(r.Context(), principalID, existing.LegalEntityID, action); err != nil {
			h.writeAuthzErr(w, err)
			return
		}

		d, err := h.store.DecideDeviation(r.Context(), contractID, deviationID, decision, req.Note, auditOf(r, principalID))
		if err != nil {
			h.writeLifecycleErr(w, "failed to decide deviation", err)
			return
		}
		writeJSON(w, http.StatusOK, d)
	}
}
