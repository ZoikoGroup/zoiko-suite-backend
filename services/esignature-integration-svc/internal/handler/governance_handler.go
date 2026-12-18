package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/esignature-integration-svc/internal/approval"
	"zoiko.io/esignature-integration-svc/internal/authz"
	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/events"
	"zoiko.io/esignature-integration-svc/internal/middleware"
	"zoiko.io/esignature-integration-svc/internal/provider"
	"zoiko.io/esignature-integration-svc/internal/store"
)

// LEG-08 spec closure. The named commands SendEnvelope, VoidEnvelope, RefreshStatus,
// ResolveUnknownOutcome, VerifySignedArtifact and the queries GetSignerStatus,
// GetAuditTrail, GetCertificateValidation, GetSignedArtifact.
const (
	ENVELOPE_SEND                 = "ENVELOPE_SEND"
	ENVELOPE_VOID                 = "ENVELOPE_VOID"
	SIGNED_ARTIFACT_VERIFY        = "SIGNED_ARTIFACT_VERIFY"
	ENVELOPE_AUDIT_READ           = "ENVELOPE_AUDIT_READ"
	CERTIFICATE_VALIDATION_RECORD = "CERTIFICATE_VALIDATION_RECORD"
	CERTIFICATE_VALIDATION_READ   = "CERTIFICATE_VALIDATION_READ"
	SIGNER_AUTHORITY_VALIDATE     = "SIGNER_AUTHORITY_VALIDATE"
)

// Canonical events (spec names in comments).
const (
	eventEnvelopeCreated   = "esignature.envelope.created"          // SignatureEnvelopeCreated
	eventSignatureDone     = "esignature.signature.completed"       // SignatureCompleted
	eventSignatureDeclined = "esignature.signature.declined"        // SignatureDeclined
	eventOutcomeUnknown    = "esignature.signature.outcome_unknown" // SignatureOutcomeUnknown
	eventArtifactVerified  = "esignature.artifact.verified"         // SignedArtifactVerified
	eventArtifactRejected  = "esignature.artifact.verification_failed"
	eventEnvelopeInvalid   = "esignature.envelope.invalidated"
	eventUnknownResolved   = "esignature.envelope.unknown_resolved"
)

type GovernanceHandler struct {
	gov       store.GovernanceStore
	envelopes store.Store
	publisher events.Publisher
	authz     *authz.Client
	logger    *zap.Logger
	providers *provider.Registry
	approval  *approval.Client
}

func NewGovernanceHandler(gov store.GovernanceStore, envelopes store.Store, pub events.Publisher, az *authz.Client, logger *zap.Logger) *GovernanceHandler {
	return &GovernanceHandler{gov: gov, envelopes: envelopes, publisher: pub, authz: az, logger: logger}
}

func (h *GovernanceHandler) WithProviders(reg *provider.Registry) *GovernanceHandler {
	h.providers = reg
	return h
}

// WithApproval sets the contract approval client; nil leaves approval NOT_CONFIGURED.
func (h *GovernanceHandler) WithApproval(c *approval.Client) *GovernanceHandler {
	h.approval = c
	return h
}

func RegisterGovernanceRoutes(r chi.Router, h *GovernanceHandler) {
	r.With(ExpectedVersion).Post("/v1/esignature/envelopes/{id}/send", h.Send)
	r.With(ExpectedVersion).Post("/v1/esignature/envelopes/{id}/void", h.Void)
	r.With(ExpectedVersion).Post("/v1/esignature/envelopes/{id}/refresh-status", h.RefreshStatus)
	r.With(ExpectedVersion).Post("/v1/esignature/envelopes/{id}/resolve-unknown", h.ResolveUnknown)
	r.Post("/v1/esignature/envelopes/{id}/verify-artifact", h.VerifyArtifact)
	r.With(ExpectedVersion).Post("/v1/esignature/envelopes/{id}/integrity-check", h.IntegrityCheck)
	r.Get("/v1/esignature/envelopes/{id}/signers", h.GetSignerStatus)
	r.Get("/v1/esignature/envelopes/{id}/audit-trail", h.GetAuditTrail)
	r.Get("/v1/esignature/envelopes/{id}/governance", h.GetGovernance)
	r.Get("/v1/esignature/envelopes/{id}/certificate-validation", h.GetCertificateValidation)
	r.Post("/v1/esignature/envelopes/{id}/certificate-validation", h.RecordCertificateValidation)
	r.Get("/v1/esignature/envelopes/{id}/signed-artifact", h.GetSignedArtifact)
	r.With(ExpectedVersion).Post("/v1/esignature/participants/{participant_id}/validate-authority", h.ValidateAuthority)
}

