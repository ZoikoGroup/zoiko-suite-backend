// Package handler exposes bank-reconciliation-svc's REST API.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"
	"zoiko.io/bank-reconciliation-svc/internal/identity"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/accountregistry"
	"zoiko.io/bank-reconciliation-svc/internal/banking"
	"zoiko.io/bank-reconciliation-svc/internal/bankpop"
	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/close"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/ledger"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
	"zoiko.io/bank-reconciliation-svc/internal/problem"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// Store is the persistence contract the handler depends on.
type Store interface {
	CreateStatementLine(ctx context.Context, l *domain.StatementLine, actorID string) (created bool, err error)
	GetStatementLine(ctx context.Context, statementLineID string) (*domain.StatementLine, error)
	ListStatementLines(ctx context.Context, filter domain.ListStatementLinesFilter) ([]domain.StatementLine, error)
	MatchStatementLine(ctx context.Context, tenantID, statementLineID, journalID, actorPrincipalID string) error
	FlagException(ctx context.Context, tenantID, statementLineID, reason, actorPrincipalID string) error
	UnmatchWithReason(ctx context.Context, tenantID, statementLineID, reason, actorPrincipalID string) error
	CountUnmatched(ctx context.Context, tenantID, bankAccountID, statementDate string) (int, error)
	CountMatched(ctx context.Context, tenantID, bankAccountID, statementDate string) (int, error)
	StatementLegalEntities(ctx context.Context, tenantID, bankAccountID, statementDate string) ([]string, error)

	// BNK-05 maker-checker manual matching + certificates.
	ProposeMatch(ctx context.Context, tenantID, statementLineID, journalID, proposedByPrincipalID string) error
	// ProposeMultiMatch is ProposeMatch's many-to-one form (A2b part 2):
	// allocations are already verified against general-ledger-svc by the
	// caller before this is reached.
	ProposeMultiMatch(ctx context.Context, tenantID, statementLineID string, allocations []domain.JournalAllocation, proposedByPrincipalID string) error
	ConfirmMatch(ctx context.Context, tenantID, statementLineID, confirmingPrincipalID string) (*domain.StatementLine, error)
	RejectProposedMatch(ctx context.Context, tenantID, statementLineID, reason, actorPrincipalID string) error
	CertifyStatement(ctx context.Context, tenantID, legalEntityID, bankAccountID, statementDate, certifiedByPrincipalID, correlationID string, matchedLineCount int) (*domain.ReconciliationCertificate, bool, error)
	MatchStatementLineWithCanonical(ctx context.Context, tenantID, statementLineID, transactionID, actorPrincipalID string) error
	ProposeMatchWithCanonical(ctx context.Context, tenantID, statementLineID, transactionID, proposedByPrincipalID string) error

	// Reconciliation run lifecycle (BNK-05 backlog).
	StartRun(ctx context.Context, tenantID string, req domain.StartRunRequest, principalID string) (*domain.ReconciliationRun, bool, error)
	GetRun(ctx context.Context, tenantID, runID string) (*domain.ReconciliationRun, error)
	PeriodReconciliationStatus(ctx context.Context, tenantID, legalEntityID, periodStart, periodEnd string) ([]domain.AccountReconciliationStatus, error)
	FreezePopulation(ctx context.Context, tenantID, runID, principalID, correlationID string, book *domain.BookPopulation, bank *domain.BankPopulation) (*domain.ReconciliationPopulation, bool, error)
	ResolveRunCashAccount(ctx context.Context, tenantID, runID string) (string, error)

	// BR-11a bank-account-to-entity registry.
	GetBankAccountScope(ctx context.Context, tenantID, bankAccountID string) (*domain.BankAccountScope, error)
	VerifyBankAccountScope(ctx context.Context, tenantID, bankAccountID, legalEntityID string) error

	// BR-02c reconciling items.
	DeclareReconcilingItem(ctx context.Context, tenantID, runID, principalID string, req domain.DeclareReconcilingItemRequest) (*domain.ReconcilingItem, bool, error)
	DecideReconcilingItem(ctx context.Context, tenantID, itemID, principalID string, approve bool, reason string) (*domain.ReconcilingItem, error)
	GetReconcilingItem(ctx context.Context, tenantID, itemID string) (*domain.ReconcilingItem, error)
	// BR-03a: BankMatchGroup reads (GetMatch).
	GetMatchGroup(ctx context.Context, tenantID, matchGroupID string) (*domain.MatchGroup, error)
	ListMatchGroups(ctx context.Context, tenantID string, f domain.MatchGroupFilter) ([]domain.MatchGroup, error)
	// BR-03b1: multi-line groups, proposed, confirmed, rejected and reversed as a whole.
	ProposeMatchGroup(ctx context.Context, tenantID string, lineIDs []string, refs []domain.MatchGroupRef, proposedBy string) (*domain.MatchGroup, error)
	ConfirmMatchGroup(ctx context.Context, tenantID, groupID, actorID string) (*domain.MatchGroup, error)
	RejectMatchGroup(ctx context.Context, tenantID, groupID, actorID, reason string) (*domain.MatchGroup, error)
	ReverseMatchGroup(ctx context.Context, tenantID, groupID, actorID, reason string) (*domain.MatchGroup, error)
	ListReconcilingItems(ctx context.Context, tenantID string, f domain.ReconcilingItemFilter) ([]domain.ReconcilingItem, error)
	GetPopulation(ctx context.Context, tenantID, populationID string) (*domain.ReconciliationPopulation, error)
	// BR-02b: the run's balance proof as it stands now.
	GetBalanceProof(ctx context.Context, tenantID, runID string) (*domain.BalanceProof, error)
	// BR-17e: the stored evidence a run's certificate was issued on.
	GetCertificateManifest(ctx context.Context, tenantID, runID string) (*domain.CertificateManifest, error)
	GetCertificationAttestation(ctx context.Context, tenantID, runID string) (*domain.CertificationAttestation, error)
	// BR-13: the completed record of an Idempotency-Key claim, or nil (ZS-API-001 §9.1).
	RecordCommandResult(ctx context.Context, tenantID string, c domain.IdempotencyClaim, status int, result any) error
	LookupCommand(ctx context.Context, tenantID string, c domain.IdempotencyClaim) (*domain.CommandRecord, error)
	AdvanceRunStatus(ctx context.Context, tenantID, runID string, from, to domain.ReconciliationRunStatus) error
	BindPolicy(ctx context.Context, tenantID, runID, policyID string) (*domain.ReconciliationRun, error)
	CertifyRun(ctx context.Context, tenantID, runID, certifierPrincipalID, correlationID string) (*domain.ReconciliationCertificate, bool, error)
	PreviewCertification(ctx context.Context, tenantID, runID, principalID string) (*domain.CertificationPreview, error)
	SupersedeRun(ctx context.Context, tenantID, existingRunID, principalID, correlationID string) (*domain.ReconciliationRun, error)
	ListUnmatchedLinesInPopulation(ctx context.Context, tenantID, populationID string) ([]domain.StatementLine, error)

	// Tolerance/materiality policies.
	CreatePolicy(ctx context.Context, tenantID string, req domain.CreatePolicyRequest, principalID string) (*domain.ReconciliationPolicy, error)
	GetCurrentPolicy(ctx context.Context, tenantID, legalEntityID string) (*domain.ReconciliationPolicy, error)
	GetPolicy(ctx context.Context, tenantID, policyID string) (*domain.ReconciliationPolicy, error)

	// Evidence conflicts.
	RaiseEvidenceConflict(ctx context.Context, tenantID string, req domain.RaiseEvidenceConflictRequest) (*domain.EvidenceConflict, bool, error)
	GetEvidenceConflict(ctx context.Context, tenantID, conflictID string) (*domain.EvidenceConflict, error)
	ListOpenConflicts(ctx context.Context, tenantID string, limit int) ([]domain.EvidenceConflict, error)
	ResolveEvidenceConflict(ctx context.Context, tenantID, conflictID, principalID, note string) (*domain.EvidenceConflict, error)
	IsEventProcessed(ctx context.Context, tenantID, eventID string) (bool, error)
	MarkEventProcessed(ctx context.Context, tenantID, eventID string) error
}

