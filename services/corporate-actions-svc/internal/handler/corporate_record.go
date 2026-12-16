package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/events"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// LEG-01 Corporate Record. It keeps the entity's constitutional and registry record; the entity's identity stays
// with ORG-03, and a registry's answer never sets the legal effective date.
const (
	actionRecordCreate   = "CORPORATE_RECORD_CREATE"
	actionRecordApprove  = "CORPORATE_RECORD_APPROVE"
	actionRecordFile     = "CORPORATE_RECORD_FILE"
	actionRecordEffect   = "CORPORATE_RECORD_EFFECT"
	actionRecordWithdraw = "CORPORATE_RECORD_WITHDRAW"
	actionRecordRead     = "CORPORATE_RECORD_READ"
)

type CorporateRecordHandler struct {
	*Handler
	records store.CorporateRecordStore
}

func NewCorporateRecordHandler(base *Handler, records store.CorporateRecordStore) *CorporateRecordHandler {
	return &CorporateRecordHandler{Handler: base, records: records}
}

func RegisterCorporateRecordRoutes(r chi.Router, h *CorporateRecordHandler) {
	r.Route("/v1/corporate-records", func(r chi.Router) {
		r.Post("/", h.Create)
		r.Get("/", h.ListRecordBook)
		r.Get("/as-of", h.GetAsOf)
		r.Get("/{id}", h.Get)
		r.Get("/{id}/filings", h.FilingHistory)
		r.Get("/{id}/verify-digest", h.VerifyDigest)
		r.Post("/{id}/approve", h.Approve)
		r.Post("/{id}/file", h.RecordFiling)
		r.Post("/{id}/acknowledge", h.LinkAcknowledgement)
		r.Post("/{id}/effective", h.MakeEffective)
		r.Post("/{id}/supersede", h.Supersede)
		r.Post("/{id}/withdraw", h.Withdraw)
		r.Post("/{id}/archive", h.Archive)
	})
}

func (h *CorporateRecordHandler) recordErr(w http.ResponseWriter, err error, what string) {
	switch {
	case errors.Is(err, domain.ErrRecordNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrRecordWrongStatus), errors.Is(err, domain.ErrRecordSeriesBusy), errors.Is(err, domain.ErrRecordFiling):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrSelfApprovalNotAllowed):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrRecordSeries), errors.Is(err, domain.ErrRecordDate):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.logger.Error(what, zap.Error(err))
		writeError(w, http.StatusInternalServerError, what)
	}
}

func (h *CorporateRecordHandler) emit(r *http.Request, eventType, id, entityID, principalID string, payload interface{}) {
	_ = h.publisher.Publish(r.Context(), events.PublishParams{
		EventType: eventType, ActionID: id, TenantID: middleware.GetTenantID(r.Context()),
		LegalEntityID: entityID, ActorID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID"), Payload: payload,
	})
}

func (h *CorporateRecordHandler) authorize(w http.ResponseWriter, r *http.Request, entityID, action string) (string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, entityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return principalID, true
}

// load fetches the record and authorises the action against its legal entity.
func (h *CorporateRecordHandler) load(w http.ResponseWriter, r *http.Request, action string) (*domain.CorporateRecord, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	c, err := h.records.GetRecord(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		h.recordErr(w, err, "failed to get the corporate record")
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, c.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, "", false
	}
	return c, principalID, true
}

func (h *CorporateRecordHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateRecordRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	principalID, ok := h.authorize(w, r, req.LegalEntityID, actionRecordCreate)
	if !ok {
		return
	}
	if req.ResolutionID != "" && !h.verifyResolution(w, r, principalID, req.ResolutionID, req.LegalEntityID) {
		return
	}
	c := &domain.CorporateRecord{LegalEntityID: req.LegalEntityID, RecordType: req.RecordType, SeriesKey: req.SeriesKey,
		Title: req.Title, Particulars: req.Particulars, DocumentRef: req.DocumentRef, DigestSHA256: req.DigestSHA256,
		ParentRecord: req.ParentRecordID, ResolutionID: req.ResolutionID, FilingRequired: req.FilingRequired, CreatedBy: principalID}
	if err := h.records.CreateRecord(r.Context(), c); err != nil {
		h.recordErr(w, err, "failed to create the corporate record")
		return
	}
	h.emit(r, "corporate_record.created", c.RecordID, c.LegalEntityID, principalID, c)
	writeJSON(w, http.StatusCreated, c)
}

