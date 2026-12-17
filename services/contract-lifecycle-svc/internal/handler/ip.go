package handler

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// LEG-11 permission actions, registered in access-control-svc.
const (
	actionIPCreate  = "IP_ASSET_CREATE"
	actionIPUpdate  = "IP_ASSET_UPDATE"
	actionIPDispose = "IP_ASSET_DISPOSE"
	actionIPRead    = "IP_ASSET_READ"
)

// IPHandler serves the IP register routes. It embeds *Handler for authorization and error helpers and holds its own
// store interface so the contract Store and its test doubles are untouched.
type IPHandler struct {
	*Handler
	ips store.IPStore
	now func() time.Time
}

func NewIPHandler(h *Handler, ips store.IPStore) *IPHandler {
	return &IPHandler{Handler: h, ips: ips, now: time.Now}
}

func (p *IPHandler) today() string { return p.now().UTC().Format("2006-01-02") }

// RegisterIPRoutes mounts the IP register routes.
func RegisterIPRoutes(r chi.Router, p *IPHandler) {
	r.Get("/v1/ip-deadlines", p.RegisterDeadlines)
	r.Route("/v1/ip-assets", func(r chi.Router) {
		r.Post("/", p.Create)
		r.Get("/", p.List)
		r.Get("/{id}", p.Get)
		r.Post("/{id}/registration", withExpectedVersion(p.RecordRegistration))
		r.Post("/{id}/deadlines", p.AddDeadline)
		r.Get("/{id}/deadlines", p.ListDeadlines)
		r.Post("/{id}/deadlines/{deadline_id}/complete", p.CompleteDeadline)
		r.Post("/{id}/licences", p.AddLicence)
		r.Get("/{id}/licences", p.ListLicences)
		r.Post("/{id}/licences/{licence_id}/terminate", p.TerminateLicence)
		r.Post("/{id}/assign", withExpectedVersion(p.Assign))
		r.Post("/{id}/abandon", withExpectedVersion(p.Abandon))
		r.Post("/{id}/expiry", withExpectedVersion(p.RecordExpiry))
		r.Post("/{id}/cancel", withExpectedVersion(p.Cancel))
		r.Post("/{id}/evidence", p.AddEvidence)
		r.Get("/{id}/evidence", p.ListEvidence)
		r.Get("/{id}/events", p.Events)
	})
}

func (p *IPHandler) writeIPErr(w http.ResponseWriter, what string, err error) {
	if writeIPModelErr(w, err) {
		return
	}
	switch {
	case errors.Is(err, domain.ErrIPAssetNotFound), errors.Is(err, domain.ErrIPDeadlineNotFound), errors.Is(err, domain.ErrIPLicenceNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrIPAssetWrongStatus), errors.Is(err, domain.ErrIPDeadlineCompleted), errors.Is(err, domain.ErrIPLicenceTerminated):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrIPExclusiveConflict):
		writeCoded(w, http.StatusConflict, "exclusive_conflict", err.Error())
	case errors.Is(err, domain.ErrIPEvidenceRequired):
		writeCoded(w, http.StatusBadRequest, "evidence_required", err.Error())
	case errors.Is(err, domain.ErrIPInstrumentNotExecuted):
		writeCoded(w, http.StatusUnprocessableEntity, "instrument_not_executed", err.Error())
	case errors.Is(err, domain.ErrIPLicenceBeyondExpiry):
		writeCoded(w, http.StatusUnprocessableEntity, "licence_beyond_expiry", err.Error())
	case errors.Is(err, domain.ErrIPExpiryNotExtended), errors.Is(err, domain.ErrIPRenewalNeedsExpiry):
		writeCoded(w, http.StatusUnprocessableEntity, "invalid_renewal", err.Error())
	case errors.Is(err, domain.ErrContractNotFound):
		writeError(w, http.StatusBadRequest, "contract_id does not name a contract of this legal entity")
	default:
		p.writeLifecycleErr(w, what, err)
	}
}

// guard runs principal → load asset → authorization against the asset's legal entity.
func (p *IPHandler) guard(w http.ResponseWriter, r *http.Request, action string) (*domain.IPAsset, string, bool) {
	principalID, ok := p.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	a, err := p.ips.GetIPAsset(r.Context(), chi.URLParam(r, "id"), p.today())
	if err != nil {
		p.writeIPErr(w, "failed to load IP asset", err)
		return nil, "", false
	}
	if err := p.authz.CheckAllowed(r.Context(), principalID, a.LegalEntityID, action); err != nil {
		p.writeAuthzErr(w, err)
		return nil, "", false
	}
	return a, principalID, true
}