// AuthZClient is the authorization contract the handler depends on.
type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// Action types checked against authorization-svc.
const (
	actionIngestStatementLine = "BANKREC_STATEMENT_INGEST"
	actionMatch               = "BANKREC_MATCH"
	actionFlagException       = "BANKREC_FLAG_EXCEPTION"
	actionCompleteStatement   = "BANKREC_COMPLETE_STATEMENT"
	actionRun                 = "BANKREC_RUN"
	actionCertify             = "BANKREC_CERTIFY"
	actionRead                = "BANKREC_READ"
	actionConflictResolve     = "BANKREC_CONFLICT_RESOLVE"
)

// maxBodyBytes bounds a request body. Every route here takes a small,
// fixed-shape document; without a bound the only limit was available memory.
const maxBodyBytes = 64 << 10

type Handler struct {
	store       Store
	authz       AuthZClient
	ledger      ledger.Client
	banking     banking.Client
	closeClient close.Client
	// book reads the BOOK side (general-ledger postings on the run's cash
	// account) at freeze, BR-02a. Unset, freezing fails closed: a population
	// with no book side can't prove nothing exists only in the books.
	book bookpop.Source
	// accounts asks BNK-01 (treasury-svc) which entity owns a bank account
	// (BR-11a). Unset, an account that isn't already verified fails closed.
	accounts accountregistry.Registry
	// bankSideMode is BANK_SIDE_SOURCE (BR-11b): "legacy" (the register,
	// default) or "bnk03" (BNK-03's accepted statement, read through bank).
	bankSideMode string
	// bookBal reads the cash account's balance at the statement date (BR-02b);
	// required in bnk03 mode.
	bookBal bookpop.BalanceSource
	bank    bankpop.Source
	// rules is the BR-04a rule-set store (WithMatchingRules); unset, those routes answer 503.
	rules MatchingRulesStore
	// engineIdentity is the matching engine service identity (WithEngineIdentity); it may never certify.
	engineIdentity string
	// engine is the BR-04b matching engine (WithMatchingEngine); nil = the route answers 404.
	engine MatchingEngineStore
	// windows is the BR-04c candidate-window store (WithCandidateWindows); nil = its routes answer 404.
	windows CandidateWindowStore
	// identity is the BR-04e identity-snapshot store and aliases its payment-status source (WithIdentity); nil = its routes answer 404.
	identity IdentityStore
	aliases  identity.Source
	// legacyMode / legacyDeprecatedAt: BR-17i D6.2 behaviour of the legacy completion route (WithLegacyCompletion).
	legacyMode         string
	legacyDeprecatedAt time.Time
	// supersession / periodAuth: BR-17h governed supersession (WithGovernedSupersession); nil = feature off.
	supersession SupersessionStore
	periodAuth   domain.PeriodAuthorizer
	// idemAdmin: D7 idempotency administration (WithIdempotencyAdmin); nil = routes answer 404.
	idemAdmin IdempotencyAdminStore
	log       *zap.Logger
}

func New(store Store, authz AuthZClient, ledgerClient ledger.Client, bankingClient banking.Client, closeClient close.Client, log *zap.Logger) *Handler {
	return &Handler{store: store, authz: recordAuthz(authz), ledger: ledgerClient, banking: bankingClient, closeClient: closeClient, log: log}
}

// WithBankSide sets where the BANK side comes from (BR-11b): mode is
// domain.BankSourceLegacy or domain.BankSourceBNK03; source is used in bnk03
// mode (unset there, freezing fails closed).
// WithBookBalanceSource sets the GL cash balance reader (BR-02b), used by a
// bnk03 freeze for the balance proof's book figure (unset there, the freeze
// fails closed).
func (h *Handler) WithBookBalanceSource(src bookpop.BalanceSource) *Handler {
	h.bookBal = src
	return h
}

func (h *Handler) WithBankSide(mode string, source bankpop.Source) *Handler {
	h.bankSideMode, h.bank = mode, source
	return h
}

// WithAccountRegistry sets the BNK-01 bank account registry (BR-11a).
func (h *Handler) WithAccountRegistry(r accountregistry.Registry) *Handler {
	h.accounts = r
	return h
}

// WithBookSource sets where the BOOK side is read from (BR-02a). Without it,
// freezing fails closed with 503.
func (h *Handler) WithBookSource(s bookpop.Source) *Handler {
	h.book = s
	return h
}

