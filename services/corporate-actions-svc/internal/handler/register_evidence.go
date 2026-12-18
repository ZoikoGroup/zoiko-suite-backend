package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/go-chi/chi/v5"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/middleware"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// Evidence attached to register records (LEG-02 / LEG-03), registry filings linked to share register changes
// (LEG-03), the officer filing list and the share class capital detail.
//
// Attaching evidence and recording a filing never move the record they point at: a late or rejected filing does not
// change when a register change took effect. No registry adapter is connected, so a filing's registry_ref and the
// answer recorded against it are what the caller reported, and every filing read says so.
const (
	actionRegisterEvidenceRecord = "REGISTER_EVIDENCE_RECORD"
	actionShareFilingRecord      = "SHARE_FILING_RECORD"
	actionShareFilingAcknowledge = "SHARE_FILING_ACKNOWLEDGE"

	// registryAdapterNotConnected is stated on every filing read: nothing here has been confirmed by a registry.
	registryAdapterNotConnected = "NOT_CONNECTED"
)

// DocumentChecker checks the document an attachment cites against document-vault-svc (recordchecks.Checker).
type DocumentChecker interface {
	Document(ctx context.Context, caller recordchecks.Caller, documentRef, digest string) recordchecks.Result
}

type RegisterEvidenceHandler struct {
	*ShareRegisterHandler
	reg    store.RegisterEvidenceStore
	checks DocumentChecker
}

// NewRegisterEvidenceHandler starts with no vault connected, so every attachment reads NOT_CHECKED (NOT_CONFIGURED)
// until WithChecks supplies a checker.
func NewRegisterEvidenceHandler(base *ShareRegisterHandler, reg store.RegisterEvidenceStore) *RegisterEvidenceHandler {
	return &RegisterEvidenceHandler{ShareRegisterHandler: base, reg: reg, checks: recordchecks.New(nil, nil)}
}

// WithChecks connects the document check.
func (h *RegisterEvidenceHandler) WithChecks(c DocumentChecker) *RegisterEvidenceHandler {
	h.checks = c
	return h
}

// RegisterRegisterEvidenceRoutes adds the routes to the register routers' paths. Register it after the routers it
// extends: the paths below are more specific than the sub-routers it sits beside.
func RegisterRegisterEvidenceRoutes(r chi.Router, h *RegisterEvidenceHandler) {
	cls, txn, off, bo := domain.EvidenceSubjectShareClass, domain.EvidenceSubjectShareTxn, domain.EvidenceSubjectOfficer, domain.EvidenceSubjectBeneficial

	r.Get("/v1/share-classes/{id}/capital", h.GetShareClassCapital)
	r.Get("/v1/share-classes/{id}/evidence-attachments", h.listEvidence(cls, actionShareRegisterRead))
	r.Post("/v1/share-classes/{id}/evidence-attachments", h.attachEvidence(cls))
	r.Get("/v1/share-classes/{id}/filings", h.listShareFilings(domain.ShareFilingSubjectClass))
	r.Post("/v1/share-classes/{id}/filings", h.submitShareFiling(domain.ShareFilingSubjectClass))
	r.Post("/v1/share-classes/{id}/filings/{filing_id}/acknowledge", h.acknowledgeShareFiling(domain.ShareFilingSubjectClass))

	r.Get("/v1/share-transactions/{id}/evidence-attachments", h.listEvidence(txn, actionShareRegisterRead))
	r.With(expectVersion).Post("/v1/share-transactions/{id}/evidence-attachments", h.attachEvidence(txn))
	r.Get("/v1/share-transactions/{id}/filings", h.listShareFilings(domain.ShareFilingSubjectTxn))
	r.With(expectVersion).Post("/v1/share-transactions/{id}/filings", h.submitShareFiling(domain.ShareFilingSubjectTxn))
	r.With(expectVersion).Post("/v1/share-transactions/{id}/filings/{filing_id}/acknowledge", h.acknowledgeShareFiling(domain.ShareFilingSubjectTxn))

	r.Get("/v1/officers/{id}/evidence-attachments", h.listEvidence(off, actionOfficerRegisterRd))
	r.With(expectVersion).Post("/v1/officers/{id}/evidence-attachments", h.attachEvidence(off))
	r.Get("/v1/officers/{id}/filings", h.ListOfficerFilings)

	r.Get("/v1/beneficial-owners/{id}/evidence-attachments", h.listEvidence(bo, actionBeneficialOwnerRead))
	r.With(expectVersion).Post("/v1/beneficial-owners/{id}/evidence-attachments", h.attachEvidence(bo))
}

