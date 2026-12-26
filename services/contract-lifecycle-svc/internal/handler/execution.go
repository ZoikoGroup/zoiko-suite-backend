package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/boardresolutions"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// CTO directive Q11 — execution policy, external execution evidence and its independent review.

// Action types passed to authorization-svc. They are not registered centrally by this change.
const (
	actionExecPolicyAuthor   = "CONTRACT_EXECUTION_POLICY_AUTHOR"
	actionExecPolicyApprove  = "CONTRACT_EXECUTION_POLICY_APPROVE"
	actionExecPolicyRetire   = "CONTRACT_EXECUTION_POLICY_RETIRE"
	actionExecEvidenceSubmit = "CONTRACT_EXECUTION_EVIDENCE_SUBMIT"
	actionExecEvidenceReview = "CONTRACT_EXECUTION_EVIDENCE_REVIEW"
)

// WithExecution wires execution policies, external execution evidence and its review. Without it the execution gate's
// execution_policy check reports NOT_CONFIGURED and blocks: the gate is never silently open.
func (h *Handler) WithExecution(s store.ExecutionStore) *Handler {
	h.exec = s
	return h
}

// withMandatoryExpectedVersion is withExpectedVersion for the Q11 commands: the precondition is ALWAYS required,
// whatever REQUIRE_EXPECTED_VERSION says. Missing -> 428 expected_version_required; malformed -> 400
// invalid_expected_version; stale -> 409 version_conflict from the store under the row lock.
func withMandatoryExpectedVersion(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		v, ok, err := parseExpectedVersion(r)
		if err != nil {
			writeCoded(w, http.StatusBadRequest, "invalid_expected_version", err.Error())
			return
		}
		if !ok {
			writeCoded(w, http.StatusPreconditionRequired, "expected_version_required",
				"expected_version (body) or X-Expected-Version (header) is required on this command; read the aggregate's row_version first")
			return
		}
		next(w, r.WithContext(store.WithExpectedVersion(r.Context(), v)))
	}
}

func registerExecution(r chi.Router, h *Handler) {
	r.Get("/{id}/execution-gate", h.ExecutionGate)
	r.Get("/{id}/execution-evidence", h.ListExecutionEvidence)
	r.Post("/{id}/execution-evidence", withMandatoryExpectedVersion(h.SubmitExecutionEvidence))
	r.Post("/{id}/execution-evidence/{submission_id}/review", withMandatoryExpectedVersion(h.ReviewExecutionEvidence))
}

// RegisterExecutionPolicyRoutes mounts the routes that are not under one contract.
func RegisterExecutionPolicyRoutes(r chi.Router, h *Handler) {
	if h.exec == nil {
		return
	}
	r.Get("/v1/execution-policies", h.ListExecutionPolicies)
	r.Post("/v1/execution-policies", h.CreateExecutionPolicy)
	r.Get("/v1/execution-policies/{policy_id}", h.GetExecutionPolicy)
	r.Post("/v1/execution-policies/{policy_id}/approve", withMandatoryExpectedVersion(h.ApproveExecutionPolicy))
	r.Post("/v1/execution-policies/{policy_id}/retire", withMandatoryExpectedVersion(h.RetireExecutionPolicy))
	registerAuthorityProfileRoutes(r, h)
}

// writeExecutionErr answers a *domain.ExecutionError, a policy/evidence lookup miss, and reports whether it did.
func writeExecutionErr(w http.ResponseWriter, err error) bool {
	var ee *domain.ExecutionError
	switch {
	case errors.As(err, &ee):
		status := ee.Status
		if status == 0 {
			status = http.StatusUnprocessableEntity
		}
		body := map[string]interface{}{"error": ee.Message, "code": ee.Code}
		if len(ee.Unmet) > 0 {
			body["unmet"] = ee.Unmet
		}
		writeJSON(w, status, body)
		return true
	case errors.Is(err, domain.ErrExecutionPolicyNotFound):
		writeCoded(w, http.StatusNotFound, "execution_policy_not_found", err.Error())
		return true
	case errors.Is(err, domain.ErrExecutionSubmissionNotFound):
		writeCoded(w, http.StatusNotFound, "execution_submission_not_found", err.Error())
		return true
	}
	return false
}

