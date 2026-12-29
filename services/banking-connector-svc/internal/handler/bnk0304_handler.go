// BNK-03 Statement Ingestion + BNK-04 Transaction Normalization's own
// HTTP surface, added to this service's existing /v1/banking routes.
package handler

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/documentvault"
	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

const (
	BANKING_STATEMENT_VALIDATE        = "BANKING_STATEMENT_VALIDATE"
	BANKING_TRANSACTION_NORMALIZE     = "BANKING_TRANSACTION_NORMALIZE"
	BANKING_MAPPING_EXCEPTION_APPROVE = "BANKING_MAPPING_EXCEPTION_APPROVE"
	BANKING_MAPPING_MANAGE            = "BANKING_MAPPING_MANAGE"

	// BANK_TRANSACTION_READ is the spec's own BNK-04 read permission (table
	// 24: "bank.transaction.read"), registered in access-control-svc's
	// permission taxonomy by its migration 000022.
	BANK_TRANSACTION_READ = "bank.transaction.read"
)

// BNK0304Handler embeds *Handler — same "separate registration function"
// pattern used for every other capability added to an existing service in
// this build.
type BNK0304Handler struct {
	*Handler
	bnk0304Store store.BNK0304Store
	// documentVault stores a statement's original raw file and returns a
	// retrievable reference (SPEC_DEVIATIONS.md A10). Nil disables raw file
	// storage: IngestStatement then behaves exactly as it did before, which
	// is what every existing caller (sending no raw file) already gets.
	documentVault documentvault.Client
}

// RegisterBNK0304Routes mounts BNK-03/04's routes on r. Called separately
// from RegisterRoutes in cmd/server/main.go. The document-vault client is
// optional: callers that do not store raw files pass none.
func RegisterBNK0304Routes(r chi.Router, h *Handler, bnk0304Store store.BNK0304Store, vaults ...documentvault.Client) {
	var documentVault documentvault.Client
	if len(vaults) > 0 {
		documentVault = vaults[0]
	}
	bh := &BNK0304Handler{Handler: h, bnk0304Store: bnk0304Store, documentVault: documentVault}
	// Full paths, not r.Route(...): a Route on /v1/banking/statements shadowed
	// the legacy POST /v1/banking/statements registered by RegisterRoutes.
	r.Post("/v1/banking/statements/ingest", bh.IngestStatement)
	r.Post("/v1/banking/statements/{id}/validate", bh.ValidateStatement)
	r.Post("/v1/banking/statements/{id}/accept", bh.AcceptStatement)
	r.Post("/v1/banking/statements/{id}/quarantine", bh.QuarantineStatement)
	r.Post("/v1/banking/statements/{id}/reprocess", bh.ReprocessQuarantinedStatement)
	r.Post("/v1/banking/transactions/normalize", bh.NormalizeTransaction)
	r.Post("/v1/banking/transactions/{id}/re-normalize", bh.ReNormalizeTransaction)
	r.Post("/v1/banking/transactions/quarantine", bh.QuarantineTransaction)
	r.Post("/v1/banking/transaction-mappings", bh.CreateTransactionMapping)
	// Full paths, not r.Route("/v1/banking/canonical-transactions", ...), for
	// the same route-shadowing reason as RegisterRoutes.
	r.Get("/v1/banking/canonical-transactions", bh.ListCanonicalTransactions)
	r.Get("/v1/banking/canonical-transactions/{id}", bh.GetCanonicalTransaction)
	r.Get("/v1/banking/canonical-transactions/{id}/raw-lineage", bh.GetRawLineage)
	r.Get("/v1/banking/canonical-transactions/{id}/normalization-version", bh.GetNormalizationVersion)
	r.Get("/v1/banking/mapping-exceptions", bh.ListMappingExceptions)
	r.Post("/v1/banking/mapping-exceptions/{id}/approve", bh.ApproveMappingException)
}