// ── shared plumbing ──────────────────────────────────────────────────────────

func (h *GovernanceHandler) authorize(w http.ResponseWriter, r *http.Request, action string) (*domain.SignatureEnvelope, string, bool) {
	env, err := h.envelopes.GetEnvelopeByID(r.Context(), chi.URLParam(r, "id"))
	if err != nil {
		if errors.Is(err, domain.ErrEnvelopeNotFound) {
			writeError(w, http.StatusNotFound, "envelope not found")
		} else {
			writeError(w, http.StatusInternalServerError, "failed to get envelope")
		}
		return nil, "", false
	}
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return nil, "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, env.LegalEntityID, action); err != nil {
		if errors.Is(err, authz.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "authorization denied")
		} else {
			h.logger.Error("authorization check failed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
		}
		return nil, "", false
	}
	return env, principalID, true
}

func (h *GovernanceHandler) publish(r *http.Request, eventType string, env *domain.SignatureEnvelope, actor string, payload interface{}) {
	_ = h.publisher.Publish(r.Context(), events.PublishParams{
		EventType: eventType, AggregateID: env.EnvelopeID, TenantID: middleware.GetTenantID(r.Context()),
		LegalEntityID: env.LegalEntityID, ActorID: actor,
		CorrelationID: r.Header.Get("X-Correlation-ID"), Payload: payload,
	})
}

