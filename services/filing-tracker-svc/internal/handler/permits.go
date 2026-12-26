package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// LEG-10 permission actions, registered in access-control-svc.
const (
	ActionPermitCreate       = "PERMIT_CREATE"
	ActionPermitUpdate       = "PERMIT_UPDATE"
	ActionPermitStatusChange = "PERMIT_STATUS_CHANGE"
	ActionPermitTerminate    = "PERMIT_TERMINATE"
	ActionPermitRead         = "PERMIT_READ"

	// Round-2 (Q1) actions, registered deny-by-default in access-control-svc migration 000089.
	ActionPermitChangeApprove   = "PERMIT_CHANGE_APPROVE"
	ActionPermitEvidenceVerify  = "PERMIT_EVIDENCE_VERIFY"
	ActionPermitConflictResolve = "PERMIT_CONFLICT_RESOLVE"
)

// PermitHandler serves the permits register routes. It embeds *Handler for authorization helpers and holds its
// own store interface so the filing Store and its test doubles are untouched.
type PermitHandler struct {
	*Handler
	permits store.PermitStore
	// waiver is the optional condition-waiver and renewal-schedule store (nil when ps does not provide it).
	waiver store.PermitConditionWaiverStore
	// lifecycle is the optional round-2 store (change requests, facts, conflicts, verification, links). When it is
	// wired, suspend / revoke / reinstate are maker-checker and the direct routes refuse.
	lifecycle store.PermitLifecycleStore
	now       func() time.Time
}

func NewPermitHandler(h *Handler, ps store.PermitStore) *PermitHandler {
	w, _ := ps.(store.PermitConditionWaiverStore)
	lc, _ := ps.(store.PermitLifecycleStore)
	return &PermitHandler{Handler: h, permits: ps, waiver: w, lifecycle: lc, now: time.Now}
}

func (p *PermitHandler) todayStr() string { return p.now().UTC().Format("2006-01-02") }

// RegisterPermitRoutes mounts the permits register routes.
func RegisterPermitRoutes(r chi.Router, p *PermitHandler) {
	r.Get("/v1/permit-conditions", p.RegisterConditions)
	r.Get("/v1/permit-renewal-schedule", p.RenewalSchedule)
	r.Route("/v1/permits", func(r chi.Router) {
		r.Post("/", p.Create)
		r.Get("/", p.List)
		r.Get("/summary", p.Summary)
		r.Get("/{id}", p.Get)
		r.Post("/{id}/issue", withExpectedVersion(p.Issue))
		r.Post("/{id}/renewal-application", withExpectedVersion(p.RenewalApplication))
		r.Post("/{id}/renew", withExpectedVersion(p.Renew))
		r.Post("/{id}/suspend", withExpectedVersion(p.statusRoute(ActionPermitStatusChange, true, store.PermitStore.SuspendPermit)))
		r.Post("/{id}/reinstate", withExpectedVersion(p.statusRoute(ActionPermitStatusChange, true, store.PermitStore.ReinstatePermit)))
		r.Post("/{id}/revoke", withExpectedVersion(p.statusRoute(ActionPermitTerminate, true, store.PermitStore.RevokePermit)))
		r.Post("/{id}/surrender", withExpectedVersion(p.statusRoute(ActionPermitTerminate, false, store.PermitStore.SurrenderPermit)))
		r.Post("/{id}/submit", withExpectedVersion(p.Submit))
		r.Post("/{id}/expiry", withExpectedVersion(p.RecordExpiry))
		r.Post("/{id}/withdraw", withExpectedVersion(p.statusRoute(ActionPermitStatusChange, false, store.PermitStore.WithdrawPermit)))
		registerLifecycleRoutes(r, p)
		r.Post("/{id}/scope", p.AddScope)
		r.Get("/{id}/scope", p.ListScope)
		r.Post("/{id}/scope/{scope_id}/end", p.EndScope)
		r.Post("/{id}/conditions", p.AddCondition)
		r.Get("/{id}/conditions", p.ListConditions)
		r.Post("/{id}/conditions/{condition_id}/meet", p.MeetCondition)
		r.Post("/{id}/conditions/{condition_id}/waive", p.WaiveCondition)
		r.Post("/{id}/evidence", p.AddEvidence)
		r.Get("/{id}/evidence", p.ListEvidence)
		r.Get("/{id}/events", p.Events)
	})
}

