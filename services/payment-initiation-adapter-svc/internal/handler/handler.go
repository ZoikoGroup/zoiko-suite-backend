// Package handler exposes payment-initiation-adapter-svc's REST API — BNK-06.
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

	authzpkg "zoiko.io/payment-initiation-adapter-svc/internal/authz"
	"zoiko.io/payment-initiation-adapter-svc/internal/clients"
	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	svcmiddleware "zoiko.io/payment-initiation-adapter-svc/internal/middleware"
	"zoiko.io/payment-initiation-adapter-svc/internal/provideradapter"
	"zoiko.io/payment-initiation-adapter-svc/internal/providers"
	"zoiko.io/payment-initiation-adapter-svc/internal/store"
)

// Action constants — BNK-06's own contract's "Permissions" line
// ("payment.initiate; payment.attempt.read; payment.attempt.resolve;
// payment.cancel.presubmit"), adapted to this platform's
// SCREAMING_SNAKE_CASE convention. Quarantine reuses Resolve (both are
// operator-exception actions).
const (
	PaymentInitiate        = "PAYMENT_INITIATE"
	PaymentAttemptRead     = "PAYMENT_ATTEMPT_READ"
	PaymentAttemptResolve  = "PAYMENT_ATTEMPT_RESOLVE"
	PaymentCancelPresubmit = "PAYMENT_CANCEL_PRESUBMIT"
)

type AuthzChecker interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// CurrencyClient resolves a currency's real ISO 4217 minor-unit count from
// currency-registry-svc (REF-02) — see internal/currency. Nil means the
// per-currency decimal-places check (domain.ValidateCurrencyPrecision)
// cannot be performed and PrepareAttempt fails closed rather than silently
// skipping it, the same posture general-ledger-svc's/treasury-svc's own
// currency clients use.
type CurrencyClient interface {
	MinorUnits(ctx context.Context, code string, asOf time.Time) (int, error)
}

type Handler struct {
	store         store.Store
	authz         AuthzChecker
	provider      provideradapter.Client
	treasury      clients.TreasuryClient
	authorization clients.AuthorizationClient
	// payroll verifies AuthorizationSourcePayroll attempts (WFP-07). Nil means that source is not
	// accepted: it is refused, never trusted.
	payroll clients.PayrollClient
	// engine drives live provider adapters (INT-07). Nil means every attempt uses the legacy stub.
	engine *providers.Engine
	log    *zap.Logger
	// currency resolves a currency's real minor-unit count for
	// PrepareAttempt's decimal-places check — see CurrencyClient. Nil means
	// that check fails closed rather than silently skips.
	currency CurrencyClient
}

// WithPayroll enables the PAYROLL_RUN_SVC authorization source.
func (h *Handler) WithPayroll(p clients.PayrollClient) *Handler {
	h.payroll = p
	return h
}

// WithCurrency wires PrepareAttempt's per-currency decimal-places check to
// a real currency-registry-svc client. Without it, PrepareAttempt refuses
// every attempt (fail closed), same as every other required-but-unwired
// dependency in this service.
func (h *Handler) WithCurrency(c CurrencyClient) *Handler {
	h.currency = c
	return h
}

func New(st store.Store, az AuthzChecker, provider provideradapter.Client, treasury clients.TreasuryClient, authorization clients.AuthorizationClient, log *zap.Logger) *Handler {
	return &Handler{store: st, authz: az, provider: provider, treasury: treasury, authorization: authorization, log: log}
}