// requireLegalEntityAuthz resolves the connection owning a statement (via
// its connection_id) and enforces authz against that connection's legal
// entity — statements have no legal_entity_id of their own, so this is
// the same authority boundary CreateConnection/IngestStatement already
// use elsewhere in this handler package.
func (h *BNK0304Handler) requireLegalEntityAuthz(w http.ResponseWriter, r *http.Request, connectionID, action string) (principalID string, ok bool) {
	conn, err := h.store.GetConnectionByID(r.Context(), connectionID)
	if err != nil {
		if errors.Is(err, domain.ErrConnectionNotFound) {
			writeErrorCode(w, http.StatusNotFound, "connection_not_found", "bank connection not found")
			return "", false
		}
		h.logger.Error("requireLegalEntityAuthz: store unavailable", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to load bank connection")
		return "", false
	}
	principalID, ok = h.requirePrincipal(w, r)
	if !ok {
		return "", false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, conn.LegalEntityID, action); err != nil {
		h.writeAuthzErr(w, err)
		return "", false
	}
	return principalID, true
}

func (h *BNK0304Handler) writeStatementErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrStatementNotFound):
		writeErrorCode(w, http.StatusNotFound, "statement_not_found", "bank statement not found")
	case errors.Is(err, domain.ErrInvalidStatementTransition):
		writeErrorCode(w, http.StatusConflict, "invalid_transition", "bank statement is not in a state that permits this action")
	default:
		h.logger.Error("bank statement operation failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "bank statement operation failed")
	}
}

func (h *BNK0304Handler) writeTransactionErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrTransactionNotFound):
		writeErrorCode(w, http.StatusNotFound, "transaction_not_found", "canonical transaction not found")
	case errors.Is(err, domain.ErrInvalidTransactionTransition):
		writeErrorCode(w, http.StatusConflict, "invalid_transition", "canonical transaction is not in a state that permits this action")
	case errors.Is(err, domain.ErrMappingExceptionNotFound):
		writeErrorCode(w, http.StatusNotFound, "mapping_exception_not_found", "mapping exception not found")
	case errors.Is(err, domain.ErrMappingExceptionNotOpen):
		writeErrorCode(w, http.StatusConflict, "mapping_exception_not_open", "mapping exception is not OPEN")
	case errors.Is(err, domain.ErrMappingExceptionSelfApproval):
		writeErrorCode(w, http.StatusForbidden, "self_approval_forbidden", "the principal who raised this exception cannot approve it")
	case errors.Is(err, domain.ErrStatementLineNotFound):
		writeErrorCode(w, http.StatusNotFound, "statement_line_not_found", "statement line not found")
	case errors.Is(err, domain.ErrTransactionEvidenceMismatch):
		writeErrorCode(w, http.StatusUnprocessableEntity, "transaction_evidence_mismatch", "transaction date, amount or currency does not match the statement line")
	case errors.Is(err, domain.ErrMappingAlreadyExists):
		writeErrorCode(w, http.StatusConflict, "mapping_already_exists", "a mapping for this bank_code already exists for this tenant")
	default:
		h.logger.Error("bank transaction operation failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "bank transaction operation failed")
	}
}

// IngestStatement handles POST /v1/banking/statements/ingest — BNK-03's
// real entry point. Idempotent on (connection_id, content_hash): a
// re-uploaded statement returns the original import, never a duplicate.
func (h *BNK0304Handler) IngestStatement(w http.ResponseWriter, r *http.Request) {
	var req domain.IngestStatementLinesRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.ConnectionID == "" || req.ContentHash == "" || len(req.Lines) == 0 {
		writeError(w, http.StatusBadRequest, "connection_id, content_hash and at least one line are required")
		return
	}
	// A value date is optional per line, but one given must be a calendar date (TR-05c1). Checked before
	// authorization and before any raw file is stored, so a malformed statement leaves nothing behind.
	if err := domain.ValidateLineValueDates(req.Lines); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_value_date", err.Error())
		return
	}
	principalID, ok := h.requireLegalEntityAuthz(w, r, req.ConnectionID, BANKING_STATEMENT_INGEST)
	if !ok {
		return
	}
	tenantID := middleware.GetTenantID(r.Context())
	correlationID := r.Header.Get("X-Correlation-ID")

	// Raw file, optional (SPEC_DEVIATIONS.md A10). Stored before the
	// statement header/lines are written, same order CreateDocument itself
	// uses for its own blob — if the vault is unreachable or refuses the
	// upload, ingestion fails closed rather than accepting evidence it
	// could not actually retain the source file for.
	if req.RawFileContentBase64 != "" {
		if h.documentVault == nil {
			h.logger.Error("IngestStatement: raw file attached but no document-vault-svc client is configured")
			writeError(w, http.StatusServiceUnavailable, "raw_file_storage_unavailable")
			return
		}
		conn, err := h.store.GetConnectionByID(r.Context(), req.ConnectionID)
		if err != nil {
			h.logger.Error("IngestStatement: failed to resolve connection for raw file upload", zap.Error(err))
			writeError(w, http.StatusInternalServerError, "failed to ingest bank statement")
			return
		}
		content, err := base64.StdEncoding.DecodeString(req.RawFileContentBase64)
		if err != nil {
			writeErrorCode(w, http.StatusBadRequest, "invalid_raw_file", "invalid raw_file_content_base64")
			return
		}
		title := req.RawFileName
		if title == "" {
			title = "bank-statement-" + req.ConnectionID + "-" + req.StatementDate.Format("2006-01-02")
		}
		contentType := req.RawFileContentType
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		ref, err := h.documentVault.StoreRawStatement(r.Context(), r, tenantID, conn.LegalEntityID, principalID, title, contentType, content)
		if err != nil {
			h.logger.Error("IngestStatement: failed to store raw statement file in document-vault-svc", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "raw_file_storage_unavailable")
			return
		}
		req.RawFileDocumentID = ref.DocumentID
		req.RawFileChecksumSHA256 = ref.ChecksumSHA256
	}

	result, err := h.bnk0304Store.IngestStatement(r.Context(), tenantID, req, principalID, correlationID)
	if errors.Is(err, domain.ErrInvalidValueDate) {
		writeErrorCode(w, http.StatusBadRequest, "invalid_value_date", err.Error())
		return
	}
	if err != nil {
		h.logger.Error("IngestStatement failed", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "failed to ingest bank statement")
		return
	}
	status := http.StatusOK
	if result.Created {
		status = http.StatusCreated
	}
	writeJSON(w, status, result)
}