func RegisterRoutes(r chi.Router, h *Handler) {
	registerMatchingRuleRoutes(r, h)
	r.Route("/v1/statement-lines", func(r chi.Router) {
		r.Post("/", h.idempotent(h.CreateStatementLine))
		r.Get("/", h.ListStatementLines)
		r.Get("/{statement_line_id}", h.GetStatementLine)
		r.Post("/{statement_line_id}/match", h.idempotent(ifMatch(h.MatchStatementLine)))
		r.Post("/{statement_line_id}/exception", h.idempotent(ifMatch(h.FlagException)))
		r.Post("/{statement_line_id}/unmatch", h.idempotent(ifMatch(h.UnmatchWithReason)))

		// BNK-05 maker-checker manual matching — additive alongside the
		// single-actor /match above.
		r.Post("/{statement_line_id}/propose-match", h.idempotent(ifMatch(h.ProposeMatch)))
		r.Post("/{statement_line_id}/confirm-match", h.idempotent(ifMatch(h.ConfirmMatch)))
		r.Post("/{statement_line_id}/reject-match", h.idempotent(ifMatch(h.RejectProposedMatch)))
	})
	r.Post("/v1/bank-accounts/{bank_account_id}/statements/{statement_date}/complete", h.CompleteStatement)

	// BR-03a: BankMatchGroups (GetMatch), and a line's or counterpart's match history.
	r.Route("/v1/match-groups", func(r chi.Router) {
		r.Get("/", h.ListMatchGroups)
		r.Post("/", h.idempotent(h.ProposeMatchGroup))
		r.Get("/{match_group_id}", h.GetMatchGroup)
		r.Post("/{match_group_id}/confirm", h.idempotent(ifMatch(h.ConfirmMatchGroup)))
		r.Post("/{match_group_id}/reject", h.idempotent(ifMatch(h.RejectMatchGroup)))
		r.Post("/{match_group_id}/reverse", h.idempotent(ifMatch(h.ReverseMatchGroup)))
	})

	// Reconciliation run lifecycle.
	r.Route("/v1/reconciliation-runs", func(r chi.Router) {
		r.Post("/", h.idempotent(h.StartRun))
		r.Get("/period-status", h.GetPeriodReconciliationStatus)
		r.Get("/{run_id}", h.GetRun)
		r.Post("/{run_id}/freeze", h.idempotent(ifMatch(h.FreezePopulation)))
		r.Get("/{run_id}/population", h.GetRunPopulation)
		r.Get("/{run_id}/balance-proof", h.GetRunBalanceProof)
		r.Get("/{run_id}/certificate-manifest", h.GetCertificateManifest)
		r.Get("/{run_id}/certification-attestation", h.GetCertificationAttestation)
		r.Get("/{run_id}/certificate-authority", h.GetCertificateAuthority)
		r.Get("/{run_id}/certification-preview", h.GetCertificationPreview)
		r.Post("/{run_id}/certify", h.idempotent(ifMatch(h.CertifyRun)))
		r.Post("/{run_id}/reperform", h.idempotent(ifMatch(h.ReperformRun)))
		registerSupersessionRoutes(r, h)
		r.Post("/{run_id}/auto-match", h.idempotentBatch(h.RunAutomaticMatching))
		r.Post("/{run_id}/run-matching", h.idempotent(h.RunMatchingEngine))
		r.Post("/{run_id}/freeze-candidate-window", h.idempotent(h.FreezeCandidateWindow))
		r.Get("/{run_id}/candidate-window", h.GetCandidateWindow)
		r.Post("/{run_id}/freeze-identity-snapshot", h.idempotent(h.FreezeIdentitySnapshot))
		r.Get("/{run_id}/identity-snapshot", h.GetIdentitySnapshot)
		r.Post("/{run_id}/bind-policy", h.idempotent(ifMatch(h.BindPolicy)))
		r.Post("/{run_id}/reconciling-items", h.idempotent(h.DeclareReconcilingItem))
		r.Get("/{run_id}/reconciling-items", h.ListRunReconcilingItems)
	})

	// BR-02c: reconciling items (timing differences on frozen book items).
	r.Route("/v1/reconciling-items", func(r chi.Router) {
		r.Get("/", h.ListBankAccountReconcilingItems)
		r.Get("/{id}", h.GetReconcilingItem)
		r.Post("/{id}/approve", h.idempotent(ifMatch(h.ApproveReconcilingItem)))
		r.Post("/{id}/reject", h.idempotent(ifMatch(h.RejectReconcilingItem)))
	})

	// Tolerance/materiality policies.
	r.Route("/v1/reconciliation-policies", func(r chi.Router) {
		r.Post("/", h.idempotent(h.CreatePolicy))
		r.Get("/current", h.GetCurrentPolicy)
	})

	registerIdempotencyAdminRoutes(r, h)

	// Evidence conflicts.
	r.Route("/v1/evidence-conflicts", func(r chi.Router) {
		r.Post("/", h.idempotent(h.RaiseConflict))
		r.Get("/", h.ListConflicts)
		r.Get("/{conflict_id}", h.GetConflict)
		r.Post("/{conflict_id}/resolve", h.idempotent(h.ResolveConflict))
	})
}

// ── POST /v1/statement-lines ─────────────────────────────────────────────────