func (h *CorporateRecordHandler) Approve(w http.ResponseWriter, r *http.Request) {
	existing, principalID, ok := h.load(w, r, actionRecordApprove)
	if !ok {
		return
	}
	c, err := h.records.ApproveRecord(r.Context(), existing.RecordID, principalID)
	if err != nil {
		h.recordErr(w, err, "failed to approve the corporate record")
		return
	}
	h.emit(r, "corporate_record.approved", c.RecordID, c.LegalEntityID, principalID, c)
	writeJSON(w, http.StatusOK, c)
}

func (h *CorporateRecordHandler) RecordFiling(w http.ResponseWriter, r *http.Request) {
	var req domain.FileRecordRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionRecordFile)
	if !ok {
		return
	}
	f, err := h.records.RecordFilingSubmission(r.Context(), existing.RecordID, principalID, req)
	if err != nil {
		h.recordErr(w, err, "failed to record the filing")
		return
	}
	h.emit(r, "corporate_record.filing_submitted", f.FilingID, existing.LegalEntityID, principalID, f)
	writeJSON(w, http.StatusCreated, f)
}

func (h *CorporateRecordHandler) LinkAcknowledgement(w http.ResponseWriter, r *http.Request) {
	var req domain.AcknowledgeRecordRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionRecordFile)
	if !ok {
		return
	}
	f, err := h.records.LinkRegistryAcknowledgement(r.Context(), existing.RecordID, principalID, req)
	if err != nil {
		h.recordErr(w, err, "failed to record the registry acknowledgement")
		return
	}
	event := "corporate_record.filing_accepted"
	if f.Outcome == domain.FilingRejected {
		event = "corporate_record.filing_rejected"
	}
	h.emit(r, event, f.FilingID, existing.LegalEntityID, principalID, f)
	writeJSON(w, http.StatusCreated, f)
}

func (h *CorporateRecordHandler) MakeEffective(w http.ResponseWriter, r *http.Request) {
	var req domain.MakeEffectiveRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionRecordEffect)
	if !ok {
		return
	}
	c, err := h.records.MakeEffective(r.Context(), existing.RecordID, principalID, req.EffectiveFrom)
	if err != nil {
		h.recordErr(w, err, "failed to make the corporate record effective")
		return
	}
	h.emit(r, "corporate_record.effective", c.RecordID, c.LegalEntityID, principalID, c)
	writeJSON(w, http.StatusOK, c)
}

// Supersede puts the successor in force from a date and ends this record the day before.
func (h *CorporateRecordHandler) Supersede(w http.ResponseWriter, r *http.Request) {
	var req domain.SupersedeRecordRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionRecordEffect)
	if !ok {
		return
	}
	c, err := h.records.SupersedeRecord(r.Context(), existing.RecordID, principalID, req)
	if err != nil {
		h.recordErr(w, err, "failed to supersede the corporate record")
		return
	}
	h.emit(r, "corporate_record.superseded", c.RecordID, c.LegalEntityID, principalID, c)
	writeJSON(w, http.StatusOK, c)
}

func (h *CorporateRecordHandler) Withdraw(w http.ResponseWriter, r *http.Request) {
	var req domain.WithdrawRecordRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	existing, principalID, ok := h.load(w, r, actionRecordWithdraw)
	if !ok {
		return
	}
	c, err := h.records.WithdrawRecord(r.Context(), existing.RecordID, principalID, req.Reason)
	if err != nil {
		h.recordErr(w, err, "failed to withdraw the corporate record")
		return
	}
	h.emit(r, "corporate_record.withdrawn", c.RecordID, c.LegalEntityID, principalID, c)
	writeJSON(w, http.StatusOK, c)
}

