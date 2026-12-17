package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
	"zoiko.io/contract-lifecycle-svc/internal/retention"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// LEG-09 permission actions, registered in access-control-svc.
const (
	actionMatterOpen        = "LEGAL_MATTER_OPEN"
	actionMatterUpdate      = "LEGAL_MATTER_UPDATE"
	actionMatterClassify    = "LEGAL_MATTER_CLASSIFY"
	actionMatterHoldRequest = "LEGAL_MATTER_HOLD_REQUEST"
	actionMatterClose       = "LEGAL_MATTER_CLOSE"
	actionMatterReopen      = "LEGAL_MATTER_REOPEN"
	actionMatterRead        = "LEGAL_MATTER_READ"
)

// HoldRegistry is the slice of retention-registry-svc a matter uses.
type HoldRegistry interface {
	CreateDraftHold(ctx context.Context, who retention.Caller, r retention.DraftHoldRequest) (string, error)
	HoldStatus(ctx context.Context, who retention.Caller, holdID string) (string, error)
}

// MatterHandler serves the legal matter routes. It embeds *Handler for authorization and error helpers, and holds
// its own store interface so the contract Store and its test doubles are untouched.
type MatterHandler struct {
	*Handler
	ms    store.MatterStore
	holds HoldRegistry
	now   func() time.Time
	// closeBlockers is what refuses a closure; see domain.CloseBlockers.
	closeBlockers domain.CloseBlockers
}

func NewMatterHandler(h *Handler, ms store.MatterStore, holds HoldRegistry) *MatterHandler {
	return &MatterHandler{Handler: h, ms: ms, holds: holds, now: time.Now, closeBlockers: domain.DefaultCloseBlockers()}
}

// WithCloseBlockers sets what refuses the closing of a matter.
func (m *MatterHandler) WithCloseBlockers(b domain.CloseBlockers) *MatterHandler {
	m.closeBlockers = b
	return m
}

func (m *MatterHandler) today() string { return m.now().UTC().Format("2006-01-02") }

// RegisterMatterRoutes mounts the legal matter routes.
func RegisterMatterRoutes(r chi.Router, m *MatterHandler) {
	r.Get("/v1/legal-matter-deadlines", m.RegisterDeadlines)
	r.Route("/v1/legal-matters", func(r chi.Router) {
		r.Post("/", m.Open)
		r.Get("/", m.List)
		r.Get("/{id}", m.Get)
		r.Post("/{id}/counsel", m.AssignCounsel)
		r.Get("/{id}/counsel", m.ListCounsel)
		r.Post("/{id}/issues", m.AddIssue)
		r.Get("/{id}/issues", m.ListIssues)
		r.Post("/{id}/deadlines", m.AddDeadline)
		r.Get("/{id}/deadlines", m.ListDeadlines)
		r.Post("/{id}/deadlines/{deadline_id}/complete", m.CompleteDeadline)
		r.Post("/{id}/privilege", withExpectedVersion(m.Classify))
		r.Post("/{id}/evidence", m.AddEvidence)
		r.Get("/{id}/evidence", m.ListEvidence)
		r.Post("/{id}/hold-requests", m.RequestHold)
		r.Get("/{id}/hold-requests", m.ListHoldRequests)
		r.Post("/{id}/settlement", withExpectedVersion(m.Settle))
		r.Post("/{id}/close", withExpectedVersion(m.Close))
		r.Post("/{id}/reopen", withExpectedVersion(m.Reopen))
		r.Get("/{id}/events", m.Events)
	})
}

func (m *MatterHandler) writeMatterErr(w http.ResponseWriter, what string, err error) {
	switch {
	case errors.Is(err, domain.ErrMatterNotFound):
		writeError(w, http.StatusNotFound, "legal matter not found")
	case errors.Is(err, domain.ErrDeadlineNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrMatterAccessNotFound), errors.Is(err, domain.ErrMatterPartyNotFound),
		errors.Is(err, domain.ErrWorkstreamNotFound), errors.Is(err, domain.ErrSpendLinkNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrMatterWrongStatus), errors.Is(err, domain.ErrDeadlineCompleted), errors.Is(err, domain.ErrMatterChanged), errors.Is(err, domain.ErrMatterAccessRevoked),
		errors.Is(err, domain.ErrMatterPartyEnded), errors.Is(err, domain.ErrWorkstreamStep), errors.Is(err, domain.ErrSpendLinkEnded):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrMatterCloseBlocked):
		writeCoded(w, http.StatusUnprocessableEntity, "close_blocked", err.Error())
	case errors.Is(err, domain.ErrMatterHoldStatusUnknown):
		writeCoded(w, http.StatusServiceUnavailable, "hold_status_unknown", err.Error())
	default:
		m.writeLifecycleErr(w, what, err)
	}
}