func (h *Handler) CreateStatementLine(w http.ResponseWriter, r *http.Request) {
	// BR-11b: in bnk03 mode BNK-03 owns statement lines (Microservices §18 "No
	// service may claim ownership of an object already owned elsewhere"); this
	// register route is retired, refused before anything is read or written.
	if h.bankSideMode == domain.BankSourceBNK03 {
		writeError(w, http.StatusGone, "statement_lines_owned_by_bnk03", domain.ErrStatementLinesOwnedByBNK03.Error())
		return
	}
	var req domain.CreateStatementLineRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if missing := requiredFieldMissing(req); missing != "" {
		writeError(w, http.StatusBadRequest, "missing_field", missing)
		return
	}
	if req.Amount.IsZero() {
		// A bank statement line of zero has no direction and reconciles
		// against nothing.
		writeError(w, http.StatusBadRequest, "invalid_field", "amount must not be zero")
		return
	}
	if len(req.CurrencyCode) != 3 {
		// currency_code is VARCHAR(3). Anything longer reached Postgres and
		// came back as SQLSTATE 22001, which the store reported as an
		// outage — a 503 for a typo.
		writeError(w, http.StatusBadRequest, "invalid_field", "currency_code must be a 3-letter ISO 4217 code")
		return
	}

	// The verified scope, not the body, decides which register this row lands
	// in. A body naming a different tenant is refused rather than quietly
	// overridden: silently substituting would hide a genuine bug in a caller
	// that believes it is writing somewhere else.
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if req.TenantID != "" && req.TenantID != tenantID {
		writeError(w, http.StatusForbidden, "tenant_scope_mismatch", domain.ErrTenantScopeMismatch.Error())
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionIngestStatementLine); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !h.ensureAccountScope(w, r, tenantID, principalID, req.BankAccountID, req.LegalEntityID) {
		return
	}

	cashAccount := req.GLCashAccountCode
	l := &domain.StatementLine{
		StatementLineID:   uuid.NewString(),
		TenantID:          tenantID,
		LegalEntityID:     req.LegalEntityID,
		BankAccountID:     req.BankAccountID,
		StatementDate:     req.StatementDate,
		Amount:            req.Amount,
		CurrencyCode:      req.CurrencyCode,
		BankReference:     req.BankReference,
		Status:            domain.StatementLineStatusUnmatched,
		GLCashAccountCode: &cashAccount,
		CorrelationID:     req.CorrelationID,
	}
	created, err := h.store.CreateStatementLine(r.Context(), l, principalID)
	if err != nil {
		h.writeStoreErr(w, "CreateStatementLine", err)
		return
	}
	if !created {
		// Replay of a prior request with the same correlation_id — return
		// the original line, do not re-enqueue the ingested event.
		setETag(w, l.Version)
		writeJSON(w, http.StatusOK, l)
		return
	}

	setETag(w, l.Version)
	writeJSON(w, http.StatusCreated, l)
}

// ── GET /v1/statement-lines/{statement_line_id} ──────────────────────────────

func (h *Handler) GetStatementLine(w http.ResponseWriter, r *http.Request) {
	// Checked here as well as in the store. A caller with no verified scope
	// used to be answered 404 statement_line_not_found — which is not what
	// happened, and reads as reassurance that the row is absent rather than
	// that the request was never scoped to look for it.
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}
	statementLineID := chi.URLParam(r, "statement_line_id")
	l, err := h.store.GetStatementLine(r.Context(), statementLineID)
	if err != nil {
		h.writeStoreErr(w, "GetStatementLine", err)
		return
	}
	if l == nil {
		writeError(w, http.StatusNotFound, "statement_line_not_found", "")
		return
	}
	setETag(w, l.Version)
	writeJSON(w, http.StatusOK, l)
}

