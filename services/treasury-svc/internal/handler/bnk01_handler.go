// BNK-01's own HTTP surface — ownership verification, metadata amendment,
// operational-status lifecycle and identifier-token rotation, added to
// treasury-svc's existing /v1/treasury/accounts routes rather than a new
// service.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/problem"
	"zoiko.io/treasury-svc/internal/tokenization"
)

const (
	actionVerifyOwnership   = "BANK_ACCOUNT_VERIFY"
	actionAmendAccount      = "BANK_ACCOUNT_MANAGE"
	actionCloseAccount      = "BANK_ACCOUNT_CLOSE"
	actionViewAccountMasked = "BANK_ACCOUNT_VIEW_MASKED"

	// actionSensitiveRead is BNK-01's own permission for the full, unmasked
	// account number, "bank.account.sensitive.read" (TR-14; access-control
	// migration 000073), decided with purpose and step-up/JIT. It replaced
	// TOKEN_DETOKENIZE here; key-management-svc still requires
	// TOKEN_DETOKENIZE of the same principal before it detokenizes
	// (SEC-T15's "additional scoped approval"), so a reader needs both.
	actionSensitiveRead = "BANK_ACCOUNT_SENSITIVE_READ"
)

// SensitiveReadAuthorizer decides a sensitive read with its purpose,
// step-up and just-in-time context (TR-14). authz.HTTPClient implements it;
// an AuthZClient that does not is refused (503), never treated as a plain
// permission check.
type SensitiveReadAuthorizer interface {
	DecideSensitiveRead(ctx context.Context, chk domain.SensitiveReadCheck) (*domain.SensitiveReadDecision, error)
}

// Headers of a sensitive read (TR-14). X-Purpose-Context is the platform
// envelope's "required for governed sensitive access"; the gateway sets the
// authentication age and assurance; X-Privileged-Session-Id names an
// approved just-in-time session.
const (
	headerPurposeContext      = "X-Purpose-Context"
	headerAuthnAge            = "X-Authn-Age-Seconds"
	headerAssuranceLevel      = "X-Assurance-Level"
	headerPrivilegedSessionID = "X-Privileged-Session-Id"
	maxPurposeLength          = 500
)

func (h *Handler) fetchAccountForAuth(w http.ResponseWriter, r *http.Request, accountID string) (*domain.BankAccount, bool) {
	acct, err := h.store.GetBankAccount(r.Context(), accountID)
	if err != nil {
		h.log.Error("fetchAccountForAuth: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return nil, false
	}
	if acct == nil {
		writeError(w, http.StatusNotFound, "bank_account_not_found", "")
		return nil, false
	}
	return acct, true
}

func (h *Handler) writeBankAccountErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrBankAccountNotFound):
		writeError(w, http.StatusNotFound, "bank_account_not_found", "")
	case errors.Is(err, domain.ErrStaleAccountVersion):
		current, _ := staleAccountVersion(err)
		writeStaleAccount(w, current)
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(w, http.StatusConflict, "invalid_transition", string(domain.ErrInvalidTransition))
	case errors.Is(err, domain.ErrSelfVerificationForbidden):
		writeError(w, http.StatusForbidden, "self_verification_forbidden", string(domain.ErrSelfVerificationForbidden))
	case errors.Is(err, domain.ErrAccountCreatorUnknown):
		writeError(w, http.StatusConflict, "account_creator_unknown", string(domain.ErrAccountCreatorUnknown))
	default:
		h.log.Error("bank account operation failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
	}
}

type verifyOwnershipRequest struct {
	VerificationMethod string `json:"verification_method"`
	EvidenceRef        string `json:"evidence_ref"`

	ExpectedVersion *int64 `json:"expected_version,omitempty"` // TR-18, or If-Match
}

