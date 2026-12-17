package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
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
	checks  RecordChecker
}

// RecordChecker runs the checks the services that own the answer can make (recordchecks.Checker).
type RecordChecker interface {
	Document(ctx context.Context, caller recordchecks.Caller, documentRef, digest string) recordchecks.Result
	LegalHold(ctx context.Context, caller recordchecks.Caller, legalEntityID string) recordchecks.Result
}

// NewCorporateRecordHandler starts with no vault and no retention registry connected, so every check reads
// NOT_CHECKED (NOT_CONFIGURED) until WithChecks supplies a checker.
func NewCorporateRecordHandler(base *Handler, records store.CorporateRecordStore) *CorporateRecordHandler {
	return &CorporateRecordHandler{Handler: base, records: records, checks: recordchecks.New(nil, nil)}
}

// WithChecks connects the document and legal-hold checks.
func (h *CorporateRecordHandler) WithChecks(c RecordChecker) *CorporateRecordHandler {
	h.checks = c
	return h
}

func RegisterCorporateRecordRoutes(r chi.Router, h *CorporateRecordHandler) {
	r.Route("/v1/corporate-records", func(r chi.Router) {
		r.Post("/", h.Create)
		r.Get("/", h.ListRecordBook)
		r.Get("/as-of", h.GetAsOf)
		r.Get("/{id}", h.Get)
		r.Get("/{id}/filings", h.FilingHistory)
		r.Get("/{id}/verify-digest", h.VerifyDigest)
		r.With(expectVersion).Post("/{id}/approve", h.Approve)
		r.With(expectVersion).Post("/{id}/file", h.RecordFiling)
		r.With(expectVersion).Post("/{id}/acknowledge", h.LinkAcknowledgement)
		r.With(expectVersion).Post("/{id}/effective", h.MakeEffective)
		r.With(expectVersion).Post("/{id}/supersede", h.Supersede)
		r.With(expectVersion).Post("/{id}/withdraw", h.Withdraw)
		r.With(expectVersion).Post("/{id}/archive", h.Archive)
	})
}

func (h *CorporateRecordHandler) recordErr(w http.ResponseWriter, err error, what string) {
	if writeVersionConflict(w, err) {
		return
	}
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
	if !checkExpected(w, r, c.RowVersion) {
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
	// The document the record cites is checked against the vault before the record exists: a digest the vault contradicts,
	// or a vault version that does not exist, is refused. A check that could not be made does not stop the record; it is
	// recorded as NOT_CHECKED with its reason.
	docRes := h.checks.Document(r.Context(), h.checkCaller(r, principalID), req.DocumentRef, req.DigestSHA256)
	if docRes.Result == domain.CheckMismatch || docRes.Result == domain.CheckNotFound {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{"error": domain.ErrDocumentContradicted.Error(),
			"document_check": docRes.Result, "detail": docRes.Detail})
		return
	}
	ctx := announce(r.Context(), r, principalID, "corporate_record.created", pickRecord)
	if err := h.records.CreateRecord(ctx, c); err != nil {
		h.recordErr(w, err, "failed to create the corporate record")
		return
	}
	if rec, err := h.recordCheck(r, c.RecordID, principalID, domain.TriggerCreate, docRes); err != nil {
		// The record stands; its document check reads NOT_CHECKED because nothing was recorded.
		h.logger.Error("record document check", zap.String("record_id", c.RecordID), zap.Error(err))
	} else {
		c.ApplyChecks(&domain.CheckSummary{Result: rec.Result, Reason: rec.Reason, CheckedAt: rec.CheckedAt}, nil)
	}
	writeJSON(w, http.StatusCreated, c)
}