// ── GET /v1/statement-lines ───────────────────────────────────────────────────
//
// Scoped to the caller's VERIFIED tenant. It used to be scoped to
// ?tenant_id — so naming somebody else's tenant returned their whole bank
// register. Reads are not separately authorized (the tenant scope is the
// boundary), matching general-ledger-svc, whose register this one reconciles
// against.
//
// ?journal_ids=<comma-separated general-ledger-svc journal ids> is the
// lookup-by-journal-id capability reconciliation-intelligence-svc's A2b part
// 3 needs: this service is the only one that knows a journal is already
// somebody's matched or proposed counterpart, because the claim is recorded
// here. It ANDs with bank_account_id/statement_date/status exactly like
// every other filter here; the expected caller asks with journal_ids alone,
// so it answers across every status, account and date that names one of the
// given ids, scalar or many-to-one (A2b part 2).
func (h *Handler) ListStatementLines(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	limit, err := parseLimit(q.Get("limit"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", err.Error())
		return
	}
	journalIDs, err := parseJournalIDsParam(q.Get("journal_ids"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", err.Error())
		return
	}
	filter := domain.ListStatementLinesFilter{
		TenantID:      tenantID,
		BankAccountID: q.Get("bank_account_id"),
		StatementDate: q.Get("statement_date"),
		Status:        q.Get("status"),
		JournalIDs:    journalIDs,
		Limit:         limit,
	}
	list, err := h.store.ListStatementLines(r.Context(), filter)
	if err != nil {
		h.writeStoreErr(w, "ListStatementLines", err)
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// parseJournalIDsParam splits a comma-separated ?journal_ids= value into
// distinct, valid, non-empty UUIDs. An empty input is not an error: it
// answers nil, the "no journal filter" case. A malformed or duplicate id is
// refused rather than silently dropped or deduplicated, so a caller sees a
// mistake in its own request instead of a quietly shorter answer.
func parseJournalIDsParam(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > domain.MaxJournalLookupIDs {
		return nil, fmt.Errorf("journal_ids names more than %d ids", domain.MaxJournalLookupIDs)
	}
	seen := make(map[string]bool, len(parts))
	ids := make([]string, 0, len(parts))
	for _, p := range parts {
		id := strings.TrimSpace(p)
		if id == "" {
			return nil, errors.New("journal_ids contains an empty id")
		}
		if _, err := uuid.Parse(id); err != nil {
			return nil, fmt.Errorf("journal_ids contains an invalid id %q", id)
		}
		if seen[id] {
			return nil, fmt.Errorf("journal_ids contains duplicate id %q", id)
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids, nil
}

// ── POST /v1/statement-lines/{statement_line_id}/match ───────────────────────
//
// UNMATCHED|EXCEPTION -> MATCHED. The caller names a general-ledger-svc
// journal_id; this handler verifies it independently — real FINALIZED
// status, matching legal entity, and matching net amount — before ever
// persisting the match. Never trusts the claim at face value.
func (h *Handler) MatchStatementLine(w http.ResponseWriter, r *http.Request) {
	var req domain.MatchStatementLineRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.JournalID == "" && req.TransactionID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "journal_id or transaction_id")
		return
	}

	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	statementLineID := chi.URLParam(r, "statement_line_id")
	l, err := h.store.GetStatementLine(r.Context(), statementLineID)
	if err != nil {
		h.writeStoreErr(w, "MatchStatementLine", err)
		return
	}
	if l == nil {
		writeError(w, http.StatusNotFound, "statement_line_not_found", "")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, l.LegalEntityID, actionMatch); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if h.banking != nil && req.TransactionID != "" {
		if err := h.verifyCanonicalMatch(r.Context(), *l, principalID, req.TransactionID); err != nil {
			switch {
			case errors.Is(err, domain.ErrCanonicalTransactionNotFound):
				writeError(w, http.StatusNotFound, "canonical_transaction_not_found", err.Error())
			case errors.Is(err, domain.ErrCanonicalVerificationFailed):
				writeError(w, http.StatusBadRequest, "canonical_verification_failed", err.Error())
			default:
				h.log.Error("banking connector verification unavailable", zap.Error(err))
				writeError(w, http.StatusServiceUnavailable, "banking_connector_unavailable", "")
			}
			return
		}
		if err := h.store.MatchStatementLineWithCanonical(r.Context(), tenantID, statementLineID, req.TransactionID, principalID); err != nil {
			h.handleTransitionErr(w, err)
			return
		}
		l.Status = domain.StatementLineStatusMatched
		l.MatchedTransactionID = &req.TransactionID
	} else {
		if req.JournalID == "" {
			writeError(w, http.StatusBadRequest, "missing_field", "journal_id is required if transaction_id is omitted")
			return
		}
		if err := h.verifyJournalMatches(r.Context(), *l, req.JournalID); err != nil {
			switch {
			case errors.Is(err, domain.ErrCashAccountUnknown):
				writeError(w, http.StatusUnprocessableEntity, "cash_account_unknown", err.Error())
			case errors.Is(err, domain.ErrLedgerVerificationFailed):
				writeError(w, http.StatusBadRequest, "ledger_verification_failed", err.Error())
			default:
				h.log.Error("ledger verification unavailable — failing closed", zap.Error(err))
				writeError(w, http.StatusServiceUnavailable, "ledger_service_unavailable", "")
			}
			return
		}
		if err := h.store.MatchStatementLine(r.Context(), tenantID, statementLineID, req.JournalID, principalID); err != nil {
			h.handleTransitionErr(w, err)
			return
		}
		l.Status = domain.StatementLineStatusMatched
		l.MatchedJournalID = &req.JournalID
	}

	l.MatchedByPrincipalID = &principalID
	h.writeLine(w, r, tenantID, statementLineID, l)
}

// verifyJournalMatches checks journalID against general-ledger-svc: it must
// exist, be FINALIZED, belong to the statement line's legal entity, and it
// must have moved exactly the statement line's amount — in the same
// direction — through the ledger account that represents this bank account.
//
// The direction half is the part that was missing. The old check compared
// abs(journal net amount) with abs(statement amount), where "net amount" was
// the sum of one side of a balanced journal and so was unsigned by
// construction. A 500.00 withdrawal therefore reconciled cleanly against a
// journal recording a 500.00 deposit, and vice versa — the two errors a
// reconciliation exists to catch. Direction is now read from which side of
// the journal the cash line falls on: a net debit to the bank's own account
// is money in, a net credit is money out.
//
// Compared exactly (BR-01): both amounts are exact decimals end to end, with
// no rounding to cents. Rounding hid a 3-decimal discrepancy (1.234 vs 1.231
// BHD) and could not tell one cent apart near 1e14; before that, a 0.005
// tolerance papered over float64 instead of removing it.
func (h *Handler) verifyJournalMatches(ctx context.Context, l domain.StatementLine, journalID string) error {
	if l.GLCashAccountCode == nil || *l.GLCashAccountCode == "" {
		// Refused, not weakened. Falling back to the magnitude comparison
		// here would quietly reinstate exactly the defect this check exists
		// to remove, on precisely the rows least able to afford it.
		return domain.ErrCashAccountUnknown
	}

	j, err := h.ledger.GetJournal(ctx, l.TenantID, journalID)
	if err != nil {
		if errors.Is(err, ledger.ErrJournalNotFound) {
			return domain.ErrLedgerVerificationFailed
		}
		return domain.ErrLedgerServiceUnavailable
	}
	if j.Status != "FINALIZED" {
		return domain.ErrLedgerVerificationFailed
	}
	if j.LegalEntityID != l.LegalEntityID {
		return domain.ErrLedgerVerificationFailed
	}

	moved, touched := j.CashMovement(*l.GLCashAccountCode)
	if !touched {
		// The journal is real and FINALIZED but posts nothing at all to this
		// bank account, so it cannot be what this line represents.
		return domain.ErrLedgerVerificationFailed
	}
	if moved.Cmp(l.Amount.Rat()) != 0 {
		return domain.ErrLedgerVerificationFailed
	}
	return nil
}

// verifyMultiJournalMatch is verifyJournalMatches' many-to-one form (A2b
// part 2): every named journal must individually pass the same checks
// (exists, FINALIZED, correct legal entity, touches the line's cash
// account) as a single-journal match, and their combined net movement —
// not any one of them alone — must equal the line's amount exactly. A
// journal named twice is refused rather than silently double-counted.
// Returns the per-journal allocation (each journal's own verified net,
// exact) so the caller can record it as evidence.
func (h *Handler) verifyMultiJournalMatch(ctx context.Context, l domain.StatementLine, journalIDs []string) ([]domain.JournalAllocation, error) {
	if l.GLCashAccountCode == nil || *l.GLCashAccountCode == "" {
		return nil, domain.ErrCashAccountUnknown
	}
	if len(journalIDs) < 2 || len(journalIDs) > domain.MaxMatchJournals {
		return nil, domain.ErrInvalidJournalIDs
	}
	seen := make(map[string]bool, len(journalIDs))
	allocations := make([]domain.JournalAllocation, 0, len(journalIDs))
	total := new(big.Rat)
	for _, journalID := range journalIDs {
		if journalID == "" || seen[journalID] {
			return nil, domain.ErrInvalidJournalIDs
		}
		seen[journalID] = true

		j, err := h.ledger.GetJournal(ctx, l.TenantID, journalID)
		if err != nil {
			if errors.Is(err, ledger.ErrJournalNotFound) {
				return nil, domain.ErrLedgerVerificationFailed
			}
			return nil, domain.ErrLedgerServiceUnavailable
		}
		if j.Status != "FINALIZED" {
			return nil, domain.ErrLedgerVerificationFailed
		}
		if j.LegalEntityID != l.LegalEntityID {
			return nil, domain.ErrLedgerVerificationFailed
		}
		moved, touched := j.CashMovement(*l.GLCashAccountCode)
		if !touched {
			return nil, domain.ErrLedgerVerificationFailed
		}
		net, err := exact.FromRat(moved)
		if err != nil {
			// A net movement outside the money columns' capacity can't be the
			// counterpart of a statement line that fits in them.
			return nil, domain.ErrLedgerVerificationFailed
		}
		allocations = append(allocations, domain.JournalAllocation{JournalID: journalID, NetAmount: net})
		total.Add(total, moved)
	}
	if total.Cmp(l.Amount.Rat()) != 0 {
		return nil, domain.ErrLedgerVerificationFailed
	}
	return allocations, nil
}

func (h *Handler) verifyCanonicalMatch(ctx context.Context, l domain.StatementLine, principalID, transactionID string) error {
	t, err := h.banking.GetCanonicalTransaction(ctx, l.TenantID, principalID, transactionID)
	if err != nil {
		if errors.Is(err, banking.ErrTransactionNotFound) {
			return domain.ErrCanonicalTransactionNotFound
		}
		return domain.ErrBankingConnectorUnavailable
	}
	if t.Status != "NORMALIZED" {
		return domain.ErrCanonicalVerificationFailed
	}
	if t.TenantID != l.TenantID {
		return domain.ErrCanonicalVerificationFailed
	}
	if t.Currency != l.CurrencyCode {
		return domain.ErrCanonicalVerificationFailed
	}
	if t.Amount.Cmp(l.Amount) != 0 {
		return domain.ErrCanonicalVerificationFailed
	}
	return nil
}

// ── POST /v1/statement-lines/{statement_line_id}/exception ───────────────────
//
// UNMATCHED -> EXCEPTION. Requires a reason — an exception with no stated
// reason isn't a useful queue item for whoever investigates it later.
func (h *Handler) FlagException(w http.ResponseWriter, r *http.Request) {
	var req domain.FlagExceptionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason")
		return
	}
	if len(req.Reason) > 500 {
		// exception_reason is VARCHAR(500); a longer one used to reach
		// Postgres and return 22001, reported to the caller as an outage.
		writeError(w, http.StatusBadRequest, "invalid_field", "reason must be 500 characters or fewer")
		return
	}

	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	statementLineID := chi.URLParam(r, "statement_line_id")
	l, err := h.store.GetStatementLine(r.Context(), statementLineID)
	if err != nil {
		h.writeStoreErr(w, "FlagException", err)
		return
	}
	if l == nil {
		writeError(w, http.StatusNotFound, "statement_line_not_found", "")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, l.LegalEntityID, actionFlagException); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if err := h.store.FlagException(r.Context(), tenantID, statementLineID, req.Reason, principalID); err != nil {
		h.handleTransitionErr(w, err)
		return
	}

	l.Status = domain.StatementLineStatusException
	l.ExceptionReason = &req.Reason
	l.FlaggedByPrincipalID = &principalID
	h.writeLine(w, r, tenantID, statementLineID, l)
}

// ── POST /v1/statement-lines/{statement_line_id}/unmatch ─────────────────────
//
// UnmatchWithReason is BNK-05's correction path for a bad match: it
// reverts a MATCHED line back to EXCEPTION with a mandatory reason,
// without reperforming the whole run. Unlike FlagException (which only
// applies to a still-UNMATCHED line), this is the one command that walks
// a line backwards out of MATCHED — so a reason is required for the same
// evidentiary reason FlagException requires one.
func (h *Handler) UnmatchWithReason(w http.ResponseWriter, r *http.Request) {
	var req domain.FlagExceptionRequest
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason")
		return
	}
	if len(req.Reason) > 500 {
		writeError(w, http.StatusBadRequest, "invalid_field", "reason must be 500 characters or fewer")
		return
	}

	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	statementLineID := chi.URLParam(r, "statement_line_id")
	l, err := h.store.GetStatementLine(r.Context(), statementLineID)
	if err != nil {
		h.writeStoreErr(w, "UnmatchWithReason", err)
		return
	}
	if l == nil {
		writeError(w, http.StatusNotFound, "statement_line_not_found", "")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, l.LegalEntityID, actionMatch); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if err := h.store.UnmatchWithReason(r.Context(), tenantID, statementLineID, req.Reason, principalID); err != nil {
		h.handleTransitionErr(w, err)
		return
	}

	l.Status = domain.StatementLineStatusException
	l.ExceptionReason = &req.Reason
	l.FlaggedByPrincipalID = &principalID
	h.writeLine(w, r, tenantID, statementLineID, l)
}

// ── POST /v1/bank-accounts/{bank_account_id}/statements/{statement_date}/complete ──
//
// Publishes reconciliation.completed once no line for this bank account +
// statement date is still UNMATCHED. This is a derived signal, not stored
// state — there's no separate "reconciliation batch" record in v1.
func (h *Handler) CompleteStatement(w http.ResponseWriter, r *http.Request) {
	h.legacyDeprecationHeaders(w)
	bankAccountID := chi.URLParam(r, "bank_account_id")
	statementDate := chi.URLParam(r, "statement_date")

	// The verified scope, not ?tenant_id. Reading it from the query string
	// meant a caller could count, complete, and publish
	// reconciliation.completed against another tenant's bank account.
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	// A bank account belongs to exactly one legal entity (data model,
	// 04-data-model.md §8.1) — required explicitly here rather than
	// inferred, since authorization-svc's /v1/authorize rejects an empty
	// legal_entity_id outright (400), and this endpoint has no single
	// statement line to read one from.
	legalEntityID := r.URL.Query().Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionCompleteStatement); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	// BR-17i D6.2: the legacy path certifies without a frozen population, balance proof or policy. When switched off it
	// answers with an explicit blocked response and the replacement, never silently succeeds.
	if h.legacyMode == "block" {
		w.Header().Set("Link", legacyLinks)
		writeError(w, http.StatusConflict, "legacy_completion_disabled", domain.ErrLegacyCompletionDisabled.Error())
		return
	}

	// Bind the authorization to the resource it just authorized. The check
	// above passed for the legal entity the CALLER named; nothing until now
	// connected that entity to the bank account being completed, so a
	// principal holding BANKREC_COMPLETE_STATEMENT over any one entity could
	// complete a statement belonging to another.
	entities, err := h.store.StatementLegalEntities(r.Context(), tenantID, bankAccountID, statementDate)
	if err != nil {
		h.writeStoreErr(w, "CompleteStatement", err)
		return
	}
	for _, e := range entities {
		if e != legalEntityID {
			writeError(w, http.StatusForbidden, "legal_entity_mismatch", domain.ErrLegalEntityMismatch.Error())
			return
		}
	}

	count, err := h.store.CountUnmatched(r.Context(), tenantID, bankAccountID, statementDate)
	if err != nil {
		h.writeStoreErr(w, "CompleteStatement", err)
		return
	}
	if count > 0 {
		writeError(w, http.StatusUnprocessableEntity, "statement_incomplete", plural(count)+" still unmatched or awaiting confirmation: "+domain.ErrStatementIncomplete.Error())
		return
	}
	if len(entities) == 0 {
		// No lines at all for this account and date. Publishing
		// reconciliation.completed here would announce that a statement
		// nobody ingested has been reconciled — an unmatched count of zero
		// and an empty statement are not the same event.
		writeError(w, http.StatusNotFound, "statement_not_found", "no statement lines exist for this bank account and date")
		return
	}

	matchedCount, err := h.store.CountMatched(r.Context(), tenantID, bankAccountID, statementDate)
	if err != nil {
		h.writeStoreErr(w, "CompleteStatement", err)
		return
	}

	cert, _, err := h.store.CertifyStatement(r.Context(), tenantID, legalEntityID, bankAccountID, statementDate,
		principalID, r.Header.Get("X-Correlation-ID"), matchedCount)
	if errors.Is(err, domain.ErrLegacyCompletionRunInUse) {
		writeError(w, http.StatusConflict, "run_workflow_in_use", err.Error())
		return
	}
	if err != nil {
		h.writeStoreErr(w, "CompleteStatement", err)
		return
	}

	writeJSON(w, http.StatusOK, cert)
}

// ── helpers ──────────────────────────────────────────────────────────────────

// requireTenant reads the caller's verified tenant scope, set from
// X-Tenant-Id by middleware.TenantContext. Absent means the request never
// passed gateway-auth-svc's ForwardAuth verification — fail closed with 401,
// which is what the caller needs to be told. Several routes previously
// answered 404 or read the tenant from a query parameter instead.
func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	if tenantID == "" {
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", domain.ErrTenantScopeMissing.Error())
		return "", false
	}
	return tenantID, true
}

