package handler

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/clauses"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// LEG-05 completion routes. Permissions are per the contract's legal entity:
//
//	reads                                   any authenticated principal (as the existing contract reads)
//	parties, clause links                   CONTRACT_UPDATE
//	reviews: request                        CONTRACT_SUBMIT_REVIEW
//	reviews: decide                         CONTRACT_REVIEW_DECIDE            (new)
//	review policies (platform per tenant)   CONTRACT_REVIEW_POLICY_MANAGE      (new), checked on the entity named by ?legal_entity_id
//	novate / assign                         CONTRACT_NOVATE                   (new)
//	invalidate approval                     CONTRACT_APPROVAL_INVALIDATE      (new)
//	archive                                 CONTRACT_ARCHIVE                  (new)
const (
	actionContractNovate       = "CONTRACT_NOVATE"
	actionContractInvalidate   = "CONTRACT_APPROVAL_INVALIDATE"
	actionContractArchive      = "CONTRACT_ARCHIVE"
	actionContractReviewDecide = "CONTRACT_REVIEW_DECIDE"
	actionContractReviewPolicy = "CONTRACT_REVIEW_POLICY_MANAGE"
	// actionContractJurisdictionCertify (S1) is what approving a JURISDICTION review needs instead of the broader
	// CONTRACT_REVIEW_DECIDE: approving that review is what certifies the contract's jurisdiction.
	actionContractJurisdictionCertify = "CONTRACT_JURISDICTION_CERTIFY"
)

// WithLifecycleExt wires the LEG-05 completion routes and the sealed-digest approval.
func (h *Handler) WithLifecycleExt(s store.LifecycleExtStore) *Handler {
	h.ext = s
	return h
}

// WithClauses wires the clause check made when a contract is linked to a clause. Without it links are NOT_CHECKED.
func (h *Handler) WithClauses(c clauses.Checker) *Handler {
	h.clauses = c
	return h
}

// registerLifecycleExt mounts the per-contract routes inside /v1/contracts.
func registerLifecycleExt(r chi.Router, h *Handler) {
	r.Get("/{id}/approval-trail", h.GetApprovalTrail)
	r.Get("/{id}/versions/compare", h.CompareVersions)
	r.Get("/{id}/executed-artifact", h.GetExecutedArtifact)
	r.Post("/{id}/invalidate-approval", withExpectedVersion(h.InvalidateApproval))
	r.Post("/{id}/archive", withExpectedVersion(h.ArchiveContract))
	r.Post("/{id}/novate", withExpectedVersion(h.Novate))
	r.Get("/{id}/novations", h.ListNovations)
	r.Get("/{id}/parties", h.ListParties)
	r.Post("/{id}/parties", h.AddParty)
	r.Post("/{id}/parties/{party_id}/end", h.EndParty)
	r.Get("/{id}/reviews", h.GetReviewRequirements)
	r.Post("/{id}/reviews", h.RequestReview)
	r.Post("/{id}/reviews/{review_id}/decide", h.DecideReview)
	r.Get("/{id}/reference-checks", h.ListReferenceChecks)
	r.Get("/{id}/clauses", h.ListClauseLinks)
	r.Post("/{id}/clauses", h.LinkClause)
	r.Post("/{id}/clauses/{link_id}/remove", h.RemoveClauseLink)
}

// RegisterLifecycleExtRoutes mounts the routes that are not under one contract.
func RegisterLifecycleExtRoutes(r chi.Router, h *Handler) {
	if h.ext == nil {
		return
	}
	r.Get("/v1/contract-review-policies", h.ListReviewPolicies)
	r.Post("/v1/contract-review-policies", h.CreateReviewPolicy)
	r.Post("/v1/contract-review-policies/{policy_id}/retire", h.RetireReviewPolicy)
	r.Get("/v1/contract-clauses", h.ListClauseUsage)
}