func (h *RegisterEvidenceHandler) regErr(w http.ResponseWriter, err error, what string) {
	if writeVersionConflict(w, err) {
		return
	}
	switch {
	case errors.Is(err, domain.ErrOfficerNotFound), errors.Is(err, domain.ErrBeneficialOwnerNotFound),
		errors.Is(err, domain.ErrShareFilingNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrEvidenceDuplicate), errors.Is(err, domain.ErrShareFilingStatus),
		errors.Is(err, domain.ErrShareFilingOpen), errors.Is(err, domain.ErrShareFilingAnswered):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrShareFilingNotASubmit):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	default:
		h.shareErr(w, err, what)
	}
}

// subject resolves the record named in the path and authorises the action against its legal entity.
func (h *RegisterEvidenceHandler) subject(w http.ResponseWriter, r *http.Request, subject domain.EvidenceSubject, action string) (*store.EvidenceSubjectRef, string, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, "", false
	}
	ref, err := h.reg.ResolveSubject(r.Context(), subject, chi.URLParam(r, "id"))
	if err != nil {
		h.regErr(w, err, "failed to read the register record")
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, ref.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return nil, "", false
	}
	return ref, principalID, true
}

func pickRegisterEvidence(e *domain.RegisterEvidence) (string, string, interface{}) {
	return e.EvidenceID, e.LegalEntityID, e
}

func pickShareFiling(f *domain.ShareFiling) (string, string, interface{}) {
	return f.FilingID, f.LegalEntityID, f
}

func (h *RegisterEvidenceHandler) attachEvidence(subject domain.EvidenceSubject) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req domain.AttachEvidenceRequest
		if !decodeBody(w, r, &req) {
			return
		}
		if err := req.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		ref, principalID, ok := h.subject(w, r, subject, actionRegisterEvidenceRecord)
		if !ok {
			return
		}
		if ref.RowVersion > 0 && !checkExpected(w, r, ref.RowVersion) {
			return
		}
		// The vault is asked before the row exists: a digest it contradicts, or a version it does not hold, is
		// refused. A check that could not be made does not stop the attachment; it is stored as NOT_CHECKED with why.
		res := h.checks.Document(r.Context(), recordchecks.Caller{TenantID: middleware.GetTenantID(r.Context()),
			PrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID")}, req.DocumentRef, req.DigestSHA256)
		switch res.Result {
		case domain.CheckMismatch, domain.CheckNotFound:
			writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{"error": domain.ErrEvidenceDocument.Error(),
				"document_check": res.Result, "detail": res.Detail})
			return
		case domain.CheckVerified:
		default:
			res.Result = domain.CheckNotChecked
			if res.Reason == "" {
				res.Reason = domain.ReasonUnavailable
			}
		}
		e := &domain.RegisterEvidence{SubjectType: subject, SubjectID: ref.ID, EvidenceType: req.EvidenceType,
			Description: req.Description, DocumentRef: req.DocumentRef, DigestSHA256: req.DigestSHA256,
			DocumentCheck: res.Result, DocumentCheckReason: res.Reason, RecordedBy: principalID}
		ctx := announce(r.Context(), r, principalID, "register_evidence.attached", pickRegisterEvidence)
		if err := h.reg.AttachEvidence(ctx, e); err != nil {
			h.regErr(w, err, "failed to attach the evidence")
			return
		}
		writeJSON(w, http.StatusCreated, e)
	}
}

func (h *RegisterEvidenceHandler) listEvidence(subject domain.EvidenceSubject, readAction string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ref, _, ok := h.subject(w, r, subject, readAction)
		if !ok {
			return
		}
		list, err := h.reg.ListEvidence(r.Context(), subject, ref.ID)
		if err != nil {
			h.regErr(w, err, "failed to list the evidence")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"subject_type": subject, "subject_id": ref.ID,
			"evidence": list, "count": len(list)})
	}
}

func (h *RegisterEvidenceHandler) submitShareFiling(subject domain.ShareFilingSubject) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req domain.SubmitShareFilingRequest
		if !decodeBody(w, r, &req) {
			return
		}
		if err := req.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		ref, principalID, ok := h.subject(w, r, evidenceSubjectFor(subject), actionShareFilingRecord)
		if !ok {
			return
		}
		if ref.RowVersion > 0 && !checkExpected(w, r, ref.RowVersion) {
			return
		}
		ctx := announce(r.Context(), r, principalID, "share_filing.submitted", pickShareFiling)
		f, err := h.reg.SubmitShareFiling(ctx, subject, ref.ID, principalID, req)
		if err != nil {
			h.regErr(w, err, "failed to record the filing")
			return
		}
		writeJSON(w, http.StatusCreated, newFilingView(f))
	}
}