func (h *Handler) VerifyBankAccountOwnership(w http.ResponseWriter, r *http.Request) {
	var req verifyOwnershipRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if req.VerificationMethod == "" || req.EvidenceRef == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "verification_method and evidence_ref are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := requireAccountVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if refuseStaleAccount(w, acct, expected) {
		return
	}
	// TR-12: an account with no recorded creator cannot be verified, since
	// no verifier can be shown independent of it. The store repeats both
	// checks on the locked row.
	switch creator := strings.TrimSpace(acct.CreatedByPrincipalID); {
	case creator == "":
		h.writeBankAccountErr(w, domain.ErrAccountCreatorUnknown)
		return
	case creator == strings.TrimSpace(principalID):
		h.writeBankAccountErr(w, domain.ErrSelfVerificationForbidden)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionVerifyOwnership); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	evidence, err := h.store.VerifyBankAccountOwnership(r.Context(), domain.VerifyOwnershipParams{
		BankAccountID: accountID, TenantID: tenantID, VerificationMethod: req.VerificationMethod,
		EvidenceRef: req.EvidenceRef, VerifiedByPrincipalID: principalID,
		CorrelationID: r.Header.Get("X-Correlation-ID"), ExpectedVersion: expected,
	})
	if err != nil {
		h.writeBankAccountErr(w, err)
		return
	}
	w.Header().Set("ETag", accountETag(evidence.AccountRowVersion))
	writeJSON(w, http.StatusOK, evidence)
}

// GetBankAccountByID handles GET /v1/treasury/accounts/{accountID} — the
// single-account read other Banking services (starting with BNK-02's
// bank_account_id validation) need and which previously didn't exist;
// only ListBankAccounts (legal-entity-scoped list) was available.
// bankAccountDetailResponse adds the derived IsOwnershipVerified fact
// (never a column — see migration 000003's own doc comment on
// domain.OwnershipEvidence) to the single-account read. Deliberately not
// added to domain.BankAccount itself: ListBankAccounts composes this type
// for every account in a legal entity (BNK-08 cash position, etc.), and
// those callers have no use for a per-account ownership-evidence query —
// this field is only computed on the single-account detail path.
type bankAccountDetailResponse struct {
	domain.BankAccount
	IsOwnershipVerified bool `json:"is_ownership_verified"`
}

func (h *Handler) GetBankAccountByID(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	verified, err := h.store.IsOwnershipVerified(r.Context(), acct.TenantID, acct.BankAccountID)
	if err != nil {
		h.log.Error("GetBankAccountByID: IsOwnershipVerified failed — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", "cannot verify ownership status")
		return
	}
	w.Header().Set("ETag", accountETag(acct.RowVersion))
	writeJSON(w, http.StatusOK, bankAccountDetailResponse{BankAccount: *acct, IsOwnershipVerified: verified})
}