func (h *GovernanceHandler) writeErr(w http.ResponseWriter, err error) {
	if writeVersionConflict(w, err) {
		return
	}
	switch {
	case errors.Is(err, domain.ErrEnvelopeNotFound), errors.Is(err, domain.ErrParticipantNotFound),
		errors.Is(err, domain.ErrProviderAttemptNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, domain.ErrInvalidAttemptAction), errors.Is(err, domain.ErrReconcileOutcomeMustBeFinal),
		errors.Is(err, domain.ErrEvidenceRefRequired), errors.Is(err, domain.ErrExternalRefRequired),
		errors.Is(err, domain.ErrInvalidAuthorityOutcome), errors.Is(err, domain.ErrInvalidCertificateStatus),
		errors.Is(err, domain.ErrInvalidDocumentHash):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, domain.ErrEnvelopeNotSendable), errors.Is(err, domain.ErrEnvelopeNotVoidable),
		errors.Is(err, domain.ErrEnvelopeNotRefreshable), errors.Is(err, domain.ErrUnresolvedUnknownOutcome),
		errors.Is(err, domain.ErrNoUnknownOutcome), errors.Is(err, domain.ErrAttemptNotUnknown),
		errors.Is(err, domain.ErrSignerSetLocked), errors.Is(err, domain.ErrSignerAuthorityRejected), errors.Is(err, domain.ErrSignerAuthorityNotValidated),
		errors.Is(err, domain.ErrWitnessRequired), errors.Is(err, domain.ErrAuthorityValidatorSameAs),
		errors.Is(err, domain.ErrAuthorityAlreadyDecided), errors.Is(err, domain.ErrNoCompletionEvidence),
		errors.Is(err, domain.ErrEnvelopeNotAmendable), errors.Is(err, domain.ErrDocumentDigestRequired),
		errors.Is(err, domain.ErrCertificateBlocksEvidence):
		writeError(w, http.StatusConflict, err.Error())
	default:
		h.logger.Error("governance store error", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

// ── provider-bracketed dispatch ──────────────────────────────────────────────

// sendOutcome is what runSend reports to its caller.
type sendOutcome struct {
	Envelope *domain.SignatureEnvelope
	Plan     *domain.SendPlan
	Result   domain.ProviderAttemptOutcome // SUCCEEDED | FAILED | UNKNOWN
	Detail   string
}

// runSend binds the signer set and records the attempt, calls the provider, then
// records exactly what came back. A timeout or unknown-outcome error leaves the
// envelope PENDING_UNKNOWN on the original; nothing is retried or replaced.
func runSend(ctx context.Context, gov store.GovernanceStore, adapter provider.Adapter, envelopeID, principalID, tenantID string, ap *domain.ApprovalCheck) (*sendOutcome, error) {
	plan, err := gov.BeginAttempt(ctx, envelopeID, domain.AttemptActionSend, principalID, ap)
	if err != nil {
		return nil, err
	}
	env := plan.Envelope
	res, sendErr := adapter.Send(ctx, provider.SendRequest{
		TenantID: tenantID, EnvelopeID: env.EnvelopeID, DocumentTitle: env.DocumentTitle,
		SignerEmail: env.SignerEmail, SignerName: env.SignerName,
	})
	ar := domain.AttemptResult{Outcome: domain.AttemptSucceeded, ExternalRef: res.ExternalRef}
	switch {
	case sendErr != nil && provider.IsUnknownOutcome(sendErr):
		ar = domain.AttemptResult{Outcome: domain.AttemptUnknown, ErrorDetail: sendErr.Error()}
	case sendErr != nil:
		ar = domain.AttemptResult{Outcome: domain.AttemptFailed, ErrorDetail: sendErr.Error()}
	case res.ExternalRef == "":
		ar = domain.AttemptResult{Outcome: domain.AttemptFailed, ErrorDetail: "provider returned no reference"}
	}
	// The provider call may have outlived the request context.
	out, err := gov.FinishAttempt(context.WithoutCancel(ctx), plan, ar, principalID)
	if err != nil {
		return nil, err
	}
	return &sendOutcome{Envelope: out, Plan: plan, Result: ar.Outcome, Detail: ar.ErrorDetail}, nil
}

func (h *GovernanceHandler) approvalFor(r *http.Request, env *domain.SignatureEnvelope, principalID string) domain.ApprovalCheck {
	if env.ContractID == "" {
		return domain.ApprovalCheck{Status: domain.ApprovalNotChecked,
			Detail: "the envelope names no contract_id, so approval of the document version could not be checked"}
	}
	return h.approval.CheckContract(r.Context(), middleware.GetTenantID(r.Context()), principalID, env.LegalEntityID, env.ContractID)
}

// Send is SendEnvelope: validates, binds the signer set, calls the provider.
func (h *GovernanceHandler) Send(w http.ResponseWriter, r *http.Request) {
	env, principalID, ok := h.authorize(w, r, ENVELOPE_SEND)
	if !ok {
		return
	}
	if env.DocumentHash == "" {
		h.writeErr(w, domain.ErrDocumentDigestRequired)
		return
	}
	adapter, err := h.providers.Resolve(env.Provider)
	if err != nil {
		writeProviderNotConfigured(w)
		return
	}
	ap := h.approvalFor(r, env, principalID)
	if ap.Status == domain.ApprovalRejected {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "contract_not_approved", "message": ap.Detail})
		return
	}
	out, err := runSend(r.Context(), h.gov, adapter, env.EnvelopeID, principalID, middleware.GetTenantID(r.Context()), &ap)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.respondSend(w, r, out, principalID, ap)
}

func (h *GovernanceHandler) respondSend(w http.ResponseWriter, r *http.Request, out *sendOutcome, principalID string, ap domain.ApprovalCheck) {
	switch out.Result {
	case domain.AttemptSucceeded:
		h.publish(r, "esignature.envelope.sent", out.Envelope, principalID, out.Envelope)
		writeJSON(w, http.StatusOK, map[string]interface{}{
			"envelope": out.Envelope, "signer_set_digest": out.Plan.SignerSetDigest,
			"approval_check": ap.Status, "approval_detail": ap.Detail,
			"signer_authority_unchecked": out.Plan.AuthorityUnchecked,
		})
	case domain.AttemptUnknown:
		h.publish(r, eventOutcomeUnknown, out.Envelope, principalID,
			map[string]interface{}{"envelope_id": out.Envelope.EnvelopeID, "attempt_id": out.Plan.AttemptID, "action": "SEND"})
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{
			"error": "provider_outcome_unknown", "envelope_id": out.Envelope.EnvelopeID, "status": out.Envelope.Status,
			"message": "the provider did not answer in time; the envelope is PENDING_UNKNOWN and must be resolved before anything is re-sent or replaced",
		})
	default:
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{
			"error": "provider_send_failed", "envelope_id": out.Envelope.EnvelopeID, "status": out.Envelope.Status,
		})
	}
}