func (h *BNK0304Handler) statementIDAndTenant(r *http.Request) (statementID, tenantID string) {
	return chi.URLParam(r, "id"), middleware.GetTenantID(r.Context())
}

func (h *BNK0304Handler) ValidateStatement(w http.ResponseWriter, r *http.Request) {
	id, tenantID := h.statementIDAndTenant(r)
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	// BR-01b: the account currency's minor units on the statement date, from
	// currency-registry-svc, resolved before the validating transaction (a
	// statement's currency and date are immutable). The state is checked first
	// so a statement that can't be validated never waits on the registry.
	sc, err := h.bnk0304Store.StatementCurrencyContext(r.Context(), tenantID, id)
	if err != nil {
		h.writeStatementErr(w, err)
		return
	}
	if !domain.CanValidateStatement(sc.Status) {
		h.writeStatementErr(w, domain.ErrInvalidStatementTransition)
		return
	}
	if h.currency == nil {
		h.logger.Error("ValidateStatement: currency registry not configured; failing closed")
		writeErrorCode(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "currency registry unavailable; the statement was not validated")
		return
	}
	rule, err := h.currency.Rule(r.Context(), sc.Currency, sc.StatementDate)
	if err != nil {
		// Never quarantine a good statement because of an outage: it stays
		// RECEIVED and validation is retried.
		h.logger.Warn("ValidateStatement: currency registry unavailable", zap.String("currency", sc.Currency), zap.Error(err))
		writeErrorCode(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "currency registry unavailable; the statement was not validated")
		return
	}
	if err := h.bnk0304Store.ValidateStatement(r.Context(), tenantID, id, principalID, r.Header.Get("X-Correlation-ID"), rule); err != nil {
		if errors.Is(err, domain.ErrStatementBalanceMismatch) || errors.Is(err, domain.ErrStatementCurrencyInvalid) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"statement_id": id, "status": domain.StatementQuarantine, "reason": err.Error()})
			return
		}
		h.writeStatementErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"statement_id": id, "status": domain.StatementValidating})
}

func (h *BNK0304Handler) AcceptStatement(w http.ResponseWriter, r *http.Request) {
	id, tenantID := h.statementIDAndTenant(r)
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.bnk0304Store.AcceptStatement(r.Context(), tenantID, id, principalID, r.Header.Get("X-Correlation-ID")); err != nil {
		h.writeStatementErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"statement_id": id, "status": domain.StatementAccepted})
}

func (h *BNK0304Handler) QuarantineStatement(w http.ResponseWriter, r *http.Request) {
	id, tenantID := h.statementIDAndTenant(r)
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	var req reasonBody
	_ = json.NewDecoder(r.Body).Decode(&req)
	if err := h.bnk0304Store.QuarantineStatement(r.Context(), tenantID, id, req.Reason, principalID, r.Header.Get("X-Correlation-ID")); err != nil {
		h.writeStatementErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"statement_id": id, "status": domain.StatementQuarantine})
}

