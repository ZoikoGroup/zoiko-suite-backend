package handler

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/boardresolutions"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// Round 2 directive Q7: signing authority profiles and the authority-sufficiency check of verified execution.

const (
	actionAuthProfileAuthor  = "SIGNING_AUTHORITY_PROFILE_AUTHOR"
	actionAuthProfileApprove = "SIGNING_AUTHORITY_PROFILE_APPROVE"
	actionAuthProfileRetire  = "SIGNING_AUTHORITY_PROFILE_RETIRE"

	// CheckAuthorityProfile is the gate line for authority sufficiency.
	checkAuthorityProfile = "authority_profile"
	codeAuthorityChanged  = "authority_profile_changed"
)

// WithAuthorityProfiles wires signing authority profiles. Round 2 Q13: a contract with no covering APPROVED profile is
// always unexecutable (the requireProfile parameter is kept for callers but ignored; it was the
// REQUIRE_AUTHORITY_PROFILE=false bypass, under which execution proceeded with authority recorded as NO_PROFILE).
func (h *Handler) WithAuthorityProfiles(s store.AuthorityStore, _ bool) *Handler {
	h.authority, h.requireAuthorityProfile = s, true
	return h
}

func registerAuthorityProfileRoutes(r chi.Router, h *Handler) {
	if h.authority == nil {
		return
	}
	r.Get("/v1/signing-authority-profiles", h.ListAuthorityProfiles)
	r.Post("/v1/signing-authority-profiles", h.CreateAuthorityProfile)
	r.Get("/v1/signing-authority-profiles/{profile_id}", h.GetAuthorityProfile)
	r.Post("/v1/signing-authority-profiles/{profile_id}/approve", withMandatoryExpectedVersion(h.ApproveAuthorityProfile))
	r.Post("/v1/signing-authority-profiles/{profile_id}/retire", withMandatoryExpectedVersion(h.RetireAuthorityProfile))
}