// writeExtErr maps the LEG-05 completion errors. It reports whether err was one of them.
func writeExtErr(w http.ResponseWriter, err error) bool {
	var bad domain.InvalidFact
	switch {
	case errors.As(err, &bad):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrDocumentDigestChanged):
		writeCoded(w, http.StatusConflict, "document_digest_changed", err.Error())
	case errors.Is(err, domain.ErrDocumentDigestRequired):
		writeCoded(w, http.StatusUnprocessableEntity, "document_digest_required", err.Error())
	case errors.Is(err, domain.ErrReviewsOutstanding):
		writeCoded(w, http.StatusUnprocessableEntity, "reviews_required", err.Error())
	case errors.Is(err, domain.ErrClauseNotUsable):
		writeCoded(w, http.StatusUnprocessableEntity, "clause_not_usable", err.Error())
	case errors.Is(err, domain.ErrApprovalNotInvalidatable), errors.Is(err, domain.ErrNovationStatus), errors.Is(err, domain.ErrArchiveStatus),
		errors.Is(err, domain.ErrNotExecuted), errors.Is(err, domain.ErrReviewContractStatus), errors.Is(err, domain.ErrReviewNotDecidable),
		errors.Is(err, domain.ErrPartyEnded), errors.Is(err, domain.ErrPolicyRetired), errors.Is(err, domain.ErrClauseLinkContractState):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrReviewDuplicate), errors.Is(err, domain.ErrClauseLinkDuplicate):
		writeCoded(w, http.StatusConflict, "duplicate", err.Error())
	case errors.Is(err, domain.ErrReviewSelfDecision):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrReviewNotFound), errors.Is(err, domain.ErrPartyNotFound), errors.Is(err, domain.ErrPolicyNotFound),
		errors.Is(err, domain.ErrClauseLinkNotFound), errors.Is(err, domain.ErrVersionNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	default:
		return false
	}
	return true
}

func (h *Handler) extErr(w http.ResponseWriter, what string, err error) {
	h.writeLifecycleErr(w, what, err)
}

// contractFor loads the contract named in the URL and the calling principal, and (when action is not empty)
// checks that principal may take the action on the contract's legal entity.
func (h *Handler) contractFor(w http.ResponseWriter, r *http.Request, action string) (string, *domain.Contract, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", nil, false
	}
	c, err := h.store.GetContract(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to fetch contract", err)
		return "", nil, false
	}
	if action != "" {
		if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, action); err != nil {
			h.writeAuthzErr(w, err)
			return "", nil, false
		}
	}
	return principalID, c, true
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

// ---- trail, compare, executed artifact ----