// access loads a matter and applies the visibility rule. A restricted matter answers 404, exactly as a missing
// one does, to a principal not on its access list. strict additionally requires list membership for a STANDARD
// matter (evidence is never open to the whole role).
func (m *MatterHandler) access(w http.ResponseWriter, r *http.Request, principalID string, strict, edit bool) (*domain.Matter, bool) {
	id := chi.URLParam(r, "id")
	mt, err := m.ms.GetMatter(r.Context(), id)
	if err != nil {
		m.writeMatterErr(w, "failed to load legal matter", err)
		return nil, false
	}
	if mt.PrivilegeClass.Restricted() || strict {
		counsel, err := m.ms.ListCounsel(r.Context(), id)
		if err != nil {
			m.writeMatterErr(w, "failed to load legal matter", err)
			return nil, false
		}
		grants, err := m.ms.ListMatterAccess(r.Context(), id, m.today())
		if err != nil {
			m.writeMatterErr(w, "failed to load legal matter", err)
			return nil, false
		}
		if !mt.OnAccessList(principalID, counsel, m.today(), grants...) {
			if mt.PrivilegeClass.Restricted() {
				writeError(w, http.StatusNotFound, "legal matter not found")
			} else {
				writeError(w, http.StatusForbidden, "not on this matter's access list")
			}
			return nil, false
		}
		// A VIEW grant lets a principal read and nothing more. That holds for a restricted matter and for the
		// parts of a STANDARD matter that are open only to the list (strict).
		if edit && !mt.CanEdit(principalID, counsel, m.today(), grants...) {
			writeError(w, http.StatusForbidden, domain.ErrMatterViewOnly.Error())
			return nil, false
		}
	}
	return mt, true
}

// guard runs principal → visibility → authorization for a matter-scoped route.
func (m *MatterHandler) guard(w http.ResponseWriter, r *http.Request, action string, strict bool) (*domain.Matter, string, bool) {
	principalID, ok := m.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	mt, ok := m.access(w, r, principalID, strict, action != actionMatterRead)
	if !ok {
		return nil, "", false
	}
	if err := m.authz.CheckAllowed(r.Context(), principalID, mt.LegalEntityID, action); err != nil {
		m.writeAuthzErr(w, err)
		return nil, "", false
	}
	return mt, principalID, true
}

func decode(w http.ResponseWriter, r *http.Request, v interface{}) bool {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

func (m *MatterHandler) Open(w http.ResponseWriter, r *http.Request) {
	var req domain.OpenMatterRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := m.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := m.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionMatterOpen); err != nil {
		m.writeAuthzErr(w, err)
		return
	}
	mt := &domain.Matter{LegalEntityID: req.LegalEntityID, MatterType: req.MatterType, Title: req.Title, Description: req.Description,
		Forum: req.Forum, Jurisdiction: req.Jurisdiction, PrivilegeClass: req.PrivilegeClass, IntakeRef: req.IntakeRef, ContractID: req.ContractID}
	if req.AsIntake {
		mt.Status = domain.MatterIntake
	}
	if err := m.ms.OpenMatter(r.Context(), mt, auditOf(r, principalID)); err != nil {
		if errors.Is(err, domain.ErrContractNotFound) {
			writeError(w, http.StatusBadRequest, "contract_id does not name a contract of this legal entity")
			return
		}
		m.writeMatterErr(w, "failed to open legal matter", err)
		return
	}
	writeJSON(w, http.StatusCreated, mt)
}