func (h *Handler) CreateAuthorityProfile(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateSigningAuthorityProfileRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeExecutionErr(w, err)
		return
	}
	principalID, ok := h.execPolicyGuard(w, r, actionAuthProfileAuthor)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.AuthoredBy) {
		return
	}
	p := &domain.SigningAuthorityProfile{
		ProfileKey: req.ProfileKey, ContractType: req.ContractType, LegalEntityID: req.LegalEntityID, Currency: req.Currency,
		MinorExponent: *req.MinorExponent, AllowedCapacities: req.AllowedCapacities, SingleSignerLimitMinor: *req.SingleSignerLimitMinor,
		JointSignerLimitMinor: req.JointSignerLimitMinor, JointMinSignatories: req.JointMinSignatories,
		BoardResolutionAboveMinor: req.BoardResolutionAboveMinor, LegalSourceRef: req.LegalSourceRef,
		EffectiveFrom: req.EffectiveFrom, EffectiveTo: req.EffectiveTo,
	}
	if err := h.authority.CreateSigningAuthorityProfile(r.Context(), p, auditOf(r, principalID)); err != nil {
		h.writeLifecycleErr(w, "failed to draft the signing authority profile", err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

func (h *Handler) GetAuthorityProfile(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	p, err := h.authority.GetSigningAuthorityProfile(r.Context(), chi.URLParam(r, "profile_id"))
	if err != nil {
		h.writeLifecycleErr(w, "failed to read the signing authority profile", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) ListAuthorityProfiles(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	q := r.URL.Query()
	status := strings.ToUpper(q.Get("status"))
	if status != "" && status != "DRAFT" && status != "APPROVED" && status != "RETIRED" {
		writeCoded(w, http.StatusBadRequest, "invalid_status", "status must be DRAFT, APPROVED or RETIRED")
		return
	}
	ps, err := h.authority.ListSigningAuthorityProfiles(r.Context(), store.AuthorityProfileFilter{
		Status: status, ContractType: strings.ToUpper(q.Get("contract_type")), LegalEntityID: q.Get("profile_legal_entity_id"), ProfileKey: q.Get("profile_key")})
	if err != nil {
		h.writeLifecycleErr(w, "failed to list signing authority profiles", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"profiles": ps, "total": len(ps)})
}

func (h *Handler) ApproveAuthorityProfile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Note       string `json:"note,omitempty"`
		ApprovedBy string `json:"approved_by,omitempty"`
	}
	if r.ContentLength != 0 && !decodeBody(w, r, &req) {
		return
	}
	principalID, ok := h.execPolicyGuard(w, r, actionAuthProfileApprove)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.ApprovedBy) {
		return
	}
	p, err := h.authority.ApproveSigningAuthorityProfile(r.Context(), chi.URLParam(r, "profile_id"), req.Note, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to approve the signing authority profile", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) RetireAuthorityProfile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason    string `json:"reason"`
		RetiredBy string `json:"retired_by,omitempty"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	principalID, ok := h.execPolicyGuard(w, r, actionAuthProfileRetire)
	if !ok {
		return
	}
	if !requireActor(w, principalID, req.RetiredBy) {
		return
	}
	p, err := h.authority.RetireSigningAuthorityProfile(r.Context(), chi.URLParam(r, "profile_id"), req.Reason, auditOf(r, principalID))
	if err != nil {
		h.writeLifecycleErr(w, "failed to retire the signing authority profile", err)
		return
	}
	writeJSON(w, http.StatusOK, p)
}

// authorityOutcome is the result of authority evaluation: an evaluation to store, or a refusal to answer with.
type authorityOutcome struct {
	Eval    *domain.AuthorityEvaluation
	Status  int
	Code    string
	Message string
}

func (o *authorityOutcome) refused() bool { return o.Code != "" }

// evaluateExecutionAuthority runs the Q7 authority-sufficiency evaluation for an evidence submission or its review.
// Where a covering APPROVED profile exists the evaluation is mandatory; where none exists the contract is refused
// when REQUIRE_AUTHORITY_PROFILE is on, and otherwise recorded as NO_PROFILE (not sufficient, not checked).
func (h *Handler) evaluateExecutionAuthority(ctx context.Context, c *domain.Contract, sigs []domain.Signatory, boardRef, executedOn string) authorityOutcome {
	noProfile := func() authorityOutcome {
		ev := &domain.AuthorityEvaluation{Status: domain.AuthorityNoProfile, Reasons: []string{}, DelegationChain: "NOT_CHECKED",
			RevocationAtSigning: "NOT_CHECKED", BoardResolution: "NOT_CHECKED", AggregateExposure: "NOT_CHECKED", FX: "NOT_CHECKED", EvaluatedAt: time.Now().UTC()}
		if h.requireAuthorityProfile {
			return authorityOutcome{Eval: ev, Status: http.StatusUnprocessableEntity, Code: domain.CodeAuthorityProfileRequired,
				Message: "no APPROVED signing authority profile covers this legal entity, contract type and currency, so authority cannot be shown sufficient"}
		}
		return authorityOutcome{Eval: ev}
	}
	if h.authority == nil {
		return noProfile()
	}
	profiles, err := h.authority.ApprovedAuthorityProfilesFor(ctx, c.LegalEntityID, c.ContractType)
	if err != nil {
		return authorityOutcome{Status: http.StatusServiceUnavailable, Code: "authority_profiles_unavailable",
			Message: "signing authority profiles could not be read, so execution was refused"}
	}
	in := domain.AuthorityInput{ContractType: c.ContractType, LegalEntityID: c.LegalEntityID, Currency: c.Currency,
		TotalValue: c.TotalValue, ExecutedOn: executedOn, Signatories: sigs, BoardResolutionRef: boardRef}
	p, ambiguous := domain.SelectAuthorityProfile(profiles, in)
	if ambiguous {
		ev := &domain.AuthorityEvaluation{Status: domain.AuthorityBlockedInput, Reasons: []string{domain.ReasonCurrencyAmbiguous},
			DelegationChain: "NOT_CHECKED", RevocationAtSigning: "NOT_CHECKED", BoardResolution: "NOT_CHECKED", AggregateExposure: "NOT_CHECKED", FX: "NOT_CHECKED", EvaluatedAt: time.Now().UTC()}
		return authorityOutcome{Eval: ev, Status: http.StatusUnprocessableEntity, Code: domain.CodeAuthorityInputMissing,
			Message: "profiles exist for this entity and contract type but none for the contract's currency; no FX conversion is applied"}
	}
	if p == nil {
		return noProfile()
	}
	ev := domain.EvaluateAuthority(p, in, time.Now())
	switch ev.Status {
	case domain.AuthorityInsufficient:
		return authorityOutcome{Eval: &ev, Status: http.StatusUnprocessableEntity, Code: domain.CodeAuthorityInsufficient,
			Message: "the signatories' authority is not sufficient for this contract under the approved signing authority profile"}
	case domain.AuthorityBlockedInput:
		return authorityOutcome{Eval: &ev, Status: http.StatusUnprocessableEntity, Code: domain.CodeAuthorityInputMissing,
			Message: "an input the signing authority profile needs is missing or ambiguous, so authority cannot be shown sufficient"}
	}
	// D11: where the profile needed a board resolution and one is stated, resolve it through its owning service.
	if ev.BoardResolution == "STATED_NOT_VERIFIED" {
		tenant := c.TenantID
		if tenant == "" {
			tenant = middleware.GetTenantID(ctx)
		}
		ev.BoardResolutionEnforced = h.requireVerifiedBoardRes
		ev.BoardResolutionCheck = boardresolutions.Verify(ctx, h.boardRes, tenant, c.LegalEntityID, strings.TrimSpace(boardRef), time.Now())
		if h.requireVerifiedBoardRes && ev.BoardResolutionCheck.Result != domain.BoardResolutionVerified {
			ev.Reasons = append(ev.Reasons, domain.CodeBoardResolutionUnverified)
			return authorityOutcome{Eval: &ev, Status: http.StatusUnprocessableEntity, Code: domain.CodeBoardResolutionUnverified,
				Message: "the board resolution the signing authority depends on is not verified against board-resolutions-svc (" + ev.BoardResolutionCheck.Result + ")"}
		}
	}
	return authorityOutcome{Eval: &ev}
}

// WithBoardResolutions wires the board resolution check (D11). A nil checker reads NOT_CONFIGURED. requireVerified
// (REQUIRE_VERIFIED_BOARD_RESOLUTION, default false = shadow mode) refuses execution unless the stated resolution is VERIFIED.
func (h *Handler) WithBoardResolutions(c boardresolutions.Checker, requireVerified bool) *Handler {
	if cl, ok := c.(*boardresolutions.Client); ok && cl == nil {
		c = nil
	}
	h.boardRes, h.requireVerifiedBoardRes = c, requireVerified
	return h
}

func writeAuthorityRefusal(w http.ResponseWriter, o authorityOutcome) {
	writeJSON(w, o.Status, map[string]interface{}{"error": o.Message, "code": o.Code, "authority_evaluation": o.Eval})
}

// authorityProfileCheck is the gate's authority_profile line. The provider path carries no signer capacity, authority
// expiry or board-resolution reference, so where a profile covers the contract the sufficiency cannot be shown there:
// the check is NOT_EVALUATED and blocks, and the contract is executed through verified execution evidence instead.
func (h *Handler) authorityProfileCheck(ctx context.Context, c *domain.Contract) domain.ExecutionCheck {
	ck := domain.ExecutionCheck{Code: checkAuthorityProfile}
	if h.authority == nil {
		ck.Status, ck.Advisory = domain.CheckNotConfigured, !h.requireAuthorityProfile
		ck.Detail = "signing authority profiles are not configured; authority sufficiency is not evaluated"
		return ck
	}
	profiles, err := h.authority.ApprovedAuthorityProfilesFor(ctx, c.LegalEntityID, c.ContractType)
	if err != nil {
		ck.Status, ck.Detail = domain.CheckUnavailable, "signing authority profiles could not be read"
		return ck
	}
	var covering int
	for i := range profiles {
		if profiles[i].Covers(today()) {
			covering++
		}
	}
	switch {
	case covering > 0:
		ck.Status = domain.CheckNotEvaluated
		ck.Detail = "an APPROVED signing authority profile covers this contract; the provider path cannot show signer capacity, authority expiry or joint signatures, so record the execution through execution evidence"
	case h.requireAuthorityProfile:
		ck.Status, ck.Reasons = domain.CheckBlocked, []string{domain.CodeAuthorityProfileRequired}
		ck.Detail = "no APPROVED signing authority profile covers this contract"
	default:
		ck.Status, ck.Advisory = domain.CheckNotConfigured, true
		ck.Detail = "no APPROVED signing authority profile covers this contract; authority sufficiency is not evaluated"
	}
	return ck
}