// Void is VoidEnvelope. An envelope the provider never received is voided locally;
// otherwise the provider is asked and the result recorded.
func (h *GovernanceHandler) Void(w http.ResponseWriter, r *http.Request) {
	env, principalID, ok := h.authorize(w, r, ENVELOPE_VOID)
	if !ok {
		return
	}
	var req domain.VoidEnvelopeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Reason) == "" {
		writeError(w, http.StatusBadRequest, "reason is required")
		return
	}
	var voider provider.Voider
	if env.Status != domain.EnvelopePending {
		adapter, err := h.providers.Resolve(env.Provider)
		if err != nil {
			writeProviderNotConfigured(w)
			return
		}
		v, can := adapter.(provider.Voider)
		if !can {
			writeError(w, http.StatusNotImplemented, "the configured provider adapter cannot void envelopes")
			return
		}
		voider = v
	}
	plan, err := h.gov.BeginAttempt(r.Context(), env.EnvelopeID, domain.AttemptActionVoid, principalID, nil)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	ar := domain.AttemptResult{Outcome: domain.AttemptSucceeded, Reason: req.Reason}
	if !plan.LocalOnly {
		verr := voider.Void(r.Context(), provider.VoidRequest{
			TenantID: middleware.GetTenantID(r.Context()), EnvelopeID: env.EnvelopeID, ExternalRef: env.ExternalRef, Reason: req.Reason,
		})
		switch {
		case verr != nil && provider.IsUnknownOutcome(verr):
			ar = domain.AttemptResult{Outcome: domain.AttemptUnknown, ErrorDetail: verr.Error(), Reason: req.Reason}
		case verr != nil:
			ar = domain.AttemptResult{Outcome: domain.AttemptFailed, ErrorDetail: verr.Error(), Reason: req.Reason}
		}
	}
	out, err := h.gov.FinishAttempt(context.WithoutCancel(r.Context()), plan, ar, principalID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	switch ar.Outcome {
	case domain.AttemptSucceeded:
		h.publish(r, "esignature.envelope."+domain.EnvelopeVoided, out, principalID, out)
		writeJSON(w, http.StatusOK, out)
	case domain.AttemptUnknown:
		h.publish(r, eventOutcomeUnknown, out, principalID,
			map[string]interface{}{"envelope_id": out.EnvelopeID, "attempt_id": plan.AttemptID, "action": "VOID"})
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{"error": "provider_outcome_unknown", "envelope_id": out.EnvelopeID, "status": out.Status})
	default:
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{"error": "provider_void_failed", "envelope_id": out.EnvelopeID, "status": out.Status})
	}
}

var providerStatuses = map[string]bool{
	domain.EnvelopeSent: true, domain.EnvelopeDelivered: true, domain.EnvelopeSigned: true,
	domain.EnvelopeDeclined: true, domain.EnvelopeExpired: true, domain.EnvelopeVoided: true,
}

