package handler

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/packregistry"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// CTO directive Q15 — the cadence of the internal IP review is tenant policy, never a statutory period.
//
// A review cadence is internal housekeeping. These routes read and write no renewal, licensing or office deadline,
// and every schedule and reminder they produce says internal_only / statutory=false.

// Action types passed to authorization-svc. They are not registered centrally by this change.
const (
	actionIPReviewPolicyAuthor   = "IP_REVIEW_POLICY_AUTHOR"
	actionIPReviewPolicyApprove  = "IP_REVIEW_POLICY_APPROVE"
	actionIPReviewPolicyRetire   = "IP_REVIEW_POLICY_RETIRE"
	actionIPReviewPolicyBackfill = "IP_REVIEW_POLICY_BACKFILL"
	// Pack constraints (the floor under a cadence, Q5(a)). Registered deny-by-default in access-control-svc.
	actionIPReviewPackAuthor  = "IP_REVIEW_PACK_CONSTRAINT_AUTHOR"
	actionIPReviewPackCertify = "IP_REVIEW_PACK_CONSTRAINT_CERTIFY"
	actionIPReviewPackRetire  = "IP_REVIEW_PACK_CONSTRAINT_RETIRE"
)

// IPReviewHandler serves review-cadence policies, the review schedule of an asset and the backfill. Recording a review
// and stating a risk tier use the existing IP_ASSET_UPDATE action; reads use IP_ASSET_READ.
type IPReviewHandler struct {
	*IPHandler
	rev   store.IPReviewCadenceStore
	floor store.IPReviewFloorStore
	// packs verifies the pack a constraint cites (directive S10). Nil means NOT_CONFIGURED, which refuses certification.
	packs packregistry.Verifier
}

// WithPackVerifier wires the jurisdiction-rules-svc pack lookup used before a pack constraint is certified.
func (h *IPReviewHandler) WithPackVerifier(v packregistry.Verifier) *IPReviewHandler {
	h.packs = v
	return h
}

func NewIPReviewHandler(base *IPHandler, rev store.IPReviewCadenceStore, floor store.IPReviewFloorStore) *IPReviewHandler {
	return &IPReviewHandler{IPHandler: base, rev: rev, floor: floor}
}

func RegisterIPReviewRoutes(r chi.Router, h *IPReviewHandler) {
	r.Post("/v1/ip-review-policies", h.CreatePolicy)
	r.Get("/v1/ip-review-policies", h.ListPolicies)
	r.Get("/v1/ip-review-policies/{policy_id}", h.GetPolicy)
	r.Post("/v1/ip-review-policies/{policy_id}/approve", withMandatoryExpectedVersion(h.ApprovePolicy))
	r.Post("/v1/ip-review-policies/{policy_id}/retire", withMandatoryExpectedVersion(h.RetirePolicy))
	r.Post("/v1/ip-review-policies/{policy_id}/backfill", h.BackfillPolicy)
	r.Get("/v1/ip-review-policies/{policy_id}/retirement-impact", h.RetirementImpact)
	r.Post("/v1/ip-review-pack-constraints", h.CreatePackConstraint)
	r.Get("/v1/ip-review-pack-constraints", h.ListPackConstraints)
	r.Get("/v1/ip-review-pack-constraints/{constraint_id}", h.GetPackConstraint)
	r.Post("/v1/ip-review-pack-constraints/{constraint_id}/certify", withMandatoryExpectedVersion(h.CertifyPackConstraint))
	r.Post("/v1/ip-review-pack-constraints/{constraint_id}/retire", withMandatoryExpectedVersion(h.RetirePackConstraint))
	r.Get("/v1/ip-assets/{id}/review-schedule", h.GetSchedule)
	r.Get("/v1/ip-assets/{id}/review-schedule/changes", h.ListChanges)
	r.Post("/v1/ip-assets/{id}/reviews", withExpectedVersion(h.RecordReview))
	r.Post("/v1/ip-assets/{id}/review-risk-tier", h.SetRiskTier)
}