func (h *BNK0304Handler) ReprocessQuarantinedStatement(w http.ResponseWriter, r *http.Request) {
	id, tenantID := h.statementIDAndTenant(r)
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if err := h.bnk0304Store.ReprocessQuarantinedStatement(r.Context(), tenantID, id); err != nil {
		h.writeStatementErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"statement_id": id, "status": domain.StatementReceived})
}

func (h *BNK0304Handler) NormalizeTransaction(w http.ResponseWriter, r *http.Request) {
	var req domain.NormalizeTransactionParams
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.StatementLineID == "" {
		writeError(w, http.StatusBadRequest, "statement_line_id is required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	req.TenantID = middleware.GetTenantID(r.Context())
	req.ActorPrincipalID = principalID
	req.CorrelationID = r.Header.Get("X-Correlation-ID")
	result, err := h.bnk0304Store.NormalizeTransaction(r.Context(), req)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	if result.Transaction != nil {
		writeJSON(w, http.StatusCreated, result)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *BNK0304Handler) ReNormalizeTransaction(w http.ResponseWriter, r *http.Request) {
	var req domain.ReNormalizeTransactionParams
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	req.PriorTransactionID = chi.URLParam(r, "id")
	req.TenantID = middleware.GetTenantID(r.Context())
	req.ActorPrincipalID = principalID
	req.CorrelationID = r.Header.Get("X-Correlation-ID")
	txn, err := h.bnk0304Store.ReNormalizeTransaction(r.Context(), req)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, txn)
}

func (h *BNK0304Handler) QuarantineTransaction(w http.ResponseWriter, r *http.Request) {
	var req domain.QuarantineTransactionParams
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.StatementLineID == "" || req.Reason == "" {
		writeError(w, http.StatusBadRequest, "statement_line_id and reason are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	req.TenantID = middleware.GetTenantID(r.Context())
	req.ActorPrincipalID = principalID
	req.CorrelationID = r.Header.Get("X-Correlation-ID")
	exc, err := h.bnk0304Store.QuarantineTransaction(r.Context(), req)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, exc)
}

// ApproveMappingException is BNK-04's maker-checker resolution — the
// approving principal must differ from whoever raised the exception,
// enforced at the store layer (domain.ErrMappingExceptionSelfApproval),
// not just checked here. Authorized for the legal entity that owns the
// exception's statement line (line -> statement -> connection): approving
// creates that entity's canonical transaction, so the decision is the
// entity's. It used to be asked with an empty legal entity.

func (h *BNK0304Handler) ApproveMappingException(w http.ResponseWriter, r *http.Request) {
	var req domain.ApproveMappingExceptionParams
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	req.ExceptionID = chi.URLParam(r, "id")
	req.TenantID = middleware.GetTenantID(r.Context())
	req.ApproverPrincipalID = principalID
	req.CorrelationID = r.Header.Get("X-Correlation-ID")
	legalEntityID, err := h.bnk0304Store.MappingExceptionLegalEntity(r.Context(), req.TenantID, req.ExceptionID)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, BANKING_MAPPING_EXCEPTION_APPROVE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	txn, err := h.bnk0304Store.ApproveMappingException(r.Context(), req)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, txn)
}

// CreateTransactionMapping handles POST /v1/banking/transaction-mappings —
// the operational entry point that populates the dictionary
// NormalizeTransaction resolves categories against. Authorized as a
// platform-level action (empty legal_entity_id), the same posture as
// ApproveMappingException: maintaining this dictionary is a shared
// ops/finance control activity, not a legal-entity-scoped business
// operation.
func (h *BNK0304Handler) CreateTransactionMapping(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateTransactionMappingParams
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request_body", "invalid request body")
		return
	}
	if req.BankCode == "" || req.Category == "" {
		writeError(w, http.StatusBadRequest, "bank_code and category are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	req.TenantID = middleware.GetTenantID(r.Context())
	req.ActorPrincipalID = principalID
	if err := h.authz.CheckAllowed(r.Context(), principalID, "", BANKING_MAPPING_MANAGE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	m, err := h.bnk0304Store.CreateTransactionMapping(r.Context(), req)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

func (h *BNK0304Handler) GetCanonicalTransaction(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenantID := middleware.GetTenantID(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	// 404 for a missing or foreign transaction before authorization is asked;
	// then the read is authorized for the owning connection's legal entity.
	legalEntityID, err := h.bnk0304Store.TransactionLegalEntity(r.Context(), tenantID, id)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, BANKING_TRANSACTION_READ); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	txn, err := h.bnk0304Store.GetCanonicalTransaction(r.Context(), tenantID, id)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, txn)
}

// listTransactionsParams are ListTransactions' accepted query parameters. Any
// other is refused, as on the control-population route: a filter misspelled
// by a caller must not silently widen the result.
var listTransactionsParams = map[string]bool{
	"legal_entity_id": true, "bank_account_id": true, "currency": true,
	"transaction_date_from": true, "transaction_date_to": true, "limit": true, "cursor": true,
}

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// ListCanonicalTransactions is BNK-04 ListTransactions:
//
//	GET /v1/banking/canonical-transactions?legal_entity_id=…[&bank_account_id=…]
//	    [&currency=…][&transaction_date_from=YYYY-MM-DD][&transaction_date_to=YYYY-MM-DD]
//	    [&limit=…][&cursor=…]
//
// NORMALIZED transactions only, of one legal entity, scoped to the request's
// tenant by row-level security. Dates are inclusive UTC calendar days on
// transaction_date. Authorized as bank.transaction.read on the legal entity —
// a real authorization-svc decision, not just a principal header.
//
// Pagination follows the control-population route: limit defaults to 1000
// and is capped at 5000; next_cursor is present exactly when more rows
// exist, so a full page is never indistinguishable from the end of the
// result.
func (h *BNK0304Handler) ListCanonicalTransactions(w http.ResponseWriter, r *http.Request) {
	tenantID := middleware.GetTenantID(r.Context())
	if tenantID == "" {
		writeError(w, http.StatusUnauthorized, "missing_tenant_scope")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}

	query := r.URL.Query()
	for k, v := range query {
		if !listTransactionsParams[k] {
			writeErrorCode(w, http.StatusBadRequest, "unknown_query_parameter", "unknown query parameter: "+k)
			return
		}
		if len(v) != 1 {
			writeErrorCode(w, http.StatusBadRequest, "duplicate_query_parameter", "query parameter must appear once: "+k)
			return
		}
	}

	q := domain.ListTransactionsQuery{Limit: controlDefaultLimit}
	q.LegalEntityID = query.Get("legal_entity_id")
	if q.LegalEntityID == "" {
		writeError(w, http.StatusBadRequest, "legal_entity_id is required")
		return
	}
	if !idPattern.MatchString(q.LegalEntityID) {
		writeError(w, http.StatusBadRequest, "legal_entity_id is invalid")
		return
	}
	if query.Has("bank_account_id") {
		q.BankAccountID = query.Get("bank_account_id")
		if !idPattern.MatchString(q.BankAccountID) {
			writeError(w, http.StatusBadRequest, "bank_account_id is invalid")
			return
		}
	}
	if query.Has("currency") {
		q.Currency = query.Get("currency")
		if !currencyPattern.MatchString(q.Currency) {
			writeError(w, http.StatusBadRequest, "currency must be a three-letter upper-case ISO 4217 code")
			return
		}
	}
	for _, f := range []struct {
		param string
		into  **time.Time
		next  bool // the exclusive upper bound is the day after
	}{{"transaction_date_from", &q.From, false}, {"transaction_date_to", &q.ToExclusive, true}} {
		if !query.Has(f.param) {
			continue
		}
		raw := query.Get(f.param)
		d, err := time.Parse("2006-01-02", raw)
		if err != nil || len(raw) != 10 {
			writeError(w, http.StatusBadRequest, f.param+" must be YYYY-MM-DD")
			return
		}
		if f.next {
			d = d.AddDate(0, 0, 1)
		}
		*f.into = &d
	}
	if q.From != nil && q.ToExclusive != nil && !q.From.Before(*q.ToExclusive) {
		writeError(w, http.StatusBadRequest, "transaction_date_from must not be after transaction_date_to")
		return
	}
	if query.Has("limit") {
		n, err := strconv.Atoi(query.Get("limit"))
		if err != nil || n < 1 {
			writeErrorCode(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
			return
		}
		q.Limit = n
		if q.Limit > controlMaxLimit {
			q.Limit = controlMaxLimit
		}
	}
	if query.Has("cursor") {
		raw, err := base64.RawURLEncoding.DecodeString(query.Get("cursor"))
		if err != nil || len(raw) == 0 || len(raw) > 128 || !utf8.Valid(raw) {
			writeErrorCode(w, http.StatusBadRequest, "invalid_cursor", "cursor is invalid")
			return
		}
		q.AfterTransactionID = string(raw)
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, q.LegalEntityID, BANK_TRANSACTION_READ); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	page, err := h.bnk0304Store.ListCanonicalTransactions(r.Context(), q)
	if err != nil {
		h.logger.Error("ListCanonicalTransactions: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "failed to list canonical transactions")
		return
	}
	if page.NextCursor != "" {
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(page.NextCursor))
	}
	writeJSON(w, http.StatusOK, page)
}

// GetRawLineage handles GET /v1/banking/canonical-transactions/{id}/raw-lineage
// (BNK-04 GetRawLineage, table 23/25). The legal entity isn't known until the
// row is loaded, so this loads first (under RLS/tenant isolation) and only
// then checks bank.transaction.read on the legal entity it resolves to — the
// same real authorization-svc decision ListCanonicalTransactions already
// makes (A20), not just a principal check.
func (h *BNK0304Handler) GetRawLineage(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenantID := middleware.GetTenantID(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	lineage, err := h.bnk0304Store.GetRawLineage(r.Context(), tenantID, id)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, lineage.LegalEntityID, BANK_TRANSACTION_READ); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, lineage)
}

// GetNormalizationVersion handles
// GET /v1/banking/canonical-transactions/{id}/normalization-version
// (BNK-04 GetNormalizationVersion, table 23/25). Same load-then-authorize
// order as GetRawLineage, and the same bank.transaction.read decision.
func (h *BNK0304Handler) GetNormalizationVersion(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	tenantID := middleware.GetTenantID(r.Context())
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	v, err := h.bnk0304Store.GetNormalizationVersion(r.Context(), tenantID, id)
	if err != nil {
		h.writeTransactionErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, v.LegalEntityID, BANK_TRANSACTION_READ); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

var listMappingExceptionsParams = map[string]bool{"status": true, "limit": true, "cursor": true}
var mappingExceptionStatuses = map[string]bool{"OPEN": true, "APPROVED": true, "REJECTED": true}

// ListMappingExceptions handles GET /v1/banking/mapping-exceptions (BNK-04
// ListNormalizationExceptions, table 23). Authorized as a platform-level
// action (empty legal_entity_id) with mapping.exception.approve — the same
// posture ApproveMappingException and CreateTransactionMapping already use:
// this is a shared ops/finance control queue, not a legal-entity-scoped
// business read, and table 24 names no separate read permission for it.
func (h *BNK0304Handler) ListMappingExceptions(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	query := r.URL.Query()
	for k, v := range query {
		if !listMappingExceptionsParams[k] {
			writeErrorCode(w, http.StatusBadRequest, "unknown_query_parameter", "unknown query parameter: "+k)
			return
		}
		if len(v) != 1 {
			writeErrorCode(w, http.StatusBadRequest, "duplicate_query_parameter", "query parameter must appear once: "+k)
			return
		}
	}
	q := domain.ListMappingExceptionsQuery{Limit: controlDefaultLimit}
	if query.Has("status") {
		q.Status = query.Get("status")
		if !mappingExceptionStatuses[q.Status] {
			writeError(w, http.StatusBadRequest, "status must be one of OPEN, APPROVED, REJECTED")
			return
		}
	}
	if query.Has("limit") {
		n, err := strconv.Atoi(query.Get("limit"))
		if err != nil || n < 1 {
			writeErrorCode(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
			return
		}
		q.Limit = n
		if q.Limit > controlMaxLimit {
			q.Limit = controlMaxLimit
		}
	}
	if query.Has("cursor") {
		raw, err := base64.RawURLEncoding.DecodeString(query.Get("cursor"))
		if err != nil || len(raw) == 0 || len(raw) > 128 || !utf8.Valid(raw) {
			writeErrorCode(w, http.StatusBadRequest, "invalid_cursor", "cursor is invalid")
			return
		}
		q.AfterExceptionID = string(raw)
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, "", BANKING_MAPPING_EXCEPTION_APPROVE); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	page, err := h.bnk0304Store.ListMappingExceptions(r.Context(), q)
	if err != nil {
		h.logger.Error("ListMappingExceptions: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "failed to list mapping exceptions")
		return
	}
	if page.NextCursor != "" {
		page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(page.NextCursor))
	}
	writeJSON(w, http.StatusOK, page)
}