// RefreshStatus is RefreshStatus: asks the provider for its own view and applies it
// forward-only. It is also how an UNKNOWN outcome with a provider reference resolves.
func (h *GovernanceHandler) RefreshStatus(w http.ResponseWriter, r *http.Request) {
	env, principalID, ok := h.authorize(w, r, ENVELOPE_STATUS_UPDATE)
	if !ok {
		return
	}
	adapter, err := h.providers.Resolve(env.Provider)
	if err != nil {
		writeProviderNotConfigured(w)
		return
	}
	checker, can := adapter.(provider.StatusChecker)
	if !can {
		writeError(w, http.StatusNotImplemented, "the configured provider adapter cannot report envelope status")
		return
	}
	plan, err := h.gov.BeginAttempt(r.Context(), env.EnvelopeID, domain.AttemptActionCheckStatus, principalID, nil)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	st, serr := checker.Status(r.Context(), provider.StatusRequest{
		TenantID: middleware.GetTenantID(r.Context()), EnvelopeID: env.EnvelopeID, ExternalRef: env.ExternalRef,
	})
	status := strings.ToUpper(st.EnvelopeStatus)
	ar := domain.AttemptResult{Outcome: domain.AttemptSucceeded, ProviderStatus: status}
	switch {
	case serr != nil:
		// A refresh that cannot be answered is FAILED, never UNKNOWN: it asserts nothing.
		ar = domain.AttemptResult{Outcome: domain.AttemptFailed, ErrorDetail: serr.Error()}
	case !providerStatuses[status]:
		ar = domain.AttemptResult{Outcome: domain.AttemptFailed, ErrorDetail: "provider reported unrecognised status " + st.EnvelopeStatus}
	default:
		for _, s := range st.Signers {
			ar.Signers = append(ar.Signers, domain.SignerObservation{Email: s.Email, State: s.State})
		}
	}
	out, err := h.gov.FinishAttempt(context.WithoutCancel(r.Context()), plan, ar, principalID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	if ar.Outcome != domain.AttemptSucceeded {
		writeJSON(w, http.StatusBadGateway, map[string]interface{}{"error": "provider_status_unavailable", "envelope_id": out.EnvelopeID, "status": out.Status})
		return
	}
	h.publishStatusChange(r, env.Status, out, principalID)
	writeJSON(w, http.StatusOK, out)
}

func (h *GovernanceHandler) publishStatusChange(r *http.Request, before string, out *domain.SignatureEnvelope, principalID string) {
	if before == out.Status {
		return
	}
	h.publish(r, "esignature.envelope."+out.Status, out, principalID, out)
	switch out.Status {
	case domain.EnvelopeSigned:
		h.publish(r, eventSignatureDone, out, principalID, out)
	case domain.EnvelopeDeclined:
		h.publish(r, eventSignatureDeclined, out, principalID, out)
	}
}

// ResolveUnknown is ResolveUnknownOutcome: closes an UNKNOWN attempt on the original
// envelope, citing the provider reference that proves the answer.
func (h *GovernanceHandler) ResolveUnknown(w http.ResponseWriter, r *http.Request) {
	env, principalID, ok := h.authorize(w, r, PROVIDER_ATTEMPT_RECONCILE)
	if !ok {
		return
	}
	var req domain.ResolveUnknownRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	out, att, err := h.gov.ResolveUnknown(r.Context(), env.EnvelopeID, &req, principalID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	h.publish(r, eventUnknownResolved, out, principalID, map[string]interface{}{"envelope": out, "attempt": att})
	h.publishStatusChange(r, env.Status, out, principalID)
	writeJSON(w, http.StatusOK, map[string]interface{}{"envelope": out, "attempt": att})
}

// VerifyArtifact is VerifySignedArtifact: compares a supplied digest with the sealed
// one and applies the profile's certificate failure action. The comparison is local;
// the result is a record, not a statement about legal validity.
func (h *GovernanceHandler) VerifyArtifact(w http.ResponseWriter, r *http.Request) {
	env, principalID, ok := h.authorize(w, r, SIGNED_ARTIFACT_VERIFY)
	if !ok {
		return
	}
	var req domain.VerifyArtifactRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	hash, err := domain.NormalizeDocumentHash(req.ArtifactHash)
	if err != nil || hash == "" {
		writeError(w, http.StatusBadRequest, "artifact_hash must be a sha256 digest as 64 hex characters")
		return
	}
	v, err := h.gov.VerifySignedArtifact(r.Context(), env.EnvelopeID, hash, principalID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	if v.Outcome == domain.VerifyVerified {
		h.publish(r, eventArtifactVerified, env, principalID, v)
	} else {
		h.publish(r, eventArtifactRejected, env, principalID, v)
	}
	writeJSON(w, http.StatusOK, v)
}

// IntegrityCheck voids (invalidates) a sent envelope whose signer set or document
// digest no longer matches what it was bound to.
func (h *GovernanceHandler) IntegrityCheck(w http.ResponseWriter, r *http.Request) {
	env, principalID, ok := h.authorize(w, r, ENVELOPE_VOID)
	if !ok {
		return
	}
	var req domain.IntegrityCheckRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	hash, err := domain.NormalizeDocumentHash(req.DocumentHash)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := h.gov.CheckIntegrity(r.Context(), env.EnvelopeID, hash, principalID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	if res.Result == "INVALIDATED" {
		h.publish(r, eventEnvelopeInvalid, env, principalID, res)
	}
	writeJSON(w, http.StatusOK, res)
}

// ── queries ──────────────────────────────────────────────────────────────────

func (h *GovernanceHandler) GetSignerStatus(w http.ResponseWriter, r *http.Request) {
	env, _, ok := h.authorize(w, r, PARTICIPANT_READ)
	if !ok {
		return
	}
	v, err := h.gov.GetSignerStatus(r.Context(), env.EnvelopeID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (h *GovernanceHandler) GetAuditTrail(w http.ResponseWriter, r *http.Request) {
	env, _, ok := h.authorize(w, r, ENVELOPE_AUDIT_READ)
	if !ok {
		return
	}
	trail, err := h.gov.ListAudit(r.Context(), env.EnvelopeID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	attempts, _ := h.gov.GetGovernance(r.Context(), env.EnvelopeID)
	writeJSON(w, http.StatusOK, map[string]interface{}{"events": trail, "total": len(trail), "governance": attempts})
}

func (h *GovernanceHandler) GetGovernance(w http.ResponseWriter, r *http.Request) {
	env, _, ok := h.authorize(w, r, ENVELOPE_AUDIT_READ)
	if !ok {
		return
	}
	g, err := h.gov.GetGovernance(r.Context(), env.EnvelopeID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, g)
}

func (h *GovernanceHandler) GetCertificateValidation(w http.ResponseWriter, r *http.Request) {
	env, _, ok := h.authorize(w, r, CERTIFICATE_VALIDATION_READ)
	if !ok {
		return
	}
	v, err := h.gov.GetCertificateValidation(r.Context(), env.EnvelopeID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// RecordCertificateValidation records a validation result with its source and
// evidence. It is an assertion by the caller, attributed to them; absent any record
// the status is NOT_CHECKED.
func (h *GovernanceHandler) RecordCertificateValidation(w http.ResponseWriter, r *http.Request) {
	env, principalID, ok := h.authorize(w, r, CERTIFICATE_VALIDATION_RECORD)
	if !ok {
		return
	}
	var req domain.RecordCertificateValidationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	v, err := h.gov.RecordCertificateValidation(r.Context(), env.EnvelopeID, &req, principalID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

func (h *GovernanceHandler) GetSignedArtifact(w http.ResponseWriter, r *http.Request) {
	env, _, ok := h.authorize(w, r, COMPLETION_EVIDENCE_READ)
	if !ok {
		return
	}
	v, err := h.gov.GetSignedArtifact(r.Context(), env.EnvelopeID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// ValidateAuthority records that a signer's authority was validated (or rejected) by
// someone other than the person who added the signer.
func (h *GovernanceHandler) ValidateAuthority(w http.ResponseWriter, r *http.Request) {
	participantID := chi.URLParam(r, "participant_id")
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return
	}
	envelopeID, err := h.gov.ParticipantEnvelope(r.Context(), participantID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	env, err := h.envelopes.GetEnvelopeByID(r.Context(), envelopeID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, env.LegalEntityID, SIGNER_AUTHORITY_VALIDATE); err != nil {
		if errors.Is(err, authz.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "authorization denied")
		} else {
			writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
		}
		return
	}
	var req domain.ValidateAuthorityRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	pt, err := h.gov.ValidateAuthority(r.Context(), participantID, &req, principalID)
	if err != nil {
		h.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, pt)
}