func (h *IPReviewHandler) reviewErr(w http.ResponseWriter, what string, err error) {
	var re *domain.IPReviewError
	switch {
	case errors.As(err, &re):
		writeCoded(w, re.Status, re.Code, re.Message)
	case errors.Is(err, domain.ErrIPReviewPolicyNotFound):
		writeCoded(w, http.StatusNotFound, "ip_review_policy_not_found", err.Error())
	case errors.Is(err, domain.ErrIPReviewPackConstraintNotFound):
		writeCoded(w, http.StatusNotFound, "ip_review_pack_constraint_not_found", err.Error())
	default:
		h.writeIPErr(w, what, err)
	}
}

// policyEntity names the legal entity a permission is checked on: the policy's own entity, else ?legal_entity_id.
func (h *IPReviewHandler) policyEntity(w http.ResponseWriter, r *http.Request, own string) (string, bool) {
	q, same := requestEntity(r)
	if !same {
		writeError(w, http.StatusBadRequest, "legal_entity_id and X-Legal-Entity-Id name different entities")
		return "", false
	}
	switch {
	case own != "" && q != "" && own != q:
		writeError(w, http.StatusBadRequest, "legal_entity_id does not match the policy's legal entity")
		return "", false
	case own != "":
		return own, true
	case q == "":
		writeError(w, http.StatusBadRequest, "legal_entity_id (query) or X-Legal-Entity-Id (header) is required: the entity the permission is checked on")
		return "", false
	}
	return q, true
}