func (h *Handler) GetApprovalTrail(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.contractFor(w, r, ""); !ok {
		return
	}
	t, err := h.ext.ListApprovalTrail(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.extErr(w, "failed to read approval trail", err)
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *Handler) CompareVersions(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.contractFor(w, r, ""); !ok {
		return
	}
	from, err1 := strconv.Atoi(r.URL.Query().Get("from"))
	to, err2 := strconv.Atoi(r.URL.Query().Get("to"))
	if err1 != nil || err2 != nil || from < 1 || to < 1 {
		writeError(w, http.StatusBadRequest, "from and to are required: the two version numbers to compare")
		return
	}
	cmp, err := h.ext.CompareVersions(r.Context(), chi.URLParam(r, "id"), from, to)
	if err != nil {
		h.extErr(w, "failed to compare versions", err)
		return
	}
	writeJSON(w, http.StatusOK, cmp)
}

// GetExecutedArtifact returns what the contract record holds about the executed document. The digest is evidence
// the caller supplied and the vault is not re-read, so integrity is UNVERIFIED; the e-signature service's answer is
// shown beside it when that service is connected.
func (h *Handler) GetExecutedArtifact(w http.ResponseWriter, r *http.Request) {
	principalID, c, ok := h.contractFor(w, r, "")
	if !ok {
		return
	}
	art, err := h.ext.GetExecutedArtifact(r.Context(), c.ContractID)
	if err != nil {
		h.extErr(w, "failed to read the executed artifact", err)
		return
	}
	art.SignatureStatus, art.SignatureEvidence = "NOT_CONNECTED", nil
	if h.esign != nil {
		st, err := h.esign.ContractSignatureStatus(r.Context(), middleware.GetTenantID(r.Context()), principalID, c.LegalEntityID, c.ContractID)
		if err != nil {
			art.SignatureStatus = "UNAVAILABLE"
		} else {
			art.SignatureStatus, art.SignatureEvidence = "READ", st
		}
	}
	writeJSON(w, http.StatusOK, art)
}

// ---- invalidate / archive / novate ----

func (h *Handler) reasonCommand(w http.ResponseWriter, r *http.Request, action, what string,
	do func(id, reason string, a store.Audit) (*domain.Contract, error)) {
	var req domain.ContractReasonRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, action)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.By) {
		return
	}
	out, err := do(c.ContractID, req.Reason, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, what, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// InvalidateApproval withdraws an approval: the contract goes back to DRAFT, any signature request in flight is
// voided, and a new approval is needed. Use it when a protected term or the final document changes after approval.
func (h *Handler) InvalidateApproval(w http.ResponseWriter, r *http.Request) {
	h.reasonCommand(w, r, actionContractInvalidate, "failed to invalidate the approval",
		func(id, reason string, a store.Audit) (*domain.Contract, error) {
			return h.ext.InvalidateApproval(r.Context(), id, reason, a)
		})
}

func (h *Handler) ArchiveContract(w http.ResponseWriter, r *http.Request) {
	h.reasonCommand(w, r, actionContractArchive, "failed to archive the contract",
		func(id, reason string, a store.Audit) (*domain.Contract, error) {
			return h.ext.ArchiveContract(r.Context(), id, reason, a)
		})
}

func (h *Handler) Novate(w http.ResponseWriter, r *http.Request) {
	var req domain.NovateRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, actionContractNovate)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RecordedBy) {
		return
	}
	out, n, err := h.ext.Novate(r.Context(), c.ContractID, req, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to record the novation", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"contract": out, "novation": n})
}

func (h *Handler) ListNovations(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.contractFor(w, r, ""); !ok {
		return
	}
	ns, err := h.ext.ListNovations(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.extErr(w, "failed to list novations", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"novations": ns, "total": len(ns)})
}

// ---- parties ----

func (h *Handler) ListParties(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.contractFor(w, r, ""); !ok {
		return
	}
	ps, err := h.ext.ListParties(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.extErr(w, "failed to list parties", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"parties": ps, "total": len(ps)})
}