// GetBankAccountAsOf handles GET /v1/treasury/accounts/{accountID}/as-of
// — the historical-reconstruction read Invariant #1 requires ("bank
// account legal-entity ownership and operational status are ...
// historically reconstructable"). Query param at is an RFC3339
// timestamp; defaults to now if omitted (equivalent to the live row).
func (h *Handler) GetBankAccountAsOf(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	asOf := time.Now().UTC()
	if raw := r.URL.Query().Get("at"); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_field", "at must be an RFC3339 timestamp")
			return
		}
		asOf = parsed
	}
	entry, err := h.store.GetBankAccountAsOf(r.Context(), acct.TenantID, accountID, asOf)
	if err != nil {
		h.log.Error("GetBankAccountAsOf: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}
	if entry == nil {
		writeError(w, http.StatusNotFound, "no_history_as_of", "the account had no recorded state as of the given time")
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

// bankAccountMaskedResponse is BNK-01's safe-default read (Invariant #2:
// "raw values never appear in ordinary logs, list APIs, search indexes or
// analytics"). Every identifier this service ever stores is already
// masked/tokenized at write time (RegisterBankAccountRequest only ever
// accepts MaskedAccountNumber, never a raw one) — there is no further
// un-masking to strip. What this response DOES omit, deliberately, versus
// the full GetBankAccountByID read: bank_identifier (routing/institution
// reference), created_by_principal_id, correlation_id and token_version —
// fields that identify who/how the account was set up or rotated, not
// needed by a caller that only wants to know the account exists and is
// usable.
type bankAccountMaskedResponse struct {
	BankAccountID       string `json:"bank_account_id"`
	LegalEntityID       string `json:"legal_entity_id"`
	AccountName         string `json:"account_name"`
	MaskedAccountNumber string `json:"masked_account_number"`
	CurrencyCode        string `json:"currency_code"`
	AccountStatus       string `json:"account_status"`
}

// GetBankAccountMasked handles GET /v1/treasury/accounts/{accountID}/masked
// — a distinct, lower-privilege read path from GetBankAccountByID
// (actionViewAccountMasked, not actionViewPositions), so a caller that
// only needs to confirm an account's identity/status doesn't need the
// broader positions-view permission. GetBankAccountByID's own
// authorization requirement is left unchanged here — tightening it to a
// stricter "sensitive read" permission is a separate policy decision, not
// made by this additive change.
func (h *Handler) GetBankAccountMasked(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionViewAccountMasked); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, bankAccountMaskedResponse{
		BankAccountID: acct.BankAccountID, LegalEntityID: acct.LegalEntityID, AccountName: acct.AccountName,
		MaskedAccountNumber: acct.MaskedAccountNumber, CurrencyCode: acct.CurrencyCode, AccountStatus: acct.AccountStatus,
	})
}

// accountNumberResponse is the privileged account-number read's body.
type accountNumberResponse struct {
	BankAccountID string `json:"bank_account_id"`
	AccountNumber string `json:"account_number"`
	Tokenized     bool   `json:"tokenized"`
}

// GetBankAccountNumber handles GET /v1/treasury/accounts/{accountID}/account-number
// — the explicit, narrowly-scoped privileged path to an account's FULL,
// real account number, mirroring banking-connector-svc's
// GetConnectionAccountNumber exactly:
//
//  1. A principal and a purpose (X-Purpose-Context) are required. TR-14:
//     authorization-svc decides BANK_ACCOUNT_SENSITIVE_READ at the
//     account's own legal entity (from the row, never the caller), with the
//     purpose, the forwarded authentication age (step-up) and any
//     just-in-time session; the decision is never cached. STEP_UP is 403
//     step_up_required.
//
//  2. A tokenized account is detokenized through key-management-svc under
//     that same principal, so the vault's own TOKEN_DETOKENIZE check,
//     tenant binding (SEC-T29) and audit event (SEC-INV-15) all apply.
//
//  3. A non-tokenized account (registered, or last rotated, before
//     TOKENIZATION_ENFORCED) has no real value to return — unlike
//     banking-connector-svc's legacy rows, RegisterBankAccountRequest's
//     ORIGINAL contract only ever accepted an already-masked string, so
//     there genuinely is nothing real stored server-side to reveal. This
//     refuses with 409, not a stale masked string presented as the real
//     number.
//
//  4. TR-14: the read is recorded (bank_account.sensitive_read: reader,
//     purpose, decision, session; never the number) before the number is
//     returned. If it cannot be recorded, nothing is returned (503).
//
// Fails closed: a vault refusal is 403, an unreachable/unconfigured vault is
// 503. The token itself is never returned in place of the number.
func (h *Handler) GetBankAccountNumber(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	purpose := strings.TrimSpace(r.Header.Get(headerPurposeContext))
	if purpose == "" || len(purpose) > maxPurposeLength {
		writeError(w, http.StatusBadRequest, "purpose_required",
			"X-Purpose-Context (at most 500 characters) is required to read an account number")
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	sensitive, ok := h.authz.(SensitiveReadAuthorizer)
	if !ok {
		h.log.Error("GetBankAccountNumber: the authorization client cannot decide a sensitive read — failing closed")
		writeError(w, http.StatusServiceUnavailable, "authz_unavailable", string(domain.ErrAuthzServiceUnavailable))
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	sessionID := strings.TrimSpace(r.Header.Get(headerPrivilegedSessionID))
	decision, err := sensitive.DecideSensitiveRead(r.Context(), domain.SensitiveReadCheck{
		TenantID: tenantID, PrincipalID: principalID, LegalEntityID: acct.LegalEntityID,
		ActionType: actionSensitiveRead, BankAccountID: acct.BankAccountID, Purpose: purpose,
		AuthnAgeSeconds: r.Header.Get(headerAuthnAge), AssuranceLevel: r.Header.Get(headerAssuranceLevel),
		PrivilegedSessionID: sessionID, CorrelationID: r.Header.Get("X-Correlation-ID"),
	})
	if err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	switch decision.Outcome {
	case domain.SensitiveReadGranted:
	case domain.SensitiveReadStepUp:
		problem.Write(w, r, http.StatusForbidden, "step_up_required",
			"reading an account number needs a recent step-up authentication",
			map[string]any{"reason_codes": decision.ReasonCodes, "access_decision_id": decision.AccessDecisionID})
		return
	default:
		h.writeAuthzErr(w, domain.ErrAuthorizationDenied)
		return
	}
	if !acct.Tokenized() {
		writeError(w, http.StatusConflict, "not_tokenized",
			"this bank account was registered without tokenization enforced; no real account number is held by this service")
		return
	}
	if h.tokenizer == nil {
		h.log.Error("GetBankAccountNumber: tokenized account read with no tokenization service configured",
			zap.String("bank_account_id", acct.BankAccountID))
		writeError(w, http.StatusServiceUnavailable, "tokenization_not_configured", "tokenization service not configured")
		return
	}
	number, err := h.tokenizer.Detokenize(r.Context(), tokenization.Scope{
		TenantID:      acct.TenantID,
		PrincipalID:   principalID,
		LegalEntityID: acct.LegalEntityID,
		CorrelationID: r.Header.Get("X-Correlation-ID"),
	}, acct.AccountNumberToken)
	if err != nil {
		if errors.Is(err, tokenization.ErrDetokenizationDenied) {
			writeError(w, http.StatusForbidden, "detokenization_denied", "")
			return
		}
		h.log.Error("GetBankAccountNumber: detokenize failed", zap.String("bank_account_id", acct.BankAccountID), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "tokenization_service_unavailable", err.Error())
		return
	}
	if err := h.store.RecordBankAccountSensitiveRead(r.Context(), domain.SensitiveReadEvidence{
		TenantID: tenantID, LegalEntityID: acct.LegalEntityID, BankAccountID: acct.BankAccountID,
		PrincipalID: principalID, Purpose: purpose, AccessDecisionID: decision.AccessDecisionID,
		PrivilegedSessionID: sessionID, CorrelationID: r.Header.Get("X-Correlation-ID"),
	}); err != nil {
		h.log.Error("GetBankAccountNumber: the read could not be recorded — nothing revealed",
			zap.String("bank_account_id", acct.BankAccountID), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", "the read could not be recorded")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, accountNumberResponse{BankAccountID: acct.BankAccountID, AccountNumber: number, Tokenized: true})
}

// availableActionsResponse names which of this account's own existing
// transition guards (CanAmendMetadata etc., domain/types.go) currently
// evaluate true for its status — a direct, mechanical read of guards that
// already exist, not new business logic. The doc lists GetAvailableActions
// as a query with no elaborating prose anywhere; this is the only
// non-invented interpretation available.
type availableActionsResponse struct {
	BankAccountID string   `json:"bank_account_id"`
	AccountStatus string   `json:"account_status"`
	Actions       []string `json:"available_actions"`
}

func (h *Handler) GetAvailableActions(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	actions := []string{}
	if domain.CanAmendMetadata(acct.AccountStatus) {
		actions = append(actions, "amend-metadata")
	}
	if domain.CanChangeOperationalUse(acct.AccountStatus) {
		actions = append(actions, "change-operational-use")
	}
	if domain.CanSuspendAccount(acct.AccountStatus) {
		actions = append(actions, "suspend")
	}
	if domain.CanReactivateAccount(acct.AccountStatus) {
		actions = append(actions, "reactivate")
	}
	if domain.CanCloseAccount(acct.AccountStatus) {
		actions = append(actions, "close")
	}
	if domain.CanRotateAccountToken(acct.AccountStatus) {
		actions = append(actions, "rotate-token")
	}
	writeJSON(w, http.StatusOK, availableActionsResponse{BankAccountID: acct.BankAccountID, AccountStatus: acct.AccountStatus, Actions: actions})
}

// ListConnectionOptions handles GET
// /v1/treasury/accounts/{accountID}/connection-options — a thin, fail-
// closed read against banking-connector-svc's real BNK-02 connection
// records for this account. This service never owns connection data; see
// internal/clients/banking.go's own doc comment on why the route lives
// here rather than on banking-connector-svc despite that.
func (h *Handler) ListConnectionOptions(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if h.banking == nil {
		writeError(w, http.StatusServiceUnavailable, "banking_connector_not_configured", "banking-connector-svc integration is not configured")
		return
	}
	options, err := h.banking.ListConnectionOptions(r.Context(), acct.TenantID, acct.LegalEntityID, accountID, r.Header.Get("X-Correlation-ID"))
	if err != nil {
		h.log.Error("ListConnectionOptions: banking-connector-svc unavailable — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "banking_connector_unavailable", err.Error())
		return
	}
	if options == nil {
		options = []domain.ConnectionOption{}
	}
	writeJSON(w, http.StatusOK, options)
}

func (h *Handler) GetOwnershipEvidence(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionViewPositions); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	evidence, err := h.store.ListOwnershipEvidence(r.Context(), tenantID, accountID)
	if err != nil {
		h.log.Error("GetOwnershipEvidence: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_error", err.Error())
		return
	}
	if evidence == nil {
		evidence = []domain.OwnershipEvidence{}
	}
	writeJSON(w, http.StatusOK, evidence)
}

type amendMetadataRequest struct {
	AccountName    string `json:"account_name"`
	BranchRef      string `json:"branch_ref"`
	BankIdentifier string `json:"bank_identifier"`
	Country        string `json:"country"`
	AccountType    string `json:"account_type"`

	ExpectedVersion *int64 `json:"expected_version,omitempty"` // TR-18, or If-Match
}

// AmendBankAccountMetadata changes only the fields the request supplies;
// an omitted or empty field keeps its current value. bank_identifier is an
// account identifier, which migration 000003 lets change only through
// RotateAccountIdentifierToken (with a token_version bump), so a request
// that tries to change it here is refused with a pointer to rotate-token.
// Before, the store wrote every field as sent: an amend that left out
// bank_identifier tripped the identifier trigger and failed as a 503, and
// one that left out branch_ref, country or account_type blanked them.
func (h *Handler) AmendBankAccountMetadata(w http.ResponseWriter, r *http.Request) {
	var req amendMetadataRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := requireAccountVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if refuseStaleAccount(w, acct, expected) {
		return
	}
	if !domain.CanAmendMetadata(acct.AccountStatus) {
		writeError(w, http.StatusConflict, "invalid_transition", string(domain.ErrInvalidTransition))
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionAmendAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if req.BankIdentifier != "" && req.BankIdentifier != acct.BankIdentifier {
		writeError(w, http.StatusBadRequest, "identifier_change_requires_rotation",
			"bank_identifier is an account identifier; change it with POST /accounts/{accountID}/rotate-token")
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	updated, err := h.store.AmendBankAccountMetadata(r.Context(), domain.AmendBankAccountMetadataParams{
		BankAccountID: accountID, TenantID: tenantID, AccountName: req.AccountName, BranchRef: req.BranchRef,
		Country: req.Country, AccountType: req.AccountType, ActorPrincipalID: principalID,
		CorrelationID: r.Header.Get("X-Correlation-ID"), ExpectedVersion: expected,
	})
	if err != nil {
		h.writeBankAccountErr(w, err)
		return
	}
	writeAccount(w, http.StatusOK, updated)
}

type changeOperationalUseRequest struct {
	RequestedOperationalUse string `json:"requested_operational_use"`

	ExpectedVersion *int64 `json:"expected_version,omitempty"` // TR-18, or If-Match
}

func (h *Handler) ChangeOperationalUse(w http.ResponseWriter, r *http.Request) {
	var req changeOperationalUseRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := requireAccountVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if refuseStaleAccount(w, acct, expected) {
		return
	}
	if !domain.CanChangeOperationalUse(acct.AccountStatus) {
		writeError(w, http.StatusConflict, "invalid_transition", string(domain.ErrInvalidTransition))
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionAmendAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	updated, err := h.store.ChangeOperationalUse(r.Context(), domain.ChangeOperationalUseParams{
		BankAccountID: accountID, TenantID: tenantID, RequestedOperationalUse: req.RequestedOperationalUse, ActorPrincipalID: principalID,
		CorrelationID: r.Header.Get("X-Correlation-ID"), ExpectedVersion: expected,
	})
	if err != nil {
		h.writeBankAccountErr(w, err)
		return
	}
	writeAccount(w, http.StatusOK, updated)
}

type reasonRequest struct {
	Reason string `json:"reason"`

	ExpectedVersion *int64 `json:"expected_version,omitempty"` // TR-18, or If-Match
}

func (h *Handler) SuspendBankAccount(w http.ResponseWriter, r *http.Request) {
	var req reasonRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := requireAccountVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if refuseStaleAccount(w, acct, expected) {
		return
	}
	if !domain.CanSuspendAccount(acct.AccountStatus) {
		writeError(w, http.StatusConflict, "invalid_transition", string(domain.ErrInvalidTransition))
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionAmendAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	updated, err := h.store.SuspendBankAccount(r.Context(), domain.SuspendAccountParams{BankAccountID: accountID, TenantID: tenantID, Reason: req.Reason, ActorPrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID"), ExpectedVersion: expected})
	if err != nil {
		h.writeBankAccountErr(w, err)
		return
	}
	writeAccount(w, http.StatusOK, updated)
}

func (h *Handler) ReactivateBankAccount(w http.ResponseWriter, r *http.Request) {
	var req reasonRequest // only expected_version is read
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := requireAccountVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if refuseStaleAccount(w, acct, expected) {
		return
	}
	if !domain.CanReactivateAccount(acct.AccountStatus) {
		writeError(w, http.StatusConflict, "invalid_transition", string(domain.ErrInvalidTransition))
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionAmendAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	updated, err := h.store.ReactivateBankAccount(r.Context(), domain.ReactivateAccountParams{BankAccountID: accountID, TenantID: tenantID, ActorPrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID"), ExpectedVersion: expected})
	if err != nil {
		h.writeBankAccountErr(w, err)
		return
	}
	writeAccount(w, http.StatusOK, updated)
}

func (h *Handler) CloseBankAccount(w http.ResponseWriter, r *http.Request) {
	var req reasonRequest
	if err := decodeOptionalJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := requireAccountVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if refuseStaleAccount(w, acct, expected) {
		return
	}
	if !domain.CanCloseAccount(acct.AccountStatus) {
		writeError(w, http.StatusConflict, "invalid_transition", string(domain.ErrInvalidTransition))
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionCloseAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	updated, err := h.store.CloseBankAccount(r.Context(), domain.CloseAccountParams{BankAccountID: accountID, TenantID: tenantID, Reason: req.Reason, ActorPrincipalID: principalID, CorrelationID: r.Header.Get("X-Correlation-ID"), ExpectedVersion: expected})
	if err != nil {
		h.writeBankAccountErr(w, err)
		return
	}
	writeAccount(w, http.StatusOK, updated)
}

type rotateTokenRequest struct {
	NewMaskedAccountNumber string `json:"new_masked_account_number"`
	NewBankIdentifier      string `json:"new_bank_identifier"`

	// NewAccountNumber is the REAL new account number. Required, and used
	// instead of NewMaskedAccountNumber above, only when
	// TOKENIZATION_ENFORCED=true — same honest-contract reasoning as
	// RegisterBankAccountRequest.AccountNumber (handler.go). While
	// tokenization is not enforced it may be sent instead of
	// NewMaskedAccountNumber: the masked form is derived from it and the
	// value itself is dropped (TR-13).
	NewAccountNumber string `json:"new_account_number,omitempty"`

	ExpectedVersion *int64 `json:"expected_version,omitempty"` // TR-18, or If-Match
}

// maskedWithoutTokenization is the masked account number to store while
// tokenization is not enforced (TR-13; BNK-01 "sensitive values are never
// exposed in ordinary list/log/search APIs"). A real number, when sent, is
// masked here and never stored; a caller's masked value is accepted only in
// the masked form (domain.IsMaskedAccountNumber). ok is false for anything
// else: it could be a real number.
func maskedWithoutTokenization(accountNumber, masked string) (string, bool) {
	if raw := strings.TrimSpace(accountNumber); raw != "" {
		return domain.MaskAccountNumber(raw), true
	}
	masked = strings.TrimSpace(masked)
	if masked == "" || domain.IsMaskedAccountNumber(masked) {
		return masked, true
	}
	return "", false
}

// writeNotMasked is the 400 for a masked account number that is not masked.
func writeNotMasked(w http.ResponseWriter, field string) {
	writeError(w, http.StatusBadRequest, "account_number_not_masked",
		field+" must be masked: \"*\" characters followed by at most the last 4 characters (for example ****1234)")
}

func (h *Handler) RotateAccountIdentifierToken(w http.ResponseWriter, r *http.Request) {
	var req rotateTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return
	}
	if h.tokenizationEnforced {
		if req.NewAccountNumber == "" {
			writeError(w, http.StatusBadRequest, "missing_field", "new_account_number is required when tokenization is enforced")
			return
		}
	} else if strings.TrimSpace(req.NewMaskedAccountNumber) == "" && strings.TrimSpace(req.NewAccountNumber) == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "new_masked_account_number is required")
		return
	} else if _, ok := maskedWithoutTokenization(req.NewAccountNumber, req.NewMaskedAccountNumber); !ok {
		writeNotMasked(w, "new_masked_account_number")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	expected, ok := requireAccountVersion(w, r, req.ExpectedVersion)
	if !ok {
		return
	}
	accountID := chi.URLParam(r, "accountID")
	acct, ok := h.fetchAccountForAuth(w, r, accountID)
	if !ok {
		return
	}
	if refuseStaleAccount(w, acct, expected) {
		return
	}
	if !domain.CanRotateAccountToken(acct.AccountStatus) {
		writeError(w, http.StatusConflict, "invalid_transition", string(domain.ErrInvalidTransition))
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, acct.LegalEntityID, actionAmendAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	newBankIdentifier := req.NewBankIdentifier
	if newBankIdentifier == "" {
		newBankIdentifier = acct.BankIdentifier
	}

	// Same real masking/tokenization treatment as RegisterBankAccount
	// (handler.go): while TOKENIZATION_ENFORCED is false the new masked
	// value is maskedWithoutTokenization's (TR-13); when
	// enforced, the REAL new value is tokenized via key-management-svc and
	// the stored masked form is derived from it server-side. acct's own
	// LegalEntityID (already fetched above, never the caller's) scopes the
	// vault call.
	newMaskedAccountNumber, _ := maskedWithoutTokenization(req.NewAccountNumber, req.NewMaskedAccountNumber) // validated above
	var newAccountNumberToken string
	if h.tokenizationEnforced {
		if h.tokenizer == nil {
			h.log.Error("RotateAccountIdentifierToken: tokenization enforced but no tokenizer configured")
			writeError(w, http.StatusServiceUnavailable, "tokenization_not_configured", "tokenization service not configured")
			return
		}
		token, err := h.tokenizer.Tokenize(r.Context(), tokenization.Scope{
			TenantID:      acct.TenantID,
			PrincipalID:   principalID,
			LegalEntityID: acct.LegalEntityID,
			CorrelationID: r.Header.Get("X-Correlation-ID"),
		}, tokenization.ClassificationRestricted, req.NewAccountNumber)
		if err != nil {
			h.log.Error("RotateAccountIdentifierToken: tokenize account number failed", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "tokenization_service_unavailable", "tokenization service unavailable")
			return
		}
		newMaskedAccountNumber = domain.MaskAccountNumber(req.NewAccountNumber)
		newAccountNumberToken = token
	}

	tenantID := svcmiddleware.TenantFromContext(r.Context())
	updated, err := h.store.RotateAccountIdentifierToken(r.Context(), domain.RotateAccountTokenParams{
		BankAccountID: accountID, TenantID: tenantID, NewMaskedAccountNumber: newMaskedAccountNumber,
		NewBankIdentifier: newBankIdentifier, ActorPrincipalID: principalID,
		CorrelationID:         r.Header.Get("X-Correlation-ID"),
		NewAccountNumberToken: newAccountNumberToken,
		ExpectedVersion:       expected,
	})
	if err != nil {
		h.writeBankAccountErr(w, err)
		return
	}
	writeAccount(w, http.StatusOK, updated)
}