func today() string { return time.Now().UTC().Format("2006-01-02") }

// ---- policies ----

// execPolicyGuard checks the action on the legal entity named in ?legal_entity_id: a policy is the tenant's, but
// permission is granted per entity (same convention as the review policies).
// requestEntity is the legal entity a policy route authorizes on: ?legal_entity_id, else the X-Legal-Entity-Id header
// every other route of this service already honours. Naming both with different values is ambiguous, so it is refused
// (ok=false) instead of one being picked.
func requestEntity(r *http.Request) (entity string, ok bool) {
	q := strings.TrimSpace(r.URL.Query().Get("legal_entity_id"))
	hd := strings.TrimSpace(r.Header.Get("X-Legal-Entity-Id"))
	if q != "" && hd != "" && q != hd {
		return "", false
	}
	if q != "" {
		return q, true
	}
	return hd, true
}

func (h *Handler) execPolicyGuard(w http.ResponseWriter, r *http.Request, action string) (string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	le, same := requestEntity(r)
	if !same {
		writeError(w, http.StatusBadRequest, "legal_entity_id and X-Legal-Entity-Id name different entities")
		return "", false
	}
	if le == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id (query) or X-Legal-Entity-Id (header) is required: the entity the permission is checked on")
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, le, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return principalID, true
}