func (h *RegisterEvidenceHandler) acknowledgeShareFiling(subject domain.ShareFilingSubject) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req domain.AcknowledgeShareFilingRequest
		if !decodeBody(w, r, &req) {
			return
		}
		if err := req.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		ref, principalID, ok := h.subject(w, r, evidenceSubjectFor(subject), actionShareFilingAcknowledge)
		if !ok {
			return
		}
		if ref.RowVersion > 0 && !checkExpected(w, r, ref.RowVersion) {
			return
		}
		// The event is named for the registry's answer, which is known only from what was recorded.
		corr := r.Header.Get("X-Correlation-ID")
		ctx := store.WithEvents(r.Context(), func(f *domain.ShareFiling) []store.EventDraft {
			event := "share_filing.accepted"
			if f.Outcome == domain.FilingRejected {
				event = "share_filing.rejected"
			}
			return []store.EventDraft{{EventType: event, AggregateID: f.FilingID, LegalEntityID: f.LegalEntityID,
				ActorID: principalID, CorrelationID: corr, Payload: f}}
		})
		f, err := h.reg.AcknowledgeShareFiling(ctx, subject, ref.ID, chi.URLParam(r, "filing_id"), principalID, req)
		if err != nil {
			h.regErr(w, err, "failed to record the registry acknowledgement")
			return
		}
		writeJSON(w, http.StatusCreated, newFilingView(f))
	}
}

func evidenceSubjectFor(s domain.ShareFilingSubject) domain.EvidenceSubject {
	if s == domain.ShareFilingSubjectClass {
		return domain.EvidenceSubjectShareClass
	}
	return domain.EvidenceSubjectShareTxn
}

// filingView is one filing as the API returns it: the fact, and what is not known about it.
type filingView struct {
	*domain.ShareFiling
	RegistryAdapter     string `json:"registry_adapter"`
	RegistryRefVerified bool   `json:"registry_ref_verified"`
}

func newFilingView(f *domain.ShareFiling) filingView {
	return filingView{ShareFiling: f, RegistryAdapter: registryAdapterNotConnected}
}

func (h *RegisterEvidenceHandler) listShareFilings(subject domain.ShareFilingSubject) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ref, _, ok := h.subject(w, r, evidenceSubjectFor(subject), actionShareRegisterRead)
		if !ok {
			return
		}
		list, err := h.reg.ListShareFilings(r.Context(), subject, ref.ID)
		if err != nil {
			h.regErr(w, err, "failed to list the filings")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"subject_type": subject, "subject_id": ref.ID, "filings": list,
			"count": len(list), "registry_adapter": registryAdapterNotConnected, "registry_ref_verified": false})
	}
}

// ListOfficerFilings lists the registry receipts recorded against an appointment (recorded with POST /v1/officers/{id}/filings).
func (h *RegisterEvidenceHandler) ListOfficerFilings(w http.ResponseWriter, r *http.Request) {
	ref, _, ok := h.subject(w, r, domain.EvidenceSubjectOfficer, actionOfficerRegisterRd)
	if !ok {
		return
	}
	list, err := h.reg.ListOfficerFilings(r.Context(), ref.ID)
	if err != nil {
		h.regErr(w, err, "failed to list the filings")
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"appointment_id": ref.ID, "filings": list, "count": len(list),
		"registry_adapter": registryAdapterNotConnected, "receipt_ref_verified": false})
}

// GetShareClassCapital reads a share class's definition with what its ledger says at as_of (default today).
func (h *RegisterEvidenceHandler) GetShareClassCapital(w http.ResponseWriter, r *http.Request) {
	ref, _, ok := h.subject(w, r, domain.EvidenceSubjectShareClass, actionShareRegisterRead)
	if !ok {
		return
	}
	asOf, ok := asOfParam(w, r)
	if !ok {
		return
	}
	c, err := h.reg.ShareClassCapital(r.Context(), ref.ID, asOf)
	if err != nil {
		h.regErr(w, err, "failed to read the share class capital")
		return
	}
	writeJSON(w, http.StatusOK, c)
}