func (m *MatterHandler) List(w http.ResponseWriter, r *http.Request) {
	principalID, ok := m.requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if err := m.authz.CheckAllowed(r.Context(), principalID, entity, actionMatterRead); err != nil {
		m.writeAuthzErr(w, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	list, err := m.ms.ListMatters(r.Context(), entity, r.URL.Query().Get("status"), principalID, m.today(), limit, offset)
	if err != nil {
		m.writeMatterErr(w, "failed to list legal matters", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"matters": list, "count": len(list)})
}

// RegisterDeadlines lists the open deadlines across the matters the caller may see. LEGAL_MATTER_READ on the entity;
// restricted matters are included only for their access list.
func (m *MatterHandler) RegisterDeadlines(w http.ResponseWriter, r *http.Request) {
	principalID, ok := m.requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if err := m.authz.CheckAllowed(r.Context(), principalID, entity, actionMatterRead); err != nil {
		m.writeAuthzErr(w, err)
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
	list, err := m.ms.ListRegisterMatterDeadlines(r.Context(), entity, principalID, m.today(), days)
	if err != nil {
		m.writeMatterErr(w, "failed to list matter deadlines", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"deadlines": list, "count": len(list)})
}

func (m *MatterHandler) Get(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := m.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	d, err := m.ms.GetMatterDetail(r.Context(), mt.MatterID, m.today())
	if err != nil {
		m.writeMatterErr(w, "failed to load legal matter", err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (m *MatterHandler) AssignCounsel(w http.ResponseWriter, r *http.Request) {
	var req domain.AssignCounselRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	c, err := m.ms.AssignCounsel(r.Context(), mt.MatterID, req, auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to assign counsel", err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (m *MatterHandler) ListCounsel(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := m.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	list, err := m.ms.ListCounsel(r.Context(), mt.MatterID)
	if err != nil {
		m.writeMatterErr(w, "failed to list counsel", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"counsel": list, "count": len(list)})
}

func (m *MatterHandler) AddIssue(w http.ResponseWriter, r *http.Request) {
	var req domain.AddIssueRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	i, err := m.ms.AddIssue(r.Context(), mt.MatterID, req, auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to add issue", err)
		return
	}
	writeJSON(w, http.StatusCreated, i)
}

func (m *MatterHandler) ListIssues(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := m.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	list, err := m.ms.ListIssues(r.Context(), mt.MatterID)
	if err != nil {
		m.writeMatterErr(w, "failed to list issues", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"issues": list, "count": len(list)})
}

func (m *MatterHandler) AddDeadline(w http.ResponseWriter, r *http.Request) {
	var req domain.AddDeadlineRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	d, err := m.ms.AddDeadline(r.Context(), mt.MatterID, req, auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to add deadline", err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

func (m *MatterHandler) ListDeadlines(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := m.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	list, err := m.ms.ListDeadlines(r.Context(), mt.MatterID, m.today())
	if err != nil {
		m.writeMatterErr(w, "failed to list deadlines", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"deadlines": list, "count": len(list)})
}

func (m *MatterHandler) CompleteDeadline(w http.ResponseWriter, r *http.Request) {
	var req domain.CompleteDeadlineRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(m.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	d, err := m.ms.CompleteDeadline(r.Context(), mt.MatterID, chi.URLParam(r, "deadline_id"), req, auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to complete deadline", err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (m *MatterHandler) Classify(w http.ResponseWriter, r *http.Request) {
	var req domain.ClassifyPrivilegeRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterClassify, false)
	if !ok {
		return
	}
	got, err := m.ms.ClassifyPrivilege(r.Context(), mt.MatterID, req, auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to classify matter", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// Evidence is read and written only by principals on the access list, whatever the matter's privilege class.
func (m *MatterHandler) AddEvidence(w http.ResponseWriter, r *http.Request) {
	var req domain.AddEvidenceRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterUpdate, true)
	if !ok {
		return
	}
	e, err := m.ms.AddEvidence(r.Context(), mt.MatterID, req, auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to link evidence", err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

func (m *MatterHandler) ListEvidence(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := m.guard(w, r, actionMatterRead, true)
	if !ok {
		return
	}
	list, err := m.ms.ListEvidence(r.Context(), mt.MatterID)
	if err != nil {
		m.writeMatterErr(w, "failed to list evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"evidence": list, "count": len(list)})
}

func (m *MatterHandler) caller(r *http.Request, mt *domain.Matter, principalID, key string) retention.Caller {
	return retention.Caller{TenantID: middleware.GetTenantID(r.Context()), PrincipalID: principalID, LegalEntityID: mt.LegalEntityID,
		CorrelationID: r.Header.Get("X-Correlation-ID"), RequestKey: key}
}

// RequestHold records the ask, then has retention-registry-svc create a DRAFT hold. The matter does not hold
// anything itself, and a draft protects nothing until it is approved in the registry by someone else.
func (m *MatterHandler) RequestHold(w http.ResponseWriter, r *http.Request) {
	var req domain.RequestHoldRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterHoldRequest, false)
	if !ok {
		return
	}
	if m.holds == nil {
		writeCoded(w, http.StatusServiceUnavailable, "retention_not_configured", "retention registry is not configured")
		return
	}
	if mt.Status == domain.MatterClosed {
		writeError(w, http.StatusConflict, domain.ErrMatterWrongStatus.Error())
		return
	}
	a := auditOf(r, principalID)
	hr, err := m.ms.BeginHoldRequest(r.Context(), mt.MatterID, req, a)
	if err != nil {
		m.writeMatterErr(w, "failed to record hold request", err)
		return
	}
	holdID, callErr := m.holds.CreateDraftHold(r.Context(), m.caller(r, mt, principalID, hr.RequestID), retention.DraftHoldRequest{
		MatterID: mt.MatterID, Title: mt.Title, ScopeDescription: req.ScopeDescription, Authority: req.Authority})
	failure := ""
	if callErr != nil {
		holdID, failure = "", callErr.Error()
	}
	done, err := m.ms.FinishHoldRequest(r.Context(), hr.RequestID, holdID, failure, a)
	if err != nil {
		m.writeMatterErr(w, "failed to finish hold request", err)
		return
	}
	if callErr != nil {
		m.logger.Warn("retention registry refused or failed the hold request", zap.Error(callErr), zap.String("matter_id", mt.MatterID))
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{"error": "the retention registry did not create the hold", "hold_request": done})
		return
	}
	done.HoldStatus = "DRAFT"
	writeJSON(w, http.StatusCreated, done)
}

func (m *MatterHandler) ListHoldRequests(w http.ResponseWriter, r *http.Request) {
	mt, principalID, ok := m.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	list, err := m.ms.ListHoldRequests(r.Context(), mt.MatterID)
	if err != nil {
		m.writeMatterErr(w, "failed to list hold requests", err)
		return
	}
	for i := range list {
		if list[i].HoldID == "" {
			continue
		}
		list[i].HoldStatus = "UNAVAILABLE"
		if m.holds != nil {
			if st, err := m.holds.HoldStatus(r.Context(), m.caller(r, mt, principalID, ""), list[i].HoldID); err == nil {
				list[i].HoldStatus = st
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"hold_requests": list, "count": len(list)})
}

func (m *MatterHandler) Settle(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordSettlementRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterUpdate, false)
	if !ok {
		return
	}
	got, err := m.ms.RecordSettlement(r.Context(), mt.MatterID, req, auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to record settlement", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// Close refuses while any hold requested for the matter is still pending, a draft or active, and fails closed
// when a hold's status cannot be read. It never touches a hold, and no setting relaxes that. The refusal on open
// deadlines is the default; LEGAL_MATTER_CLOSE_BLOCKERS configures it and the workstream check.
func (m *MatterHandler) Close(w http.ResponseWriter, r *http.Request) {
	var req domain.CloseMatterRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterClose, false)
	if !ok {
		return
	}
	reqs, err := m.ms.ListHoldRequests(r.Context(), mt.MatterID)
	if err != nil {
		m.writeMatterErr(w, "failed to read hold requests", err)
		return
	}
	for _, h := range reqs {
		switch {
		case h.Status == "PENDING":
			m.writeMatterErr(w, "", domain.ErrMatterCloseBlocked)
			return
		case h.Status == "CREATED" && h.HoldID != "":
			if m.holds == nil {
				m.writeMatterErr(w, "", domain.ErrMatterHoldStatusUnknown)
				return
			}
			st, err := m.holds.HoldStatus(r.Context(), m.caller(r, mt, principalID, ""), h.HoldID)
			if err != nil {
				m.writeMatterErr(w, "", domain.ErrMatterHoldStatusUnknown)
				return
			}
			if st != "RELEASED" && st != "VOIDED" {
				writeCoded(w, http.StatusUnprocessableEntity, "close_blocked",
					"matter cannot be closed: a hold on it is "+st+"; release or void it in the retention registry first")
				return
			}
		}
	}
	got, err := m.ms.CloseMatter(store.WithCloseBlockers(r.Context(), m.closeBlockers), mt.MatterID, req, len(reqs), auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to close legal matter", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (m *MatterHandler) Reopen(w http.ResponseWriter, r *http.Request) {
	var req domain.ReopenMatterRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	mt, principalID, ok := m.guard(w, r, actionMatterReopen, false)
	if !ok {
		return
	}
	got, err := m.ms.ReopenMatter(r.Context(), mt.MatterID, req, auditOf(r, principalID))
	if err != nil {
		m.writeMatterErr(w, "failed to reopen legal matter", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (m *MatterHandler) Events(w http.ResponseWriter, r *http.Request) {
	mt, _, ok := m.guard(w, r, actionMatterRead, false)
	if !ok {
		return
	}
	list, err := m.ms.ListMatterEvents(r.Context(), mt.MatterID)
	if err != nil {
		m.writeMatterErr(w, "failed to list matter history", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"events": list, "count": len(list)})
}