func (h *Handler) AddParty(w http.ResponseWriter, r *http.Request) {
	var req domain.AddPartyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, actionContractUpdate)
	if !ok {
		return
	}
	p, err := h.ext.AddParty(r.Context(), c.ContractID, req, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to add the party", err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handler) EndParty(w http.ResponseWriter, r *http.Request) {
	var req domain.EndPartyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, actionContractUpdate)
	if !ok {
		return
	}
	p, err := h.ext.EndParty(r.Context(), c.ContractID, chi.URLParam(r, "party_id"), req, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to end the party", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// ---- reviews and review policies ----

func (h *Handler) GetReviewRequirements(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.contractFor(w, r, ""); !ok {
		return
	}
	out, err := h.ext.ReviewRequirements(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.extErr(w, "failed to read review requirements", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) RequestReview(w http.ResponseWriter, r *http.Request) {
	var req domain.RequestReviewRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, actionContractSubmitReview)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RequestedBy) {
		return
	}
	rv, err := h.ext.RequestReview(r.Context(), c.ContractID, req, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to request the review", err)
		return
	}
	writeJSON(w, http.StatusCreated, rv)
}

func (h *Handler) DecideReview(w http.ResponseWriter, r *http.Request) {
	var req domain.DecideReviewRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, "")
	if !ok {
		return
	}
	// S1: the review's kind picks the permission. Approving a JURISDICTION review certifies the contract's
	// jurisdiction and needs CONTRACT_JURISDICTION_CERTIFY; every other decision needs CONTRACT_REVIEW_DECIDE.
	action := actionContractReviewDecide
	cur, err := h.ext.GetContractReview(r.Context(), c.ContractID, chi.URLParam(r, "review_id"))
	if err != nil {
		h.extErr(w, "failed to read the review", err)
		return
	}
	if cur.ReviewKind == "JURISDICTION" && req.Decision == "APPROVED" {
		action = actionContractJurisdictionCertify
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !requireActor(w, principalID, req.DecidedBy) {
		return
	}
	rv, err := h.ext.DecideReview(r.Context(), c.ContractID, chi.URLParam(r, "review_id"), req, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to decide the review", err)
		return
	}
	writeJSON(w, http.StatusOK, rv)
}

func (h *Handler) ListReviewPolicies(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	ps, err := h.ext.ListReviewPolicies(r.Context(), r.URL.Query().Get("include_retired") == "true")
	if err != nil {
		h.extErr(w, "failed to list review policies", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"policies": ps, "total": len(ps)})
}

// policyGuard checks CONTRACT_REVIEW_POLICY_MANAGE on the legal entity named in ?legal_entity_id: a policy is the
// tenant's, but permission is granted per entity.
func (h *Handler) policyGuard(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	le := r.URL.Query().Get("legal_entity_id")
	if le == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required: the entity the permission is checked on")
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, le, actionContractReviewPolicy); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return principalID, true
}

func (h *Handler) CreateReviewPolicy(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateReviewPolicyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, ok := h.policyGuard(w, r)
	if !ok {
		return
	}
	p, err := h.ext.CreateReviewPolicy(r.Context(), req, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to create the review policy", err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handler) RetireReviewPolicy(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.policyGuard(w, r)
	if !ok {
		return
	}
	p, err := h.ext.RetireReviewPolicy(r.Context(), chi.URLParam(r, "policy_id"), auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to retire the review policy", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// ---- clause links ----

func (h *Handler) ListClauseLinks(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.contractFor(w, r, ""); !ok {
		return
	}
	ls, err := h.ext.ListClauseLinks(r.Context(), chi.URLParam(r, "id"), r.URL.Query().Get("include_removed") == "true")
	if err != nil {
		h.extErr(w, "failed to list clause links", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clauses": ls, "total": len(ls),
		"high_risk_clause_count": domain.HighRiskClauseCount(ls), "deviating_clause_count": domain.DeviatingClauseCount(ls)})
}

func (h *Handler) LinkClause(w http.ResponseWriter, r *http.Request) {
	var req domain.LinkClauseRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, actionContractUpdate)
	if !ok {
		return
	}
	snap := clauses.Check(r.Context(), h.clauses, middleware.GetTenantID(r.Context()), principalID, req.ClauseID)
	l, err := h.ext.LinkClause(r.Context(), c.ContractID, req, snap, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to link the clause", err)
		return
	}
	writeJSON(w, http.StatusCreated, l)
}

func (h *Handler) RemoveClauseLink(w http.ResponseWriter, r *http.Request) {
	var req domain.ContractReasonRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExtErr(w, err)
		return
	}
	principalID, c, ok := h.contractFor(w, r, actionContractUpdate)
	if !ok {
		return
	}
	l, err := h.ext.RemoveClauseLink(r.Context(), c.ContractID, chi.URLParam(r, "link_id"), req.Reason, auditOf(r, principalID))
	if err != nil {
		h.extErr(w, "failed to remove the clause link", err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

// ListClauseUsage lists the contracts built from one clause, so a retired or superseded clause can be traced to
// every contract that still carries it.
func (h *Handler) ListClauseUsage(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	id := r.URL.Query().Get("clause_id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "clause_id is required")
		return
	}
	us, err := h.ext.ListClauseUsage(r.Context(), id)
	if err != nil {
		h.extErr(w, "failed to list clause usage", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"clause_id": id, "usage": us, "total": len(us)})
}