func (p *PermitHandler) writePermitErr(w http.ResponseWriter, what string, err error) {
	if writeVersionConflict(w, err) {
		return
	}
	var checkErr *domain.EvidenceCheckError
	if errors.As(err, &checkErr) {
		status := http.StatusUnprocessableEntity
		if checkErr.Code == domain.CheckNotConnected || checkErr.Code == domain.CheckVaultError {
			status = http.StatusServiceUnavailable
		}
		writeCoded(w, status, strings.ToLower(checkErr.Code), checkErr.Error())
		return
	}
	switch {
	case errors.Is(err, domain.ErrPermitSubmissionRefNotGrant):
		writeCoded(w, http.StatusUnprocessableEntity, "submission_ref_not_grant", err.Error())
	case errors.Is(err, domain.ErrReferenceJurisdiction):
		writeCoded(w, http.StatusUnprocessableEntity, "reference_jurisdiction_mismatch", err.Error())
	case errors.Is(err, domain.ErrPermitNotFound), errors.Is(err, domain.ErrPermitConditionNotFound), errors.Is(err, domain.ErrPermitScopeNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrPermitWrongStatus), errors.Is(err, domain.ErrPermitConditionMet), errors.Is(err, domain.ErrPermitConditionWaived), errors.Is(err, domain.ErrPermitScopeEnded):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrPermitAuthorityConflict):
		writeCoded(w, http.StatusConflict, "authority_conflict", err.Error())
	case errors.Is(err, domain.ErrPermitRenewalPending):
		writeCoded(w, http.StatusConflict, "duplicate_renewal", err.Error())
	case errors.Is(err, domain.ErrPermitIndependence):
		writeCoded(w, http.StatusForbidden, "independent_actor_required", err.Error())
	case errors.Is(err, domain.ErrPermitChangeNotFound), errors.Is(err, domain.ErrPermitConflictNotFound), errors.Is(err, domain.ErrPermitEvidenceNotFound), errors.Is(err, domain.ErrPermitFilingNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrPermitChangeNotPending), errors.Is(err, domain.ErrPermitChangeDuplicate), errors.Is(err, domain.ErrPermitConflictResolved),
		errors.Is(err, domain.ErrPermitLinkExists), errors.Is(err, domain.ErrPermitNotLinked):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrPermitLinkScope):
		writeCoded(w, http.StatusUnprocessableEntity, "link_scope_mismatch", err.Error())
	case errors.Is(err, domain.ErrPermitCorrectionInvalid), errors.Is(err, domain.ErrPermitBadAcceptedFact), errors.Is(err, domain.ErrPermitEvidenceNoDigest):
		writeCoded(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
	case errors.Is(err, domain.ErrPermitRenewalNotExtend), errors.Is(err, domain.ErrPermitNotRenewable):
		writeCoded(w, http.StatusUnprocessableEntity, "invalid_renewal", err.Error())
	case errors.Is(err, domain.ErrTenantMissing):
		writeError(w, http.StatusUnauthorized, "tenant scope missing")
	default:
		p.logger.Error(what, zap.Error(err))
		writeError(w, http.StatusInternalServerError, what)
	}
}

