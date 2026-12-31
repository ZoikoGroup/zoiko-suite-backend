package handler

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"zoiko.io/corporate-actions-svc/internal/callbackauth"
	"zoiko.io/corporate-actions-svc/internal/containment"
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
	actionRegisterEvidenceRestrict = "REGISTER_EVIDENCE_RESTRICT"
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
	// callbackAuth verifies signed registry callbacks and callbackNonces makes each nonce single-use. Either one missing
	// or unconfigured means callbacks are not configured and the endpoint refuses everything (503): it fails closed.
	callbackAuth   *callbackauth.Verifier
	callbackNonces CallbackNonceStore
	// callbackWorkloads is the allow-list of workload ids that may make a callback. Empty means none is authorised
	// and the callback endpoint refuses everything (503), even with a secret configured.
	callbackWorkloads map[string]bool
	// splitActions is LEGAL_SPLIT_ACTIONS_ENFORCED (split_actions.go). False: legacy actions, as before.
	splitActions bool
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

// CallbackNonceStore records a callback nonce as used. fresh is false when (tenant, key id, nonce) was already
// consumed and has not expired. store.PgStore implements it.
type CallbackNonceStore interface {
	ConsumeCallbackNonce(ctx context.Context, keyID, nonce string, now, expiresAt time.Time) (fresh bool, err error)
}

// WithCallbackAuth configures how registry callbacks are authenticated: the keyring/audience/window policy and the
// store that remembers nonces. A nil verifier, an unconfigured one or a nil store leaves callbacks refused (503).
func (h *RegisterEvidenceHandler) WithCallbackAuth(v *callbackauth.Verifier, nonces CallbackNonceStore) *RegisterEvidenceHandler {
	h.callbackAuth, h.callbackNonces = v, nonces
	return h
}

// WithCallbackWorkloads configures the allow-list of workload ids permitted to make registry callbacks.
func (h *RegisterEvidenceHandler) WithCallbackWorkloads(ids []string) *RegisterEvidenceHandler {
	h.callbackWorkloads = map[string]bool{}
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" {
			h.callbackWorkloads[id] = true
		}
	}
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

	// Correction proposals against the evidence of a record, so the approver can find the proposal id.
	r.Get("/v1/share-classes/{id}/evidence-supersessions", h.listSupersessions(cls, actionShareRegisterRead))
	r.Get("/v1/share-transactions/{id}/evidence-supersessions", h.listSupersessions(txn, actionShareRegisterRead))
	r.Get("/v1/officers/{id}/evidence-supersessions", h.listSupersessions(off, actionOfficerRegisterRd))
	r.Get("/v1/beneficial-owners/{id}/evidence-supersessions", h.listSupersessions(bo, actionBeneficialOwnerRead))

	r.Get("/v1/beneficial-owners/{id}/evidence-attachments", h.listEvidence(bo, actionBeneficialOwnerRead))
	r.With(expectVersion).Post("/v1/beneficial-owners/{id}/evidence-attachments", h.attachEvidence(bo))

	// Q5: second-person review, resolution of an unknown outcome, and registry callbacks (transport evidence only).
	r.Post("/v1/share-classes/{id}/filings/{filing_id}/acknowledgement-reviews", h.reviewShareFiling(domain.ShareFilingSubjectClass))
	r.Post("/v1/share-classes/{id}/filings/{filing_id}/resolve", h.resolveShareFiling(domain.ShareFilingSubjectClass))
	r.With(expectVersion).Post("/v1/share-transactions/{id}/filings/{filing_id}/acknowledgement-reviews", h.reviewShareFiling(domain.ShareFilingSubjectTxn))
	r.With(expectVersion).Post("/v1/share-transactions/{id}/filings/{filing_id}/resolve", h.resolveShareFiling(domain.ShareFilingSubjectTxn))
	// Reads of the reviews, so an acknowledgement can cite one by id. The per-submission path mirrors the POST.
	r.Get("/v1/share-classes/{id}/acknowledgement-reviews", h.listShareFilingReviews(domain.ShareFilingSubjectClass))
	r.Get("/v1/share-classes/{id}/filings/{filing_id}/acknowledgement-reviews", h.listShareFilingReviews(domain.ShareFilingSubjectClass))
	r.Get("/v1/share-transactions/{id}/acknowledgement-reviews", h.listShareFilingReviews(domain.ShareFilingSubjectTxn))
	r.Get("/v1/share-transactions/{id}/filings/{filing_id}/acknowledgement-reviews", h.listShareFilingReviews(domain.ShareFilingSubjectTxn))
	r.Post("/v1/registry-callbacks/share-filings", h.RegistryCallback)

	// Q6: supersede or restrict an evidence link. The version here is the link's link_version.
	r.With(expectVersion).Post("/v1/evidence-links/{id}/supersessions", h.proposeSupersession)
	r.With(expectVersion).Post("/v1/evidence-links/{id}/supersessions/{supersession_id}/approve", h.approveSupersession)
	r.With(expectVersion).Post("/v1/evidence-links/{id}/restrict", h.restrictEvidenceLink)
}