func (h *Handler) CreateExecutionPolicy(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateExecutionPolicyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	p, err := req.Build()
	if err != nil {
		writeExecutionErr(w, err)
		return
	}
	principalID, ok := h.execPolicyGuard(w, r, actionExecPolicyAuthor)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.AuthoredBy) {
		return
	}
	if err := h.exec.CreateExecutionPolicy(r.Context(), p, auditOf(r, principalID)); err != nil {
		h.writeLifecycleErr(w, "failed to draft the execution policy", err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handler) GetExecutionPolicy(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	p, err := h.exec.GetExecutionPolicy(r.Context(), chi.URLParam(r, "policy_id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to read the execution policy", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) ListExecutionPolicies(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	q := r.URL.Query()
	status := strings.ToUpper(q.Get("status"))
	if status != "" && status != "DRAFT" && status != "APPROVED" && status != "RETIRED" {
		writeCoded(w, http.StatusBadRequest, "invalid_status", "status must be DRAFT, APPROVED or RETIRED")
		return
	}
	ps, err := h.exec.ListExecutionPolicies(r.Context(), store.ExecutionPolicyFilter{
		Status: status, ContractType: strings.ToUpper(q.Get("contract_type")), Jurisdiction: strings.ToUpper(q.Get("jurisdiction")), PolicyKey: q.Get("policy_key")})
	if err != nil {
		h.writeLifecycleErr(w, "failed to list execution policies", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"policies": ps, "total": len(ps)})
}

// ApproveExecutionPolicy approves a DRAFT policy. The approver must be a different principal than the author.
func (h *Handler) ApproveExecutionPolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Note       string `json:"note,omitempty"`
		ApprovedBy string `json:"approved_by,omitempty"`
	}
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	principalID, ok := h.execPolicyGuard(w, r, actionExecPolicyApprove)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.ApprovedBy) {
		return
	}
	p, err := h.exec.ApproveExecutionPolicy(r.Context(), chi.URLParam(r, "policy_id"), req.Note, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to approve the execution policy", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) RetireExecutionPolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason    string `json:"reason"`
		RetiredBy string `json:"retired_by,omitempty"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	principalID, ok := h.execPolicyGuard(w, r, actionExecPolicyRetire)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RetiredBy) {
		return
	}
	p, err := h.exec.RetireExecutionPolicy(r.Context(), chi.URLParam(r, "policy_id"), req.Reason, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to retire the execution policy", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// ---- the policy check of the execution gate (provider path) ----

// executionPolicyCheck is the gate's execution_policy line for the live-provider path. It blocks whenever no APPROVED
// PROVIDER_ESIGN policy is in force, and whenever that policy demands a formality the provider path cannot evidence.
// Reasons carries the stable error code. Not configured / unreadable blocks (fail closed).
func (h *Handler) executionPolicyCheck(ctx context.Context, c *domain.Contract) domain.ExecutionCheck {
	ck := domain.ExecutionCheck{Code: domain.CheckExecutionPolicy}
	if h.exec == nil {
		ck.Status, ck.Detail = domain.CheckNotConfigured, "execution policies are not configured, so no policy can permit execution"
		return ck
	}
	policies, err := h.exec.ApprovedPoliciesFor(ctx, c.ContractType, c.Jurisdiction)
	if err != nil {
		ck.Status, ck.Detail = domain.CheckUnavailable, "execution policies could not be read"
		return ck
	}
	res := domain.SelectPolicy(policies, c.ContractType, c.Jurisdiction, domain.FormProviderESign, today())
	if res.Block != nil {
		ck.Status, ck.Detail, ck.Reasons = domain.CheckBlocked, res.Block.Message, []string{res.Block.Code}
		return ck
	}
	if unmet := domain.ProviderPathUnmet(res.Policy); len(unmet) > 0 {
		ck.Status, ck.Reasons = domain.CheckBlocked, []string{domain.CodeExecutionFormalitiesUnmet}
		ck.Detail = "the policy requires formalities the provider path cannot evidence (" + strings.Join(unmet, ", ") + "); they are never waived"
		return ck
	}
	ck.Status = domain.CheckPass
	return ck
}

// ---- evidence ----

func (h *Handler) attachExecution(r *http.Request, c *domain.Contract) {
	if h.exec == nil {
		return
	}
	rec, err := h.exec.GetExecutionRecord(r.Context(), c.ContractID)
	if err != nil {
		return
	}
	c.ExecutionRecord = rec
	pending := false
	if rec == nil {
		if subs, err := h.exec.ListExecutionSubmissions(r.Context(), c.ContractID); err == nil {
			for _, s := range subs {
				if s.Status == domain.SubmissionSubmitted {
					pending = true
				}
			}
		}
	}
	c.ExecutionState = domain.ExecutionStateOf(c, pending)
}

// authorityRefusal runs the signatory-authority check a PLATFORM_SIGNER_AUTHORITY policy needs. It writes the refusal
// (422 execution_blocked, or 503 when authority could not be confirmed) and reports whether it did.
func (h *Handler) authorityRefusal(w http.ResponseWriter, r *http.Request, c *domain.Contract, p *domain.ExecutionPolicy, signatory string) bool {
	if p == nil || p.AuthorityRequirement != domain.AuthorityPlatformSigner {
		return false
	}
	ck := h.signatoryCheck(r.Context(), c, signatory)
	if ck.Status == domain.CheckPass {
		return false
	}
	writeGateRefusal(w, &domain.ExecutionReadiness{ContractID: c.ContractID, SignatoryPrincipalID: signatory, Checks: []domain.ExecutionCheck{ck}})
	return true
}

// SubmitExecutionEvidence records external wet-ink / external e-signature / no-signature-profile evidence. It does not
// execute the contract: the submission is EXECUTION_EVIDENCE_SUBMITTED until a different principal reviews it.
func (h *Handler) SubmitExecutionEvidence(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	var req domain.SubmitExecutionEvidenceRequest
	if !decodeBody(w, r, &req) {
		return
	}
	v, err := req.Validate(today())
	if err != nil {
		writeExecutionErr(w, err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.SubmittedBy) {
		return
	}
	c, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, actionExecEvidenceSubmit); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if c.Status != domain.ContractStatusApproved {
		h.writeLifecycleErr(w, "failed to submit execution evidence", domain.ErrWrongLifecycleStatus)
		return
	}
	if h.rulesDependencyDown(w, r, c, principalID) {
		return
	}
	// Authority of a platform signatory is checked against the policy that applies; the store re-selects the policy
	// under the row lock and is the authority on which one binds.
	policies, err := h.exec.ApprovedPoliciesFor(r.Context(), c.ContractType, c.Jurisdiction)
	if err != nil {
		h.writeLifecycleErr(w, "failed to read execution policies", err)
		return
	}
	res := domain.SelectPolicy(policies, c.ContractType, c.Jurisdiction, v.Form, v.ExecutedOn)
	if res.Block != nil {
		writeExecutionErr(w, res.Block)
		return
	}
	if err := v.CheckAgainstPolicy(res.Policy); err != nil {
		writeExecutionErr(w, err)
		return
	}
	if h.authorityRefusal(w, r, c, res.Policy, v.SignatoryPrincipalID) {
		return
	}
	// Q7: authority sufficiency against the signing authority profile (amount, currency, capacity, joint signatures,
	// authority expiry, board resolution). Stored with the submission and re-evaluated at review.
	ao := h.evaluateExecutionAuthority(boardresolutions.WithPrincipal(r.Context(), principalID), c, v.Signatories, v.BoardResolutionRef, v.ExecutedOn)
	if ao.refused() {
		writeAuthorityRefusal(w, ao)
		return
	}
	v.AuthorityEvaluation = ao.Eval
	// Each artefact reference is checked against document-vault-svc where it is configured; a mismatch is refused, an
	// unanswered check leaves it NOT_CHECKED (never VERIFIED).
	var checks []*domain.ReferenceCheck
	for i := range v.Artefacts {
		ck := h.checkVaultRef(r.Context(), principalID, r.Header.Get("X-Correlation-ID"), v.Artefacts[i].Ref, v.Artefacts[i].SHA256)
		v.Artefacts[i].Check = domain.RefNotChecked
		if ck != nil && ck.Status == domain.RefVerified {
			v.Artefacts[i].Check = "VERIFIED"
		}
		checks = append(checks, ck)
	}
	if refuseMismatch(w, checks) {
		return
	}
	sub, updated, err := h.exec.SubmitExecutionEvidence(r.Context(), id, v, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to submit execution evidence", err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]interface{}{
		"submission": sub, "execution_state": domain.ExecutionStateEvidenceSubmitted,
		"contract_status": updated.Status, "row_version": updated.RowVersion,
	})
}

func (h *Handler) ListExecutionEvidence(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "id")
	if _, err := h.store.GetContract(r.Context(), id); err != nil {
		h.writeLifecycleErr(w, "failed to get contract", err)
		return
	}
	subs, err := h.exec.ListExecutionSubmissions(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to list execution evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"submissions": subs, "total": len(subs)})
}

// ReviewExecutionEvidence is the independently reviewed RecordExecution path: a principal other than the submitter
// (compared by subject identity, X-Principal-Id) ACCEPTs, which records the execution with provenance, or REJECTs,
// which leaves the contract unexecuted. Every submission and review is kept.
func (h *Handler) ReviewExecutionEvidence(w http.ResponseWriter, r *http.Request) {
	id, subID := chi.URLParam(r, "id"), chi.URLParam(r, "submission_id")
	var req domain.ReviewExecutionEvidenceRequest
	if !decodeBody(w, r, &req) {
		return
	}
	req.Decision = strings.ToUpper(strings.TrimSpace(req.Decision))
	if req.Decision != "ACCEPT" && req.Decision != "REJECT" {
		writeCoded(w, http.StatusBadRequest, domain.CodeExecutionEvidenceInvalid, "decision must be ACCEPT or REJECT")
		return
	}
	if req.Decision == "REJECT" && strings.TrimSpace(req.Note) == "" {
		writeCoded(w, http.StatusBadRequest, domain.CodeExecutionEvidenceInvalid, "a note is required to reject execution evidence")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.ReviewedBy) {
		return
	}
	c, err := h.store.GetContract(r.Context(), id)
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, actionExecEvidenceReview); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	sub, err := h.exec.GetExecutionSubmission(r.Context(), id, subID)
	if err != nil {
		h.writeLifecycleErr(w, "failed to read execution evidence", err)
		return
	}
	if req.Decision == "ACCEPT" {
		if h.rulesDependencyDown(w, r, c, principalID) {
			return
		}
		// Authority of the platform signatory, against the policy the evidence was submitted under.
		if pol, err := h.exec.GetExecutionPolicy(r.Context(), sub.PolicyID); err == nil {
			if h.authorityRefusal(w, r, c, pol, sub.SignatoryPrincipalID) {
				return
			}
		}
		// Q7: authority is re-evaluated at acceptance (profile, expiry and value as they stand now). A profile that
		// applied at submission and no longer does is not silently skipped.
		ao := h.evaluateExecutionAuthority(boardresolutions.WithPrincipal(r.Context(), principalID), c, sub.Signatories, sub.BoardResolutionRef, sub.ExecutionDateStated)
		if !ao.refused() && sub.AuthorityEvaluation != nil && sub.AuthorityEvaluation.ProfileID != "" && ao.Eval != nil && ao.Eval.Status == domain.AuthorityNoProfile {
			ao = authorityOutcome{Eval: ao.Eval, Status: http.StatusConflict, Code: codeAuthorityChanged,
				Message: "the signing authority profile this evidence was evaluated under no longer applies; resubmit the evidence"}
		}
		if ao.refused() {
			writeAuthorityRefusal(w, ao)
			return
		}
	}
	out, updated, err := h.exec.ReviewExecutionEvidence(r.Context(), id, subID, req.Decision, req.Note, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to review execution evidence", err)
		return
	}
	state := domain.ExecutionStateNotExecuted
	if req.Decision == "ACCEPT" {
		state = domain.ExecutionStateExecuted
	}
	h.attachJurisdiction(r.Context(), updated)
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"submission": out, "execution_state": state, "contract": updated, "row_version": updated.RowVersion,
	})
}

// ---- the explanation endpoint ----

// permittedForm is one execution form that an APPROVED policy permits for this contract type x jurisdiction.
type permittedForm struct {
	ExecutionForm               domain.ExecutionForm `json:"execution_form"`
	PolicyID                    string               `json:"policy_id"`
	PolicyKey                   string               `json:"policy_key"`
	PolicyVersion               int                  `json:"policy_version"`
	RequiredFormalities         []domain.Formality   `json:"required_formalities"`
	AlternativeEvidenceRequired []string             `json:"alternative_evidence_required"`
	AuthorityRequirement        string               `json:"authority_requirement"`
	EffectiveFrom               string               `json:"effective_from"`
	EffectiveTo                 *string              `json:"effective_to,omitempty"`
	InForceToday                bool                 `json:"in_force_today"`
	// Usable is whether this form can currently be used; Blockers says why not.
	Usable   bool     `json:"usable"`
	Blockers []string `json:"blockers,omitempty"`
}

// ExecutionGate explains, read-only, which requirement blocks verified execution of the contract: the contract-level
// requirements, which execution forms an APPROVED policy permits for its type x jurisdiction, and the state of the
// live-provider path. It changes nothing.
func (h *Handler) ExecutionGate(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	c, err := h.store.GetContract(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to get contract", err)
		return
	}
	h.attachExecution(r, c)
	var checks []domain.ExecutionCheck
	pass := func(code string) {
		checks = append(checks, domain.ExecutionCheck{Code: code, Status: domain.CheckPass})
	}
	block := func(code, detail string, reasons ...string) {
		checks = append(checks, domain.ExecutionCheck{Code: code, Status: domain.CheckBlocked, Detail: detail, Reasons: reasons})
	}

	if c.Status == domain.ContractStatusApproved && c.ExecutedAt == nil {
		pass(domain.CheckContractApproved)
	} else {
		block(domain.CheckContractApproved, "contract is "+string(c.Status)+", not an APPROVED, unexecuted contract")
	}
	p := h.profileOf(r.Context(), c.ContractID)
	if b := domain.EvaluateJurisdictionGate(p, domain.ActionExecute, false); b != nil {
		block("jurisdiction_certified", b.Reason, b.Code)
	} else {
		pass("jurisdiction_certified")
	}
	checks = append(checks, h.deviationCheck(r.Context(), c.ContractID))

	out := map[string]interface{}{
		"contract_id": c.ContractID, "contract_type": c.ContractType, "governing_law_jurisdiction": c.Jurisdiction,
		"contract_status": c.Status, "signature_status": c.SignatureStatus, "execution_state": c.ExecutionState,
		"executed_at": c.ExecutedAt, "effective_at": c.EffectiveAt, "effective_from": c.EffectiveFrom,
		"row_version": c.RowVersion,
		"note":        "approved, signed, executed and effective are separate facts; recording execution never changes effective_from",
	}
	if c.ExecutionRecord != nil {
		out["execution_record"] = c.ExecutionRecord
	}

	var forms []permittedForm
	policyOK := false
	if h.exec == nil {
		checks = append(checks, domain.ExecutionCheck{Code: domain.CheckExecutionPolicy, Status: domain.CheckNotConfigured,
			Detail: "execution policies are not configured, so no policy can permit execution"})
	} else if c.Jurisdiction == "" {
		block(domain.CheckExecutionPolicy, "no governing-law jurisdiction is recorded on the contract, so no execution policy can apply", domain.CodeExecutionPolicyRequired)
	} else if policies, err := h.exec.ApprovedPoliciesFor(r.Context(), c.ContractType, c.Jurisdiction); err != nil {
		checks = append(checks, domain.ExecutionCheck{Code: domain.CheckExecutionPolicy, Status: domain.CheckUnavailable, Detail: "execution policies could not be read"})
	} else {
		now := today()
		for i := range policies {
			pol := &policies[i]
			f := permittedForm{ExecutionForm: pol.ExecutionForm, PolicyID: pol.PolicyID, PolicyKey: pol.PolicyKey, PolicyVersion: pol.PolicyVersion,
				RequiredFormalities: pol.RequiredFormalities, AlternativeEvidenceRequired: pol.AlternativeEvidenceRequired,
				AuthorityRequirement: pol.AuthorityRequirement, EffectiveFrom: pol.EffectiveFrom, EffectiveTo: pol.EffectiveTo, InForceToday: pol.Covers(now)}
			switch {
			case !f.InForceToday:
				f.Blockers = append(f.Blockers, "policy is not in force today")
			case pol.ExecutionForm == domain.FormProviderESign:
				if unmet := domain.ProviderPathUnmet(pol); len(unmet) > 0 {
					f.Blockers = append(f.Blockers, domain.CodeExecutionFormalitiesUnmet+": the provider path cannot evidence "+strings.Join(unmet, ", "))
				}
			}
			f.Usable = len(f.Blockers) == 0
			policyOK = policyOK || f.Usable
			forms = append(forms, f)
		}
		if policyOK {
			pass(domain.CheckExecutionPolicy)
		} else {
			block(domain.CheckExecutionPolicy, "no APPROVED execution policy in force permits a usable execution form for this contract type and jurisdiction; verified execution is blocked", domain.CodeExecutionPolicyRequired)
		}
	}
	if forms == nil {
		forms = []permittedForm{}
	}
	out["permitted_forms"] = forms

	// The live-provider path: read-only; nothing is enabled or simulated. esignature-integration-svc does not expose
	// its provider registry, so the connection itself is NOT_CHECKED; the signature_completed check is what it is.
	sig := h.signatureCheck(r.Context(), c, gateInput{Principal: principalID, Correlation: r.Header.Get("X-Correlation-ID")})
	out["provider_path"] = map[string]interface{}{
		"provider_connection": "NOT_CHECKED",
		"detail":              "esignature-integration-svc does not report its provider registry to this service; no provider is enabled or simulated by this service",
		"signature_completed": sig,
	}
	pending := ""
	if h.exec != nil {
		if subs, err := h.exec.ListExecutionSubmissions(r.Context(), c.ContractID); err == nil {
			for _, s := range subs {
				if s.Status == domain.SubmissionSubmitted {
					pending = s.SubmissionID
				}
			}
		}
	}
	out["evidence_path"] = map[string]interface{}{"pending_submission_id": pending}

	allowed := true
	var blocking []string
	for _, ck := range checks {
		if ck.Status != domain.CheckPass {
			allowed = false
			blocking = append(blocking, ck.Code)
		}
	}
	if blocking == nil {
		blocking = []string{}
	}
	out["requirements"] = checks
	out["verified_execution_allowed"] = allowed
	out["blocking"] = blocking
	writeJSON(w, http.StatusOK, out)
}