func (h *IPReviewHandler) CreatePolicy(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateIPReviewPolicyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	p, err := req.Build()
	if err != nil {
		h.reviewErr(w, "", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	entity, ok := h.policyEntity(w, r, p.LegalEntityID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionIPReviewPolicyAuthor); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !requireActor(w, principalID, req.AuthoredBy) {
		return
	}
	if err := h.rev.CreateIPReviewPolicy(r.Context(), p, auditOf(r, principalID)); err != nil {
		h.reviewErr(w, "failed to draft the review policy", err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (h *IPReviewHandler) readGuard(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	entity, ok := h.policyEntity(w, r, "")
	if !ok {
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionIPRead); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return principalID, true
}

func (h *IPReviewHandler) ListPolicies(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.readGuard(w, r); !ok {
		return
	}
	q := r.URL.Query()
	status := strings.ToUpper(q.Get("status"))
	if status != "" && status != "DRAFT" && status != "APPROVED" && status != "RETIRED" {
		writeCoded(w, http.StatusBadRequest, "invalid_status", "status must be DRAFT, APPROVED or RETIRED")
		return
	}
	ps, err := h.rev.ListIPReviewPolicies(r.Context(), store.IPReviewPolicyFilter{Status: status, PolicyKey: q.Get("policy_key"),
		IPType: strings.ToUpper(q.Get("ip_type")), RiskTier: strings.ToUpper(q.Get("risk_tier"))})
	if err != nil {
		h.reviewErr(w, "failed to list review policies", err)
		return
	}
	entity, _ := requestEntity(r)
	visible := ps[:0]
	for _, p := range ps {
		if p.LegalEntityID == "" || p.LegalEntityID == entity {
			visible = append(visible, p)
		}
	}
	ps = visible
	writeJSON(w, http.StatusOK, map[string]interface{}{"policies": ps, "total": len(ps),
		"internal_default": map[string]interface{}{"cadence_unit": domain.CadenceMonths, "cadence_value": domain.InternalDefaultReviewMonths,
			"applies_when": "no approved policy is in force for the asset", "statutory": false, "notice": domain.InternalDefaultNotice}})
}

// GetPolicy returns the policy and its append-only history.
func (h *IPReviewHandler) GetPolicy(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.readGuard(w, r); !ok {
		return
	}
	id := chi.URLParam(r, "policy_id")
	p, err := h.rev.GetIPReviewPolicy(r.Context(), id)
	if err != nil {
		h.reviewErr(w, "failed to read the review policy", err)
		return
	}
	hist, err := h.rev.ListIPReviewPolicyHistory(r.Context(), id)
	if err != nil {
		h.reviewErr(w, "failed to read the review policy history", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"policy": p, "history": hist})
}

// decide loads the policy, checks the action on its entity and returns the principal.
func (h *IPReviewHandler) decide(w http.ResponseWriter, r *http.Request, action string) (*domain.IPReviewPolicy, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	p, err := h.rev.GetIPReviewPolicy(r.Context(), chi.URLParam(r, "policy_id"))
	if err != nil {
		h.reviewErr(w, "failed to read the review policy", err)
		return nil, "", false
	}
	entity, ok := h.policyEntity(w, r, p.LegalEntityID)
	if !ok {
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, "", false
	}
	return p, principalID, true
}

// ApprovePolicy approves a DRAFT policy. The approver must differ from the author.
func (h *IPReviewHandler) ApprovePolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Note       string `json:"note,omitempty"`
		ApprovedBy string `json:"approved_by,omitempty"`
	}
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	p, principalID, ok := h.decide(w, r, actionIPReviewPolicyApprove)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.ApprovedBy) {
		return
	}
	out, err := h.rev.ApproveIPReviewPolicy(r.Context(), p.PolicyID, req.Note, auditOf(r, principalID))
	if err != nil {
		h.reviewErr(w, "failed to approve the review policy", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// RetirePolicy retires a policy. Retiring an APPROVED policy needs a successor in force or a recorded governed exception,
// the digest of the impact preview the retirer read, and an actor who is neither the policy's author nor its approver.
// A refusal for want of a successor also raises a blocked-action event.
func (h *IPReviewHandler) RetirePolicy(w http.ResponseWriter, r *http.Request) {
	var req domain.RetireIPReviewPolicyRequest
	if !decodeBody(w, r, &req) {
		return
	}
	p, principalID, ok := h.decide(w, r, actionIPReviewPolicyRetire)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RetiredBy) {
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if p.Status == "APPROVED" {
		// L9: retiring an approved policy is a human act of an authorized Legal role (the IP_REVIEW_POLICY_RETIRE grant
		// checked above); a workload or service account, or anyone acting through one, cannot retire it.
		if !canonicalHuman(r, principalID) {
			writeCoded(w, http.StatusForbidden, domain.CodeRetirementNotHuman,
				"retiring an approved review policy needs a canonical human principal; a workload, service or delegated account cannot retire it")
			return
		}
		if err := req.Validate(); err != nil {
			var re *domain.IPReviewError
			if errors.As(err, &re) && domain.IsRetirementBlock(re.Code) {
				_ = h.floor.RecordIPReviewRetirementBlocked(r.Context(), p.PolicyID, re.Message, auditOf(r, principalID))
			}
			h.reviewErr(w, "", err)
			return
		}
	} else if req.Reason == "" {
		h.reviewErr(w, "", &domain.IPReviewError{Status: http.StatusUnprocessableEntity, Code: domain.CodeIPReviewPolicyInvalid, Message: "reason is required to retire a review policy"})
		return
	}
	out, err := h.floor.RetireIPReviewPolicy(r.Context(), p.PolicyID, req, h.today(), auditOf(r, principalID))
	if err != nil {
		var re *domain.IPReviewError
		if errors.As(err, &re) && domain.IsRetirementBlock(re.Code) {
			_ = h.floor.RecordIPReviewRetirementBlocked(r.Context(), p.PolicyID, re.Message, auditOf(r, principalID))
		}
		h.reviewErr(w, "failed to retire the review policy", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// RetirementImpact previews a retirement: how many schedules the policy governs, how many are overdue, whether the named
// successor is in force and covers its scope. It writes nothing; its digest is what the retirement must carry.
func (h *IPReviewHandler) RetirementImpact(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.decide(w, r, actionIPReviewPolicyRetire)
	if !ok {
		return
	}
	q := r.URL.Query()
	imp, err := h.floor.PreviewIPReviewPolicyRetirement(r.Context(), p.PolicyID, q.Get("successor_policy_id"), q.Get("exception_ref"), h.today())
	if err != nil {
		h.reviewErr(w, "failed to preview the retirement", err)
		return
	}
	writeJSON(w, http.StatusOK, imp)
}

func (h *IPReviewHandler) CreatePackConstraint(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateIPReviewPackConstraintRequest
	if !decodeBody(w, r, &req) {
		return
	}
	c, err := req.Build()
	if err != nil {
		h.reviewErr(w, "", err)
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	entity, ok := h.policyEntity(w, r, "")
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, actionIPReviewPackAuthor); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !requireActor(w, principalID, req.AuthoredBy) {
		return
	}
	if err := h.floor.CreateIPReviewPackConstraint(r.Context(), c, auditOf(r, principalID)); err != nil {
		h.reviewErr(w, "failed to draft the pack constraint", err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (h *IPReviewHandler) ListPackConstraints(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.readGuard(w, r); !ok {
		return
	}
	q := r.URL.Query()
	cs, err := h.floor.ListIPReviewPackConstraints(r.Context(), strings.ToUpper(q.Get("status")), q.Get("jurisdiction"))
	if err != nil {
		h.reviewErr(w, "failed to list pack constraints", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"constraints": cs, "total": len(cs), "notice": domain.PackNotice,
		"note": "a jurisdiction with no certified record is UNKNOWN, not 'no requirement'"})
}

func (h *IPReviewHandler) GetPackConstraint(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.readGuard(w, r); !ok {
		return
	}
	c, err := h.floor.GetIPReviewPackConstraint(r.Context(), chi.URLParam(r, "constraint_id"))
	if err != nil {
		h.reviewErr(w, "failed to read the pack constraint", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *IPReviewHandler) decidePack(w http.ResponseWriter, r *http.Request, action string) (*domain.IPReviewPackConstraint, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	c, err := h.floor.GetIPReviewPackConstraint(r.Context(), chi.URLParam(r, "constraint_id"))
	if err != nil {
		h.reviewErr(w, "failed to read the pack constraint", err)
		return nil, "", false
	}
	entity, ok := h.policyEntity(w, r, "")
	if !ok {
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entity, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, "", false
	}
	return c, principalID, true
}

// CertifyPackConstraint certifies a DRAFT constraint. The certifier must differ from the author.
func (h *IPReviewHandler) CertifyPackConstraint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Note        string `json:"note,omitempty"`
		CertifiedBy string `json:"certified_by,omitempty"`
	}
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	c, principalID, ok := h.decidePack(w, r, actionIPReviewPackCertify)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.CertifiedBy) {
		return
	}
	// S10: the typed pack id and version are never trusted. The pack must exist, be approved, apply to the constraint's
	// jurisdiction, be in its effective period and carry that version; no lookup (or no answer) is a refusal.
	var v packregistry.Verifier = packregistry.NotConfiguredVerifier{}
	if h.packs != nil {
		v = h.packs
	}
	lk := v.Verify(r.Context(), packregistry.Request{TenantID: middleware.GetTenantID(r.Context()), PrincipalID: principalID,
		CorrelationID: r.Header.Get("X-Correlation-ID"), PackID: c.PackID, PackVersion: c.PackVersion, Jurisdiction: c.Jurisdiction, EffectiveFrom: c.EffectiveFrom})
	if !lk.OK() {
		status := http.StatusUnprocessableEntity
		if lk.Status == packregistry.NotConfigured || lk.Status == packregistry.Unavailable {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]interface{}{"error": "the pack constraint cannot be certified: " + lk.Reason, "code": lk.Code(), "pack_lookup": lk})
		return
	}
	out, err := h.floor.CertifyIPReviewPackConstraint(store.WithPackLookup(r.Context(), lk), c.ConstraintID, req.Note, auditOf(r, principalID))
	if err != nil {
		h.reviewErr(w, "failed to certify the pack constraint", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *IPReviewHandler) RetirePackConstraint(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason    string `json:"reason"`
		RetiredBy string `json:"retired_by,omitempty"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	c, principalID, ok := h.decidePack(w, r, actionIPReviewPackRetire)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RetiredBy) {
		return
	}
	out, err := h.floor.RetireIPReviewPackConstraint(r.Context(), c.ConstraintID, req.Reason, auditOf(r, principalID))
	if err != nil {
		h.reviewErr(w, "failed to retire the pack constraint", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// BackfillPolicy recomputes next-review dates under an APPROVED policy. Idempotent: a repeat changes nothing.
func (h *IPReviewHandler) BackfillPolicy(w http.ResponseWriter, r *http.Request) {
	var req domain.BackfillIPReviewRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		h.reviewErr(w, "", err)
		return
	}
	p, principalID, ok := h.decide(w, r, actionIPReviewPolicyBackfill)
	if !ok {
		return
	}
	res, err := h.rev.BackfillIPReviewPolicy(r.Context(), p.PolicyID, req, h.today(), auditOf(r, principalID))
	if err != nil {
		h.reviewErr(w, "failed to backfill the review schedules", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *IPReviewHandler) GetSchedule(w http.ResponseWriter, r *http.Request) {
	a, _, ok := h.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	sch, err := h.rev.GetIPReviewSchedule(r.Context(), a.AssetID, h.today())
	if err != nil {
		h.reviewErr(w, "failed to read the review schedule", err)
		return
	}
	writeJSON(w, http.StatusOK, sch)
}

func (h *IPReviewHandler) ListChanges(w http.ResponseWriter, r *http.Request) {
	a, _, ok := h.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	cs, err := h.rev.ListIPReviewScheduleChanges(r.Context(), a.AssetID)
	if err != nil {
		h.reviewErr(w, "failed to read the review schedule changes", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"changes": cs, "total": len(cs)})
}

// RecordReview records that a review was done and starts the next cycle. The optional expected_version is the
// schedule's row_version.
func (h *IPReviewHandler) RecordReview(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordIPReviewRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(h.today()); err != nil {
		h.reviewErr(w, "", err)
		return
	}
	a, who, ok := h.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	sch, err := h.rev.RecordIPReview(r.Context(), a.AssetID, req, h.today(), auditOf(r, who))
	if err != nil {
		h.reviewErr(w, "failed to record the review", err)
		return
	}
	writeJSON(w, http.StatusCreated, sch)
}

// SetRiskTier states the asset's risk tier (tenant data). It moves no date; a backfill applies it.
func (h *IPReviewHandler) SetRiskTier(w http.ResponseWriter, r *http.Request) {
	var req domain.SetIPRiskTierRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		h.reviewErr(w, "", err)
		return
	}
	a, who, ok := h.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	sch, err := h.rev.SetIPRiskTier(r.Context(), a.AssetID, req, h.today(), auditOf(r, who))
	if err != nil {
		h.reviewErr(w, "failed to set the risk tier", err)
		return
	}
	writeJSON(w, http.StatusCreated, sch)
}

// canonicalHuman reports whether the request is made by a human subject acting as themself: a workload identity header,
// or a service-style principal id, is not one (directive L9: no delegated-account bypass).
func canonicalHuman(r *http.Request, principalID string) bool {
	if strings.TrimSpace(r.Header.Get("X-Workload-Id")) != "" {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(principalID))
	return p != "" && !strings.HasPrefix(p, "svc-") && !strings.HasPrefix(p, "workload:") && !strings.HasPrefix(p, "service:")
}