func decodePermit(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

// guard runs principal → load permit → authorization against the permit's legal entity.
func (p *PermitHandler) guard(w http.ResponseWriter, r *http.Request, action string) (*domain.Permit, string, bool) {
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	pm, err := p.permits.GetPermit(r.Context(), chi.URLParam(r, "id"), p.todayStr())
	if err != nil {
		p.writePermitErr(w, "failed to load permit", err)
		return nil, "", false
	}
	if !p.checkAllowed(w, r, principalID, pm.LegalEntityID, action) {
		return nil, "", false
	}
	return pm, principalID, true
}

func (p *PermitHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req domain.CreatePermitRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	if !p.checkAllowed(w, r, principalID, req.LegalEntityID, ActionPermitCreate) {
		return
	}
	pm := &domain.Permit{LegalEntityID: req.LegalEntityID, PermitType: req.PermitType, Title: req.Title, Authority: req.Authority,
		JurisdictionID: req.JurisdictionID, Scope: req.Scope, AppliedOn: req.AppliedOn,
		JurisdictionCheck: p.checkJurisdiction(r.Context(), principalID, req.JurisdictionID)}
	if err := p.permits.CreatePermit(r.Context(), pm, eventMeta(r, principalID)); err != nil {
		p.writePermitErr(w, "failed to add permit", err)
		return
	}
	writeJSON(w, http.StatusCreated, pm)
}

func (p *PermitHandler) List(w http.ResponseWriter, r *http.Request) {
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if q.Get("legal_entity_id") == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if !p.checkAllowed(w, r, principalID, q.Get("legal_entity_id"), ActionPermitRead) {
		return
	}
	f := store.PermitFilter{LegalEntityID: q.Get("legal_entity_id"), PermitType: q.Get("permit_type"), Status: q.Get("status"),
		JurisdictionID: q.Get("jurisdiction_id"), Today: p.todayStr()}
	f.Limit, _ = strconv.Atoi(q.Get("limit"))
	f.Offset, _ = strconv.Atoi(q.Get("offset"))
	if v := q.Get("expiring_within_days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 3650 {
			writeError(w, http.StatusBadRequest, "expiring_within_days must be between 1 and 3650")
			return
		}
		f.ExpiringWithinDays = n
	}
	list, err := p.permits.ListPermits(r.Context(), f)
	if err != nil {
		p.writePermitErr(w, "failed to list permits", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"permits": list, "count": len(list)})
}

func (p *PermitHandler) Summary(w http.ResponseWriter, r *http.Request) {
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if !p.checkAllowed(w, r, principalID, entity, ActionPermitRead) {
		return
	}
	sum, err := p.permits.PermitSummary(r.Context(), entity, p.todayStr())
	if err != nil {
		p.writePermitErr(w, "failed to summarise permits", err)
		return
	}
	writeJSON(w, http.StatusOK, sum)
}