func (h *RegisterEvidenceHandler) regErr(w http.ResponseWriter, err error, what string) {
	if writeVersionConflict(w, err) {
		return
	}
	switch {
	case errors.Is(err, domain.ErrOfficerNotFound), errors.Is(err, domain.ErrBeneficialOwnerNotFound),
		errors.Is(err, domain.ErrShareFilingNotFound), errors.Is(err, domain.ErrEvidenceLinkNotFound), errors.Is(err, domain.ErrSupersessionNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrEvidenceDuplicate), errors.Is(err, domain.ErrShareFilingStatus),
		errors.Is(err, domain.ErrShareFilingOpen), errors.Is(err, domain.ErrShareFilingAnswered), errors.Is(err, domain.ErrShareFilingNotPending),
		errors.Is(err, domain.ErrFilingCorrelation), errors.Is(err, domain.ErrCallbackCorrelation), errors.Is(err, domain.ErrEvidenceLinkNotActive),
		errors.Is(err, domain.ErrSupersessionDecided), errors.Is(err, domain.ErrSupersessionMismatch):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, domain.ErrAttestationNotIndependent), errors.Is(err, domain.ErrAttestationNotHuman):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, domain.ErrShareFilingNotASubmit), errors.Is(err, domain.ErrAckReviewRequired), errors.Is(err, domain.ErrAckReviewMismatch),
		errors.Is(err, domain.ErrFilingSourceUnverified):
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
		list = visibleEvidence(list)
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
		req.ActingFor = actingFor(r)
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

// actingForHeader is the subject a caller says they are acting for (a delegation). The service has no delegation
// model of its own, so this is a caller assertion: it can only widen who is excluded from attesting, never narrow it.
const actingForHeader = "X-Acting-For-Subject-Id"

func actingFor(r *http.Request) string { return strings.TrimSpace(r.Header.Get(actingForHeader)) }

// humanAttestor is subject() for a command that attests to something: it also refuses a workload identity, so a
// registry callback identity (or any workload) cannot be used to attest in place of an independent human.
func (h *RegisterEvidenceHandler) humanAttestor(w http.ResponseWriter, r *http.Request, subject domain.ShareFilingSubject, action string) (*store.EvidenceSubjectRef, string, bool) {
	if strings.TrimSpace(r.Header.Get("X-Workload-Id")) != "" {
		h.regErr(w, domain.ErrAttestationNotHuman, "")
		return nil, "", false
	}
	return h.subject(w, r, evidenceSubjectFor(subject), action)
}

// requireIndependent refuses an attestor who is the submitter, a preparer, a registry callback identity, or acted for
// any of them. The store repeats it under the lock and the database guards it as well.
func (h *RegisterEvidenceHandler) requireIndependent(w http.ResponseWriter, r *http.Request, subject domain.ShareFilingSubject, id, filingID, principalID, acting string) bool {
	fc, err := h.reg.FilingAttestationContext(r.Context(), subject, id, filingID)
	if err != nil {
		h.regErr(w, err, "failed to read the filing")
		return false
	}
	if err := domain.CheckIndependentAttestation(domain.Identity{Subject: principalID, ActingFor: acting}, fc.Involved()); err != nil {
		h.regErr(w, err, "")
		return false
	}
	return true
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
		ref, principalID, ok := h.humanAttestor(w, r, subject, actionShareFilingAcknowledge)
		if !ok {
			return
		}
		if h.contained(w, r, ref.LegalEntityID, containment.ClassShareFilingCertification) {
			return
		}
		req.ActingFor = actingFor(r)
		filingID := chi.URLParam(r, "filing_id")
		if req.SubmissionID != filingID {
			h.regErr(w, domain.ErrFilingCorrelation, "")
			return
		}
		if ref.RowVersion > 0 && !checkExpected(w, r, ref.RowVersion) {
			return
		}
		if !h.requireIndependent(w, r, subject, ref.ID, filingID, principalID, req.ActingFor) {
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
		f, err := h.reg.AcknowledgeShareFiling(ctx, subject, ref.ID, filingID, principalID, req)
		if err != nil {
			h.regErr(w, err, "failed to record the registry acknowledgement")
			return
		}
		writeJSON(w, http.StatusCreated, newFilingView(f))
	}
}

func pickShareFilingReview(v *domain.ShareFilingReview) (string, string, interface{}) {
	return v.ReviewID, v.LegalEntityID, v
}