// decodeBody bounds the request body and rejects unknown fields. Silently
// ignoring an unrecognised key means a caller that misspells one — or sends a
// field this version does not honour, such as a tenant_id it expects to be
// respected — is told its request succeeded exactly as written.
func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}

// writeStoreErr separates a caller's malformed input from an actual outage.
// Everything used to be reported as 503 store_unavailable, so a mistyped uuid
// read as "the database is down" — both to whoever sent it and to anything
// watching this service's error rate.
func (h *Handler) writeStoreErr(w http.ResponseWriter, op string, err error) {
	// BR-13: the command found its Idempotency-Key already completed (a concurrent first attempt won the race):
	// answer with the original result.
	if replay, ok := domain.AsReplay(err); ok {
		writeReplay(w, replay.Status, replay.Body)
		return
	}
	switch {
	case errors.Is(err, domain.ErrTenantScopeMissing):
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", domain.ErrTenantScopeMissing.Error())
	case errors.Is(err, domain.ErrInvalidIdentifier):
		writeError(w, http.StatusBadRequest, "invalid_identifier", domain.ErrInvalidIdentifier.Error())
	// BR-17a: the database refused a write to certified evidence (migration 000026). A conflict with
	// the run's state, not an outage: retrying can't succeed, superseding the run is the way.
	case errors.Is(err, domain.ErrCertifiedEvidenceImmutable):
		writeError(w, http.StatusConflict, "certified_evidence_immutable", err.Error())
	// BR-17g: an automatic proposal of a run that can no longer change (migration 000028). A conflict with
	// the run's state: reject the proposal; the current run proposes again.
	case errors.Is(err, domain.ErrStaleProposal):
		writeError(w, http.StatusConflict, "stale_proposal", err.Error())
	// BR-17c: another transaction holds the account lock (a certification, freeze, start or supersede is running),
	// or a trigger found it held. Nothing was written; retrying shortly succeeds.
	// BR-13: the caller's If-Match is not the current version (ZS-API-001 §10).
	// BR-13: the same Idempotency-Key was already used for a different request (ZS-API-001 §9).
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_reuse_conflict", err.Error())
	case errors.Is(err, domain.ErrIdempotencyResultExpired):
		writeError(w, http.StatusConflict, "idempotency_result_expired", err.Error())
	case errors.Is(err, domain.ErrStaleVersion):
		writeError(w, http.StatusPreconditionFailed, "stale_version", err.Error())
	case errors.Is(err, domain.ErrReconciliationBusy):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "reconciliation_busy", err.Error())
	// BR-11a: the account-to-entity guard, wherever it fires (the store's own
	// checks or migration 000021's trigger as the backstop).
	case errors.Is(err, domain.ErrEntityScopeMismatch):
		writeError(w, http.StatusForbidden, "entity_scope_mismatch", err.Error())
	case errors.Is(err, domain.ErrBankAccountScopeConflict):
		writeError(w, http.StatusConflict, "bank_account_scope_conflict", err.Error())
	default:
		h.log.Error(op+": store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
	}
}