// writeIPValidation answers a request that failed validation: 400, with the evidence rule keeping its own code.
func (p *IPHandler) writeIPValidation(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrIPEvidenceRequired) {
		writeCoded(w, http.StatusBadRequest, "evidence_required", err.Error())
		return
	}
	writeError(w, http.StatusBadRequest, err.Error())
}

// RecordExpiry records expiry against the office's evidence. It is final, so it needs the HIGH-risk dispose action.
func (p *IPHandler) RecordExpiry(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordIPExpiryRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(p.today()); err != nil {
		p.writeIPValidation(w, err)
		return
	}
	a, who, ok := p.guard(w, r, actionIPDispose)
	if !ok {
		return
	}
	got, err := p.ips.RecordIPExpiry(r.Context(), a.AssetID, req, p.today(), auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to record the expiry", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

// Cancel records that the office cancelled the right. Final: the dispose action.
func (p *IPHandler) Cancel(w http.ResponseWriter, r *http.Request) {
	var req domain.CancelIPRightRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(p.today()); err != nil {
		p.writeIPValidation(w, err)
		return
	}
	a, who, ok := p.guard(w, r, actionIPDispose)
	if !ok {
		return
	}
	got, err := p.ips.CancelIPRight(r.Context(), a.AssetID, req, p.today(), auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to record the cancellation", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (p *IPHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateIPAssetRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := p.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := p.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionIPCreate); err != nil {
		p.writeAuthzErr(w, err)
		return
	}
	a := &domain.IPAsset{LegalEntityID: req.LegalEntityID, IPType: req.IPType, Title: req.Title, Description: req.Description,
		Jurisdiction: req.Jurisdiction, Status: req.InitialStatus(), ApplicationNo: req.ApplicationNo, FiledOn: req.FiledOn,
		RegistrationNo: req.RegistrationNo, RegisteredOn: req.RegisteredOn, ExpiresOn: req.ExpiresOn,
		SourceEvidenceRef: req.EvidenceRef}
	if err := p.ips.CreateIPAsset(r.Context(), a, auditOf(r, principalID)); err != nil {
		p.writeIPErr(w, "failed to add IP asset", err)
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

func (p *IPHandler) List(w http.ResponseWriter, r *http.Request) {
	principalID, ok := p.requirePrincipal(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	if q.Get("legal_entity_id") == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if err := p.authz.CheckAllowed(r.Context(), principalID, q.Get("legal_entity_id"), actionIPRead); err != nil {
		p.writeAuthzErr(w, err)
		return
	}
	f := store.IPFilter{LegalEntityID: q.Get("legal_entity_id"), IPType: q.Get("ip_type"), Status: q.Get("status"),
		Jurisdiction: q.Get("jurisdiction"), Today: p.today()}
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
	list, err := p.ips.ListIPAssets(r.Context(), f)
	if err != nil {
		p.writeIPErr(w, "failed to list IP assets", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"assets": list, "count": len(list)})
}

func (p *IPHandler) Get(w http.ResponseWriter, r *http.Request) {
	a, _, ok := p.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	d, err := p.ips.GetIPAssetDetail(r.Context(), a.AssetID, p.today())
	if err != nil {
		p.writeIPErr(w, "failed to load IP asset", err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

// RegisterDeadlines lists the entity's open renewal and maintenance deadlines across every live asset.
func (p *IPHandler) RegisterDeadlines(w http.ResponseWriter, r *http.Request) {
	principalID, ok := p.requirePrincipal(w, r)
	if !ok {
		return
	}
	entity := r.URL.Query().Get("legal_entity_id")
	if entity == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if err := p.authz.CheckAllowed(r.Context(), principalID, entity, actionIPRead); err != nil {
		p.writeAuthzErr(w, err)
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
	list, err := p.ips.ListRegisterDeadlines(r.Context(), entity, p.today(), days)
	if err != nil {
		p.writeIPErr(w, "failed to list IP deadlines", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"deadlines": list, "count": len(list)})
}

func (p *IPHandler) RecordRegistration(w http.ResponseWriter, r *http.Request) {
	var req domain.RecordRegistrationRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := p.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	got, err := p.ips.RecordIPRegistration(r.Context(), a.AssetID, req, p.today(), auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to record registration", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (p *IPHandler) AddDeadline(w http.ResponseWriter, r *http.Request) {
	var req domain.AddIPDeadlineRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := p.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	d, err := p.ips.AddIPDeadline(r.Context(), a.AssetID, req, auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to add deadline", err)
		return
	}
	writeJSON(w, http.StatusCreated, d)
}

func (p *IPHandler) ListDeadlines(w http.ResponseWriter, r *http.Request) {
	a, _, ok := p.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := p.ips.ListIPDeadlines(r.Context(), a.AssetID, p.today())
	if err != nil {
		p.writeIPErr(w, "failed to list deadlines", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"deadlines": list, "count": len(list)})
}

func (p *IPHandler) CompleteDeadline(w http.ResponseWriter, r *http.Request) {
	var req domain.CompleteIPDeadlineRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(p.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := p.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	d, err := p.ips.CompleteIPDeadline(r.Context(), a.AssetID, chi.URLParam(r, "deadline_id"), req, p.today(), auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to complete deadline", err)
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (p *IPHandler) AddLicence(w http.ResponseWriter, r *http.Request) {
	var req domain.AddLicenceRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := p.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	l, err := p.ips.AddIPLicence(r.Context(), a.AssetID, req, p.today(), auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to add licence", err)
		return
	}
	writeJSON(w, http.StatusCreated, l)
}

func (p *IPHandler) ListLicences(w http.ResponseWriter, r *http.Request) {
	a, _, ok := p.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := p.ips.ListIPLicences(r.Context(), a.AssetID, p.today())
	if err != nil {
		p.writeIPErr(w, "failed to list licences", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"licences": list, "count": len(list)})
}

func (p *IPHandler) TerminateLicence(w http.ResponseWriter, r *http.Request) {
	var req domain.TerminateLicenceRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(p.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := p.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	l, err := p.ips.TerminateIPLicence(r.Context(), a.AssetID, chi.URLParam(r, "licence_id"), req, p.today(), auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to terminate licence", err)
		return
	}
	writeJSON(w, http.StatusOK, l)
}

func (p *IPHandler) Assign(w http.ResponseWriter, r *http.Request) {
	var req domain.AssignIPAssetRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := p.guard(w, r, actionIPDispose)
	if !ok {
		return
	}
	got, err := p.ips.AssignIPAsset(r.Context(), a.AssetID, req, p.today(), auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to assign IP asset", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (p *IPHandler) Abandon(w http.ResponseWriter, r *http.Request) {
	var req domain.AbandonIPAssetRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(p.today()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := p.guard(w, r, actionIPDispose)
	if !ok {
		return
	}
	got, err := p.ips.AbandonIPAsset(r.Context(), a.AssetID, req, p.today(), auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to abandon IP asset", err)
		return
	}
	writeJSON(w, http.StatusOK, got)
}

func (p *IPHandler) AddEvidence(w http.ResponseWriter, r *http.Request) {
	var req domain.AddIPEvidenceRequest
	if !decode(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	a, who, ok := p.guard(w, r, actionIPUpdate)
	if !ok {
		return
	}
	e, err := p.ips.AddIPEvidence(r.Context(), a.AssetID, req, auditOf(r, who))
	if err != nil {
		p.writeIPErr(w, "failed to link evidence", err)
		return
	}
	writeJSON(w, http.StatusCreated, e)
}

func (p *IPHandler) ListEvidence(w http.ResponseWriter, r *http.Request) {
	a, _, ok := p.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := p.ips.ListIPEvidence(r.Context(), a.AssetID)
	if err != nil {
		p.writeIPErr(w, "failed to list evidence", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"evidence": list, "count": len(list)})
}

func (p *IPHandler) Events(w http.ResponseWriter, r *http.Request) {
	a, _, ok := p.guard(w, r, actionIPRead)
	if !ok {
		return
	}
	list, err := p.ips.ListIPEvents(r.Context(), a.AssetID)
	if err != nil {
		p.writeIPErr(w, "failed to list history", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"events": list, "count": len(list)})
}