// reviewShareFiling records the second person's review of the source artifact. The vault has to confirm the artifact
// and its hash: a review that could not be verified is refused, because the acknowledgement rests on it.
func (h *RegisterEvidenceHandler) reviewShareFiling(subject domain.ShareFilingSubject) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req domain.ReviewShareFilingRequest
		if !decodeBody(w, r, &req) {
			return
		}
		if err := req.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		ref, principalID, ok := h.humanAttestor(w, r, subject, h.splitAction(routeShareFilingReview))
		if !ok {
			return
		}
		if h.contained(w, r, ref.LegalEntityID, containment.ClassShareFilingCertification) {
			return
		}
		req.ActingFor = actingFor(r)
		filingID := chi.URLParam(r, "filing_id")
		if req.SubmissionID != filingID {
			h.regErr(w, domain.ErrFilingCorrelation, "")
			return
		}
		if ref.RowVersion > 0 && !checkExpected(w, r, ref.RowVersion) {
			return
		}
		if !h.requireIndependent(w, r, subject, ref.ID, filingID, principalID, req.ActingFor) {
			return
		}
		res := h.checks.Document(r.Context(), recordchecks.Caller{TenantID: middleware.GetTenantID(r.Context()),
			PrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID")}, req.SourceArtifactRef, req.DocumentHash)
		if res.Result != domain.CheckVerified {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]interface{}{"error": domain.ErrFilingSourceUnverified.Error(),
				"document_check": res.Result, "detail": res.Detail})
			return
		}
		ctx := announce(r.Context(), r, principalID, "share_filing.reviewed", pickShareFilingReview)
		rv, err := h.reg.ReviewShareFiling(ctx, subject, ref.ID, filingID, principalID, req)
		if err != nil {
			h.regErr(w, err, "failed to record the review")
			return
		}
		writeJSON(w, http.StatusCreated, rv)
	}
}

// resolveShareFiling closes a submission whose outcome is unknown as never received, which is what allows the change
// to be filed again. The person who recorded the timeout cannot be the one who declares it resolved.
func (h *RegisterEvidenceHandler) resolveShareFiling(subject domain.ShareFilingSubject) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req domain.ResolveShareFilingRequest
		if !decodeBody(w, r, &req) {
			return
		}
		if err := req.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		ref, principalID, ok := h.humanAttestor(w, r, subject, h.splitAction(routeShareFilingResolve))
		if !ok {
			return
		}
		if h.contained(w, r, ref.LegalEntityID, containment.ClassShareFilingCertification) {
			return
		}
		req.ActingFor = actingFor(r)
		filingID := chi.URLParam(r, "filing_id")
		if ref.RowVersion > 0 && !checkExpected(w, r, ref.RowVersion) {
			return
		}
		if !h.requireIndependent(w, r, subject, ref.ID, filingID, principalID, req.ActingFor) {
			return
		}
		ctx := announce(r.Context(), r, principalID, "share_filing.resolved", pickShareFiling)
		f, err := h.reg.ResolveShareFiling(ctx, subject, ref.ID, filingID, principalID, req)
		if err != nil {
			h.regErr(w, err, "failed to resolve the filing")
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
	one := []domain.ShareFiling{*f}
	domain.DescribeFilings(one)
	return filingView{ShareFiling: &one[0], RegistryAdapter: registryAdapterNotConnected}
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
		transport, err := h.reg.ListFilingTransportEvents(r.Context(), subject, ref.ID)
		if err != nil {
			h.regErr(w, err, "failed to list the filings")
			return
		}
		domain.DescribeFilings(list)
		// The filing's stages are separate from the register change's: acceptance of a filing says nothing about when
		// the change became legally effective, which stays UNVERIFIED here and is read from the change itself.
		writeJSON(w, http.StatusOK, map[string]interface{}{"subject_type": subject, "subject_id": ref.ID, "filings": list,
			"count": len(list), "transport_events": transport, "register_change_status": ref.Status,
			"legal_effectiveness": "UNVERIFIED", "registry_adapter": registryAdapterNotConnected, "registry_ref_verified": false})
	}
}

// listShareFilingReviews lists the second-person reviews of a register change's filing submissions, optionally for one
// submission (the {filing_id} path form). It is a read of recorded facts: a review is not an acknowledgement, and the
// legal effectiveness of the change is not inferred from it.
func (h *RegisterEvidenceHandler) listShareFilingReviews(subject domain.ShareFilingSubject) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ref, _, ok := h.subject(w, r, evidenceSubjectFor(subject), actionShareRegisterRead)
		if !ok {
			return
		}
		filingID := chi.URLParam(r, "filing_id")
		list, err := h.reg.ListShareFilingReviews(r.Context(), subject, ref.ID, filingID)
		if err != nil {
			h.regErr(w, err, "failed to list the reviews")
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"subject_type": subject, "subject_id": ref.ID, "reviews": list, "count": len(list)})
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