// ensureAccountScope makes sure the bank account belongs to legalEntityID
// before a line or run is created for it (BR-11a). An account already verified
// against BNK-01 is checked locally; otherwise treasury-svc is asked, as the
// caller, and the answer recorded. Fails closed on every path: an unknown
// account, a refusal, an outage, a disagreement with an existing binding and
// an account in conflict all stop the request.
func (h *Handler) ensureAccountScope(w http.ResponseWriter, r *http.Request, tenantID, principalID, bankAccountID, legalEntityID string) bool {
	scope, err := h.store.GetBankAccountScope(r.Context(), tenantID, bankAccountID)
	if err != nil {
		h.writeStoreErr(w, "ensureAccountScope", err)
		return false
	}
	if scope != nil {
		if scope.Conflict {
			h.writeStoreErr(w, "ensureAccountScope", domain.ErrBankAccountScopeConflict)
			return false
		}
		if scope.Verified() {
			if *scope.LegalEntityID != legalEntityID {
				h.writeStoreErr(w, "ensureAccountScope", domain.ErrEntityScopeMismatch)
				return false
			}
			return true
		}
	}
	if h.accounts == nil {
		h.log.Error("ensureAccountScope: BNK-01 account registry not configured; failing closed")
		writeError(w, http.StatusServiceUnavailable, "account_registry_unavailable", "")
		return false
	}
	acct, err := h.accounts.GetBankAccount(r.Context(), tenantID, principalID, bankAccountID, r.Header.Get("X-Correlation-ID"))
	switch {
	case errors.Is(err, domain.ErrBankAccountUnknown):
		writeError(w, http.StatusUnprocessableEntity, "bank_account_unknown", err.Error())
		return false
	case errors.Is(err, domain.ErrAccountRegistryForbidden):
		writeError(w, http.StatusForbidden, "account_registry_forbidden", err.Error())
		return false
	case err != nil:
		h.log.Error("ensureAccountScope: BNK-01 unavailable; failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "account_registry_unavailable", "")
		return false
	}
	if !strings.EqualFold(acct.LegalEntityID, legalEntityID) {
		h.writeStoreErr(w, "ensureAccountScope", domain.ErrEntityScopeMismatch)
		return false
	}
	if err := h.store.VerifyBankAccountScope(r.Context(), tenantID, bankAccountID, legalEntityID); err != nil {
		h.writeStoreErr(w, "ensureAccountScope", err)
		return false
	}
	return true
}

// parseLimit reads ?limit. A non-numeric value is refused rather than
// silently treated as "use the default" — a caller asking for 500 rows and
// receiving 200 with no indication of why would read the short page as the
// whole register.
func parseLimit(raw string) (int, error) {
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return 0, errors.New("limit must be a positive integer")
	}
	if n <= 0 {
		return 0, errors.New("limit must be a positive integer")
	}
	if n > domain.MaxListLimit {
		return 0, fmt.Errorf("limit must be %d or fewer", domain.MaxListLimit)
	}
	return n, nil
}