func (h *CorporateRecordHandler) Archive(w http.ResponseWriter, r *http.Request) {
	existing, principalID, ok := h.load(w, r, actionRecordWithdraw)
	if !ok {
		return
	}
	c, err := h.records.ArchiveRecord(r.Context(), existing.RecordID, principalID)
	if err != nil {
		h.recordErr(w, err, "failed to archive the corporate record")
		return
	}
	h.emit(r, "corporate_record.archived", c.RecordID, c.LegalEntityID, principalID, c)
	writeJSON(w, http.StatusOK, c)
}

func (h *CorporateRecordHandler) Get(w http.ResponseWriter, r *http.Request) {
	c, _, ok := h.load(w, r, actionRecordRead)
	if !ok {
		return
	}
	d, err := h.records.GetRecordDetail(r.Context(), c.RecordID)
	if err != nil {
		h.recordErr(w, err, "failed to get the corporate record")
		return
	}
	writeJSON(w, http.StatusOK, d)
}

func (h *CorporateRecordHandler) FilingHistory(w http.ResponseWriter, r *http.Request) {
	c, _, ok := h.load(w, r, actionRecordRead)
	if !ok {
		return
	}
	list, err := h.records.ListFilingHistory(r.Context(), c.RecordID)
	if err != nil {
		h.recordErr(w, err, "failed to list the filing history")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"record_id": c.RecordID, "filings": list, "count": len(list), "registry_adapter": "NOT_CONNECTED"})
}

// VerifyDigest compares a digest the caller computed with the one stored. It never reads the document: no vault is
// connected, so the document itself is NOT_CHECKED.
func (h *CorporateRecordHandler) VerifyDigest(w http.ResponseWriter, r *http.Request) {
	c, _, ok := h.load(w, r, actionRecordRead)
	if !ok {
		return
	}
	supplied := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("digest")))
	if supplied == "" {
		writeError(w, http.StatusBadRequest, "digest is required")
		return
	}
	res := "MATCH"
	switch {
	case c.DigestSHA256 == "":
		res = "NO_DIGEST_STORED"
	case c.DigestSHA256 != supplied:
		res = "MISMATCH"
	}
	writeJSON(w, http.StatusOK, domain.DigestCheck{RecordID: c.RecordID, Result: res, DocumentCheck: "NOT_CHECKED",
		StoredDigest: c.DigestSHA256, SuppliedDigest: supplied})
}

func (h *CorporateRecordHandler) ListRecordBook(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entityID := q.Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionRecordRead); !ok {
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	list, err := h.records.ListRecordBook(r.Context(), domain.RecordFilter{LegalEntityID: entityID,
		RecordType: q.Get("record_type"), SeriesKey: q.Get("series_key"), Status: q.Get("status")}, limit, offset)
	if err != nil {
		h.recordErr(w, err, "failed to list the record book")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"records": list, "count": len(list)})
}

// GetAsOf reconstructs the book on a date, by legal effective date (default) or by recording date (basis=recorded).
func (h *CorporateRecordHandler) GetAsOf(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	entityID := q.Get("legal_entity_id")
	if entityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	basis := q.Get("basis")
	if basis == "" {
		basis = "effective"
	}
	if basis != "effective" && basis != "recorded" {
		writeError(w, http.StatusBadRequest, "basis must be effective or recorded")
		return
	}
	asOf, ok := asOfParam(w, r)
	if !ok {
		return
	}
	if _, ok := h.authorize(w, r, entityID, actionRecordRead); !ok {
		return
	}
	list, err := h.records.GetAsOfRecord(r.Context(), entityID, q.Get("record_type"), q.Get("series_key"), asOf, basis)
	if err != nil {
		h.recordErr(w, err, "failed to get the record as of the date")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"legal_entity_id": entityID, "as_of": asOf, "basis": basis, "records": list, "count": len(list)})
}