func RegisterRoutes(r chi.Router, h *Handler) {
	RegisterProviderRoutes(r, h)
	r.Get("/v1/control-populations/{population}", h.GetControlPopulation)
	r.Route("/bnk06/attempts", func(r chi.Router) {
		r.Post("/", h.PrepareAttempt)
		r.Get("/", h.ListPaymentAttempts)
		r.Get("/{attemptID}", h.GetPaymentAttempt)
		r.Get("/{attemptID}/receipt", h.GetProviderReceipt)
		r.Get("/{attemptID}/state", h.GetSubmissionState)
		r.Get("/{attemptID}/evidence", h.GetAttemptEvidence)
		r.Post("/{attemptID}/submit", h.SubmitAttempt)
		r.Post("/{attemptID}/retry", h.RetrySameAttempt)
		r.Post("/{attemptID}/cancel", h.CancelBeforeSubmission)
		r.Post("/{attemptID}/resolve-ambiguous", h.ResolveAmbiguousSubmission)
		r.Post("/{attemptID}/quarantine", h.QuarantineAttempt)
	})
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "X-Principal-Id header is required")
		return "", false
	}
	return principalID, true
}

func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, principalID, legalEntityID, actionType string) bool {
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionType); err != nil {
		if errors.Is(err, authzpkg.ErrAuthorizationDenied) {
			writeError(w, http.StatusForbidden, "not authorized to perform this action")
			return false
		}
		h.log.Error("authorization check failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
		return false
	}
	return true
}