func plural(n int) string {
	if n == 1 {
		return "1 line"
	}
	return strconv.Itoa(n) + " lines"
}

func (h *Handler) writeAuthzErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrAuthorizationDenied):
		writeError(w, http.StatusForbidden, "authorization_denied", "")
	default:
		h.log.Error("authorization check failed — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "authorization_service_unavailable", "")
	}
}

func (h *Handler) handleTransitionErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, domain.ErrInvalidTransition):
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", domain.ErrInvalidTransition.Error())
	// BR-03a: one journal or transaction can't explain two bank lines.
	case errors.Is(err, domain.ErrCounterpartAlreadyMatched):
		writeError(w, http.StatusConflict, "counterpart_already_matched", err.Error())
	// BR-17a: the database refused a write to certified evidence (migration 000026). A conflict with
	// the run's state, not an outage: retrying can't succeed, superseding the run is the way.
	case errors.Is(err, domain.ErrCertifiedEvidenceImmutable):
		writeError(w, http.StatusConflict, "certified_evidence_immutable", err.Error())
	// BR-17g: an automatic proposal of a run that can no longer change (migration 000028). A conflict with
	// the run's state: reject the proposal; the current run proposes again.
	case errors.Is(err, domain.ErrStaleProposal):
		writeError(w, http.StatusConflict, "stale_proposal", err.Error())
	// BR-17c: another transaction holds the account lock (a certification, freeze, start or supersede is running),
	// or a trigger found it held. Nothing was written; retrying shortly succeeds.
	// BR-13: the caller's If-Match is not the current version (ZS-API-001 §10).
	// BR-13: the same Idempotency-Key was already used for a different request (ZS-API-001 §9).
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_reuse_conflict", err.Error())
	case errors.Is(err, domain.ErrIdempotencyResultExpired):
		writeError(w, http.StatusConflict, "idempotency_result_expired", err.Error())
	case errors.Is(err, domain.ErrStaleVersion):
		writeError(w, http.StatusPreconditionFailed, "stale_version", err.Error())
	case errors.Is(err, domain.ErrReconciliationBusy):
		w.Header().Set("Retry-After", "1")
		writeError(w, http.StatusServiceUnavailable, "reconciliation_busy", err.Error())
	case errors.Is(err, domain.ErrMatchGroupMissing):
		h.log.Error("transition: match state inconsistent", zap.Error(err))
		writeError(w, http.StatusConflict, "match_state_inconsistent", err.Error())
	default:
		h.log.Error("transition: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
	}
}

// tenant_id is deliberately absent from this list: the row's tenant comes
// from the verified X-Tenant-Id header, so requiring it in the body would
// demand a field the service does not act on.
func requiredFieldMissing(req domain.CreateStatementLineRequest) string {
	switch {
	case req.GLCashAccountCode == "":
		// Required since migration 000003. Without it no future match
		// against this line can verify direction, and the service refuses to
		// match rather than verifying something weaker — so accepting the
		// line without one would only defer the failure to a point where the
		// caller can no longer fix it.
		return "gl_cash_account_code"
	case req.LegalEntityID == "":
		return "legal_entity_id"
	case req.BankAccountID == "":
		return "bank_account_id"
	case req.StatementDate.IsZero():
		return "statement_date"
	case req.CurrencyCode == "":
		return "currency_code"
	case req.BankReference == "":
		return "bank_reference"
	case req.CorrelationID == "":
		return "correlation_id"
	default:
		return ""
	}
}

// requirePrincipal reads the caller's identity from X-Principal-Id — set by
// gateway-auth-svc's ForwardAuth verification after checking the signed
// IdentityContextEnvelope JWT. This service never decodes a JWT itself,
// matching every other Phase 3 service's pattern. A request with no
// resolved principal never passed identity verification — fail closed with
// 401.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", domain.ErrIdentityMissing.Error())
		return "", false
	}
	return principalID, true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeError answers a refusal as an RFC 9457 problem document (TR-18b2a,
// B68): code is the stable code, detail the human text, and the request ids
// come from the request apicontract.CaptureRequest stored on w.
func writeError(w http.ResponseWriter, status int, code, detail string) {
	problem.WriteFor(w, status, code, detail)
}
