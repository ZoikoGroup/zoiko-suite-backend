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
	"zoiko.io/payment-initiation-adapter-svc/internal/problem"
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
	// receivables verifies AuthorizationSourceReceivables attempts (AR-10 refunds). Nil means that
	// source is refused, never trusted.
	receivables clients.ReceivablesClient
	// engine drives live provider adapters (INT-07). Nil means every attempt uses the legacy stub.
	engine *providers.Engine
	log    *zap.Logger
	// currency resolves a currency's real minor-unit count for
	// PrepareAttempt's decimal-places check — see CurrencyClient. Nil means
	// that check fails closed rather than silently skips.
	currency CurrencyClient
	// stubAllowed (ZS-FIN-CTO-003 P0 containment) lets the legacy stub adapter send, for development and tests only
	// (PAYMENT_STUB_PROVIDER_ALLOWED). Off, an attempt with no live provider is refused before anything changes.
	stubAllowed bool
}

// WithPayroll enables the PAYROLL_RUN_SVC authorization source.
func (h *Handler) WithPayroll(p clients.PayrollClient) *Handler {
	h.payroll = p
	return h
}

// WithReceivables enables the ACCOUNTS_RECEIVABLE_SVC authorization source.
func (h *Handler) WithReceivables(c clients.ReceivablesClient) *Handler {
	h.receivables = c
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
		r.Post("/{attemptID}/resolve-ambiguous", h.ProposeResolution)
		r.Get("/{attemptID}/resolution-proposals", h.ListResolutionProposals)
		r.Post("/{attemptID}/resolution-proposals/{proposalID}/confirm", h.ConfirmResolution)
		r.Post("/{attemptID}/resolution-proposals/{proposalID}/decline", h.DeclineResolution)
		r.Post("/{attemptID}/quarantine", h.QuarantineAttempt)
	})
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes a refusal as an RFC 9457 problem document (TR-18b2c,
// B19). msg was the whole body once ({"error": msg}); a msg that is already a
// lower_snake code stays the code, and a sentence becomes the detail under the
// status's own code. A refusal callers need to tell apart uses writeErrorCode.
func writeError(w http.ResponseWriter, status int, msg string) {
	code, detail := problem.CodeAndDetail(status, msg)
	problem.WriteFor(w, status, code, detail)
}

// writeAttemptStateConflict refuses a command the attempt's current status
// does not permit (B19). An attempt whose outcome is unknown is the Banking §4
// PAYMENT_OUTCOME_UNKNOWN condition: nothing else is done with it until it is
// resolved from provider evidence (BNK-06: "The original attempt is resolved
// before any new irreversible submission can occur"). One still leaving is in
// flight; anything else is a step the lifecycle does not allow.
func writeAttemptStateConflict(w http.ResponseWriter, s domain.AttemptStatus, detail string) {
	switch s {
	case domain.StatusPendingUnknown:
		writeErrorCode(w, http.StatusConflict, "payment_outcome_unknown",
			"the attempt's outcome is unknown (PENDING_UNKNOWN); it is resolved from provider evidence (resolve-ambiguous) first")
	case domain.StatusSubmitting:
		writeErrorCode(w, http.StatusConflict, "attempt_in_flight", "the attempt is being sent; its outcome is not known yet")
	default:
		writeErrorCode(w, http.StatusConflict, "invalid_transition", detail)
	}
}

func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeErrorCode(w, http.StatusUnauthorized, "identity_missing", "X-Principal-Id header is required")
		return "", false
	}
	return principalID, true
}

func (h *Handler) authorize(w http.ResponseWriter, r *http.Request, principalID, legalEntityID, actionType string) bool {
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionType); err != nil {
		if errors.Is(err, authzpkg.ErrAuthorizationDenied) {
			writeErrorCode(w, http.StatusForbidden, "authorization_denied", "not authorized to perform this action")
			return false
		}
		h.log.Error("authorization check failed", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "authorization_unavailable", "authorization service unavailable")
		return false
	}
	return true
}