func (p *PermitHandler) Get(w http.ResponseWriter, r *http.Request) {
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	d, err := p.permits.GetPermitDetail(r.Context(), pm.PermitID, p.todayStr())
	if err != nil {
		p.writePermitErr(w, "failed to load permit", err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (p *PermitHandler) Issue(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordIssueRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	got, err := p.permits.RecordPermitIssue(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to record issue", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (p *PermitHandler) RenewalApplication(w http.ResponseWriter, r *http.Request) {
	var req domain.RenewalApplicationRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	got, err := p.permits.RecordRenewalApplication(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to record renewal application", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (p *PermitHandler) Renew(w http.ResponseWriter, r *http.Request) {
	var req domain.RenewRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	// Renewal authorization (H6): stopped by a PERMIT_RENEWAL_AUTHORIZATION switch or a tenant-wide switch. After authorization, before the store call.
	if p.contained(w, r, pm.LegalEntityID, containment.ClassPermitRenewalAuthorization) {
		return
	}
	got, err := p.permits.RenewPermit(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to renew permit", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// statusRoute builds the handler for a status command (suspend, reinstate, revoke, surrender).
func (p *PermitHandler) statusRoute(action string, protected bool, op func(store.PermitStore, context.Context, string, domain.StatusChangeRequest, string, store.EventMeta) (*domain.Permit, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Suspend, revoke and reinstate are maker-checker for every permit type, with no direct path: this refuses even
		// when no lifecycle store is wired (ZS-LEG-DEC-055 L13).
		if protected {
			writeCoded(w, http.StatusConflict, "maker_checker_required", domain.ErrPermitMakerCheckerNeeded.Error())
			return
		}
		var req domain.StatusChangeRequest
		if !decodePermit(w, r, &req) {
			return
		}
		if err := req.Validate(p.todayStr()); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		pm, who, ok := p.guard(w, r, action)
		if !ok {
			return
		}
		got, err := op(p.permits, r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
		if err != nil {
			p.writePermitErr(w, "failed to change permit status", err)
			return
		}
		writeJSON(w, http.StatusOK, got)
	}
}

// Submit moves an application to the authority: PERMIT_STATUS_CHANGE.
func (p *PermitHandler) Submit(w http.ResponseWriter, r *http.Request) {
	var req domain.SubmitApplicationRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitStatusChange)
	if !ok {
		return
	}
	got, err := p.permits.SubmitPermitApplication(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to submit the application", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// RecordExpiry records expiry against the authority's evidence. It is final, so it needs the HIGH-risk terminate action.
func (p *PermitHandler) RecordExpiry(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordExpiryRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitTerminate)
	if !ok {
		return
	}
	got, err := p.permits.RecordPermitExpiry(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to record the expiry", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (p *PermitHandler) AddScope(w http.ResponseWriter, r *http.Request) {
	var req domain.AddScopeItemRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	item, err := p.permits.AddPermitScopeItem(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to add scope item", err)
		return
	}
	writeJSON(w, http.StatusCreated, item)
}

func (p *PermitHandler) ListScope(w http.ResponseWriter, r *http.Request) {
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.permits.ListPermitScope(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to list scope", err)
		return
	}
	// The scope is as stated to the register; it is not checked with the authority.
	writeJSON(w, http.StatusOK, map[string]interface{}{"scope": list, "count": len(list), "authority_verified": false})
}

func (p *PermitHandler) EndScope(w http.ResponseWriter, r *http.Request) {
	var req domain.EndScopeItemRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	item, err := p.permits.EndPermitScopeItem(r.Context(), pm.PermitID, chi.URLParam(r, "scope_id"), req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to end scope item", err)
		return
	}
	writeJSON(w, http.StatusOK, item)
}

func (p *PermitHandler) AddCondition(w http.ResponseWriter, r *http.Request) {
	var req domain.AddConditionRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	c, err := p.permits.AddPermitCondition(r.Context(), pm.PermitID, req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to add condition", err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (p *PermitHandler) ListConditions(w http.ResponseWriter, r *http.Request) {
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.permits.ListPermitConditions(r.Context(), pm.PermitID, p.todayStr())
	if err != nil {
		p.writePermitErr(w, "failed to list conditions", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"conditions": list, "count": len(list)})
}

func (p *PermitHandler) MeetCondition(w http.ResponseWriter, r *http.Request) {
	var req domain.MeetConditionRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(p.todayStr()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	c, err := p.permits.MeetPermitCondition(r.Context(), pm.PermitID, chi.URLParam(r, "condition_id"), req, p.todayStr(), eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to record condition as met", err)
		return
	}
	writeJSON(w, http.StatusOK, c)
}

// RegisterConditions lists the entity's open permit conditions across every live permit.
func (p *PermitHandler) RegisterConditions(w http.ResponseWriter, r *http.Request) {
	principalID, ok := requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if !p.checkAllowed(w, r, principalID, entity, ActionPermitRead) {
		return
	}
	days := 0
	if v := r.URL.Query().Get("within_days"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 3650 {
			writeError(w, http.StatusBadRequest, "within_days must be between 1 and 3650")
			return
		}
		days = n
	}
	list, err := p.permits.ListRegisterConditions(r.Context(), entity, p.todayStr(), days)
	if err != nil {
		p.writePermitErr(w, "failed to list conditions", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"conditions": list, "count": len(list)})
}

func (p *PermitHandler) AddEvidence(w http.ResponseWriter, r *http.Request) {
	var req domain.AddPermitEvidenceRequest
	if !decodePermit(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	pm, who, ok := p.guard(w, r, ActionPermitUpdate)
	if !ok {
		return
	}
	e, err := p.permits.AddPermitEvidence(r.Context(), pm.PermitID, req, eventMeta(r, who))
	if err != nil {
		p.writePermitErr(w, "failed to link evidence", err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

func (p *PermitHandler) ListEvidence(w http.ResponseWriter, r *http.Request) {
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.permits.ListPermitEvidence(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to list evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"evidence": list, "count": len(list)})
}

func (p *PermitHandler) Events(w http.ResponseWriter, r *http.Request) {
	pm, _, ok := p.guard(w, r, ActionPermitRead)
	if !ok {
		return
	}
	list, err := p.permits.ListPermitEvents(r.Context(), pm.PermitID)
	if err != nil {
		p.writePermitErr(w, "failed to list history", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"events": list, "count": len(list)})
}