func (h *Handler) fetchAttemptForAuth(w http.ResponseWriter, r *http.Request, attemptID string) (*domain.PaymentInitiationAttempt, bool) {
	a, err := h.store.FindAttempt(r.Context(), attemptID)
	if err != nil {
		if errors.Is(err, domain.ErrAttemptNotFound) {
			writeError(w, http.StatusNotFound, "payment initiation attempt not found")
			return nil, false
		}
		h.log.Error("fetchAttemptForAuth: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return nil, false
	}
	return a, true
}

// PrepareAttempt is the durable-record-before-network-call guarantee: this
// commits before SubmitAttempt is ever allowed to call the provider
// adapter. Idempotent on idempotency_key — a repeat call with the same key
// returns the existing attempt (200) rather than erroring or creating a
// second row, which is what actually prevents "provider timeout triggers
// new payment ID."
func (h *Handler) PrepareAttempt(w http.ResponseWriter, r *http.Request) {
	var req domain.PrepareAttemptRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.LegalEntityID == "" || req.PayerAccountRef == "" || req.PayeeRef == "" || req.Amount == "" || req.Currency == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id, payer_account_ref, payee_ref, positive amount and currency are required")
		return
	}
	// A6: the amount is decoded as decimal text, never a float, so an amount
	// the column would round (10.005) is refused here instead of being stored
	// and sent as a different number. From here on it is held in the column's
	// own form, so the provider check, the row and the pinned payload all
	// read the same digits.
	amount, err := domain.ValidatePositiveAmount(req.Amount)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Currency-specific precision, separate from the column-capacity check
	// above: a value that fits NUMERIC(18,4) can still have more decimal
	// places than req.Currency actually allows (e.g. a fractional JPY
	// amount, or a 3rd decimal place on USD/GBP). Fails closed if no
	// currency client is configured or currency-registry-svc is
	// unreachable — an amount whose real precision could not be confirmed
	// must not be accepted as correct.
	if h.currency == nil {
		h.log.Error("PrepareAttempt: no currency client configured (CURRENCY_REGISTRY_URL) — failing closed")
		writeError(w, http.StatusServiceUnavailable, "currency_registry_unavailable: cannot verify currency decimal precision")
		return
	}
	minorUnit, err := h.currency.MinorUnits(r.Context(), req.Currency, time.Now())
	if err != nil {
		h.log.Error("PrepareAttempt: currency-registry-svc unavailable — failing closed", zap.String("currency", req.Currency), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "currency_registry_unavailable: cannot verify currency decimal precision")
		return
	}
	if err := domain.ValidateCurrencyPrecision(amount, minorUnit); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Amount = domain.Decimal(domain.ColumnText(amount))
	if req.IdempotencyKey == "" {
		writeError(w, http.StatusBadRequest, domain.ErrIdempotencyKeyRequired.Error())
		return
	}
	if !req.PayerAccountVerified {
		writeError(w, http.StatusBadRequest, domain.ErrPayerAccountNotVerified.Error())
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if !h.authorize(w, r, principalID, req.LegalEntityID, PaymentInitiate) {
		return
	}

	verifiedTenant := svcmiddleware.TenantFromContext(r.Context())

	// Wave 11a/11b: for an attempt declaring a recognized AuthorizationSource,
	// AuthorizationFingerprint is no longer trusted as given — it's
	// independently re-verified against that source's own live record.
	// Empty remains exempted (backward compatibility with any caller that
	// predates this field); any other, unrecognized value is refused
	// rather than silently trusted — see the AuthorizationSource* doc
	// comment in internal/domain/types.go.
	switch req.AuthorizationSource {
	case domain.AuthorizationSourcePaymentAuthorization:
		if req.AuthorizationFingerprint == "" || req.AuthorizationID == "" {
			writeError(w, http.StatusBadRequest, domain.ErrAuthorizationFingerprintRequired.Error())
			return
		}
		if err := h.authorization.VerifyFingerprint(r.Context(), verifiedTenant, req.AuthorizationID, req.AuthorizationFingerprint); err != nil {
			if errors.Is(err, domain.ErrAuthorizationFingerprintMismatch) {
				writeError(w, http.StatusUnprocessableEntity, domain.ErrAuthorizationFingerprintMismatch.Error())
				return
			}
			h.log.Error("PrepareAttempt: payment-authorization-svc fingerprint verification failed — failing closed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "authorization service unavailable")
			return
		}
	case domain.AuthorizationSourceTreasury:
		if req.AuthorizationFingerprint == "" || req.AuthorizationID == "" {
			writeError(w, http.StatusBadRequest, domain.ErrAuthorizationFingerprintRequired.Error())
			return
		}
		if err := h.treasury.VerifyTransferFingerprint(r.Context(), verifiedTenant, req.AuthorizationID, req.AuthorizationFingerprint); err != nil {
			if errors.Is(err, domain.ErrTreasuryFingerprintMismatch) {
				writeError(w, http.StatusUnprocessableEntity, domain.ErrTreasuryFingerprintMismatch.Error())
				return
			}
			h.log.Error("PrepareAttempt: treasury-svc transfer fingerprint verification failed — failing closed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "treasury service unavailable")
			return
		}
	case domain.AuthorizationSourcePayroll:
		if h.payroll == nil {
			writeError(w, http.StatusBadRequest, domain.ErrUnrecognizedAuthorizationSource.Error())
			return
		}
		if req.AuthorizationFingerprint == "" || req.AuthorizationID == "" {
			writeError(w, http.StatusBadRequest, domain.ErrAuthorizationFingerprintRequired.Error())
			return
		}
		if err := h.payroll.VerifyInstructionFingerprint(r.Context(), verifiedTenant, req.AuthorizationID, req.AuthorizationFingerprint); err != nil {
			if errors.Is(err, domain.ErrPayrollFingerprintMismatch) {
				writeError(w, http.StatusUnprocessableEntity, domain.ErrPayrollFingerprintMismatch.Error())
				return
			}
			h.log.Error("PrepareAttempt: payroll-run-svc instruction fingerprint verification failed — failing closed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "payroll service unavailable")
			return
		}
	case "":
		// Exempted — no currently-integrated caller sends empty.
	default:
		writeError(w, http.StatusBadRequest, domain.ErrUnrecognizedAuthorizationSource.Error())
		return
	}

	// PayerAccountVerified above is a caller-attested flag, not a real
	// check — this is the actual one, against treasury-svc's own BNK-01
	// record. Fail closed (503) if treasury-svc is unreachable, reject
	// (422) if the account doesn't resolve, isn't ACTIVE, or ownership
	// was never verified. Negative path "payment from a suspended/
	// unverified account" is what this closes.
	if err := h.treasury.VerifyPayerAccount(r.Context(), verifiedTenant, req.PayerAccountRef, principalID, r.Header.Get("X-Correlation-ID")); err != nil {
		if errors.Is(err, clients.ErrPayerAccountNotEligible) {
			writeError(w, http.StatusUnprocessableEntity, "payer account is not ACTIVE and ownership-verified")
			return
		}
		h.log.Error("PrepareAttempt: treasury-svc payer account verification failed — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "treasury service unavailable")
		return
	}

	if !h.checkProviderBinding(w, r, &req) {
		return
	}

	correlationID := r.Header.Get("X-Correlation-ID")
	created, err := h.store.PrepareAttempt(r.Context(), verifiedTenant, req, principalID, correlationID)
	if err != nil {
		if errors.Is(err, domain.ErrDuplicateIdempotencyKey) {
			existing, findErr := h.store.FindByIdempotencyKey(r.Context(), req.IdempotencyKey)
			if findErr != nil {
				if errors.Is(findErr, domain.ErrAttemptNotFound) {
					// The idempotency_key unique index is platform-wide, but
					// the lookup above is tenant-scoped by row-level security.
					// A duplicate the caller's own tenant cannot see is another
					// tenant's attempt: refuse rather than leak it or return a
					// misleading 503.
					writeError(w, http.StatusConflict, "idempotency_key is already in use in another tenant")
					return
				}
				h.log.Error("PrepareAttempt: failed to fetch existing attempt for duplicate key", zap.Error(findErr))
				writeError(w, http.StatusServiceUnavailable, "store unavailable")
				return
			}
			writeJSON(w, http.StatusOK, existing)
			return
		}
		if errors.Is(err, domain.ErrUnresolvedAttemptExists) {
			// Invariant #16: same posture as the idempotency-key duplicate
			// above — return the existing, still-unresolved attempt rather
			// than erroring, since this is very often a legitimate retry
			// with a fresh idempotency_key for the same instruction, not a
			// caller mistake.
			writeJSON(w, http.StatusOK, created)
			return
		}
		h.log.Error("PrepareAttempt: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}

	writeJSON(w, http.StatusCreated, created)
}

// fetchReadableAttempt requires an authenticated principal and authorizes
// PAYMENT_ATTEMPT_READ against the attempt's own legal entity before any
// attempt data (including its existence) is returned.
func (h *Handler) fetchReadableAttempt(w http.ResponseWriter, r *http.Request, attemptID string) (*domain.PaymentInitiationAttempt, bool) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return nil, false
	}
	a, ok := h.fetchAttemptForAuth(w, r, attemptID)
	if !ok {
		return nil, false
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentAttemptRead) {
		return nil, false
	}
	return a, true
}

func (h *Handler) GetPaymentAttempt(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	a, ok := h.fetchReadableAttempt(w, r, attemptID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// ListPaymentAttempts (SPEC_DEVIATIONS A1) — GET /bnk06/attempts?legal_entity_id=...
// legal_entity_id is mandatory: there is no tenant-wide list, the same
// scoping every other BNK-06 read already requires. status is optional;
// after/limit are a keyset cursor, not an offset — see
// domain.ListPaymentAttemptsFilter's doc comment.
func (h *Handler) ListPaymentAttempts(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if !h.authorize(w, r, principalID, legalEntityID, PaymentAttemptRead) {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	items, err := h.store.ListPaymentAttempts(r.Context(), domain.ListPaymentAttemptsFilter{
		LegalEntityID: legalEntityID, Status: r.URL.Query().Get("status"),
		AfterID: r.URL.Query().Get("after"), Limit: limit,
	})
	if err != nil {
		h.log.Error("ListPaymentAttempts: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}
	if items == nil {
		items = []domain.PaymentAttemptSummary{}
	}
	resp := map[string]interface{}{"items": items}
	if n := len(items); n > 0 && n == effectiveListLimit(limit) {
		resp["next_after"] = items[n-1].AttemptID
	}
	writeJSON(w, http.StatusOK, resp)
}

func effectiveListLimit(l int) int {
	if l <= 0 || l > 500 {
		return 100
	}
	return l
}

func (h *Handler) GetProviderReceipt(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	a, ok := h.fetchReadableAttempt(w, r, attemptID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"attempt_id": attemptID, "provider_request_id": a.ProviderRequestID, "provider_response_ref": a.ProviderResponseRef,
	})
}

func (h *Handler) GetSubmissionState(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	a, ok := h.fetchReadableAttempt(w, r, attemptID)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{"attempt_id": attemptID, "status": a.Status})
}

func (h *Handler) GetAttemptEvidence(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	a, ok := h.fetchReadableAttempt(w, r, attemptID)
	if !ok {
		return
	}
	events, err := h.store.ListEvents(r.Context(), attemptID)
	if err != nil {
		h.log.Error("GetAttemptEvidence: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}
	if events == nil {
		events = []domain.AttemptEvent{}
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"attempt_id": attemptID, "authorization_fingerprint": a.AuthorizationFingerprint,
		"idempotency_key": a.IdempotencyKey, "events": events,
	})
}

// SubmitAttempt is where the actual (stub) provider call happens — always
// against an already-durable PREPARED row, never before one exists. See
// internal/domain and internal/provideradapter's package docs for the full
// reasoning on what's real here versus the documented Provider Adapter
// boundary.
func (h *Handler) SubmitAttempt(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	a, ok := h.fetchAttemptForAuth(w, r, attemptID)
	if !ok {
		return
	}
	if !domain.CanSubmit(a.Status) {
		writeError(w, http.StatusConflict, "attempt is not in a submittable state")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentInitiate) {
		return
	}
	if h.sendViaEngine(w, r, a, principalID) {
		return
	}

	updated, err := h.submitToProvider(r.Context(), a, principalID, r.Header.Get("X-Correlation-ID"))
	if errors.Is(err, domain.ErrInvalidTransition) {
		// Tracker PY-02: another caller put this attempt in flight (or finished it) between our read and our claim. Nothing was sent.
		writeError(w, http.StatusConflict, "a submission of this attempt is already in flight or has finished")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "the attempt could not be put in flight; nothing was sent")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// submitToProvider sends one attempt on the default (non-engine) path. Tracker PY-02: it first moves the attempt to SUBMITTING by
// compare-and-set from the status the caller read, so of two concurrent submits (or retries) exactly one reaches the provider, and a
// crash between the provider's answer and the recorded outcome leaves a durable in-flight row the sweeper releases to
// PENDING_UNKNOWN instead of a PREPARED row that would be sent again. Every send of an attempt carries the attempt's own
// IdempotencyKey, so a provider that dedupes on it never executes a retry twice.
func (h *Handler) submitToProvider(ctx context.Context, a *domain.PaymentInitiationAttempt, principalID, correlationID string) (*domain.PaymentInitiationAttempt, error) {
	if _, err := h.store.BeginLegacySend(ctx, a.AttemptID, a.Status, principalID); err != nil {
		return nil, err
	}
	result, err := h.provider.Submit(ctx, provideradapter.SubmitRequest{
		IdempotencyKey: a.IdempotencyKey, PayerAccountRef: a.PayerAccountRef, PayeeRef: a.PayeeRef,
		Amount: string(a.Amount), Currency: a.Currency, PaymentReference: a.PaymentReference,
	})
	if err != nil {
		h.log.Warn("provider adapter unreachable — treating as PENDING_UNKNOWN, never Rejected", zap.Error(err))
		updated, err := h.store.MarkPendingUnknown(ctx, a.AttemptID, principalID, correlationID)
		if err != nil {
			h.log.Error("failed to record PENDING_UNKNOWN", zap.Error(err))
			return a, nil
		}
		return updated, nil
	}

	var updated *domain.PaymentInitiationAttempt
	switch result.Outcome {
	case provideradapter.OutcomeSubmitted:
		updated, err = h.store.MarkSubmitted(ctx, a.AttemptID, result.ProviderRequestID, result.ResponseRef, principalID, correlationID)
	case provideradapter.OutcomeTimeout:
		updated, err = h.store.MarkPendingUnknown(ctx, a.AttemptID, principalID, correlationID)
	case provideradapter.OutcomeRejected:
		updated, err = h.store.MarkRejected(ctx, a.AttemptID, result.RejectionReason, principalID, correlationID)
	default:
		updated, err = h.store.MarkPendingUnknown(ctx, a.AttemptID, principalID, correlationID)
	}
	if err != nil {
		h.log.Error("failed to record submission outcome", zap.Error(err))
		return a, nil
	}
	return updated, nil
}

// RetrySameAttempt reuses the SAME AttemptID/IdempotencyKey — there is no
// code path in this service that creates a second attempt for one payment
// intent, which is what makes "provider timeout triggers new payment ID"
// structurally impossible rather than merely discouraged.
func (h *Handler) RetrySameAttempt(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	a, ok := h.fetchAttemptForAuth(w, r, attemptID)
	if !ok {
		return
	}
	if !domain.CanRetry(a.Status) {
		writeError(w, http.StatusConflict, "attempt is not in a retryable (PENDING_UNKNOWN) state")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentInitiate) {
		return
	}
	if h.sendViaEngine(w, r, a, principalID) {
		return
	}

	updated, err := h.submitToProvider(r.Context(), a, principalID, r.Header.Get("X-Correlation-ID"))
	if errors.Is(err, domain.ErrInvalidTransition) {
		// Tracker PY-02: another caller put this attempt in flight (or finished it) between our read and our claim. Nothing was sent.
		writeError(w, http.StatusConflict, "a submission of this attempt is already in flight or has finished")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "the attempt could not be put in flight; nothing was sent")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) CancelBeforeSubmission(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	a, ok := h.fetchAttemptForAuth(w, r, attemptID)
	if !ok {
		return
	}
	if !domain.CanCancelBeforeSubmission(a.Status) {
		writeError(w, http.StatusConflict, "attempt has already been submitted and can no longer be cancelled")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentCancelPresubmit) {
		return
	}

	updated, err := h.store.CancelAttempt(r.Context(), attemptID, principalID)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			writeError(w, http.StatusConflict, "attempt has already been submitted and can no longer be cancelled")
			return
		}
		h.log.Error("CancelBeforeSubmission: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) ResolveAmbiguousSubmission(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	var req domain.ResolveAmbiguousRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.ResolvedStatus != domain.StatusSubmitted && req.ResolvedStatus != domain.StatusRejectedBeforeSubmission {
		writeError(w, http.StatusBadRequest, domain.ErrInvalidResolution.Error())
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	a, ok := h.fetchAttemptForAuth(w, r, attemptID)
	if !ok {
		return
	}
	if !domain.CanResolveAmbiguous(a.Status) {
		writeError(w, http.StatusConflict, "attempt is not PENDING_UNKNOWN")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentAttemptResolve) {
		return
	}

	updated, err := h.store.ResolveAmbiguous(r.Context(), attemptID, req, principalID)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			writeError(w, http.StatusConflict, "attempt is not PENDING_UNKNOWN")
			return
		}
		h.log.Error("ResolveAmbiguousSubmission: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) QuarantineAttempt(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	var req domain.QuarantineRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "reason is required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	a, ok := h.fetchAttemptForAuth(w, r, attemptID)
	if !ok {
		return
	}
	if !domain.CanQuarantine(a.Status) {
		writeError(w, http.StatusConflict, "attempt is not in a quarantinable state")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentAttemptResolve) {
		return
	}

	updated, err := h.store.QuarantineAttempt(r.Context(), attemptID, req, principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			writeError(w, http.StatusConflict, "attempt is not in a quarantinable state")
			return
		}
		h.log.Error("QuarantineAttempt: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