func (h *Handler) fetchAttemptForAuth(w http.ResponseWriter, r *http.Request, attemptID string) (*domain.PaymentInitiationAttempt, bool) {
	a, err := h.store.FindAttempt(r.Context(), attemptID)
	if err != nil {
		if errors.Is(err, domain.ErrAttemptNotFound) {
			writeErrorCode(w, http.StatusNotFound, "attempt_not_found", "payment initiation attempt not found")
			return nil, false
		}
		h.log.Error("fetchAttemptForAuth: store unavailable", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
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
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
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
		writeErrorCode(w, http.StatusBadRequest, "invalid_amount", err.Error())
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
		writeErrorCode(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "currency_registry_unavailable: cannot verify currency decimal precision")
		return
	}
	minorUnit, err := h.currency.MinorUnits(r.Context(), req.Currency, time.Now())
	if err != nil {
		h.log.Error("PrepareAttempt: currency-registry-svc unavailable — failing closed", zap.String("currency", req.Currency), zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "currency_registry_unavailable: cannot verify currency decimal precision")
		return
	}
	if err := domain.ValidateCurrencyPrecision(amount, minorUnit); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_amount", err.Error())
		return
	}
	req.Amount = domain.Decimal(domain.ColumnText(amount))
	if req.IdempotencyKey == "" {
		writeErrorCode(w, http.StatusBadRequest, "idempotency_key_required", domain.ErrIdempotencyKeyRequired.Error())
		return
	}
	if !req.PayerAccountVerified {
		writeErrorCode(w, http.StatusBadRequest, "payer_account_unattested", domain.ErrPayerAccountNotVerified.Error())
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

	// Tracker PY-01 (SPEC_DEVIATIONS A2): the attempt must be exactly the payment its upstream
	// approved, not just carry a live approval's fingerprint.
	if !h.verifyAuthorizedSubject(w, r, req, verifiedTenant, principalID) {
		return
	}

	// PayerAccountVerified above is a caller-attested flag, not a real
	// check — this is the actual one, against treasury-svc's own BNK-01
	// record. Fail closed (503) if treasury-svc is unreachable, reject
	// (422) if the account doesn't resolve, isn't ACTIVE, or ownership
	// was never verified. Negative path "payment from a suspended/
	// unverified account" is what this closes.
	if err := h.treasury.VerifyPayerAccount(r.Context(), verifiedTenant, req.LegalEntityID, req.PayerAccountRef, principalID, r.Header.Get("X-Correlation-ID")); err != nil {
		if errors.Is(err, clients.ErrPayerAccountNotEligible) {
			writeErrorCode(w, http.StatusUnprocessableEntity, "payer_account_unverified", "payer account is not ACTIVE, ownership-verified and owned by this legal entity")
			return
		}
		h.log.Error("PrepareAttempt: treasury-svc payer account verification failed — failing closed", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "treasury_unavailable", "treasury service unavailable")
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
					writeErrorCode(w, http.StatusConflict, "idempotency_key_conflict", "idempotency_key is already in use in another tenant")
					return
				}
				h.log.Error("PrepareAttempt: failed to fetch existing attempt for duplicate key", zap.Error(findErr))
				writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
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
		if errors.Is(err, domain.ErrAuthorizedSubjectInFlight) {
			// Tracker PY-01: a different instruction (new key, new source_reference) for a payment
			// another live attempt already pays. Refused, never returned as that other attempt.
			writeErrorCode(w, http.StatusConflict, "authorized_payment_in_flight", domain.ErrAuthorizedSubjectInFlight.Error())
			return
		}
		h.log.Error("PrepareAttempt: store unavailable", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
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
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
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
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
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
		writeAttemptStateConflict(w, a.Status, "attempt is not in a submittable state")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentInitiate) {
		return
	}
	if h.sendViaEngine(w, r, a, principalID) {
		return
	}
	// ZS-FIN-CTO-003 P0 containment: without a live provider the stub would record a payment as SUBMITTED that no bank
	// ever received. Refused unless the stub is allowed (development and tests only); nothing changes.
	if !h.stubAllowed {
		writeErrorCode(w, http.StatusServiceUnavailable, "no_payment_provider",
			"no certified payment provider is configured for this attempt; nothing was sent")
		return
	}

	updated, err := h.submitToProvider(r.Context(), a, principalID, r.Header.Get("X-Correlation-ID"))
	if errors.Is(err, domain.ErrInvalidTransition) {
		// Tracker PY-02: another caller put this attempt in flight (or finished it) between our read and our claim. Nothing was sent.
		writeErrorCode(w, http.StatusConflict, "submission_conflict", "a submission of this attempt is already in flight or has finished")
		return
	}
	if err != nil {
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "the attempt could not be put in flight; nothing was sent")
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
		writeAttemptStateConflict(w, a.Status, "attempt is not in a retryable (PENDING_UNKNOWN) state")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentInitiate) {
		return
	}
	if h.sendViaEngine(w, r, a, principalID) {
		return
	}
	// ZS-FIN-CTO-003 P0 containment: the legacy path cannot ask the provider what it already has, so an unknown outcome
	// is never resent from it; it is resolved by two people from provider evidence (resolve-ambiguous, PY-03).
	writeErrorCode(w, http.StatusConflict, "unknown_outcome_requires_resolution",
		"no live provider can be asked about this attempt; resolve it with provider evidence (resolve-ambiguous), never by resending")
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
		writeAttemptStateConflict(w, a.Status, "attempt has already been submitted and can no longer be cancelled")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentCancelPresubmit) {
		return
	}

	updated, err := h.store.CancelAttempt(r.Context(), attemptID, principalID)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			writeErrorCode(w, http.StatusConflict, "invalid_transition", "attempt has already been submitted and can no longer be cancelled")
			return
		}
		h.log.Error("CancelBeforeSubmission: store unavailable", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (h *Handler) QuarantineAttempt(w http.ResponseWriter, r *http.Request) {
	attemptID := chi.URLParam(r, "attemptID")
	var req domain.QuarantineRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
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
		writeAttemptStateConflict(w, a.Status, "attempt is not in a quarantinable state")
		return
	}
	if !h.authorize(w, r, principalID, a.LegalEntityID, PaymentAttemptResolve) {
		return
	}

	updated, err := h.store.QuarantineAttempt(r.Context(), attemptID, req, principalID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		if errors.Is(err, domain.ErrInvalidTransition) {
			writeErrorCode(w, http.StatusConflict, "invalid_transition", "attempt is not in a quarantinable state")
			return
		}
		h.log.Error("QuarantineAttempt: store unavailable", zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "store_unavailable", "store unavailable")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}