func (h *CorporateRecordHandler) Approve(w http.ResponseWriter, r *http.Request) {
	existing, principalID, ok := h.load(w, r, actionRecordApprove)
	if !ok {
		return
	}
	ctx := announce(r.Context(), r, principalID, "corporate_record.approved", pickRecord)
	c, err := h.records.ApproveRecord(ctx, existing.RecordID, principalID)
	if err != nil {
		h.recordErr(w, err, "failed to approve the corporate record")
		return
	}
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
	ctx := announce(r.Context(), r, principalID, "corporate_record.filing_submitted", pickRecordFiling(existing.LegalEntityID))
	f, err := h.records.RecordFilingSubmission(ctx, existing.RecordID, principalID, req)
	if err != nil {
		h.recordErr(w, err, "failed to record the filing")
		return
	}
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
	// The event is named for the registry's answer, which is known only from what was recorded.
	corr := r.Header.Get("X-Correlation-ID")
	ctx := store.WithEvents(r.Context(), func(f *domain.RecordFiling) []store.EventDraft {
		event := "corporate_record.filing_accepted"
		if f.Outcome == domain.FilingRejected {
			event = "corporate_record.filing_rejected"
		}
		return []store.EventDraft{{EventType: event, AggregateID: f.FilingID, LegalEntityID: existing.LegalEntityID,
			ActorID: principalID, CorrelationID: corr, Payload: f}}
	})
	f, err := h.records.LinkRegistryAcknowledgement(ctx, existing.RecordID, principalID, req)
	if err != nil {
		h.recordErr(w, err, "failed to record the registry acknowledgement")
		return
	}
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
	ctx := announce(r.Context(), r, principalID, "corporate_record.effective", pickRecord)
	c, err := h.records.MakeEffective(ctx, existing.RecordID, principalID, req.EffectiveFrom)
	if err != nil {
		h.recordErr(w, err, "failed to make the corporate record effective")
		return
	}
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
	if !h.legalHoldGate(w, r, existing, principalID, domain.TriggerSupersede) {
		return
	}
	ctx := announce(r.Context(), r, principalID, "corporate_record.superseded", pickRecord)
	c, err := h.records.SupersedeRecord(ctx, existing.RecordID, principalID, req)
	if err != nil {
		h.recordErr(w, err, "failed to supersede the corporate record")
		return
	}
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
	if !h.legalHoldGate(w, r, existing, principalID, domain.TriggerWithdraw) {
		return
	}
	ctx := announce(r.Context(), r, principalID, "corporate_record.withdrawn", pickRecord)
	c, err := h.records.WithdrawRecord(ctx, existing.RecordID, principalID, req.Reason)
	if err != nil {
		h.recordErr(w, err, "failed to withdraw the corporate record")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (h *CorporateRecordHandler) Archive(w http.ResponseWriter, r *http.Request) {
	existing, principalID, ok := h.load(w, r, actionRecordWithdraw)
	if !ok {
		return
	}
	if !h.legalHoldGate(w, r, existing, principalID, domain.TriggerArchive) {
		return
	}
	ctx := announce(r.Context(), r, principalID, "corporate_record.archived", pickRecord)
	c, err := h.records.ArchiveRecord(ctx, existing.RecordID, principalID)
	if err != nil {
		h.recordErr(w, err, "failed to archive the corporate record")
		return
	}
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

// VerifyDigest compares a digest the caller computed with the one stored and, when the record cites a vault document
// version, with the content hash the vault stored at ingest. It never reads the document. The vault comparison is live
// and is not recorded: only the checks made when a record is created are part of its history.
func (h *CorporateRecordHandler) VerifyDigest(w http.ResponseWriter, r *http.Request) {
	c, principalID, ok := h.load(w, r, actionRecordRead)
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
	doc := h.checks.Document(r.Context(), h.checkCaller(r, principalID), c.DocumentRef, supplied)
	vaultHash, _ := doc.Detail["vault_content_hash"].(string)
	writeJSON(w, http.StatusOK, domain.DigestCheck{RecordID: c.RecordID, Result: res, DocumentCheck: doc.Result, DocumentCheckReason: doc.Reason,
		VaultContentHash: vaultHash, StoredDigest: c.DigestSHA256, SuppliedDigest: supplied})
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

func (h *CorporateRecordHandler) checkCaller(r *http.Request, principalID string) recordchecks.Caller {
	return recordchecks.Caller{TenantID: middleware.GetTenantID(r.Context()), PrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID")}
}

// recordCheck appends a check result to the record's history and returns it as recorded.
func (h *CorporateRecordHandler) recordCheck(r *http.Request, recordID, principalID, trigger string, res recordchecks.Result) (*domain.RecordCheck, error) {
	c := &domain.RecordCheck{RecordID: recordID, Kind: res.Kind, Result: res.Result, Reason: res.Reason, Detail: res.Detail,
		Trigger: trigger, CheckedBy: principalID}
	if err := h.records.RecordCheck(r.Context(), c); err != nil {
		return nil, err
	}
	return c, nil
}

// legalHoldGate asks retention-registry-svc whether an active hold covers corporate records of the record's legal
// entity, records the answer on the record, and refuses the step (409) when one does. When the registry cannot be
// asked the step goes ahead and the record shows the legal-hold check as NOT_CHECKED with the reason: the service is
// not the owner of holds, and an unanswered question is shown as unanswered, not as "no hold".
func (h *CorporateRecordHandler) legalHoldGate(w http.ResponseWriter, r *http.Request, c *domain.CorporateRecord, principalID, trigger string) bool {
	res := h.checks.LegalHold(r.Context(), h.checkCaller(r, principalID), c.LegalEntityID)
	_, err := h.recordCheck(r, c.RecordID, principalID, trigger, res)
	if err != nil && res.Result != domain.CheckBlocked {
		h.logger.Error("record legal hold check", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to record the legal hold check")
		return false
	}
	if res.Result == domain.CheckBlocked {
		writeJSON(w, http.StatusConflict, map[string]interface{}{"error": domain.ErrRecordUnderLegalHold.Error(),
			"legal_hold": res.Result, "legal_hold_id": res.Detail["legal_hold_id"], "authority": res.Detail["authority"]})
		return false
	}
	return true
}
