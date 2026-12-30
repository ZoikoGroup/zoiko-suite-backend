// Package handler exposes general-ledger-svc's REST API.
package handler

import (
	"context"
	"crypto/sha256"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/general-ledger-svc/internal/close"
	"zoiko.io/general-ledger-svc/internal/certwatch"
	"zoiko.io/general-ledger-svc/internal/domain"
	svcenvelope "zoiko.io/general-ledger-svc/internal/envelope"
	"zoiko.io/general-ledger-svc/internal/evidencereq"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
)

// Store is the persistence contract the handler depends on.
type Store interface {
	CreateJournal(ctx context.Context, h *domain.JournalHeader, lines []domain.JournalLine) (resultLines []domain.JournalLine, created bool, err error)
	GetJournal(ctx context.Context, journalID string) (*domain.JournalHeader, []domain.JournalLine, error)

	// GetJournalByCorrelationID resolves the idempotency key to the journal it
	// created, so a retried reversal can be recognised as one.
	GetJournalByCorrelationID(ctx context.Context, tenantID, correlationID string) (*domain.JournalHeader, []domain.JournalLine, error)
	ListJournals(ctx context.Context, filter domain.ListJournalsFilter) ([]domain.JournalHeader, error)
	TransitionJournal(ctx context.Context, tenantID, journalID string, fromStatus, toStatus domain.JournalStatus, actorPrincipalID string) error

	// ReverseJournal posts the reversing journal and marks the original
	// REVERSED in one transaction — see the store method's comment for why
	// these cannot be two calls.
	ReverseJournal(ctx context.Context, tenantID, originalJournalID string, reversing *domain.JournalHeader, reversingLines []domain.JournalLine, actorPrincipalID string) (resultLines []domain.JournalLine, created bool, err error)

	// SumLines returns the exact debit and credit totals (never float64, never cents) — the balance
	// invariant below is decided by exact equality.
	SumLines(ctx context.Context, tenantID, journalID string) (debitTotal, creditTotal domain.Amount, err error)

	// CompileTrialBalance is ACC-15's real, durable trial-balance capability
	// — see migration 000006's doc comment.
	CompileTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, bookID, principalID, idempotencyKey string) (*domain.TrialBalanceSnapshot, bool, error)
	GetTrialBalance(ctx context.Context, tenantID, snapshotID string) (*domain.TrialBalanceSnapshot, error)
	// ValidateTrialBalance reconciles a dataset to the ledger at its watermark (ACC-15); on a mismatch it returns the
	// dataset with its recorded validation and domain.ErrTrialBalanceMismatch.
	ValidateTrialBalance(ctx context.Context, tenantID, snapshotID, principalID string) (*domain.TrialBalanceSnapshot, error)
	GetTrialBalanceMetadata(ctx context.Context, tenantID, snapshotID string) (*domain.TrialBalanceMetadata, error)

	// ACC-01 Chart of Accounts — see migration 000007's doc comment.
	CreateAccount(ctx context.Context, a *domain.Account) error
	GetAccountByCode(ctx context.Context, tenantID, accountCode string) (*domain.Account, error)
	ListAccounts(ctx context.Context, tenantID string) ([]domain.Account, error)
	AmendAccountVersion(ctx context.Context, tenantID, accountCode, idempotencyKey string, expectedVersion int64, effectiveFrom time.Time, a *domain.Account, reason string, evidenceRefs []string, sourcePolicyRef string, principalID string) (*domain.Account, *domain.AccountChangeApproval, bool, error)
	ActivateAccount(ctx context.Context, tenantID, accountCode string, expectedVersion int64, effectiveFrom time.Time, reason string, evidenceRefs []string, principalID string) (*domain.Account, error)
	DeactivateAccount(ctx context.Context, tenantID, accountCode string, expectedVersion int64, effectiveFrom time.Time, reason string, evidenceRefs []string, principalID string) (*domain.Account, error)
	ReparentAccount(ctx context.Context, tenantID, accountCode, idempotencyKey string, parentAccountID *string, expectedVersion int64, effectiveFrom time.Time, reason string, evidenceRefs []string, sourcePolicyRef string, principalID string) (*domain.Account, *domain.AccountChangeApproval, bool, error)
	GetAccountAsOf(ctx context.Context, tenantID, accountCode string, asOf time.Time) (*domain.AccountVersion, error)

	// ApproveAccountChange/GetAccountChangeApproval are ACC-01's maker-checker
	// lifecycle (SPEC_DEVIATIONS A4/B16) — see migration 000031's doc comment.
	ApproveAccountChange(ctx context.Context, tenantID, changeID, principalID, idempotencyKey string) (*domain.Account, bool, error)
	GetAccountChangeApproval(ctx context.Context, tenantID, changeID string) (*domain.AccountChangeApproval, error)

	// ACC-02 Account Mapping — see migration 000008's doc comment.
	SetAccountMapping(ctx context.Context, m *domain.AccountMapping) error
	GetCurrentAccountMapping(ctx context.Context, tenantID, mappingKey string) (*domain.AccountMapping, error)
	GetCurrentAccountMappingScoped(ctx context.Context, tenantID, mappingKey, legalEntityID, bookID string) (*domain.AccountMapping, error)
	ListAccountMappings(ctx context.Context, tenantID string) ([]domain.AccountMapping, error)
	CreateMapping(ctx context.Context, m *domain.AccountMapping, idempotencyKey string) (replay bool, err error)
	ApproveMapping(ctx context.Context, tenantID, mappingID, principalID, idempotencyKey, reason string) (*domain.AccountMapping, bool, error)
	ActivateMapping(ctx context.Context, tenantID, mappingID string, effectiveFrom time.Time, idempotencyKey, reason string) (*domain.AccountMapping, bool, error)
	SupersedeMapping(ctx context.Context, tenantID, mappingID, principalID, idempotencyKey, reason string) (*domain.AccountMapping, bool, error)
	GetMappingByID(ctx context.Context, tenantID, mappingID string) (*domain.AccountMapping, error)
	GetMappingAsOf(ctx context.Context, tenantID, mappingKey string, asOf time.Time) (*domain.AccountMapping, error)
	ListMappingAmbiguities(ctx context.Context, tenantID string) ([]string, error)

	// ACC-04 Posting Engine — see migration 000009's doc comment.
	CreatePostingExecution(ctx context.Context, e *domain.PostingExecution) error
	GetPostingExecution(ctx context.Context, tenantID, executionID string) (*domain.PostingExecution, error)
	GetPostingExecutionBySource(ctx context.Context, tenantID, sourceEventID string) (*domain.PostingExecution, error)
	MarkPostingExecutionCommitted(ctx context.Context, tenantID, executionID, journalID string, committedAt time.Time) error
	MarkPostingExecutionFailed(ctx context.Context, tenantID, executionID, status, reason string) error
	ClaimPostingExecutionForReprocess(ctx context.Context, tenantID, executionID string, now time.Time) (bool, error)
	SetPostingExecutionTrace(ctx context.Context, tenantID, executionID, trace string) error
	FindJournalIDsBySourceEvent(ctx context.Context, tenantID, sourceEventID string) ([]string, error)

	// ACC-03 journal proposal/approval lifecycle — see migration 000010's
	// doc comment.
	SubmitJournalForApproval(ctx context.Context, tenantID, journalID, principalID string) error
	ApproveJournal(ctx context.Context, tenantID, journalID, principalID, fingerprint string) error
	RejectJournal(ctx context.Context, tenantID, journalID, principalID, reason string) error
	RequestJournalPosting(ctx context.Context, tenantID, journalID, principalID string) error
	MarkJournalPosted(ctx context.Context, tenantID, journalID string) error
	AmendDraftJournal(ctx context.Context, tenantID, journalID string, h *domain.JournalHeader, lines []domain.JournalLine) error

	// ACC-05 General Ledger — see migration 000011's doc comment.
	// AppendPostedJournal itself is "(internal only)" per the spec's own
	// wireframe and is deliberately NOT a Store method here — it runs
	// only as TransitionJournal's own side effect (see appendLedgerEntries
	// in pg_store.go), never reachable from a handler.
	QueryLedger(ctx context.Context, tenantID string, filter domain.QueryLedgerFilter, limit int) (entries []domain.LedgerEntry, hasMore bool, err error)
	QuerySourceEntries(ctx context.Context, tenantID, sourceEventID string) ([]domain.LedgerEntry, error)
	QueryAccountBalance(ctx context.Context, tenantID string, req domain.QueryAccountBalanceRequest) (*domain.LedgerBalance, error)
	RebuildDerivedBalanceProjection(ctx context.Context, tenantID string, req domain.RebuildBalanceProjectionRequest) error

	// ZS-CONTROL-001 §9 control population source — see
	// docs/architecture/control-population-contract.md. Read-only.
	QueryAccountPostings(ctx context.Context, tenantID string, q domain.AccountPostingsQuery) (*domain.AccountPostingsPage, error)
	QueryJournalAccountTotals(ctx context.Context, tenantID string, q domain.JournalAccountTotalsQuery) (*domain.ControlPopulationPage, error)
	QueryTrialBalancePopulation(ctx context.Context, tenantID string, q domain.TrialBalancePopulationQuery) (*domain.ControlPopulationPage, error)
	// BR-02b: an account's balance at a cut-off, per currency (account-balances).
	QueryAccountBalancesPopulation(ctx context.Context, tenantID string, q domain.AccountBalancesQuery) (*domain.ControlPopulationPage, error)
	QueryJournalBalances(ctx context.Context, tenantID string, q domain.FiscalPeriodPopulationQuery) (*domain.ControlPopulationPage, error)
	QueryControlAccountPostings(ctx context.Context, tenantID string, q domain.FiscalPeriodPopulationQuery) (*domain.ControlPopulationPage, error)
	QueryUnpostedEvents(ctx context.Context, tenantID string, q domain.UnpostedEventsQuery) (*domain.ControlPopulationPage, error)
	QueryManualJournals(ctx context.Context, tenantID string, q domain.FiscalPeriodPopulationQuery) (*domain.ControlPopulationPage, error)
	QueryEventJournalBreaks(ctx context.Context, tenantID string, q domain.EventJournalBreaksQuery) (*domain.ControlPopulationPage, error)
	QueryClearingBalanceAging(ctx context.Context, tenantID string, q domain.ClearingBalanceAgingQuery) (*domain.ControlPopulationPage, error)
	QueryPostSealEntries(ctx context.Context, tenantID string, q domain.PostSealEntriesQuery) (*domain.ControlPopulationPage, error)
	QueryFXRateObservations(ctx context.Context, tenantID string, q domain.FXRateObservationsQuery) (*domain.ControlPopulationPage, error)
	QueryMigrationBatchTieout(ctx context.Context, tenantID string, q domain.MigrationBatchTieoutQuery) (*domain.ControlPopulationPage, error)

	// Linked corrections (tracker TR-05d1, ZS-FIN-CTO-003 Q8).
	PostCorrectionJournal(ctx context.Context, tenantID string, header *domain.JournalHeader, link *domain.JournalCorrection, plan domain.CorrectionPlanner) (correctionJournalID string, created bool, err error)
	JournalCorrections(ctx context.Context, tenantID, journalID string) (corrections []domain.JournalCorrection, residuals []domain.LineResidual, found bool, err error)
}

// Publisher is the event-publishing contract the handler depends on.
type Publisher interface {
	PublishJournalCreated(ctx context.Context, h domain.JournalHeader)
	PublishJournalValidated(ctx context.Context, h domain.JournalHeader)
	PublishJournalPosted(ctx context.Context, h domain.JournalHeader)
	PublishJournalReversed(ctx context.Context, h domain.JournalHeader, reversingJournalID string)
}

// AuthZClient is the authorization contract the handler depends on.
type AuthZClient interface {
	CheckAllowed(ctx context.Context, principalID, legalEntityID, actionType string) error
}

// EvidenceChecker is the evidence-requirements contract the handler depends
// on. A nil checker leaves the gate unwired (tests); production always wires
// it in main.
type EvidenceChecker interface {
	EvaluateSufficient(ctx context.Context, tenantID, legalEntityID, domainCode, actionType, correlationID, principalID string, evidenceRefs []string) error
}

// Action types checked against authorization-svc. A single, platform-wide
// action type per journal lifecycle stage — nothing in the docs specifies
// finer-grained codes for v1.
const (
	actionCreateJournal   = "GL_JOURNAL_CREATE"
	actionValidateJournal = "GL_JOURNAL_VALIDATE"
	actionPostJournal     = "GL_JOURNAL_POST"
	actionReverseJournal  = "GL_JOURNAL_REVERSE"
	// actionCompileTrialBalance is read-adjacent but materially different
	// from actionValidateJournal/actionPostJournal: it doesn't mutate any
	// journal, but it DOES create a new permanent, signed-off-on financial
	// artifact (a durable snapshot other services rely on), which is closer
	// in consequence to a write than to GL_JOURNAL's own read actions.
	actionCompileTrialBalance = "GL_TRIAL_BALANCE_COMPILE"
	actionViewTrialBalance    = "GL_TRIAL_BALANCE_VIEW"
	// ACC-15 ValidateTrialBalance: records a reconciliation and can supersede the scope's earlier validated dataset.
	actionValidateTrialBalance = "GL_TRIAL_BALANCE_VALIDATE"
	// ACC-15 trialbalance.export: taking the whole dataset out of the system is its own permission, not implied by
	// viewing it (negative path 3, unauthorized export).
	actionExportTrialBalance = "GL_TRIAL_BALANCE_EXPORT"

	// ACC-01 Chart of Accounts actions — deliberately their own action
	// namespace (COA_*, not GL_*), since this is a separate authority per
	// the spec's own Cross-Service Accounting Authority Matrix even though
	// it's co-deployed in this same process.
	actionCreateAccount     = "COA_ACCOUNT_CREATE"
	actionViewAccount       = "COA_ACCOUNT_VIEW"
	actionAmendAccount      = "COA_ACCOUNT_AMEND"
	actionActivateAccount   = "COA_ACCOUNT_ACTIVATE"
	actionDeactivateAccount = "COA_ACCOUNT_DEACTIVATE"
	actionReparentAccount   = "COA_ACCOUNT_REPARENT"
	// actionApproveAccountChange gates ApproveAccountChange (SPEC_DEVIATIONS
	// A4/B16) — a distinct action from actionAmendAccount/actionReparentAccount
	// so the two can be granted to different people, the structural precondition
	// for the SoD check itself (approver != proposer) to mean anything.
	actionApproveAccountChange = "COA_ACCOUNT_CHANGE_APPROVE"
	// actionOverridePostingRestriction gates the invariant #7 override —
	// deliberately a distinct, more sensitive action than actionCreateJournal
	// itself, so it can be granted to a narrower group.
	actionOverridePostingRestriction = "COA_CONTROL_ACCOUNT_POSTING_OVERRIDE"

	// actionOverrideSoftClose gates the soft-close override (ZS-SVC-B-001
	// ACC-14 §10.1) — elevated finance role + mandatory reason + evidence.
	// Distinct from actionOverridePostingRestriction so it can be granted to
	// a different (typically narrower) group.
	actionOverrideSoftClose = "GL_SOFT_CLOSE_POSTING_OVERRIDE"

	// actionCloseReviewPosting gates use of a journal's close-journal
	// designation in CLOSE_REVIEW (posting_policy CLOSE_JOURNALS_ONLY). It is
	// a separate action from actionOverrideSoftClose because CLOSE_REVIEW's
	// "only designated close journals/workflows" rule is not a soft-close
	// exception: it admits a specific class of journal, not an arbitrary
	// posting with a reason. It never bypasses a hard-closed period.
	actionCloseReviewPosting = "GL_CLOSE_REVIEW_POSTING"

	// ACC-02 Account Mapping actions.
	actionSetAccountMapping  = "COA_MAPPING_SET"
	actionViewAccountMapping = "COA_MAPPING_VIEW"
	// actionCreateMapping/actionApproveMapping/actionActivateMapping/
	// actionSupersedeMapping are the governed lifecycle's own actions,
	// deliberately distinct from actionSetAccountMapping so an authz policy
	// can grant drafting widely while keeping approval narrow — the whole
	// point of a maker-checker action separation.
	actionCreateMapping    = "COA_MAPPING_CREATE"
	actionApproveMapping   = "COA_MAPPING_APPROVE"
	actionActivateMapping  = "COA_MAPPING_ACTIVATE"
	actionSupersedeMapping = "COA_MAPPING_SUPERSEDE"

	// ACC-04 Posting Engine actions. The spec names a single execute action
	// literally ("accounting.post.execute internal") and requires it never
	// be reachable by ordinary human bypass of source approval/SoD — this
	// platform enforces WHICH identities hold an action via
	// authorization-svc's own role grants, so actionPostingExecute is the
	// namespaced action a deployment would grant ONLY to internal service
	// identities, never a general human role. actionPostingReverse is
	// deliberately separate ("reversal requires authorized correction
	// command") — a correction is a materially more sensitive act than an
	// ordinary posting.
	actionPostingExecute   = "GL_POSTING_EXECUTE"
	actionPostingReverse   = "GL_POSTING_REVERSE"
	actionPostingReprocess = "GL_POSTING_REPROCESS"
	actionPostingView      = "GL_POSTING_VIEW"

	// ACC-03 journal proposal/approval lifecycle actions. The spec's own
	// permissions field: "journal.create; journal.submit; journal.approve;
	// journal.post.request" — mapped onto this platform's GL_JOURNAL_*
	// namespace rather than the doc's dotted form, matching every other
	// action name in this file. actionApproveJournalProposal is
	// deliberately distinct from actionSubmitJournal — segregation of
	// duties is what SoD MEANS, and collapsing the two into one grantable
	// action would make maker/checker unenforceable at the authorization
	// layer no matter what the handler itself checks.
	actionSubmitJournal          = "GL_JOURNAL_SUBMIT"
	actionApproveJournalProposal = "GL_JOURNAL_APPROVE"
	actionRejectJournal          = "GL_JOURNAL_REJECT"
	actionRequestPosting         = "GL_JOURNAL_POST_REQUEST"
	actionAmendDraftJournal      = "GL_JOURNAL_AMEND"
	actionRequestCorrection      = "GL_JOURNAL_CORRECT"

	// ACC-05 General Ledger actions. actionLedgerRebuildBalances is
	// deliberately separate from actionLedgerQuery — the spec's own
	// "controlled" annotation on RebuildDerivedBalanceProjection marks it
	// as a materially more sensitive act than an ordinary read, grantable
	// to a narrower operational group.
	actionLedgerQuery           = "GL_LEDGER_QUERY"
	actionLedgerRebuildBalances = "GL_LEDGER_REBUILD_BALANCES"

	// actionControlPopulationRead gates the ZS-CONTROL-001 §9 control
	// population read (GET /v1/control-populations/{population}). Distinct
	// from actionLedgerQuery: it hands a whole-entity extract to the control
	// framework, and is granted to that service identity only.
	actionControlPopulationRead = "GL_CONTROL_POPULATION_READ"
)

// coaPlatformScopeID is the legal_entity_id presented to authorization-svc
// for Chart of Accounts administration — v1 treats the chart as tenant-wide
// reference data shared across legal entities (same posture as
// jurisdiction-rules-svc's platform-wide facts), not entity-scoped. A
// future version splitting per-entity local charts would change this, not
// this handler's authz call shape.
const coaPlatformScopeID = "00000000-0000-0000-0000-00000000f001"

type Handler struct {
	store       Store
	publisher   Publisher
	authz       AuthZClient
	closeClient close.Client
	evidence    EvidenceChecker
	// certs records reliance on the certifications a journal's evidence cites; see WithCertificationReliance.
	certs CertificationRelianceRecorder
	// cwSweeper and cwStore are the certification watch (cert_watch.go); see WithCertificationWatch.
	cwSweeper CertificationSweeper
	cwStore   certwatch.Store
	cwObserver certwatch.Observer
	log         *zap.Logger

	// ctl and policy are the kernel's manual-journal controls (standard §9); see WithJournalControls.
	ctl    JournalControlStore
	policy ManualJournalPolicy

	// clock supplies the reversal posting date. Injectable because a test that
	// asserts which day a reversal posts to cannot do so against time.Now, and
	// a reversal landing in the wrong period is exactly the bug worth a test.
	// Nil means time.Now — see Handler.now.
	clock func() time.Time

	// currency is REF-02 (currency-registry-svc): an amount may carry at most its currency's minor units. See
	// WithCurrencyUnits and amountsFitCurrency.
	currency CurrencyUnits

	// legacyPostings counts calls to the deprecated /v1/postings write routes; nil counts nothing.
	legacyPostings LegacyPostingObserver

	// rejectUnregisteredFrom (ZS-FIN-CTO-003 Q16, GL_REJECT_UNREGISTERED_ACCOUNTS_FROM): from this date a line on an
	// unregistered account code is refused. Zero is off.
	rejectUnregisteredFrom time.Time
}

// CurrencyUnits is the REF-02 read the journal API needs: a currency's minor units in force at a date. Implemented by
// *currency.Client.
type CurrencyUnits interface {
	MinorUnits(ctx context.Context, code string, asOf time.Time) (int, error)
}

// WithCurrencyUnits wires REF-02 for the journal-amount precision rule (ZS-DATA-001 §18: money is stored as
// NUMERIC(38,12); "currency/business rules determine posting/display rounding"). Without it only the storage scale
// (domain.AmountScale) bounds an amount.
func (h *Handler) WithCurrencyUnits(c CurrencyUnits) *Handler {
	h.currency = c
	return h
}

// amountsFitCurrency refuses an amount with more decimals than its currency's minor units as of asOf (USD 2, JPY 0,
// KWD 3): a USD 100.005 is not a USD amount, and the ledger no longer rounds it away. REF-02 not answering refuses
// the journal (503), as the accounting kernel does: an amount is never accepted on an unconfirmed precision.
func (h *Handler) amountsFitCurrency(w http.ResponseWriter, r *http.Request, currency string, asOf time.Time, amounts ...domain.Amount) bool {
	if h.currency == nil {
		return true
	}
	max := 0
	for _, a := range amounts {
		if s := a.Scale(); s > max {
			max = s
		}
	}
	if max == 0 {
		return true // a whole amount fits every currency
	}
	units, err := h.currency.MinorUnits(r.Context(), currency, asOf)
	if err != nil {
		h.log.Error("currency registry unavailable — refusing the journal rather than guessing its precision", zap.String("currency", currency), zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "currency_registry_unavailable", "the currency's precision could not be confirmed")
		return false
	}
	if max > units {
		writeError(w, http.StatusBadRequest, "amount_precision_exceeded",
			fmt.Sprintf("%s amounts have at most %d decimal place(s); an amount here has %d", currency, units, max))
		return false
	}
	return true
}

func journalLineAmounts(lines []domain.CreateJournalLineInput) []domain.Amount {
	out := make([]domain.Amount, 0, 2*len(lines))
	for _, l := range lines {
		out = append(out, l.DebitAmount, l.CreditAmount)
	}
	return out
}

func New(store Store, publisher Publisher, authz AuthZClient, closeClient close.Client, log *zap.Logger) *Handler {
	return &Handler{store: store, publisher: publisher, authz: authz, closeClient: closeClient, log: log}
}

// WithRejectUnregisteredAccountsFrom sets the approved cut-over from which an account code the chart does not
// register can no longer be posted to (ZS-FIN-CTO-003 Q16: "No bootstrap exception in production").
func (h *Handler) WithRejectUnregisteredAccountsFrom(from time.Time) *Handler {
	h.rejectUnregisteredFrom = from
	return h
}

// unregisteredAccountsRefused reports whether, now, a posting to an account the chart does not register is refused.
func (h *Handler) unregisteredAccountsRefused() bool {
	return !h.rejectUnregisteredFrom.IsZero() && !h.now().UTC().Before(h.rejectUnregisteredFrom)
}

// WithClock returns h with its clock replaced, for tests.
func (h *Handler) WithClock(clock func() time.Time) *Handler {
	h.clock = clock
	return h
}

// WithEvidenceGate wires the evidence-requirements gate into finalization
// paths. Without it the gate is not consulted.
func (h *Handler) WithEvidenceGate(c EvidenceChecker) *Handler {
	h.evidence = c
	return h
}

// checkEvidence refuses a finalization when required evidence is missing or
// the evidence service cannot answer. A nil checker means this deployment has
// not wired the gate (tests); production wires it in main.
func (h *Handler) checkEvidence(w http.ResponseWriter, r *http.Request, tenantID, legalEntityID, principalID string, evidenceRefs []string) bool {
	if h.evidence == nil {
		return true
	}
	err := h.evidence.EvaluateSufficient(r.Context(), tenantID, legalEntityID,
		"FINANCE", "JOURNAL_POST", r.Header.Get("X-Correlation-ID"), principalID, evidenceRefs)
	switch {
	case err == nil:
		return true
	case errors.Is(err, evidencereq.ErrEvidenceMissing):
		writeError(w, http.StatusUnprocessableEntity, "evidence_missing", "required evidence is missing")
	default:
		h.log.Error("evidence gate unavailable — failing closed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "evidence_service_unavailable", "")
	}
	return false
}

func (h *Handler) now() time.Time {
	if h.clock != nil {
		return h.clock()
	}
	return time.Now()
}

// periodRefOf is the shadow-gate reference for a stored journal header.
// SHADOW DATE for sites 2 (PostJournal), 4 (commitJournal), 6 (PostApprovedJournal)
// and 8 (ReprocessFailedPosting): header.PostingDate, the date the entry takes
// effect in the ledger (ACC-03), as loaded from the store. A legacy row with a
// NULL posting_date yields the zero Date and the shadow skips (no_date).
func periodRefOf(header *domain.JournalHeader) close.PeriodRef {
	return close.PeriodRef{
		LegalEntityID: header.LegalEntityID,
		PeriodName:    header.FiscalPeriod,
		PostingDate:   header.PostingDate,
		JournalID:     header.JournalID,
	}
}

// reversalPostingDate is the posting date ReverseJournal gives the reversing
// journal: today (UTC), or the original document date if that is in the future.
func (h *Handler) reversalPostingDate(header *domain.JournalHeader) domain.Date {
	d := domain.Date{Time: h.now().UTC().Truncate(24 * time.Hour)}
	if d.Before(header.TransactionDate.Time) {
		// Only reachable for a journal whose document is dated in the future.
		// Posting before the document exists would trip the same invariant
		// CreateJournal refuses, so the reversal follows the document instead.
		d = header.TransactionDate
	}
	return d
}

func RegisterRoutes(r chi.Router, h *Handler) {
	r.Route("/v1/journals", func(r chi.Router) {
		r.Post("/", h.CreateJournal)
		r.Get("/", h.ListJournals)
		r.Get("/{journal_id}", h.GetJournal)
		r.Post("/{journal_id}/validate", h.ValidateJournal)
		r.Post("/{journal_id}/post", h.PostJournal)
		r.Post("/{journal_id}/reverse", h.ReverseJournal)
		r.Post("/{journal_id}/withdraw", h.WithdrawJournal)
		r.Post("/{journal_id}/copy", h.CopyJournal)

		// ACC-03 journal proposal/approval lifecycle.
		r.Post("/{journal_id}/amend", h.AmendDraftJournal)
		r.Post("/{journal_id}/submit", h.SubmitJournal)
		r.Post("/{journal_id}/approve", h.ApproveJournal)
		r.Post("/{journal_id}/reject", h.RejectJournal)
		r.Post("/{journal_id}/request-posting", h.RequestPosting)
		r.Post("/{journal_id}/correct", h.RequestCorrection)
		r.Get("/{journal_id}/available-actions", h.GetAvailableActions)
		r.Get("/{journal_id}/history", h.GetJournalHistory)
		r.Get("/{journal_id}/corrections", h.GetJournalCorrections)
	})
	r.Route("/v1/recurring-journal-templates", func(r chi.Router) {
		r.Post("/", h.CreateRecurringTemplate)
		r.Get("/", h.ListRecurringTemplates)
		r.Get("/{template_id}", h.GetRecurringTemplate)
		r.Post("/{template_id}/generate", h.GenerateRecurringJournal)
		r.Post("/{template_id}/pause", h.SetRecurringStatus("PAUSED"))
		r.Post("/{template_id}/resume", h.SetRecurringStatus("ACTIVE"))
		r.Post("/{template_id}/end", h.SetRecurringStatus("ENDED"))
	})
	r.Route("/v1/trial-balance", func(r chi.Router) {
		r.Post("/compile", h.CompileTrialBalance)
		r.Get("/{snapshot_id}", h.GetTrialBalance)
		r.Post("/{snapshot_id}/validate", h.ValidateTrialBalance)
		r.Get("/{snapshot_id}/metadata", h.GetTrialBalanceMetadata)
		r.Get("/{snapshot_id}/export", h.ExportTrialBalance)
	})
	r.Route("/v1/shadow-ledger/equivalence-reports", func(r chi.Router) {
		r.Post("/", h.CreateShadowEquivalenceReport)
		r.Get("/", h.ListShadowEquivalenceReports)
		r.Get("/{id}", h.GetShadowEquivalenceReport)
	})
	r.Route("/v1/chart-of-accounts", func(r chi.Router) {
		r.Post("/", h.CreateAccount)
		r.Get("/", h.ListAccounts)
		r.Get("/resolve-posting-eligibility", h.ResolvePostingEligibility)
		r.Post("/resolve-posting-eligibility", h.ResolvePostingEligibility)
		r.Get("/as-of", h.GetAccountAsOf)
		r.Post("/as-of", h.GetAccountAsOf)
		r.Get("/{account_code}", h.GetAccount)
		r.Get("/{account_code}/as-of", h.GetAccountAsOf)
		r.Post("/{account_code}/as-of", h.GetAccountAsOf)
		r.Get("/{account_code}/posting-eligibility", h.ResolvePostingEligibility)
		r.Post("/{account_code}/posting-eligibility", h.ResolvePostingEligibility)
		r.Post("/{account_code}/amend", h.AmendAccountVersion)
		r.Post("/{account_code}/activate", h.ActivateAccount)
		r.Post("/{account_code}/deactivate", h.DeactivateAccount)
		r.Post("/{account_code}/reparent", h.ReparentAccount)
		r.Post("/{account_code}/scoped-versions", h.CreateAccountScopeVersion)
		r.Get("/{account_code}/scoped-versions", h.ListAccountScopeVersions)
	})
	r.Route("/v1/account-change-approvals", func(r chi.Router) {
		r.Get("/{change_id}", h.GetAccountChangeApproval)
		r.Post("/{change_id}/approve", h.ApproveAccountChange)
	})
	r.Route("/v1/account-mappings", func(r chi.Router) {
		r.Post("/", h.SetAccountMapping)
		r.Get("/", h.ListAccountMappings)
		r.Get("/ambiguities", h.ListMappingAmbiguities)
		r.Post("/draft", h.CreateMapping)
		r.Get("/{mapping_key}", h.GetAccountMapping)
		r.Get("/{mapping_key}/resolve", h.ResolveAccountMapping)
		r.Get("/{mapping_key}/as-of", h.GetMappingAsOf)
		r.Get("/{mapping_key}/explain", h.ExplainMapping)
		r.Post("/by-id/{mapping_id}/approve", h.ApproveMapping)
		r.Post("/by-id/{mapping_id}/activate", h.ActivateMapping)
		r.Post("/by-id/{mapping_id}/supersede", h.SupersedeMapping)
	})
	r.Post("/v1/certification-watch/sweeps", h.SweepCertifications)
	r.Get("/v1/certification-flags", h.ListCertificationFlags)
	r.Post("/v1/certification-flags/{flag_id}/acknowledge", h.AcknowledgeCertificationFlag)
	r.Route("/v1/postings", func(r chi.Router) {
		// The legacy posting path: deprecated in favour of the accounting kernel, counted per caller (legacy_posting.go).
		r.With(h.legacyPosting("events")).Post("/events", h.PostAccountingEvent)
		r.With(h.legacyPosting("journals")).Post("/journals", h.PostApprovedJournal)
		r.With(h.legacyPosting("reversals")).Post("/reversals", h.CreateReversalPosting)
		r.Get("/by-source", h.GetPostingBySource)
		r.Get("/verify-uniqueness", h.VerifyPostingUniqueness)
		r.Get("/{execution_id}", h.GetPostingExecution)
		r.Get("/{execution_id}/explain", h.ExplainPosting)
		r.Post("/{execution_id}/reprocess", h.ReprocessFailedPosting)
	})
	r.Route("/v1/ledger", func(r chi.Router) {
		r.Get("/entries", h.QueryLedger)
		r.Get("/as-of", h.QueryLedgerAsOf)
		r.Get("/source-entries", h.QuerySourceEntries)
		r.Get("/balance", h.QueryAccountBalance)
		r.Post("/rebuild-balances", h.RebuildDerivedBalanceProjection)
	})
	r.Get("/v1/control-populations/{population}", h.GetControlPopulation)
}

// ── POST /v1/journals ────────────────────────────────────────────────────────

func (h *Handler) CreateJournal(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateJournalRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	h.createJournal(w, r, req, nil, createIntent(req))
}

// createJournal is CreateJournal after the body is decoded, shared with CopyJournal: a copy is a new journal and passes
// every check a new journal passes. copyOf is the journal being copied, or nil. intent is what the caller sent (the create
// body, or the copy body), which the request hash is taken over.
func (h *Handler) createJournal(w http.ResponseWriter, r *http.Request, req domain.CreateJournalRequest, copyOf *string, intent any) {
	if missing := requiredJournalFieldMissing(req); missing != "" {
		writeError(w, http.StatusBadRequest, "missing_field", missing)
		return
	}
	if code, detail := invalidJournalInput(req); code != "" {
		writeError(w, http.StatusBadRequest, code, detail)
		return
	}
	if len(req.Lines) == 0 {
		writeError(w, http.StatusBadRequest, "no_lines", domain.ErrNoLines.Error())
		return
	}
	for _, l := range req.Lines {
		if !exactlyOneNonZero(l.DebitAmount, l.CreditAmount) {
			writeError(w, http.StatusBadRequest, "invalid_line", domain.ErrInvalidLine.Error())
			return
		}
	}
	if !h.amountsFitCurrency(w, r, req.CurrencyCode, req.PostingDate.Time, journalLineAmounts(req.Lines)...) {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	// The body names a tenant and so does the gateway. Only one of them was
	// verified. They used to be allowed to disagree, and the store then wrote
	// the row under the body's tenant while scoping the transaction to the
	// header's — filing a journal into a ledger the caller has no relationship
	// with, invisible to the tenant who created it.
	if req.TenantID != tenantID {
		writeError(w, http.StatusForbidden, "tenant_scope_mismatch", domain.ErrTenantScopeMismatch.Error())
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionCreateJournal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// correlation_id is this command's idempotency key (tracker ID-15). A repeat is answered here, before the period, account and
	// control checks, so a retry gets its journal even after the period has since closed or an account changed; and only when it
	// is the same request: the same correlation_id with another request is 409, never the first journal reported as this one.
	requestHash := journalRequestHash(r, copyOf, intent)
	if existing, existingLines, err := h.store.GetJournalByCorrelationID(r.Context(), tenantID, req.CorrelationID); err != nil {
		h.log.Error("CreateJournal: correlation look-up failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	} else if existing != nil {
		if !existing.AnswersCreate(requestHash) {
			writeJournalKeyConflict(w)
			return
		}
		w.Header().Set("Idempotent-Replay", "true")
		writeJSON(w, http.StatusOK, domain.JournalWithLines{JournalHeader: *existing, Lines: existingLines})
		return
	}

	// A designation is validated even in OPEN: an unrecognised value or one
	// that disagrees with the journal type is a bad request, not something to
	// store and discover at posting time. The dedicated authorization action
	// is checked only when CLOSE_REVIEW actually relies on the designation, so
	// ordinary open-period postings do not need the close-review grant.
	if !domain.ValidCloseJournalDesignation(req.CloseJournalDesignation, req.JournalType) {
		writeError(w, http.StatusUnprocessableEntity, "invalid_close_journal_designation",
			domain.ErrInvalidCloseJournalDesignation.Error())
		return
	}

	// Enforce Period Lock Check with soft-close override support
	if err := h.closeClient.CheckPeriodOpenAt(r.Context(), req.TenantID, close.PeriodRef{
		LegalEntityID: req.LegalEntityID, PeriodName: req.FiscalPeriod,
		// SHADOW DATE (site 1, CreateJournal): the request's own posting_date,
		// validated non-zero by requiredJournalFieldMissing above.
		PostingDate: req.PostingDate,
	}); err != nil {
		switch {
		case errors.Is(err, domain.ErrSoftCloseOverrideRequired):
			if !h.checkSoftCloseOverride(w, r, req.OverrideSoftClose, req.SoftCloseOverrideReason, principalID, req.LegalEntityID) {
				return
			}
			// Override allowed — fall through to create the journal
		case errors.Is(err, domain.ErrCloseJournalsOnly):
			if !h.closeReviewPostingAllowed(w, r, principalID, req.LegalEntityID, req.CloseJournalDesignation, req.JournalType) {
				return
			}
			// Designated close journal, authorized — fall through
		default:
			h.writePeriodErr(w, err)
			return
		}
	}

	// ACC-01 invariant #7: "Control accounts cannot be bypassed by ordinary
	// manual journals where policy restricts direct posting." Enforced for
	// real for any account someone has actually registered — an account
	// code that has never been onboarded into the Chart of Accounts is
	// allowed through unvalidated (an honest, deliberate bootstrap gap: the
	// chart started empty, and every existing caller across this platform
	// posts using account codes nothing has ever validated, so treating an
	// unregistered code as a hard failure would break every one of them the
	// moment this shipped, not just newly-restricted ones).
	if !h.checkAccountRestrictions(w, r, req, principalID) {
		return
	}
	reconBook, ok := h.checkWave2Controls(w, r, req)
	if !ok {
		return
	}

	// ACC-03's book input. §4 makes book_id server-resolvable, so an envelope
	// value is preferred over the body's — the header is set by the gateway
	// from verified context, the body by whoever wrote the JSON.
	env := svcenvelope.MustFromContext(r.Context())
	bookID, reportingBasis := req.BookID, req.ReportingBasis
	if env.BookID != "" {
		bookID = &env.BookID
	}
	if env.ReportingBasis != "" {
		reportingBasis = &env.ReportingBasis
	}
	if reconBook != "" {
		// a reconciliation adjustment lands in the book of the case it settles, or the reconciliation could never see it
		if bookID != nil && *bookID != reconBook {
			writeError(w, http.StatusUnprocessableEntity, "book_mismatch", "a reconciliation adjustment belongs to the book of its case ("+reconBook+")")
			return
		}
		bookID = &reconBook
	}

	var closeJournalDesignation *string
	if req.CloseJournalDesignation != "" {
		d := req.CloseJournalDesignation
		closeJournalDesignation = &d
	}

	header := &domain.JournalHeader{
		JournalID:            uuid.NewString(),
		TenantID:             req.TenantID,
		LegalEntityID:        req.LegalEntityID,
		FiscalPeriod:         req.FiscalPeriod,
		Status:               domain.JournalStatusPending,
		Description:          req.Description,
		CreatedByPrincipalID: principalID,
		CorrelationID:        req.CorrelationID,
		SourceEventID:        req.SourceEventID,
		GovernanceDecisionID: req.GovernanceDecisionID,

		JournalType:             req.JournalType,
		TransactionDate:         req.TransactionDate,
		PostingDate:             req.PostingDate,
		CurrencyCode:            req.CurrencyCode,
		BookID:                  bookID,
		ReportingBasis:          reportingBasis,
		EvidenceRefs:            mergeEvidenceRefs(req.EvidenceRefs, env.EvidenceRefs),
		SoftCloseOverrideReason: &req.SoftCloseOverrideReason,
		CloseJournalDesignation: closeJournalDesignation,
		JournalPurpose:          optionalString(req.JournalPurpose),
		CopyOfJournalID:         copyOf,
		ReconciliationCaseID:    optionalString(req.ReconciliationCaseID),
		RequestHash:             &requestHash,

		// ACC-03: every ordinary journal a human creates starts as a
		// proposal nobody has acted on yet — explicit here rather than
		// left to a store-layer default, since the handler is where this
		// service's actual intent belongs.
		ApprovalStatus: domain.ApprovalStatusDraft,
	}
	lines := make([]domain.JournalLine, len(req.Lines))
	for i, l := range req.Lines {
		lines[i] = domain.JournalLine{
			AccountCode:        l.AccountCode,
			DebitAmount:        l.DebitAmount,
			CreditAmount:       l.CreditAmount,
			Description:        l.Description,
			TaxCode:            l.TaxCode,
			TaxLogicSnapshotID: l.TaxLogicSnapshotID,
			Dimensions:         l.Dimensions,
			CounterpartyID:     l.CounterpartyID,
		}
	}

	resultLines, created, err := h.store.CreateJournal(r.Context(), header, lines)
	if err != nil {
		// tenant_id and legal_entity_id are compared against uuid columns, so a
		// non-UUID is a bad field — a 400 naming them, not a 503 implying the
		// ledger is down.
		if errors.Is(err, domain.ErrInvalidIdentifier) {
			writeError(w, http.StatusBadRequest, "invalid_field",
				"tenant_id and legal_entity_id must both be UUIDs")
			return
		}
		// a concurrent request with the same correlation_id won the insert, and it was another request
		if errors.Is(err, domain.ErrIdempotencyKeyConflict) {
			writeJournalKeyConflict(w)
			return
		}
		h.log.Error("CreateJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	// created=false means a concurrent request with this correlation_id and
	// the same request hash created the journal first — a client retry, not
	// a genuinely new journal. Return the original journal with 200, not a
	// duplicate with 201.
	if !created {
		w.Header().Set("Idempotent-Replay", "true")
		writeJSON(w, http.StatusOK, domain.JournalWithLines{JournalHeader: *header, Lines: resultLines})
		return
	}

	writeJSON(w, http.StatusCreated, domain.JournalWithLines{JournalHeader: *header, Lines: resultLines})
}

// checkAccountRestrictions is ACC-01 invariant #7 enforced for real: a
// registered account that is INACTIVE may never be posted to, and a
// registered control account with direct_posting_restricted=true requires
// both the caller's explicit opt-in (OverrideControlAccountRestriction)
// AND a separate, more sensitive authorization
// (actionOverridePostingRestriction) to be posted to directly. An account
// code the chart has never heard of is let through unvalidated — see
// CreateJournal's own call-site comment for why that bootstrap gap is
// deliberate, not an oversight. Writes its own HTTP response and returns
// false on any rejection.
func (h *Handler) checkAccountRestrictions(w http.ResponseWriter, r *http.Request, req domain.CreateJournalRequest, principalID string) bool {
	seen := map[string]bool{}
	for _, l := range req.Lines {
		if seen[l.AccountCode] {
			continue // avoid re-checking (and re-authorizing) the same account twice in one journal
		}
		seen[l.AccountCode] = true

		acct, err := h.store.GetAccountByCode(r.Context(), req.TenantID, l.AccountCode)
		if errors.Is(err, domain.ErrAccountNotFound) {
			// ZS-FIN-CTO-003 Q16: from the approved cut-over an unregistered code is refused, on every posting path.
			if h.unregisteredAccountsRefused() {
				writeError(w, http.StatusUnprocessableEntity, "account_not_registered",
					domain.ErrAccountNotRegistered.Error()+": "+l.AccountCode)
				return false
			}
			continue // unregistered legacy account code — allowed until the cut-over, see caller comment
		}
		if err != nil {
			h.log.Error("checkAccountRestrictions: store unavailable", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
			return false
		}
		status := acct.Status
		bookRef := ""
		if req.BookID != nil {
			bookRef = *req.BookID
		}
		on := req.PostingDate.Time
		if on.IsZero() {
			on = time.Now().UTC()
		}
		if st, overridden, serr := h.scopedAccountStatus(r.Context(), req.TenantID, l.AccountCode, req.LegalEntityID, bookRef, on); serr != nil {
			h.log.Error("checkAccountRestrictions: scoped account status unavailable", zap.Error(serr))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
			return false
		} else if overridden {
			status = st
		}
		if status != "ACTIVE" {
			writeError(w, http.StatusUnprocessableEntity, "account_inactive",
				domain.ErrAccountInactive.Error()+": "+l.AccountCode)
			return false
		}
		if acct.IsControlAccount && acct.DirectPostingRestricted {
			if !req.OverrideControlAccountRestriction {
				writeError(w, http.StatusUnprocessableEntity, "control_account_posting_restricted",
					domain.ErrControlAccountPostingRestricted.Error()+": "+l.AccountCode)
				return false
			}
			if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionOverridePostingRestriction); err != nil {
				h.writeAuthzErr(w, err)
				return false
			}
		}
	}
	return true
}

// checkSoftCloseOverride enforces the soft-close posting restriction
// (ZS-SVC-B-001 ACC-14 §10.1, ZS global accounting kernel §10.1/§10.2).
// When a period is in SOFT_CLOSE (posting_policy RESTRICTED), ordinary
// posting is refused unless the caller explicitly declares an override,
// holds the GL_SOFT_CLOSE_POSTING_OVERRIDE authorization action, AND
// provides a non-empty reason string that is persisted on the journal
// header and emitted in outbox events. Unlike the control-account
// override, the reason is mandatory here per the kernel standard.
func (h *Handler) checkSoftCloseOverride(w http.ResponseWriter, r *http.Request, overrideFlag bool, reason string, principalID, legalEntityID string) bool {
	if !overrideFlag {
		writeError(w, http.StatusPreconditionFailed, "soft_close_override_required",
			domain.ErrSoftCloseOverrideRequired.Error())
		return false
	}
	if reason == "" || len(strings.TrimSpace(reason)) == 0 {
		writeError(w, http.StatusBadRequest, "soft_close_override_reason_required",
			"soft_close_override_reason is required and must be non-empty when override_soft_close is true")
		return false
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionOverrideSoftClose); err != nil {
		h.writeAuthzErr(w, err)
		return false
	}
	return true
}

// authorizeCloseReviewPosting is the CLOSE_REVIEW gate for a designated close
// journal. It is deliberately separate from checkSoftCloseOverride: SOFT_CLOSE
// admits an arbitrary posting only with an elevated reason, while CLOSE_REVIEW
// admits only a journal whose persisted designation names a recognised close
// workflow. An empty designation is an ordinary journal and is refused with
// ErrCloseJournalsOnly; the caller must also hold GL_CLOSE_REVIEW_POSTING.
//
// The period state itself is checked by the close client before this runs.
// Nothing here can turn a CLOSED result into an allowance: the handler only
// calls this for ErrCloseJournalsOnly.
func (h *Handler) authorizeCloseReviewPosting(ctx context.Context, principalID, legalEntityID, designation string, journalType domain.JournalType) error {
	if designation == "" {
		return domain.ErrCloseJournalsOnly
	}
	if !domain.ValidCloseJournalDesignation(designation, journalType) {
		return domain.ErrInvalidCloseJournalDesignation
	}
	return h.authz.CheckAllowed(ctx, principalID, legalEntityID, actionCloseReviewPosting)
}

// closeReviewPostingAllowed is authorizeCloseReviewPosting with the HTTP
// response written for the handler paths that have a ResponseWriter.
func (h *Handler) closeReviewPostingAllowed(w http.ResponseWriter, r *http.Request, principalID, legalEntityID, designation string, journalType domain.JournalType) bool {
	err := h.authorizeCloseReviewPosting(r.Context(), principalID, legalEntityID, designation, journalType)
	switch {
	case err == nil:
		return true
	case errors.Is(err, domain.ErrCloseJournalsOnly):
		h.writePeriodErr(w, err)
	case errors.Is(err, domain.ErrInvalidCloseJournalDesignation):
		writeError(w, http.StatusUnprocessableEntity, "invalid_close_journal_designation", err.Error())
	default:
		h.writeAuthzErr(w, err)
	}
	return false
}

// closeJournalDesignationOf returns a stored designation, or "" when the
// journal is ordinary. It keeps the nil-pointer handling out of every period
// check that needs to ask "is this a designated close journal?".
func closeJournalDesignationOf(header *domain.JournalHeader) string {
	if header.CloseJournalDesignation == nil {
		return ""
	}
	return *header.CloseJournalDesignation
}

// ── GET /v1/journals/{journal_id} ────────────────────────────────────────────

func (h *Handler) GetJournal(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	header, lines, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("GetJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	if !h.workloadMayRead(w, r, header) {
		return
	}
	if !h.resolveIntercompanyLines(w, r, header.TenantID, lines) {
		return
	}
	kind, err := h.sourceExecutionKind(r.Context(), header) // tracker TR-05b1
	if err != nil {
		h.log.Error("GetJournal: the journal's posting execution could not be read", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, domain.JournalWithLines{JournalHeader: *header, Lines: lines, SourceExecutionKind: kind})
}

// resolveIntercompanyLines sets IsIntercompanyAccount on each line from the
// current chart of accounts (ACC-01's IsIntercompanyAccount) — ACC-11 §14's
// "Server-resolved: intercompany accounts", read by intercompany-accounting-svc's
// MatchEntry off this same GetJournal response (SPEC_DEVIATIONS A5) rather
// than a separate endpoint this service does not otherwise expose. It reuses
// the same GetAccountByCode call and the same "unregistered code passes
// through" posture checkAccountRestrictions already uses: an account code
// the chart has never heard of resolves to false, not an error. Writes its
// own HTTP response and returns false only on a genuine store outage.
func (h *Handler) resolveIntercompanyLines(w http.ResponseWriter, r *http.Request, tenantID string, lines []domain.JournalLine) bool {
	cache := map[string]bool{}
	for i := range lines {
		code := lines[i].AccountCode
		isIC, ok := cache[code]
		if !ok {
			acct, err := h.store.GetAccountByCode(r.Context(), tenantID, code)
			if err != nil && !errors.Is(err, domain.ErrAccountNotFound) {
				h.log.Error("GetJournal: intercompany-account resolution unavailable", zap.Error(err))
				writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
				return false
			}
			isIC = acct != nil && acct.IsIntercompanyAccount
			cache[code] = isIC
		}
		lines[i].IsIntercompanyAccount = isIC
	}
	return true
}

// ── GET /v1/journals ──────────────────────────────────────────────────────────
//
// Scoped to the caller's VERIFIED tenant, not to the tenant_id in the query
// string. It used to be the other way around: GetJournal filtered by the
// gateway-verified X-Tenant-Id and answered 404 for another tenant's journal,
// while ListJournals passed the query parameter straight through to the WHERE
// clause. So the boundary this service enforced one journal at a time could be
// stepped over wholesale — `?tenant_id=<anyone>` returned that tenant's entire
// general ledger, every entity, every period, amounts and all. A read that
// needs no id to guess is the worse of the two leaks, and it was the unguarded
// one.
//
// tenant_id is still accepted, because callers inside the estate send it
// (accounts-receivable-svc, financial-close-svc, consolidation-svc), but it is
// now only permitted to agree with the verified scope. Disagreement is refused
// outright rather than served under either tenant, and rather than answered
// with an empty list — an empty register reads as "this tenant has no
// journals", which is a different and more misleading claim than "no".
func (h *Handler) ListJournals(w http.ResponseWriter, r *http.Request) {
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	q := r.URL.Query()
	if claimed := q.Get("tenant_id"); claimed != "" && claimed != tenantID {
		writeError(w, http.StatusForbidden, "tenant_scope_mismatch", domain.ErrTenantScopeMismatch.Error())
		return
	}

	limit, ok := parseLimit(w, q.Get("limit"))
	if !ok {
		return
	}

	filter := domain.ListJournalsFilter{
		TenantID:      tenantID,
		LegalEntityID: q.Get("legal_entity_id"),
		FiscalPeriod:  q.Get("fiscal_period"),
		Status:        q.Get("status"),
		Limit:         limit,
	}

	journals, err := h.store.ListJournals(r.Context(), filter)
	if err != nil {
		if errors.Is(err, domain.ErrInvalidIdentifier) {
			// legal_entity_id is compared as text, so it cannot land here; the
			// verified tenant is the only uuid comparison left, and a gateway
			// that forwarded a non-UUID tenant scope is a fault worth naming
			// rather than reporting as a dead store.
			writeError(w, http.StatusBadRequest, "invalid_field", "tenant scope must be a UUID")
			return
		}
		h.log.Error("ListJournals: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	// A nil slice marshals to JSON null, which every caller then has to
	// special-case. An empty ledger is an empty list.
	if journals == nil {
		journals = []domain.JournalHeader{}
	}
	writeJSON(w, http.StatusOK, journals)
}

// ── POST /v1/trial-balance/compile ──────────────────────────────────────────

// CompileTrialBalance is ACC-15's real, durable trial-balance capability:
// the platform's own authoritative compilation, pinned to an explicit
// ledger watermark, replacing what used to be every caller (financial-
// close-svc included) re-deriving one ad hoc from raw journal pages. See
// migration 000006 and master-register-findings-2026-08-27.md §3.32.
func (h *Handler) CompileTrialBalance(w http.ResponseWriter, r *http.Request) {
	var req domain.CompileTrialBalanceRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.FiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id and fiscal_period are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	// ACC-15 GenerateTrialBalance is a command with an Idempotency-Key (tracker ID-13): each compile writes a dataset and
	// raises trial-balance.generated, so a retry must be told apart from a new request.
	key, ok := requireCommandKey(w, r)
	if !ok {
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionCompileTrialBalance); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	snap, replayed, err := h.store.CompileTrialBalance(r.Context(), tenantID, req.LegalEntityID, req.FiscalPeriod, strings.TrimSpace(req.BookID), principalID, key)
	if errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
		return
	}
	if err != nil {
		h.log.Error("CompileTrialBalance: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if snap.Lines == nil {
		snap.Lines = []domain.TrialBalanceLine{}
	}
	writeCreatedOrReplay(w, snap, replayed)
}

// ── POST /v1/trial-balance/{snapshot_id}/validate ───────────────────────────

// ValidateTrialBalance is ACC-15 ValidateTrialBalance. 200 with the VALIDATED dataset; 422 trial_balance_mismatch with
// the recorded reconciliation when it does not agree with the ledger; 409 when it is superseded, a newer dataset of
// the scope is already validated, or it predates the generation metadata.
func (h *Handler) ValidateTrialBalance(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	snapshotID := chi.URLParam(r, "snapshot_id")
	cur, err := h.store.GetTrialBalance(r.Context(), tenantID, snapshotID)
	if !h.trialBalanceFound(w, err) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, cur.LegalEntityID, actionValidateTrialBalance); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	snap, err := h.store.ValidateTrialBalance(r.Context(), tenantID, snapshotID, principalID)
	switch {
	case errors.Is(err, domain.ErrTrialBalanceMismatch):
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "trial_balance_mismatch", "message": domain.ErrTrialBalanceMismatch.Error(), "validation": snap.Validation,
		})
		return
	case errors.Is(err, domain.ErrTrialBalanceSuperseded):
		writeError(w, http.StatusConflict, "trial_balance_superseded", err.Error())
		return
	case errors.Is(err, domain.ErrTrialBalanceNewerValidated):
		writeError(w, http.StatusConflict, "trial_balance_newer_validated", err.Error())
		return
	case errors.Is(err, domain.ErrTrialBalanceNotValidatable):
		writeError(w, http.StatusConflict, "trial_balance_not_validatable", err.Error())
		return
	case !h.trialBalanceFound(w, err):
		return
	}
	if snap.Lines == nil {
		snap.Lines = []domain.TrialBalanceLine{}
	}
	writeJSON(w, http.StatusOK, snap)
}

// trialBalanceFound writes the not-found / unavailable answer for err and reports whether there was none.
func (h *Handler) trialBalanceFound(w http.ResponseWriter, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, domain.ErrTrialBalanceNotFound):
		writeError(w, http.StatusNotFound, "trial_balance_not_found", "")
	default:
		h.log.Error("trial balance: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
	}
	return false
}

// ── GET /v1/trial-balance/{snapshot_id}/metadata ────────────────────────────

// GetTrialBalanceMetadata is ACC-15 GetGenerationMetadata: scope, watermarks, totals, creator and lifecycle.
func (h *Handler) GetTrialBalanceMetadata(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	md, err := h.store.GetTrialBalanceMetadata(r.Context(), tenantID, chi.URLParam(r, "snapshot_id"))
	if !h.trialBalanceFound(w, err) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, md.Snapshot.LegalEntityID, actionViewTrialBalance); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, md)
}

// ── GET /v1/trial-balance/{snapshot_id}/export ──────────────────────────────

// ExportTrialBalance is ACC-15 ExportTrialBalance: the dataset as CSV (account_code, debit_total, credit_total,
// net_balance), with its identity, state and watermarks in response headers so a file is never separated from what it
// is. It needs GL_TRIAL_BALANCE_EXPORT on the entity; viewing does not imply it.
func (h *Handler) ExportTrialBalance(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	snap, err := h.store.GetTrialBalance(r.Context(), tenantID, chi.URLParam(r, "snapshot_id"))
	if !h.trialBalanceFound(w, err) {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionExportTrialBalance); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	var b strings.Builder
	cw := csv.NewWriter(&b)
	_ = cw.Write([]string{"account_code", "debit_total", "credit_total", "net_balance"})
	for _, l := range snap.Lines {
		dr, cr := "", ""
		if l.DebitTotal != nil {
			dr = *l.DebitTotal
		}
		if l.CreditTotal != nil {
			cr = *l.CreditTotal
		}
		_ = cw.Write([]string{l.AccountCode, dr, cr, l.NetBalance})
	}
	cw.Flush()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"trial-balance-%s.csv\"", snap.TrialBalanceSnapshotID))
	w.Header().Set("X-Trial-Balance-Id", snap.TrialBalanceSnapshotID)
	w.Header().Set("X-Trial-Balance-Status", snap.Status)
	w.Header().Set("X-Ledger-Watermark", strconv.FormatInt(snap.LedgerWatermark, 10))
	if snap.LedgerEntryWatermark != nil {
		w.Header().Set("X-Ledger-Entry-Watermark", strconv.FormatInt(*snap.LedgerEntryWatermark, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(b.String()))
}

// ── GET /v1/trial-balance/{snapshot_id} ─────────────────────────────────────

func (h *Handler) GetTrialBalance(w http.ResponseWriter, r *http.Request) {
	snapshotID := chi.URLParam(r, "snapshot_id")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	snap, err := h.store.GetTrialBalance(r.Context(), tenantID, snapshotID)
	if errors.Is(err, domain.ErrTrialBalanceNotFound) {
		writeError(w, http.StatusNotFound, "trial_balance_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("GetTrialBalance: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	if err := h.authz.CheckAllowed(r.Context(), principalID, snap.LegalEntityID, actionViewTrialBalance); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if snap.Lines == nil {
		snap.Lines = []domain.TrialBalanceLine{}
	}
	writeJSON(w, http.StatusOK, snap)
}

// ── ACC-01 Chart of Accounts ─────────────────────────────────────────────────

// CreateAccount is ACC-01's real posting-account master — see migration
// 000007's doc comment and this package's own domain doc comment for why
// this is a separate authority from journal state even though it lives in
// this same deployable process.
func (h *Handler) CreateAccount(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateAccountRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.AccountCode == "" || req.AccountName == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "account_code and account_name are required")
		return
	}
	if !domain.IsValidAccountType(req.AccountType) {
		writeError(w, http.StatusBadRequest, "invalid_field", domain.ErrInvalidAccountType.Error())
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionCreateAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	a := &domain.Account{
		AccountID:               uuid.NewString(),
		TenantID:                tenantID,
		AccountCode:             req.AccountCode,
		AccountName:             req.AccountName,
		AccountType:             req.AccountType,
		ParentAccountID:         req.ParentAccountID,
		IsControlAccount:        req.IsControlAccount,
		DirectPostingRestricted: req.DirectPostingRestricted,
		IsIntercompanyAccount:   req.IsIntercompanyAccount,
		Status:                  "ACTIVE",
		CreatedAt:               time.Now().UTC(),
		CreatedByPrincipalID:    principalID,
	}
	if err := h.store.CreateAccount(r.Context(), a); err != nil {
		switch {
		case errors.Is(err, domain.ErrAccountAlreadyExists):
			writeError(w, http.StatusConflict, "account_already_exists", err.Error())
		case errors.Is(err, domain.ErrParentAccountNotFound):
			writeError(w, http.StatusBadRequest, "parent_account_not_found", err.Error())
		default:
			h.log.Error("CreateAccount: store unavailable", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		}
		return
	}
	writeJSON(w, http.StatusCreated, a)
}

// AmendAccountVersion appends a new version of an existing account. Omitted
// fields keep their current values; an explicit null parent clears the parent.
// The current chart row is advanced as a projection, but the prior version is
// never overwritten — account_versions retains the full prior interval and
// GetAccountAsOf reconstructs it.
func (h *Handler) AmendAccountVersion(w http.ResponseWriter, r *http.Request) {
	accountCode := chi.URLParam(r, "account_code")
	var req domain.AmendAccountVersionRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	// Idempotency-Key is mandatory on this command (SPEC_DEVIATIONS A6/B12):
	// it appends a version, and expected_version alone cannot stop a retry
	// from appending a second one.
	idempotencyKey := strings.TrimSpace(r.Header.Get(svcenvelope.HeaderIdempotencyKey))
	if idempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "missing_idempotency_key", "Idempotency-Key header is required for account amendments")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionAmendAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	current, err := h.store.GetAccountByCode(r.Context(), tenantID, accountCode)
	if errors.Is(err, domain.ErrAccountNotFound) {
		writeError(w, http.StatusNotFound, "account_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("AmendAccountVersion: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	updated := *current
	if req.AccountName != nil {
		name := strings.TrimSpace(*req.AccountName)
		if name == "" {
			writeError(w, http.StatusBadRequest, "invalid_field", "account_name must not be empty")
			return
		}
		updated.AccountName = name
	}
	if req.AccountType != nil {
		if !domain.IsValidAccountType(*req.AccountType) {
			writeError(w, http.StatusBadRequest, "invalid_field", domain.ErrInvalidAccountType.Error())
			return
		}
		updated.AccountType = *req.AccountType
	}
	if req.ParentAccountIDSet {
		updated.ParentAccountID = req.ParentAccountID
	}
	if req.IsControlAccount != nil {
		updated.IsControlAccount = *req.IsControlAccount
	}
	if req.DirectPostingRestricted != nil {
		updated.DirectPostingRestricted = *req.DirectPostingRestricted
	}
	if req.IsIntercompanyAccount != nil {
		updated.IsIntercompanyAccount = *req.IsIntercompanyAccount
	}

	effectiveFrom := time.Now().UTC()
	if req.EffectiveFrom != nil {
		effectiveFrom = req.EffectiveFrom.Time
	}
	result, pending, replay, err := h.store.AmendAccountVersion(r.Context(), tenantID, accountCode, idempotencyKey,
		req.ExpectedVersion, effectiveFrom, &updated, req.Reason, req.EvidenceRefs, req.SourcePolicyRef, principalID)
	if err != nil {
		if h.writeAccountVersionErr(w, err) {
			return
		}
		h.log.Error("AmendAccountVersion: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if replay {
		// A retried command returns the recorded result without executing
		// again; the header says so explicitly.
		w.Header().Set("Idempotent-Replay", "true")
	}
	if pending != nil {
		// A control-account amendment is not applied yet (SPEC_DEVIATIONS
		// A4/B16): a different principal must call ApproveAccountChange.
		writeJSON(w, http.StatusAccepted, pending)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// writeAccountVersionErr maps the shared versioned-account failures to stable
// API errors. It returns true when the error was recognised.
func (h *Handler) writeAccountVersionErr(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, domain.ErrAccountNotFound):
		writeError(w, http.StatusNotFound, "account_not_found", "")
	case errors.Is(err, domain.ErrAccountVersionConflict):
		writeError(w, http.StatusConflict, "account_version_conflict", err.Error())
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	case errors.Is(err, domain.ErrParentAccountNotFound):
		writeError(w, http.StatusBadRequest, "parent_account_not_found", err.Error())
	case errors.Is(err, domain.ErrAccountEffectiveDate):
		writeError(w, http.StatusUnprocessableEntity, "effective_date_invalid", err.Error())
	case errors.Is(err, domain.ErrAccountHierarchyCycle):
		writeError(w, http.StatusUnprocessableEntity, "hierarchy_cycle", err.Error())
	case errors.Is(err, domain.ErrAccountHierarchyBackdated):
		writeError(w, http.StatusUnprocessableEntity, "hierarchy_backdated", err.Error())
	case errors.Is(err, domain.ErrAccountChangeAlreadyPending):
		writeError(w, http.StatusConflict, "account_change_already_pending", err.Error())
	case errors.Is(err, domain.ErrAccountChangeReasonRequired):
		writeError(w, http.StatusBadRequest, "reason_required", err.Error())
	default:
		return false
	}
	return true
}

// ResolvePostingEligibility is ACC-01's read contract used by the posting
// engine before a journal line is accepted. It reproduces ACC-04's inline
// rules exactly — unregistered codes stay postable, INACTIVE accounts do not,
// control accounts with direct posting restricted need the same explicit,
// separately authorized override — while answering with a stable shape a
// caller can persist or explain rather than only a boolean.
func (h *Handler) ResolvePostingEligibility(w http.ResponseWriter, r *http.Request) {
	var req domain.ResolvePostingEligibilityRequest
	if r.Method == http.MethodPost {
		if !decodeOptionalJSON(w, r, &req) {
			return
		}
	}

	accountCode := chi.URLParam(r, "account_code")
	if accountCode == "" {
		accountCode = req.AccountCode
	}
	q := r.URL.Query()
	if accountCode == "" {
		accountCode = q.Get("account_code")
	}
	if accountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "account_code is required")
		return
	}
	if req.LegalEntityID == "" {
		req.LegalEntityID = q.Get("legal_entity_id")
	}
	if !req.OverrideControlAccountRestriction {
		if v := q.Get("override_control_account_restriction"); v != "" {
			override, err := strconv.ParseBool(v)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_field", "override_control_account_restriction must be true or false")
				return
			}
			req.OverrideControlAccountRestriction = override
		}
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	acct, err := h.store.GetAccountByCode(r.Context(), tenantID, accountCode)
	if errors.Is(err, domain.ErrAccountNotFound) {
		e := domain.EvaluatePostingEligibility(accountCode, nil, false)
		if h.unregisteredAccountsRefused() {
			e.Eligible, e.Reason = false, domain.ErrAccountNotRegistered.Error()
		}
		writeJSON(w, http.StatusOK, e)
		return
	}
	if err != nil {
		h.log.Error("ResolvePostingEligibility: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	if req.LegalEntityID != "" {
		if st, overridden, serr := h.scopedAccountStatus(r.Context(), tenantID, accountCode, req.LegalEntityID, q.Get("book_id"), time.Now().UTC()); serr == nil && overridden {
			scoped := *acct
			scoped.Status = st
			acct = &scoped
		}
	}
	eligibility := domain.EvaluatePostingEligibility(accountCode, acct, req.OverrideControlAccountRestriction)
	if eligibility.RequiresOverride && req.OverrideControlAccountRestriction {
		scope := req.LegalEntityID
		if scope == "" {
			scope = coaPlatformScopeID
		}
		if err := h.authz.CheckAllowed(r.Context(), principalID, scope, actionOverridePostingRestriction); err != nil {
			h.writeAuthzErr(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, eligibility)
}

// GetAccountAsOf answers the point-in-time read over AmendAccountVersion's
// history: which version of this account was in force at as_of. The natural
// callers are audit/reporting reconstructions and any consumer that must
// explain what the posting engine could have seen on an earlier date.
func (h *Handler) GetAccountAsOf(w http.ResponseWriter, r *http.Request) {
	var req domain.GetAccountAsOfRequest
	if r.Method == http.MethodPost {
		if !decodeOptionalJSON(w, r, &req) {
			return
		}
	}
	q := r.URL.Query()
	accountCode := chi.URLParam(r, "account_code")
	if accountCode == "" {
		accountCode = req.AccountCode
	}
	if accountCode == "" {
		accountCode = q.Get("account_code")
	}
	if accountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "account_code is required")
		return
	}

	asOf := req.AsOf
	if asOf == nil {
		for _, key := range []string{"as_of", "at", "effective_at"} {
			if raw := q.Get(key); raw != "" {
				var parsed domain.EffectiveDate
				if err := json.Unmarshal([]byte(strconv.Quote(raw)), &parsed); err != nil {
					writeError(w, http.StatusBadRequest, "invalid_field", domain.ErrAccountEffectiveDateRequired.Error())
					return
				}
				asOf = &parsed
				break
			}
		}
	}
	if asOf == nil {
		writeError(w, http.StatusBadRequest, "missing_field", domain.ErrAccountEffectiveDateRequired.Error())
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if entity := q.Get("legal_entity_id"); entity != "" {
		if st, ok := h.scopedAccounts(); ok {
			scoped, err := st.GetScopedAccountAsOf(r.Context(), tenantID, accountCode, entity, q.Get("book_id"), asOf.Time)
			if errors.Is(err, domain.ErrAccountNotFound) {
				writeError(w, http.StatusNotFound, "account_not_found", "")
				return
			}
			if err != nil {
				h.log.Error("GetAccountAsOf: store unavailable", zap.Error(err))
				writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
				return
			}
			writeJSON(w, http.StatusOK, scoped)
			return
		}
	}
	version, err := h.store.GetAccountAsOf(r.Context(), tenantID, accountCode, asOf.Time)
	if errors.Is(err, domain.ErrAccountNotFound) {
		writeError(w, http.StatusNotFound, "account_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("GetAccountAsOf: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, version)
}

// ReparentAccount changes an account's position in the chart hierarchy. The
// store enforces the cycle guard and refuses a backdated effective date; the
// handler's own guard is the structural one — a request that never names the
// parent key at all is refused rather than treated as "make it a root".
func (h *Handler) ReparentAccount(w http.ResponseWriter, r *http.Request) {
	accountCode := chi.URLParam(r, "account_code")
	var req domain.ReparentAccountRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	// Idempotency-Key is mandatory on this command (SPEC_DEVIATIONS A6/B12):
	// it appends a version, and expected_version alone cannot stop a retry
	// from appending a second one.
	idempotencyKey := strings.TrimSpace(r.Header.Get(svcenvelope.HeaderIdempotencyKey))
	if idempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "missing_idempotency_key", "Idempotency-Key header is required for a hierarchy change")
		return
	}

	if !req.ParentAccountIDSet {
		writeError(w, http.StatusBadRequest, "missing_field", "parent_account_id is required; send an explicit null to make the account a root")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionReparentAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	effectiveFrom := time.Now().UTC()
	if req.EffectiveFrom != nil {
		effectiveFrom = req.EffectiveFrom.Time
	}
	updated, pending, replay, err := h.store.ReparentAccount(r.Context(), tenantID, accountCode, idempotencyKey,
		req.ParentAccountID, req.ExpectedVersion, effectiveFrom, req.Reason, req.EvidenceRefs, req.SourcePolicyRef, principalID)
	if err != nil {
		if h.writeAccountVersionErr(w, err) {
			return
		}
		h.log.Error("ReparentAccount: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if replay {
		// A retried command returns the recorded result without executing
		// again; the header says so explicitly.
		w.Header().Set("Idempotent-Replay", "true")
	}
	if pending != nil {
		// A reparent touching a control account is not applied yet
		// (SPEC_DEVIATIONS A4/B16): a different principal must call
		// ApproveAccountChange.
		writeJSON(w, http.StatusAccepted, pending)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// ApproveAccountChange is ACC-01's maker-checker second step: a different
// principal than whoever proposed a control-account reparent or amendment
// (ReparentAccount/AmendAccountVersion) applies it for real. See migration
// 000031's doc comment (SPEC_DEVIATIONS A4/B16).
func (h *Handler) ApproveAccountChange(w http.ResponseWriter, r *http.Request) {
	changeID := chi.URLParam(r, "change_id")

	idempotencyKey := strings.TrimSpace(r.Header.Get(svcenvelope.HeaderIdempotencyKey))
	if idempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "missing_idempotency_key", "Idempotency-Key header is required to approve an account change")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionApproveAccountChange); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	result, replay, err := h.store.ApproveAccountChange(r.Context(), tenantID, changeID, principalID, idempotencyKey)
	if err != nil {
		switch {
		case errors.Is(err, domain.ErrAccountChangeNotFound):
			writeError(w, http.StatusNotFound, "account_change_not_found", "")
		case errors.Is(err, domain.ErrAccountChangeNotPending):
			writeError(w, http.StatusConflict, "account_change_not_pending", err.Error())
		case errors.Is(err, domain.ErrAccountChangeSelfApproval):
			writeError(w, http.StatusForbidden, "self_approval_not_permitted", err.Error())
		case h.writeAccountVersionErr(w, err):
		default:
			h.log.Error("ApproveAccountChange: store unavailable", zap.Error(err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		}
		return
	}
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeJSON(w, http.StatusOK, result)
}

// GetAccountChangeApproval returns one pending or decided material account
// change, so a caller can display or act on what ReparentAccount/
// AmendAccountVersion handed back as 202 Accepted.
func (h *Handler) GetAccountChangeApproval(w http.ResponseWriter, r *http.Request) {
	changeID := chi.URLParam(r, "change_id")

	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}

	change, err := h.store.GetAccountChangeApproval(r.Context(), tenantID, changeID)
	if errors.Is(err, domain.ErrAccountChangeNotFound) {
		writeError(w, http.StatusNotFound, "account_change_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("GetAccountChangeApproval: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, change)
}

func (h *Handler) GetAccount(w http.ResponseWriter, r *http.Request) {
	accountCode := chi.URLParam(r, "account_code")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	a, err := h.store.GetAccountByCode(r.Context(), tenantID, accountCode)
	if errors.Is(err, domain.ErrAccountNotFound) {
		writeError(w, http.StatusNotFound, "account_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("GetAccount: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, a)
}

func (h *Handler) ListAccounts(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccount); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	accounts, err := h.store.ListAccounts(r.Context(), tenantID)
	if err != nil {
		h.log.Error("ListAccounts: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if accounts == nil {
		accounts = []domain.Account{}
	}
	writeJSON(w, http.StatusOK, accounts)
}

// ActivateAccount reactivates a previously deactivated account. It mirrors
// DeactivateAccount exactly — same path, same identity/authz requirements, an
// optional body rather than a required one — and only the direction of the
// status transition differs. The historical version capture is shared by both.
func (h *Handler) ActivateAccount(w http.ResponseWriter, r *http.Request) {
	h.changeAccountState(w, r, "ActivateAccount", actionActivateAccount, h.store.ActivateAccount)
}

func (h *Handler) DeactivateAccount(w http.ResponseWriter, r *http.Request) {
	h.changeAccountState(w, r, "DeactivateAccount", actionDeactivateAccount, h.store.DeactivateAccount)
}

func (h *Handler) changeAccountState(
	w http.ResponseWriter,
	r *http.Request,
	opName, action string,
	op func(ctx context.Context, tenantID, accountCode string, expectedVersion int64, effectiveFrom time.Time, reason string, evidenceRefs []string, principalID string) (*domain.Account, error),
) {
	accountCode := chi.URLParam(r, "account_code")
	var req domain.DeactivateAccountRequest
	if !decodeOptionalJSON(w, r, &req) {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, action); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	effectiveFrom := time.Now().UTC()
	if req.EffectiveFrom != nil {
		effectiveFrom = req.EffectiveFrom.Time
	}
	updated, err := op(r.Context(), tenantID, accountCode, req.ExpectedVersion, effectiveFrom, req.Reason, req.EvidenceRefs, principalID)
	if err != nil {
		if h.writeAccountVersionErr(w, err) {
			return
		}
		h.log.Error(opName+": store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// ── ACC-02 Account Mapping ───────────────────────────────────────────────────

// SetAccountMapping records a new effective-dated mapping, superseding any
// prior current mapping for the same key. See migration 000008's doc
// comment — this never destructively overwrites the mapping's history.
func (h *Handler) SetAccountMapping(w http.ResponseWriter, r *http.Request) {
	var req domain.SetAccountMappingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.MappingKey == "" || req.AccountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "mapping_key and account_code are required")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionSetAccountMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	m := &domain.AccountMapping{
		AccountMappingID:     uuid.NewString(),
		TenantID:             tenantID,
		MappingKey:           req.MappingKey,
		AccountCode:          req.AccountCode,
		EffectiveFrom:        time.Now().UTC(),
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: principalID,
	}
	if err := h.store.SetAccountMapping(r.Context(), m); err != nil {
		if errors.Is(err, domain.ErrMappingTargetAccountInvalid) {
			writeError(w, http.StatusBadRequest, "invalid_target_account", err.Error())
			return
		}
		if errors.Is(err, domain.ErrMappingHighRiskRequiresGovernedLifecycle) {
			writeError(w, http.StatusUnprocessableEntity, "high_risk_mapping_requires_governed_lifecycle", err.Error())
			return
		}
		h.log.Error("SetAccountMapping: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusCreated, m)
}

// ── ACC-02 governed lifecycle: CreateMapping / ApproveMapping /
// ActivateMapping / SupersedeMapping ─────────────────────────────────────────

// requireMappingIdempotencyKey is the Engineering Interaction Wireframe's own
// "Mandatory controls" for every ACC-02 command: Idempotency-Key. Mirrors
// AmendAccountVersion/ReparentAccount's identical requirement in this same
// file (SPEC_DEVIATIONS A6/B12).
func requireMappingIdempotencyKey(w http.ResponseWriter, r *http.Request) (string, bool) {
	key := strings.TrimSpace(r.Header.Get(svcenvelope.HeaderIdempotencyKey))
	if key == "" {
		writeError(w, http.StatusBadRequest, "missing_idempotency_key", "Idempotency-Key header is required for this command")
		return "", false
	}
	return key, true
}

// CreateMapping drafts a new mapping version (status DRAFT). It is not
// resolvable by GetCurrentAccountMapping until ApproveMapping and
// ActivateMapping have both run.
func (h *Handler) CreateMapping(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateMappingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.MappingKey == "" || req.AccountCode == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "mapping_key and account_code are required")
		return
	}
	if req.BookID != nil && req.LegalEntityID == nil {
		writeError(w, http.StatusBadRequest, "invalid_field", domain.ErrMappingBookRequiresEntity.Error())
		return
	}
	idempotencyKey, ok := requireMappingIdempotencyKey(w, r)
	if !ok {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionCreateMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	m := &domain.AccountMapping{
		AccountMappingID:     uuid.NewString(),
		TenantID:             tenantID,
		MappingKey:           req.MappingKey,
		AccountCode:          req.AccountCode,
		EffectiveFrom:        time.Now().UTC(),
		CreatedAt:            time.Now().UTC(),
		CreatedByPrincipalID: principalID,
		Reason:               req.Reason,
		LegalEntityID:        req.LegalEntityID,
		BookID:               req.BookID,
	}
	replay, err := h.store.CreateMapping(r.Context(), m, idempotencyKey)
	if err != nil {
		if errors.Is(err, domain.ErrMappingTargetAccountInvalid) {
			writeError(w, http.StatusBadRequest, "invalid_target_account", err.Error())
			return
		}
		if errors.Is(err, domain.ErrMappingBookRequiresEntity) {
			writeError(w, http.StatusBadRequest, "invalid_field", err.Error())
			return
		}
		if h.writeMappingErr(w, err) {
			return
		}
		h.log.Error("CreateMapping: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeJSON(w, http.StatusCreated, m)
}

func (h *Handler) writeMappingErr(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, domain.ErrMappingNotFoundByID):
		writeError(w, http.StatusNotFound, "mapping_not_found", "")
	case errors.Is(err, domain.ErrMappingNotDraft):
		writeError(w, http.StatusConflict, "mapping_not_draft", err.Error())
	case errors.Is(err, domain.ErrMappingNotApproved):
		writeError(w, http.StatusConflict, "mapping_not_approved", err.Error())
	case errors.Is(err, domain.ErrMappingNotActive):
		writeError(w, http.StatusConflict, "mapping_not_active", err.Error())
	case errors.Is(err, domain.ErrMappingSelfApproval):
		writeError(w, http.StatusForbidden, "mapping_self_approval", err.Error())
	case errors.Is(err, domain.ErrIdempotencyKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key_conflict", err.Error())
	case errors.Is(err, domain.ErrMappingActivationConflict):
		writeError(w, http.StatusConflict, "mapping_activation_conflict", err.Error())
	default:
		return false
	}
	return true
}

// ApproveMapping advances DRAFT -> APPROVED. For a high-risk mapping (onto a
// control account), the approving principal must differ from the mapping's
// own author — ACC-02's maker-checker SoD requirement.
func (h *Handler) ApproveMapping(w http.ResponseWriter, r *http.Request) {
	mappingID := chi.URLParam(r, "mapping_id")
	var req domain.MappingReasonRequest
	if !decodeOptionalJSON(w, r, &req) {
		return
	}
	idempotencyKey, ok := requireMappingIdempotencyKey(w, r)
	if !ok {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionApproveMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	m, replay, err := h.store.ApproveMapping(r.Context(), tenantID, mappingID, principalID, idempotencyKey, req.Reason)
	if err != nil {
		if h.writeMappingErr(w, err) {
			return
		}
		h.log.Error("ApproveMapping: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeJSON(w, http.StatusOK, m)
}

// ActivateMapping advances APPROVED -> ACTIVE, atomically superseding
// whatever mapping was previously ACTIVE for the same key.
func (h *Handler) ActivateMapping(w http.ResponseWriter, r *http.Request) {
	mappingID := chi.URLParam(r, "mapping_id")
	var req domain.ActivateMappingRequest
	if !decodeOptionalJSON(w, r, &req) {
		return
	}
	idempotencyKey, ok := requireMappingIdempotencyKey(w, r)
	if !ok {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionActivateMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	effectiveFrom := time.Now().UTC()
	if req.EffectiveFrom != nil {
		effectiveFrom = req.EffectiveFrom.Time
	}
	m, replay, err := h.store.ActivateMapping(r.Context(), tenantID, mappingID, effectiveFrom, idempotencyKey, req.Reason)
	if err != nil {
		if h.writeMappingErr(w, err) {
			return
		}
		h.log.Error("ActivateMapping: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeJSON(w, http.StatusOK, m)
}

// SupersedeMapping retires an ACTIVE mapping directly, with no replacement
// yet approved to take its place.
func (h *Handler) SupersedeMapping(w http.ResponseWriter, r *http.Request) {
	mappingID := chi.URLParam(r, "mapping_id")
	var req domain.MappingReasonRequest
	if !decodeOptionalJSON(w, r, &req) {
		return
	}
	idempotencyKey, ok := requireMappingIdempotencyKey(w, r)
	if !ok {
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionSupersedeMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	m, replay, err := h.store.SupersedeMapping(r.Context(), tenantID, mappingID, principalID, idempotencyKey, req.Reason)
	if err != nil {
		if h.writeMappingErr(w, err) {
			return
		}
		h.log.Error("SupersedeMapping: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if replay {
		w.Header().Set("Idempotent-Replay", "true")
	}
	writeJSON(w, http.StatusOK, m)
}

// mappingAsOf resolves the as_of query/body parameter shared by GetMappingAsOf
// and ExplainMapping, matching GetAccountAsOf's own parsing.
func (h *Handler) mappingAsOf(w http.ResponseWriter, r *http.Request) (time.Time, bool) {
	q := r.URL.Query()
	for _, key := range []string{"as_of", "at", "effective_at"} {
		if raw := q.Get(key); raw != "" {
			var parsed domain.EffectiveDate
			if err := json.Unmarshal([]byte(strconv.Quote(raw)), &parsed); err != nil {
				writeError(w, http.StatusBadRequest, "invalid_field", domain.ErrAccountEffectiveDateRequired.Error())
				return time.Time{}, false
			}
			return parsed.Time, true
		}
	}
	return time.Now().UTC(), true
}

// GetMappingAsOf answers ACC-02's GetMappingAsOf query: which mapping
// version was in force for mapping_key at as_of (defaulting to now).
func (h *Handler) GetMappingAsOf(w http.ResponseWriter, r *http.Request) {
	mappingKey := chi.URLParam(r, "mapping_key")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccountMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	asOf, ok := h.mappingAsOf(w, r)
	if !ok {
		return
	}
	m, err := h.store.GetMappingAsOf(r.Context(), tenantID, mappingKey, asOf)
	if errors.Is(err, domain.ErrAccountMappingNotFound) {
		writeError(w, http.StatusNotFound, "mapping_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("GetMappingAsOf: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// ExplainMapping answers ACC-02's ExplainMapping query: the full lineage of
// whichever mapping version resolves for mapping_key at as_of — every field
// evidencing its resolution path (who created it, who approved it, when it
// was activated, what it superseded) is already on domain.AccountMapping.
func (h *Handler) ExplainMapping(w http.ResponseWriter, r *http.Request) {
	mappingKey := chi.URLParam(r, "mapping_key")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccountMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	asOf, ok := h.mappingAsOf(w, r)
	if !ok {
		return
	}
	m, err := h.store.GetMappingAsOf(r.Context(), tenantID, mappingKey, asOf)
	if errors.Is(err, domain.ErrAccountMappingNotFound) {
		writeError(w, http.StatusNotFound, "mapping_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("ExplainMapping: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		*domain.AccountMapping
		AsOf time.Time `json:"resolved_as_of"`
	}{AccountMapping: m, AsOf: asOf})
}

// ListMappingAmbiguities answers ACC-02's ListAmbiguities query. See
// PgStore.ListMappingAmbiguities's doc comment: idx_account_mappings_active
// makes a real ambiguity structurally impossible, so this always answers
// empty — it exists so the query the spec requires has a real answer, not a
// placeholder.
func (h *Handler) ListMappingAmbiguities(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccountMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	keys, err := h.store.ListMappingAmbiguities(r.Context(), tenantID)
	if err != nil {
		h.log.Error("ListMappingAmbiguities: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if keys == nil {
		keys = []string{}
	}
	writeJSON(w, http.StatusOK, keys)
}

func (h *Handler) GetAccountMapping(w http.ResponseWriter, r *http.Request) {
	mappingKey := chi.URLParam(r, "mapping_key")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccountMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	m, err := h.store.GetCurrentAccountMapping(r.Context(), tenantID, mappingKey)
	if errors.Is(err, domain.ErrAccountMappingNotFound) {
		writeError(w, http.StatusNotFound, "mapping_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("GetAccountMapping: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, m)
}

// ResolveAccountMapping is ACC-02's own ResolveAccountMapping query, fully
// scope-aware: given mapping_key and an optional legal_entity_id/book_id, it
// resolves the most specific ACTIVE mapping — entity+book, then entity-only,
// then tenant-wide — this service's "mapping precedence" (spec: "Server-
// resolved / derived context: mapping precedence"), derived from scope
// specificity rather than a caller-supplied number. With neither query
// parameter given, this is identical to GetAccountMapping.
func (h *Handler) ResolveAccountMapping(w http.ResponseWriter, r *http.Request) {
	mappingKey := chi.URLParam(r, "mapping_key")

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccountMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	q := r.URL.Query()
	m, err := h.store.GetCurrentAccountMappingScoped(r.Context(), tenantID, mappingKey, q.Get("legal_entity_id"), q.Get("book_id"))
	if errors.Is(err, domain.ErrAccountMappingNotFound) {
		writeError(w, http.StatusNotFound, "mapping_not_found", "")
		return
	}
	if err != nil {
		h.log.Error("ResolveAccountMapping: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, m)
}

func (h *Handler) ListAccountMappings(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, coaPlatformScopeID, actionViewAccountMapping); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	mappings, err := h.store.ListAccountMappings(r.Context(), tenantID)
	if err != nil {
		h.log.Error("ListAccountMappings: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if mappings == nil {
		mappings = []domain.AccountMapping{}
	}
	writeJSON(w, http.StatusOK, mappings)
}

// parseLimit reads an optional ?limit. A limit that isn't a positive integer is
// refused rather than silently replaced with the default — a caller who asked
// for a specific page size and got another one has no way to notice.
func parseLimit(w http.ResponseWriter, raw string) (int, bool) {
	if raw == "" {
		return 0, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_field", "limit must be a positive integer")
		return 0, false
	}
	return n, true
}

// ── POST /v1/journals/{journal_id}/validate ──────────────────────────────────
//
// PENDING -> VALIDATED. Enforces the double-entry invariant: sum(debits)
// must equal sum(credits) across every line, otherwise the journal is
// rejected outright — it never silently becomes VALIDATED unbalanced.
func (h *Handler) ValidateJournal(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("ValidateJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionValidateJournal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	// Exact equality on exact decimals. Postgres sums the NUMERIC columns and
	// SumLines returns the exact totals, so this compares values exactly — the
	// same test written over two float64 sums would reject journals that
	// balance perfectly well in decimal, and one over cents would accept
	// journals that differ past the second decimal.
	debitTotal, creditTotal, err := h.store.SumLines(r.Context(), header.TenantID, journalID)
	if err != nil {
		h.log.Error("ValidateJournal: failed to sum lines", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if debitTotal.Rat().Cmp(creditTotal.Rat()) != 0 {
		writeError(w, http.StatusUnprocessableEntity, "unbalanced_journal", domain.ErrUnbalancedJournal.Error())
		return
	}

	if err := h.store.TransitionJournal(r.Context(), header.TenantID, journalID,
		domain.JournalStatusPending, domain.JournalStatusValidated, principalID); err != nil {
		h.handleTransitionErr(w, err)
		return
	}

	header.Status = domain.JournalStatusValidated
	writeJSON(w, http.StatusOK, header)
}

// ── POST /v1/journals/{journal_id}/post ──────────────────────────────────────
//
// VALIDATED -> FINALIZED. This is the immutable-posting step: once FINALIZED,
// the journal's lines may never be edited — corrections only via reversal.
func (h *Handler) PostJournal(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("PostJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionPostJournal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !h.checkEvidence(w, r, header.TenantID, header.LegalEntityID, principalID, header.EvidenceRefs) {
		return
	}
	if !h.recordCertificationReliance(w, r, header, principalID) {
		return
	}
	if !h.refuseFutureDated(w, header) {
		return
	}

	// Soft-close override: if the journal was created with a soft-close override
	// reason, allow it through SOFT_CLOSE without requiring a new override at post time.
	softCloseOverrideReason := ""
	if header.SoftCloseOverrideReason != nil {
		softCloseOverrideReason = *header.SoftCloseOverrideReason
	}
	if err := h.closeClient.CheckPeriodOpenAt(r.Context(), header.TenantID, periodRefOf(header)); err != nil {
		switch {
		case errors.Is(err, domain.ErrSoftCloseOverrideRequired) && softCloseOverrideReason != "":
			if !h.checkSoftCloseOverride(w, r, true, softCloseOverrideReason, principalID, header.LegalEntityID) {
				return
			}
			// Override allowed — fall through
		case errors.Is(err, domain.ErrCloseJournalsOnly):
			if !h.closeReviewPostingAllowed(w, r, principalID, header.LegalEntityID,
				closeJournalDesignationOf(header), header.JournalType) {
				return
			}
			// Designated close journal, authorized — fall through
		default:
			h.writePeriodErr(w, err)
			return
		}
	}

	if err := h.store.TransitionJournal(r.Context(), header.TenantID, journalID,
		domain.JournalStatusValidated, domain.JournalStatusFinalized, principalID); err != nil {
		h.handleTransitionErr(w, err)
		return
	}

	header.Status = domain.JournalStatusFinalized
	writeJSON(w, http.StatusOK, header)
}

// ── POST /v1/journals/{journal_id}/reverse ───────────────────────────────────
//
// Only a FINALIZED journal may be reversed. Reversal never edits the
// original journal's lines — it creates a brand-new journal whose lines are
// the exact debit/credit inverse of the original, already FINALIZED (a
// reversal is itself an authoritative posting, not a draft), and marks the
// original REVERSED. This is the platform's only sanctioned "correction"
// mechanism for posted financial data.
func (h *Handler) ReverseJournal(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")

	var req domain.ReverseJournalRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason")
		return
	}
	if req.CorrelationID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "correlation_id")
		return
	}
	if req.CorrectionKind != "" && !domain.ValidCorrectionKind(req.CorrectionKind) {
		writeError(w, http.StatusBadRequest, "invalid_correction_kind", "correction_kind is the nature of the correction: ERROR_CORRECTION, ESTIMATE_CHANGE, POLICY_CHANGE, SOURCE_DOCUMENT_CORRECTION, COMMERCIAL_ADJUSTMENT, PERIOD_REOPEN_CORRECTION or MIGRATION_CORRECTION")
		return
	}

	header, lines, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("ReverseJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}

	// Authorization is checked before the state of the journal is reported on,
	// so an unauthorized caller cannot use the difference between 422 and 412
	// to read a journal's posting status.
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionReverseJournal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	if header.Status != domain.JournalStatusFinalized {
		// A journal that is already REVERSED may be the caller's own reversal
		// coming back after a network timeout. Reversal advertises an
		// idempotency key, and this check used to reject the retry before the
		// store could recognise it — answering "only a FINALIZED journal may be
		// reversed", which reads as a refusal for an operation that in fact
		// succeeded. The idempotent branch below it was unreachable code.
		if replay, replayLines, ok := h.reversalReplay(r.Context(), header, journalID, req.CorrelationID); ok {
			writeJSON(w, http.StatusOK, domain.JournalWithLines{JournalHeader: *replay, Lines: replayLines})
			return
		}
		writeError(w, http.StatusUnprocessableEntity, "only_finalized_reversible", domain.ErrOnlyFinalizedReversible.Error())
		return
	}

	// Enforce Period Lock Check with soft-close override support
	// SHADOW DATE (site 3, ReverseJournal): the date the reversal journal will
	// actually carry (see reversalPostingDate), computed once and reused below.
	reversalPostingDate := h.reversalPostingDate(header)
	if !req.PostingDate.IsZero() {
		// The caller chooses the date the reversal takes effect (§32). It may not precede the document it neutralizes.
		if req.PostingDate.Before(header.TransactionDate.Time) {
			writeError(w, http.StatusBadRequest, "invalid_posting_date", domain.ErrPostingBeforeTransaction.Error())
			return
		}
		reversalPostingDate = req.PostingDate
	}
	// A reversal the caller dates explicitly belongs to the period that date falls in; without a date it stays in the original's.
	reversalPeriod := header.FiscalPeriod
	if !req.PostingDate.IsZero() {
		reversalPeriod = reversalPostingDate.Format("2006-01")
	}
	if err := h.closeClient.CheckPeriodOpenAt(r.Context(), header.TenantID, close.PeriodRef{
		LegalEntityID: header.LegalEntityID, PeriodName: reversalPeriod,
		PostingDate: reversalPostingDate, JournalID: header.JournalID,
	}); err != nil {
		h.writePeriodErr(w, err)
		return
	}

	reversalID := journalID

	// The reversing journal inherits the original's ACC-03 inputs rather than
	// taking new ones. A reversal is not an independent business event: it must
	// land in the same book, the same currency and against the same source
	// document, or it does not net the original out. The two fields that do
	// differ are journal_type, which is REVERSAL by definition, and
	// posting_date — the reversal reaches the ledger today, not on the day the
	// entry it reverses did. transaction_date stays the original's, because the
	// underlying document has not changed.

	reversingHeader := &domain.JournalHeader{
		JournalID:               uuid.NewString(),
		TenantID:                header.TenantID,
		LegalEntityID:           header.LegalEntityID,
		FiscalPeriod:            reversalPeriod,
		Status:                  domain.JournalStatusFinalized,
		ReversalOfJournalID:     &reversalID,
		Description:             "Reversal of " + journalID + ": " + req.Reason,
		CreatedByPrincipalID:    principalID,
		PostedByPrincipalID:     &principalID,
		CorrelationID:           req.CorrelationID,
		SoftCloseOverrideReason: &req.SoftCloseOverrideReason,

		JournalType:      domain.JournalTypeReversal,
		TransactionDate:  header.TransactionDate,
		PostingDate:      reversalPostingDate,
		CurrencyCode:     header.CurrencyCode,
		BookID:           header.BookID,
		ReportingBasis:   header.ReportingBasis,
		EvidenceRefs:     header.EvidenceRefs,
		EvidenceBundleID: header.EvidenceBundleID,

		// Lineage (§11): the reversal stays in the original's book and under the original's accounting event, carries the
		// reason and the nature of the correction, and — for a kernel posting — gets an execution record of its own.
		AccountingBookID:        header.AccountingBookID,
		SourceAccountingEventID: header.SourceAccountingEventID,
		ReversalReason:          optionalString(req.Reason),
		CorrectionKind:          optionalString(req.CorrectionKind),
	}
	if header.SourceAccountingEventID != nil {
		execID := uuid.NewString()
		reversingHeader.PostingExecutionID = &execID
	}
	reversingLines := make([]domain.JournalLine, len(lines))
	for i, l := range lines {
		reversingLines[i] = domain.JournalLine{
			AccountCode:        l.AccountCode,
			DebitAmount:        l.CreditAmount, // exact debit/credit inverse
			CreditAmount:       l.DebitAmount,
			Description:        l.Description,
			TaxCode:            l.TaxCode, // same tax basis as the line being reversed
			TaxLogicSnapshotID: l.TaxLogicSnapshotID,
			Dimensions:         l.Dimensions, // reverse against the same analysis axes

			// The original foreign-currency basis and rule provenance are kept: the reversal neutralizes at the same rate.
			TransactionAmount: l.TransactionAmount, TransactionCcy: l.TransactionCcy, ExchangeRate: l.ExchangeRate,
			RateRef: l.RateRef, PostingRuleLineRef: l.PostingRuleLineRef, CounterpartyID: l.CounterpartyID, TaxDetailRef: l.TaxDetailRef, SourceLineRef: l.SourceLineRef,
		}
	}

	// One transaction: the reversing journal is posted and the original marked
	// REVERSED together, or neither happens. As two calls, a failure between
	// them left the books holding both the original posting and its inverse as
	// live FINALIZED entries — a double-counted ledger no later request would
	// ever reconcile.
	resultLines, created, err := h.store.ReverseJournal(
		r.Context(), header.TenantID, journalID, reversingHeader, reversingLines, principalID)
	if err != nil {
		// The original stopped being FINALIZED between the read above and the
		// write — a concurrent reversal won the race. Its reversing journal
		// rolled back with it, so there is nothing to clean up.
		if errors.Is(err, domain.ErrInvalidTransition) {
			writeError(w, http.StatusUnprocessableEntity, "only_finalized_reversible",
				domain.ErrOnlyFinalizedReversible.Error())
			return
		}
		if errors.Is(err, domain.ErrJournalHasCorrections) {
			writeError(w, http.StatusConflict, "journal_has_corrections", err.Error())
			return
		}
		if errors.Is(err, domain.ErrPeriodLocked) {
			writeError(w, http.StatusPreconditionFailed, "period_locked", err.Error())
			return
		}
		h.log.Error("ReverseJournal: failed to post reversing journal", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	// created=false means this correlation_id already reversed this journal on
	// an earlier call — a retry, not a new reversal. reversingHeader has been
	// resolved to the journal that actually exists, so the reply is the stored
	// reversal rather than a fresh id for a row that was never written.
	if !created {
		writeJSON(w, http.StatusOK, domain.JournalWithLines{JournalHeader: *reversingHeader, Lines: resultLines})
		return
	}

	header.Status = domain.JournalStatusReversed
	writeJSON(w, http.StatusCreated, domain.JournalWithLines{JournalHeader: *reversingHeader, Lines: resultLines})
}

// reversalReplay reports whether this exact reversal has already been applied:
// the journal is REVERSED, and the caller's correlation_id belongs to a journal
// that reverses this one. Only then is the earlier reversal returned — a
// correlation_id that names some unrelated journal is not this caller's
// reversal coming back, and must not be answered as though it were.
func (h *Handler) reversalReplay(ctx context.Context, header *domain.JournalHeader, journalID, correlationID string) (*domain.JournalHeader, []domain.JournalLine, bool) {
	if header.Status != domain.JournalStatusReversed || correlationID == "" {
		return nil, nil, false
	}
	existing, lines, err := h.store.GetJournalByCorrelationID(ctx, header.TenantID, correlationID)
	if err != nil {
		// Treat a failed lookup as "not a replay". The caller then gets the
		// ordinary 422, which is the truthful answer for a REVERSED journal;
		// inventing a success here would be worse than an unhelpful refusal.
		h.log.Error("reversalReplay: lookup failed", zap.Error(err))
		return nil, nil, false
	}
	if existing == nil || existing.ReversalOfJournalID == nil || *existing.ReversalOfJournalID != journalID {
		return nil, nil, false
	}
	return existing, lines, true
}

// ── ACC-03 (Journal Entry: proposal/approval lifecycle) ──────────────────────
//
// "owns JournalHeader, JournalLine proposal, journal lifecycle state,
// approval subject fingerprint and posting reference. Must never own:
// Append-only ledger truth." State model (verbatim): "Draft →
// PendingApproval → Approved → PostingRequested → Posted; rejected/
// cancelled before posting; corrections create new journals." This is a
// SEPARATE lifecycle from journal_headers.status — see
// domain.ApprovalStatus's own doc comment and migration 000010.

// AmendDraftJournal replaces a journal's editable fields and every line.
// Legal only from DRAFT or PENDING_APPROVAL — the store's own WHERE
// clause is the real enforcement (see AmendDraftJournal's store-layer doc
// comment), satisfying the spec's own negative paths #2 ("journal changed
// after approval") and #4 ("attempt edit after posting") structurally:
// there is no other status this ever succeeds from.
func (h *Handler) AmendDraftJournal(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	var req domain.AmendDraftJournalRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if len(req.Lines) == 0 {
		writeError(w, http.StatusBadRequest, "no_lines", domain.ErrNoLines.Error())
		return
	}
	for _, l := range req.Lines {
		if !exactlyOneNonZero(l.DebitAmount, l.CreditAmount) {
			writeError(w, http.StatusBadRequest, "invalid_line", domain.ErrInvalidLine.Error())
			return
		}
	}
	if !domain.ValidJournalType(req.JournalType) {
		writeError(w, http.StatusBadRequest, "invalid_journal_type", domain.ErrInvalidJournalType.Error())
		return
	}
	if !domain.ValidCurrencyCode(req.CurrencyCode) {
		writeError(w, http.StatusBadRequest, "invalid_currency_code", domain.ErrInvalidCurrency.Error())
		return
	}
	if req.PostingDate.Before(req.TransactionDate.Time) {
		writeError(w, http.StatusBadRequest, "invalid_posting_date", domain.ErrPostingBeforeTransaction.Error())
		return
	}
	if !h.amountsFitCurrency(w, r, req.CurrencyCode, req.PostingDate.Time, journalLineAmounts(req.Lines)...) {
		return
	}

	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("AmendDraftJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionAmendDraftJournal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	newHeader := &domain.JournalHeader{
		Description: req.Description, JournalType: req.JournalType,
		TransactionDate: req.TransactionDate, PostingDate: req.PostingDate,
		CurrencyCode: req.CurrencyCode, BookID: req.BookID, ReportingBasis: req.ReportingBasis,
		EvidenceRefs: req.EvidenceRefs,
	}
	lines := make([]domain.JournalLine, len(req.Lines))
	for i, l := range req.Lines {
		lines[i] = domain.JournalLine{
			AccountCode: l.AccountCode, DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount,
			Description: l.Description, TaxCode: l.TaxCode, TaxLogicSnapshotID: l.TaxLogicSnapshotID,
			Dimensions: l.Dimensions,
		}
	}
	if err := h.store.AmendDraftJournal(r.Context(), tenantID, journalID, newHeader, lines); err != nil {
		if errors.Is(err, domain.ErrInvalidApprovalTransition) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_transition", domain.ErrInvalidApprovalTransition.Error())
			return
		}
		h.log.Error("AmendDraftJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	updated, lines2, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil || updated == nil {
		h.log.Error("AmendDraftJournal: failed to reload amended journal", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, domain.JournalWithLines{JournalHeader: *updated, Lines: lines2})
}

// SubmitJournal moves DRAFT -> PENDING_APPROVAL. The spec's own negative
// path #1, "Debit/credit imbalance," is caught HERE — before an
// approver's time is spent reviewing a proposal that could never post —
// not only later at ValidateJournal's own balance check.
func (h *Handler) SubmitJournal(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("SubmitJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionSubmitJournal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}

	debitTotal, creditTotal, err := h.store.SumLines(r.Context(), tenantID, journalID)
	if err != nil {
		h.log.Error("SubmitJournal: failed to sum lines", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if debitTotal.Rat().Cmp(creditTotal.Rat()) != 0 {
		writeError(w, http.StatusUnprocessableEntity, "unbalanced_journal", domain.ErrJournalUnbalancedAtSubmit.Error())
		return
	}
	if !h.requireEvidence(w, header, debitTotal) {
		return
	}

	if err := h.store.SubmitJournalForApproval(r.Context(), tenantID, journalID, principalID); err != nil {
		if errors.Is(err, domain.ErrInvalidApprovalTransition) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_transition", domain.ErrInvalidApprovalTransition.Error())
			return
		}
		h.log.Error("SubmitJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	now := time.Now().UTC()
	header.ApprovalStatus, header.SubmittedAt, header.SubmittedByPrincipalID = domain.ApprovalStatusPendingApproval, &now, &principalID
	writeJSON(w, http.StatusOK, header)
}

// ApproveJournal moves PENDING_APPROVAL -> APPROVED. The spec's own
// negative path #3, "Preparer self-approves protected journal": no
// journal-class configuration exists to say which journals are
// "protected" (see domain.ErrSelfApprovalNotPermitted's own doc comment),
// so maker/checker applies universally — the principal who submitted a
// journal may never also approve it.
func (h *Handler) ApproveJournal(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("ApproveJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionApproveJournalProposal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if (header.SubmittedByPrincipalID != nil && *header.SubmittedByPrincipalID == principalID) || header.CreatedByPrincipalID == principalID {
		writeError(w, http.StatusForbidden, "self_approval_not_permitted", domain.ErrSelfApprovalNotPermitted.Error())
		return
	}

	_, lines, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("ApproveJournal: failed to load lines for fingerprint", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	fingerprint := computeApprovalFingerprint(*header, lines)

	if err := h.store.ApproveJournal(r.Context(), tenantID, journalID, principalID, fingerprint); err != nil {
		if errors.Is(err, domain.ErrInvalidApprovalTransition) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_transition", domain.ErrInvalidApprovalTransition.Error())
			return
		}
		h.log.Error("ApproveJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	now := time.Now().UTC()
	header.ApprovalStatus, header.ApprovedAt, header.ApprovedByPrincipalID, header.ApprovalFingerprint = domain.ApprovalStatusApproved, &now, &principalID, &fingerprint
	writeJSON(w, http.StatusOK, header)
}

// computeApprovalFingerprint hashes exactly the content an approver is
// signing off on — the spec's own named evidence field, "approval subject
// fingerprint." Deterministic and order-sensitive (lines are already
// stored in line_number order), so the same content always produces the
// same fingerprint.
func computeApprovalFingerprint(h domain.JournalHeader, lines []domain.JournalLine) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s|%s|%s|%s|%s|%s|%s\n", h.LegalEntityID, h.FiscalPeriod, h.Description,
		h.JournalType, h.TransactionDate.String(), h.PostingDate.String(), h.CurrencyCode)
	for _, l := range lines {
		// Fixed(2) is byte-identical to the "%.2f" this used for every 2-decimal amount, so fingerprints already
		// stored still match; an amount with more decimals keeps them instead of being rounded into a collision.
		fmt.Fprintf(&b, "%d:%s:%s:%s\n", l.LineNumber, l.AccountCode, l.DebitAmount.Fixed(2), l.CreditAmount.Fixed(2))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func (h *Handler) RejectJournal(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	var req domain.RejectJournalRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("RejectJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionRejectJournal); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "reason_required", domain.ErrRejectReasonRequired.Error())
		return
	}
	if err := h.store.RejectJournal(r.Context(), tenantID, journalID, principalID, req.Reason); err != nil {
		if errors.Is(err, domain.ErrInvalidApprovalTransition) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_transition", domain.ErrInvalidApprovalTransition.Error())
			return
		}
		h.log.Error("RejectJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	now := time.Now().UTC()
	header.ApprovalStatus, header.RejectedAt, header.RejectedByPrincipalID, header.RejectionReason = domain.ApprovalStatusRejected, &now, &principalID, &req.Reason
	writeJSON(w, http.StatusOK, header)
}

// RequestPosting moves APPROVED -> POSTING_REQUESTED — the handoff to
// ACC-04. Only a POSTING_REQUESTED journal is eligible for
// PostApprovedJournal to actually commit (see that handler's own check).
func (h *Handler) RequestPosting(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("RequestPosting: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionRequestPosting); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if err := h.store.RequestJournalPosting(r.Context(), tenantID, journalID, principalID); err != nil {
		if errors.Is(err, domain.ErrInvalidApprovalTransition) {
			writeError(w, http.StatusUnprocessableEntity, "invalid_transition", domain.ErrInvalidApprovalTransition.Error())
			return
		}
		h.log.Error("RequestPosting: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	now := time.Now().UTC()
	header.ApprovalStatus, header.PostingRequestedAt, header.PostingRequestedByPrincipalID = domain.ApprovalStatusPostingRequested, &now, &principalID
	writeJSON(w, http.StatusOK, header)
}

// RequestCorrection implements the spec's own state model literally:
// "corrections create new journals" — never an in-place edit of a POSTED
// one. Creates a brand-new DRAFT journal, CorrectionOfJournalID pointing
// at the original, ready to go through the full lifecycle again.
func (h *Handler) RequestCorrection(w http.ResponseWriter, r *http.Request) {
	originalID := chi.URLParam(r, "journal_id")
	var req domain.RequestCorrectionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "reason")
		return
	}
	if len(req.Lines) == 0 {
		writeError(w, http.StatusBadRequest, "no_lines", domain.ErrNoLines.Error())
		return
	}
	for _, l := range req.Lines {
		if !exactlyOneNonZero(l.DebitAmount, l.CreditAmount) {
			writeError(w, http.StatusBadRequest, "invalid_line", domain.ErrInvalidLine.Error())
			return
		}
	}
	// Tracker ID-08 (SPEC_DEVIATIONS B21): the correction's correlation id is
	// built from the client's Idempotency-Key, so a retry after a lost response
	// resolves to the first correction (the (tenant_id, correlation_id) unique
	// index) instead of creating a second correcting journal. A new key is a new
	// correction: one journal may legitimately be corrected more than once.
	idempotencyKey := strings.TrimSpace(r.Header.Get(svcenvelope.HeaderIdempotencyKey))
	if idempotencyKey == "" {
		writeError(w, http.StatusBadRequest, "missing_idempotency_key", "Idempotency-Key header is required for a correction")
		return
	}
	// correlation_id is VARCHAR(255): "correction:" + a 36-character journal id
	// + ":" leaves room for 207; a longer key would fail in the database as a 503.
	if len(idempotencyKey) > maxCorrectionIdempotencyKey {
		writeError(w, http.StatusBadRequest, "invalid_idempotency_key", fmt.Sprintf("Idempotency-Key is at most %d characters", maxCorrectionIdempotencyKey))
		return
	}

	original, _, err := h.store.GetJournal(r.Context(), originalID)
	if err != nil {
		h.log.Error("RequestCorrection: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if original == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, original.LegalEntityID, actionRequestCorrection); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if original.ApprovalStatus != domain.ApprovalStatusPosted {
		writeError(w, http.StatusUnprocessableEntity, "correction_source_not_posted", domain.ErrCorrectionSourceNotPosted.Error())
		return
	}
	if !h.amountsFitCurrency(w, r, original.CurrencyCode, original.PostingDate.Time, journalLineAmounts(req.Lines)...) {
		return
	}

	correctionOf := originalID
	newHeader := &domain.JournalHeader{
		JournalID: uuid.NewString(), TenantID: tenantID, LegalEntityID: original.LegalEntityID,
		FiscalPeriod: original.FiscalPeriod, Status: domain.JournalStatusPending,
		JournalType: original.JournalType, TransactionDate: original.TransactionDate, PostingDate: original.PostingDate,
		CurrencyCode: original.CurrencyCode, BookID: original.BookID, ReportingBasis: original.ReportingBasis,
		Description: "Correction of " + originalID + ": " + req.Reason, CreatedByPrincipalID: principalID,
		CorrelationID:         "correction:" + originalID + ":" + idempotencyKey,
		CorrectionOfJournalID: &correctionOf,
		// "Corrections create new journals" — a correction is a brand-new
		// proposal, starting DRAFT and going through the full ACC-03
		// lifecycle again, exactly like any other journal a human creates.
		ApprovalStatus: domain.ApprovalStatusDraft,
	}
	lines := make([]domain.JournalLine, len(req.Lines))
	for i, l := range req.Lines {
		lines[i] = domain.JournalLine{
			AccountCode: l.AccountCode, DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount,
			Description: l.Description, TaxCode: l.TaxCode, TaxLogicSnapshotID: l.TaxLogicSnapshotID,
			Dimensions: l.Dimensions,
		}
	}
	_, created, err := h.store.CreateJournal(r.Context(), newHeader, lines)
	if err != nil {
		h.log.Error("RequestCorrection: failed to create correcting journal", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	// created=false: this key already made a correction of this journal. The
	// store resolved newHeader to that correction; return it, not a second one.
	if !created {
		writeJSON(w, http.StatusOK, newHeader)
		return
	}
	writeJSON(w, http.StatusCreated, newHeader)
}

// maxCorrectionIdempotencyKey keeps "correction:<journal id>:<key>" within
// journal_headers.correlation_id VARCHAR(255).
const maxCorrectionIdempotencyKey = 200

// GetAvailableActions answers ACC-03's own GetAvailableActions query,
// derived directly from ValidApprovalTransitions — the same rulebook
// every lifecycle handler above actually enforces, so this can never
// advertise an action that would then be refused.
func (h *Handler) GetAvailableActions(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("GetAvailableActions: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	actionsByTarget := map[domain.ApprovalStatus]string{
		domain.ApprovalStatusPendingApproval:  "submit",
		domain.ApprovalStatusApproved:         "approve",
		domain.ApprovalStatusRejected:         "reject",
		domain.ApprovalStatusPostingRequested: "request_posting",
		domain.ApprovalStatusCancelled:        "cancel",
	}
	var actions []string
	for _, to := range domain.ValidApprovalTransitions[header.ApprovalStatus] {
		if name, ok := actionsByTarget[to]; ok {
			actions = append(actions, name)
		}
	}
	if header.ApprovalStatus == domain.ApprovalStatusDraft || header.ApprovalStatus == domain.ApprovalStatusPendingApproval {
		actions = append(actions, "amend")
	}
	if header.ApprovalStatus == domain.ApprovalStatusPosted {
		actions = append(actions, "correct")
	}
	if actions == nil {
		actions = []string{}
	}
	writeJSON(w, http.StatusOK, domain.AvailableActions{JournalID: journalID, Actions: actions})
}

// GetJournalHistory answers ACC-03's own GetJournalHistory query, derived
// from the header's own timestamp/actor columns — never a separate events
// table this v1 didn't build; an entry appears only if its corresponding
// timestamp is actually set.
func (h *Handler) GetJournalHistory(w http.ResponseWriter, r *http.Request) {
	journalID := chi.URLParam(r, "journal_id")
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil {
		h.log.Error("GetJournalHistory: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	if _, ok := h.requireTenant(w, r); !ok {
		return
	}

	history := []domain.JournalHistoryEntry{
		{Event: "created", At: header.CreatedAt, PrincipalID: header.CreatedByPrincipalID},
	}
	if header.SubmittedAt != nil {
		history = append(history, domain.JournalHistoryEntry{Event: "submitted", At: *header.SubmittedAt, PrincipalID: derefString(header.SubmittedByPrincipalID)})
	}
	if header.ApprovedAt != nil {
		history = append(history, domain.JournalHistoryEntry{Event: "approved", At: *header.ApprovedAt, PrincipalID: derefString(header.ApprovedByPrincipalID), Detail: derefString(header.ApprovalFingerprint)})
	}
	if header.RejectedAt != nil {
		history = append(history, domain.JournalHistoryEntry{Event: "rejected", At: *header.RejectedAt, PrincipalID: derefString(header.RejectedByPrincipalID), Detail: derefString(header.RejectionReason)})
	}
	if header.PostingRequestedAt != nil {
		history = append(history, domain.JournalHistoryEntry{Event: "posting_requested", At: *header.PostingRequestedAt, PrincipalID: derefString(header.PostingRequestedByPrincipalID)})
	}
	if header.PostedAt != nil {
		history = append(history, domain.JournalHistoryEntry{Event: "posted", At: *header.PostedAt, PrincipalID: derefString(header.PostedByPrincipalID)})
	}
	writeJSON(w, http.StatusOK, history)
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ── ACC-04 (Posting Engine) ───────────────────────────────────────────────────
//
// "owns PostingExecution, calculation trace, rule resolution, posting
// batch and consequence uniqueness record; ledger entries are committed
// to ACC-05." In this platform's own co-located deployment, ACC-05 IS
// this same service's journal_headers/journal_lines — so ACC-04
// deliberately ORCHESTRATES the existing Create/Validate/Post primitives
// (checkAccountRestrictions, closeClient.CheckPeriodOpen, store.CreateJournal,
// store.SumLines, store.TransitionJournal, store.ReverseJournal) rather than
// re-implementing ledger writes, exactly matching the spec's own boundary:
// "must never own: Source business fact, tax determination" — a caller
// still supplies the business fact (which accounts, which amounts); ACC-04
// only decides HOW that gets committed, atomically, exactly once.

// resolvePostingLines turns caller-declared PostingEventLineInput lines
// into real journal lines, resolving every mapping_key via ACC-02. The
// spec's own negative path, "Posting rule ambiguity," is enforced here: a
// line naming no mapping_key, or a mapping_key with no current mapping, is
// refused rather than guessed. A caller-supplied account code is not part of
// this contract at all — ACC-02 is the only account-resolution authority on
// this path, so the resolution (and its version) is always evidenced in the
// trace.
func (h *Handler) resolvePostingLines(ctx context.Context, tenantID string, lines []domain.PostingEventLineInput) ([]domain.CreateJournalLineInput, map[string]string, error) {
	resolved := make([]domain.CreateJournalLineInput, len(lines))
	trace := make(map[string]string, len(lines))
	for i, l := range lines {
		if l.MappingKey == nil || *l.MappingKey == "" {
			return nil, nil, domain.ErrPostingRuleAmbiguous
		}
		m, err := h.store.GetCurrentAccountMapping(ctx, tenantID, *l.MappingKey)
		if err != nil {
			return nil, nil, domain.ErrPostingRuleAmbiguous
		}
		accountCode := m.AccountCode
		// ACC-02's evidence requirement is "persist mapping version and
		// resolution path on every posting" — account_mapping_id is the
		// version (the specific ACTIVE row GetCurrentAccountMapping matched),
		// distinct from account_code, which can be shared by a later,
		// different mapping version pointing at the same account.
		trace[fmt.Sprintf("line_%d", i)] = "mapping_key:" + *l.MappingKey + " -> account_code:" + accountCode +
			" (account_mapping_id:" + m.AccountMappingID + ")"
		if !exactlyOneNonZero(l.DebitAmount, l.CreditAmount) {
			return nil, nil, domain.ErrInvalidLine
		}
		resolved[i] = domain.CreateJournalLineInput{
			AccountCode:  accountCode,
			DebitAmount:  l.DebitAmount,
			CreditAmount: l.CreditAmount,
			Description:  l.Description,
		}
	}
	return resolved, trace, nil
}

// commitJournal drives an already-created PENDING journal through the
// exact same Validate and Post transitions ValidateJournal/PostJournal's
// own handlers use — including a period-lock re-check immediately before
// the FINALIZED transition, the spec's own negative path, "Closed period
// race during commit": a period locked AFTER this journal was created but
// BEFORE it is actually posted must still block the commit.
// If the journal was created with a soft-close override reason, it is
// honored for this re-check as well (mirroring the control-account override
// pattern where the override is declared at creation and honored at posting).
func (h *Handler) commitJournal(ctx context.Context, header *domain.JournalHeader, principalID string) error {
	debitTotal, creditTotal, err := h.store.SumLines(ctx, header.TenantID, header.JournalID)
	if err != nil {
		return err
	}
	if debitTotal.Rat().Cmp(creditTotal.Rat()) != 0 {
		return domain.ErrUnbalancedJournal
	}
	if err := h.store.TransitionJournal(ctx, header.TenantID, header.JournalID,
		domain.JournalStatusPending, domain.JournalStatusValidated, principalID); err != nil {
		return err
	}
	// Re-check period with the override/designation declared at journal
	// creation. A close-journal designation is only usable here when the
	// period is actually CLOSE_JOURNALS_ONLY; a CLOSED result is returned
	// unchanged and cannot be overridden.
	if err := h.closeClient.CheckPeriodOpenAt(ctx, header.TenantID, periodRefOf(header)); err != nil {
		switch {
		case errors.Is(err, domain.ErrSoftCloseOverrideRequired) &&
			header.SoftCloseOverrideReason != nil && *header.SoftCloseOverrideReason != "":
			// Override was declared at journal creation — honor it
		case errors.Is(err, domain.ErrCloseJournalsOnly):
			if authErr := h.authorizeCloseReviewPosting(ctx, principalID, header.LegalEntityID,
				closeJournalDesignationOf(header), header.JournalType); authErr != nil {
				return authErr
			}
			// Designated close journal, authorized — fall through
		default:
			return err
		}
	}
	if err := h.store.TransitionJournal(ctx, header.TenantID, header.JournalID,
		domain.JournalStatusValidated, domain.JournalStatusFinalized, principalID); err != nil {
		return err
	}
	// Close the loop with ACC-03: the ledger commit above is the primary
	// fact and has already happened, so a failure here is logged, not
	// fatal to the overall post — the same posture this file already takes
	// with every other "secondary evidence write after the real fact
	// already landed" case (e.g. posting execution records).
	if err := h.store.MarkJournalPosted(ctx, header.TenantID, header.JournalID); err != nil {
		h.log.Error("journal finalized but ApprovalStatus could not be advanced to POSTED",
			zap.String("journal_id", header.JournalID), zap.Error(err))
	}
	return nil
}

// PostAccountingEvent is ACC-04's primary command: given a caller-declared
// accounting event, resolve its lines, create the journal, and commit it —
// atomically, exactly once per source_event_id.
func (h *Handler) PostAccountingEvent(w http.ResponseWriter, r *http.Request) {
	var req domain.PostAccountingEventRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.FiscalPeriod == "" || req.SourceEventID == "" || req.CorrelationID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id, fiscal_period, source_event_id and correlation_id are required")
		return
	}
	if req.TransactionCurrency == "" || req.DocumentDate.IsZero() {
		writeError(w, http.StatusBadRequest, "missing_field", "transaction_currency and document_date are required")
		return
	}
	if !domain.ValidCurrencyCode(req.TransactionCurrency) {
		writeError(w, http.StatusBadRequest, "invalid_currency_code", domain.ErrInvalidCurrency.Error())
		return
	}
	if req.PostingDate.IsZero() {
		req.PostingDate = req.DocumentDate
	}
	if req.PostingDate.Before(req.DocumentDate.Time) {
		writeError(w, http.StatusBadRequest, "invalid_posting_date", domain.ErrPostingBeforeTransaction.Error())
		return
	}
	eventAmounts := make([]domain.Amount, 0, 2*len(req.Lines))
	for _, l := range req.Lines {
		eventAmounts = append(eventAmounts, l.DebitAmount, l.CreditAmount)
	}
	if !h.amountsFitCurrency(w, r, req.TransactionCurrency, req.PostingDate.Time, eventAmounts...) {
		return
	}
	if len(req.Lines) == 0 {
		writeError(w, http.StatusBadRequest, "no_lines", domain.ErrNoLines.Error())
		return
	}
	if req.Correction != nil {
		c := req.Correction
		c.CorrectsJournalID, c.CorrectionReason, c.EvidenceRef = strings.TrimSpace(c.CorrectsJournalID), strings.TrimSpace(c.CorrectionReason), strings.TrimSpace(c.EvidenceRef)
		if !domain.ValidCorrectionRequest(c) {
			writeError(w, http.StatusBadRequest, "invalid_correction", domain.ErrCorrectionInvalid.Error())
			return
		}
	} else {
		for _, l := range req.Lines {
			if l.CorrectsLineID != nil {
				writeError(w, http.StatusBadRequest, "invalid_line", "corrects_line_id is accepted only with a correction")
				return
			}
		}
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if !h.authorizeEventPosting(w, r, tenantID, principalID, req) {
		return
	}

	// Duplicate source event: return the PRIOR execution, never a second
	// posting consequence for the same source fact. A correction (TR-05d1)
	// is replayed only for the same request; a different one is a conflict.
	if existing, err := h.store.GetPostingExecutionBySource(r.Context(), tenantID, req.SourceEventID); err == nil {
		if workloadReplayRefused(r.Context(), existing, req) {
			writeError(w, http.StatusConflict, "source_event_conflict",
				"another posting is recorded under this source event; a workload gets back only its transfer's own journal")
			return
		}
		if sourceEventConflict(existing, req) {
			writeError(w, http.StatusConflict, "source_event_conflict", domain.ErrSourceEventConflict.Error())
			return
		}
		writeJSON(w, http.StatusOK, existing)
		return
	} else if !errors.Is(err, domain.ErrPostingExecutionNotFound) {
		h.log.Error("PostAccountingEvent: failed to check for an existing execution", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if req.Correction != nil {
		h.postCorrection(w, r, tenantID, principalID, req)
		return
	}

	resolvedLines, trace, err := h.resolvePostingLines(r.Context(), tenantID, req.Lines)
	if err != nil {
		if errors.Is(err, domain.ErrPostingRuleAmbiguous) {
			writeError(w, http.StatusUnprocessableEntity, "posting_rule_ambiguous", err.Error())
		} else {
			writeError(w, http.StatusBadRequest, "invalid_line", err.Error())
		}
		return
	}

	journalReq := domain.CreateJournalRequest{
		TenantID:                tenantID,
		LegalEntityID:           req.LegalEntityID,
		FiscalPeriod:            req.FiscalPeriod,
		Description:             req.Description,
		Lines:                   resolvedLines,
		CorrelationID:           req.CorrelationID,
		SourceEventID:           &req.SourceEventID,
		OverrideSoftClose:       req.OverrideSoftClose,
		SoftCloseOverrideReason: req.SoftCloseOverrideReason,
	}
	if err := h.closeClient.CheckPeriodOpenAt(r.Context(), tenantID, close.PeriodRef{
		LegalEntityID: req.LegalEntityID, PeriodName: req.FiscalPeriod,
		// SHADOW DATE (site 5, PostAccountingEvent): req.PostingDate, which the
		// handler has already defaulted to document_date when omitted and
		// validated non-zero. No journal id exists yet.
		PostingDate: req.PostingDate,
	}); err != nil {
		if errors.Is(err, domain.ErrSoftCloseOverrideRequired) {
			if !h.checkSoftCloseOverride(w, r, req.OverrideSoftClose, req.SoftCloseOverrideReason, principalID, req.LegalEntityID) {
				return
			}
			// Override allowed — fall through
		} else {
			h.writePeriodErr(w, err)
			return
		}
	}
	if !h.checkAccountRestrictions(w, r, journalReq, principalID) {
		return
	}

	traceJSON, _ := json.Marshal(trace)
	sourceEventID := req.SourceEventID
	// The accepted request, PostingDate default applied, kept so a failure
	// before the journal is written can be replayed (migration 000014).
	requestPayload, err := json.Marshal(req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "request_not_recordable", err.Error())
		return
	}
	exec := &domain.PostingExecution{
		ExecutionID: uuid.NewString(), TenantID: tenantID, LegalEntityID: req.LegalEntityID, Kind: domain.PostingExecutionKindEvent,
		SourceEventID: &sourceEventID, Status: domain.PostingExecutionStatusSubmitted,
		CalculationTrace: string(traceJSON), CorrelationID: req.CorrelationID,
		CreatedAt: time.Now().UTC(), CreatedByPrincipalID: principalID,
		RequestPayload: requestPayload,
		// Tracker TR-05b1: the workload that recorded it and, for its ordinary event, the lineage (B36).
		CreatedByWorkload: workloadOf(r.Context()), Lineage: req.Lineage,
	}
	if err := h.store.CreatePostingExecution(r.Context(), exec); err != nil {
		h.log.Error("PostAccountingEvent: failed to record posting execution", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	header, lines := eventJournal(tenantID, principalID, req, resolvedLines)
	if _, _, err := h.store.CreateJournal(r.Context(), header, lines); err != nil {
		h.failExecution(r.Context(), tenantID, exec.ExecutionID, err)
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	if err := h.commitJournal(r.Context(), header, principalID); err != nil {
		h.failExecution(r.Context(), tenantID, exec.ExecutionID, err)
		h.writePeriodErr(w, err)
		return
	}

	now := time.Now().UTC()
	if err := h.store.MarkPostingExecutionCommitted(r.Context(), tenantID, exec.ExecutionID, header.JournalID, now); err != nil {
		h.log.Error("journal committed but the posting execution could not be marked COMMITTED",
			zap.String("execution_id", exec.ExecutionID), zap.String("journal_id", header.JournalID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "execution_not_recorded",
			"the journal IS finalized ("+header.JournalID+"), but the posting execution could not be marked COMMITTED.")
		return
	}
	exec.Status, exec.JournalID, exec.CommittedAt = domain.PostingExecutionStatusCommitted, &header.JournalID, &now
	writeJSON(w, http.StatusCreated, exec)
}

// eventJournal builds the journal an accounting event posts as. Shared by
// PostAccountingEvent and the replay in ReprocessFailedPosting so a replayed
// event posts exactly the journal the original request would have.
func eventJournal(tenantID, principalID string, req domain.PostAccountingEventRequest, resolvedLines []domain.CreateJournalLineInput) (*domain.JournalHeader, []domain.JournalLine) {
	sourceEventID := req.SourceEventID
	header := &domain.JournalHeader{
		JournalID:               uuid.NewString(),
		TenantID:                tenantID,
		LegalEntityID:           req.LegalEntityID,
		FiscalPeriod:            req.FiscalPeriod,
		Status:                  domain.JournalStatusPending,
		Description:             req.Description,
		CreatedByPrincipalID:    principalID,
		CorrelationID:           req.CorrelationID,
		SourceEventID:           &sourceEventID,
		JournalType:             domain.JournalTypeStandard,
		TransactionDate:         req.DocumentDate,
		PostingDate:             req.PostingDate,
		CurrencyCode:            req.TransactionCurrency,
		SoftCloseOverrideReason: &req.SoftCloseOverrideReason,
		// System-originated: this bypasses ACC-03's human Draft/Submit/
		// Approve workflow entirely (already gated by actionPostingExecute,
		// which a deployment grants only to internal service identities —
		// see that action's own doc comment), landing directly at
		// POSTING_REQUESTED so commitJournal's own MarkJournalPosted call
		// has a valid ApprovalStatus to advance from.
		ApprovalStatus: domain.ApprovalStatusPostingRequested,
	}
	lines := make([]domain.JournalLine, len(resolvedLines))
	for i, l := range resolvedLines {
		lines[i] = domain.JournalLine{AccountCode: l.AccountCode, DebitAmount: l.DebitAmount, CreditAmount: l.CreditAmount, Description: l.Description}
	}
	return header, lines
}

// replayFailedEvent is ReprocessFailedPosting for an EVENT execution that
// failed before any journal was written: it replays the captured request.
//
// Order matters, and each step exists for a failure mode:
//
//  1. Claim (FAILED/QUARANTINED -> VALIDATING) so two concurrent reprocesses
//     cannot both post the fact.
//  2. Look for a journal already carrying the source event. journal_headers
//     does not make source_event_id unique, so if the failed attempt's write
//     did commit (acknowledgement lost), replaying blindly would post twice.
//     One such journal is adopted; more than one is refused for a person.
//  3. Otherwise re-resolve the lines against the CURRENT mappings (the cause
//     is usually a mapping fixed since), re-check the period and account
//     restrictions, post, and record the resolution that actually posted.
//
// Any failure puts the execution back to FAILED (or QUARANTINED) with the new
// reason, so it stays visible in the posting backlog and the period close
// stays blocked until it succeeds.
func (h *Handler) replayFailedEvent(w http.ResponseWriter, r *http.Request, tenantID, principalID string, exec *domain.PostingExecution) {
	ctx := r.Context()
	if exec.Kind != domain.PostingExecutionKindEvent || len(exec.RequestPayload) == 0 || exec.SourceEventID == nil {
		writeError(w, http.StatusUnprocessableEntity, "no_journal_to_reprocess",
			"this execution failed before any journal was created and has no captured request to replay "+
				"(it predates request capture, or is not an accounting-event posting)")
		return
	}
	var req domain.PostAccountingEventRequest
	if err := json.Unmarshal(exec.RequestPayload, &req); err != nil {
		h.log.Error("captured posting request does not decode", zap.String("execution_id", exec.ExecutionID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "captured_request_unreadable", "")
		return
	}

	claimed, err := h.store.ClaimPostingExecutionForReprocess(ctx, tenantID, exec.ExecutionID, time.Now().UTC())
	if err != nil {
		h.log.Error("reprocess: claim failed", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if !claimed {
		writeError(w, http.StatusConflict, "reprocess_in_progress", "another reprocess of this execution is already running")
		return
	}

	existing, err := h.store.FindJournalIDsBySourceEvent(ctx, tenantID, *exec.SourceEventID)
	if err != nil {
		h.failExecution(ctx, tenantID, exec.ExecutionID, fmt.Errorf("reprocess: could not check for an existing journal: %w", err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	var journalID string
	switch len(existing) {
	case 0:
		var ok bool
		if journalID, ok = h.postReplayedEvent(w, r, tenantID, principalID, exec, req); !ok {
			return
		}
	case 1:
		var ok bool
		if journalID, ok = h.adoptExistingJournal(w, r, tenantID, principalID, exec, existing[0]); !ok {
			return
		}
	default:
		cause := fmt.Errorf("%d journals already carry source event %s; refusing to choose between them", len(existing), *exec.SourceEventID)
		h.failExecution(ctx, tenantID, exec.ExecutionID, cause)
		writeError(w, http.StatusConflict, "ambiguous_source_journals", cause.Error())
		return
	}

	now := time.Now().UTC()
	if err := h.store.MarkPostingExecutionCommitted(ctx, tenantID, exec.ExecutionID, journalID, now); err != nil {
		h.log.Error("journal committed on replay but the posting execution could not be marked COMMITTED",
			zap.String("execution_id", exec.ExecutionID), zap.String("journal_id", journalID), zap.Error(err))
		writeError(w, http.StatusInternalServerError, "execution_not_recorded",
			"the journal IS finalized ("+journalID+"), but the posting execution could not be marked COMMITTED.")
		return
	}
	exec.Status, exec.JournalID, exec.CommittedAt, exec.FailureReason = domain.PostingExecutionStatusCommitted, &journalID, &now, nil
	writeJSON(w, http.StatusOK, exec)
}

// postReplayedEvent posts the captured request afresh. Reports the journal
// id, or false after writing the response.
func (h *Handler) postReplayedEvent(w http.ResponseWriter, r *http.Request, tenantID, principalID string, exec *domain.PostingExecution, req domain.PostAccountingEventRequest) (string, bool) {
	ctx := r.Context()
	if req.Correction != nil {
		return h.replayCorrection(w, r, tenantID, principalID, exec, req)
	}
	resolvedLines, trace, err := h.resolvePostingLines(ctx, tenantID, req.Lines)
	if err != nil {
		h.failExecution(ctx, tenantID, exec.ExecutionID, err)
		if errors.Is(err, domain.ErrPostingRuleAmbiguous) {
			writeError(w, http.StatusUnprocessableEntity, "posting_rule_ambiguous", err.Error())
		} else {
			writeError(w, http.StatusUnprocessableEntity, "invalid_line", err.Error())
		}
		return "", false
	}
	// Dated, like the first attempt (PostAccountingEvent): an undated check cannot be resolved by the
	// REF-05 gate, so under PERIOD_GATE_MODE=enforce it would refuse every replay.
	replayPostingDate := req.PostingDate
	if replayPostingDate.IsZero() {
		replayPostingDate = req.DocumentDate
	}
	if err := h.closeClient.CheckPeriodOpenAt(ctx, tenantID, close.PeriodRef{
		LegalEntityID: req.LegalEntityID, PeriodName: req.FiscalPeriod, PostingDate: replayPostingDate,
	}); err != nil {
		if errors.Is(err, domain.ErrSoftCloseOverrideRequired) {
			if !h.checkSoftCloseOverride(w, r, req.OverrideSoftClose, req.SoftCloseOverrideReason, principalID, req.LegalEntityID) {
				h.failExecution(ctx, tenantID, exec.ExecutionID, err)
				return "", false
			}
			// Override allowed — fall through
		} else {
			h.failExecution(ctx, tenantID, exec.ExecutionID, err)
			h.writePeriodErr(w, err)
			return "", false
		}
	}
	sourceEventID := req.SourceEventID
	journalReq := domain.CreateJournalRequest{
		TenantID:                tenantID,
		LegalEntityID:           req.LegalEntityID,
		FiscalPeriod:            req.FiscalPeriod,
		Description:             req.Description,
		Lines:                   resolvedLines,
		CorrelationID:           req.CorrelationID,
		SourceEventID:           &sourceEventID,
		OverrideSoftClose:       req.OverrideSoftClose,
		SoftCloseOverrideReason: req.SoftCloseOverrideReason,
	}
	if !h.checkAccountRestrictions(w, r, journalReq, principalID) {
		h.failExecution(ctx, tenantID, exec.ExecutionID, errors.New("reprocess: refused by account posting restrictions"))
		return "", false
	}

	if traceJSON, err := json.Marshal(trace); err == nil {
		if err := h.store.SetPostingExecutionTrace(ctx, tenantID, exec.ExecutionID, string(traceJSON)); err != nil {
			h.failExecution(ctx, tenantID, exec.ExecutionID, fmt.Errorf("reprocess: could not record the calculation trace: %w", err))
			writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
			return "", false
		}
		exec.CalculationTrace = string(traceJSON)
	}

	header, lines := eventJournal(tenantID, principalID, req, resolvedLines)
	if _, _, err := h.store.CreateJournal(ctx, header, lines); err != nil {
		h.failExecution(ctx, tenantID, exec.ExecutionID, err)
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return "", false
	}
	if err := h.commitJournal(ctx, header, principalID); err != nil {
		h.failExecution(ctx, tenantID, exec.ExecutionID, err)
		h.writePeriodErr(w, err)
		return "", false
	}
	return header.JournalID, true
}

// adoptExistingJournal finishes a journal the failed attempt did manage to
// write, instead of posting the source fact a second time.
func (h *Handler) adoptExistingJournal(w http.ResponseWriter, r *http.Request, tenantID, principalID string, exec *domain.PostingExecution, journalID string) (string, bool) {
	ctx := r.Context()
	header, _, err := h.store.GetJournal(ctx, journalID)
	if err != nil || header == nil {
		h.failExecution(ctx, tenantID, exec.ExecutionID, fmt.Errorf("reprocess: could not load existing journal %s", journalID))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return "", false
	}
	switch header.Status {
	case domain.JournalStatusFinalized:
		return journalID, true
	case domain.JournalStatusPending:
		// Soft-close override: if the journal was created with a soft-close override
		// reason, allow it through SOFT_CLOSE without requiring a new override at commit time.
		softCloseOverrideReason := ""
		if header.SoftCloseOverrideReason != nil {
			softCloseOverrideReason = *header.SoftCloseOverrideReason
		}
		if err := h.closeClient.CheckPeriodOpenAt(ctx, header.TenantID, periodRefOf(header)); err != nil {
			switch {
			case errors.Is(err, domain.ErrSoftCloseOverrideRequired) && softCloseOverrideReason != "":
				if !h.checkSoftCloseOverride(w, r, true, softCloseOverrideReason, principalID, header.LegalEntityID) {
					return "", false
				}
				// Override allowed — fall through to commit
			case errors.Is(err, domain.ErrCloseJournalsOnly):
				if !h.closeReviewPostingAllowed(w, r, principalID, header.LegalEntityID,
					closeJournalDesignationOf(header), header.JournalType) {
					h.failExecution(ctx, tenantID, exec.ExecutionID, err)
					return "", false
				}
				// Designated close journal, authorized — commitJournal re-checks
			default:
				h.failExecution(ctx, tenantID, exec.ExecutionID, err)
				h.writePeriodErr(w, err)
				return "", false
			}
		}
		if err := h.commitJournal(ctx, header, principalID); err != nil {
			h.failExecution(ctx, tenantID, exec.ExecutionID, err)
			h.writePeriodErr(w, err)
			return "", false
		}
		return journalID, true
	default:
		cause := fmt.Errorf("existing journal %s for this source event is %s; a person must decide", journalID, header.Status)
		h.failExecution(ctx, tenantID, exec.ExecutionID, cause)
		writeError(w, http.StatusConflict, "existing_journal_not_adoptable", cause.Error())
		return "", false
	}
}

// failExecution marks an execution FAILED (or QUARANTINED for an
// ambiguous/unbalanced posting rule, which needs a human to resolve
// rather than a simple retry) with the underlying error as its permanent,
// evidenced reason — the spec's own state model, "no partial committed
// state": an execution is never left silently stuck in SUBMITTED.
func (h *Handler) failExecution(ctx context.Context, tenantID, executionID string, cause error) {
	status := domain.PostingExecutionStatusFailed
	if errors.Is(cause, domain.ErrPostingRuleAmbiguous) || errors.Is(cause, domain.ErrUnbalancedJournal) {
		status = domain.PostingExecutionStatusQuarantined
	}
	if err := h.store.MarkPostingExecutionFailed(ctx, tenantID, executionID, status, cause.Error()); err != nil {
		h.log.Error("failed to record posting execution failure", zap.String("execution_id", executionID), zap.Error(err))
	}
}

func (h *Handler) writePeriodErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrSoftCloseOverrideRequired) {
		writeError(w, http.StatusPreconditionFailed, "soft_close_override_required", err.Error())
		return
	}
	// CLOSE_JOURNALS_ONLY keeps the same external refusal ordinary posting
	// has always received. The distinction is internal: the handler uses it
	// to decide whether a designated close journal may pass, and never
	// exposes a different code that would make the state look hard-closed.
	if errors.Is(err, domain.ErrCloseJournalsOnly) ||
		errors.Is(err, domain.ErrPeriodHardClosed) || errors.Is(err, domain.ErrPeriodLocked) {
		writeError(w, http.StatusPreconditionFailed, "period_locked", err.Error())
		return
	}
	if errors.Is(err, domain.ErrInvalidCloseJournalDesignation) {
		writeError(w, http.StatusUnprocessableEntity, "invalid_close_journal_designation", err.Error())
		return
	}
	// REF-05 enforcement: definitive refusals are 412/409 (do not retry); "could not confirm" is 503.
	if errors.Is(err, domain.ErrPeriodNotRegistered) {
		writeError(w, http.StatusPreconditionFailed, "period_not_registered", err.Error())
		return
	}
	if errors.Is(err, domain.ErrPeriodAmbiguous) {
		writeError(w, http.StatusConflict, "period_ambiguous", err.Error())
		return
	}
	if errors.Is(err, domain.ErrPostingDateRequired) {
		writeError(w, http.StatusInternalServerError, "period_check_undated", err.Error())
		return
	}
	if errors.Is(err, domain.ErrPeriodAuthorityUnavailable) {
		writeError(w, http.StatusServiceUnavailable, "period_authority_unavailable", err.Error())
		return
	}
	if errors.Is(err, domain.ErrAuthorizationDenied) || errors.Is(err, domain.ErrAuthorizationServiceUnavailable) {
		h.writeAuthzErr(w, err)
		return
	}
	if errors.Is(err, domain.ErrUnbalancedJournal) {
		writeError(w, http.StatusUnprocessableEntity, "unbalanced_journal", err.Error())
		return
	}
	writeError(w, http.StatusServiceUnavailable, "close_check_failed", err.Error())
}

// PostApprovedJournal wraps the final VALIDATED -> FINALIZED commit of an
// already-existing journal (created via the ordinary journal API, e.g.
// ACC-03's own approval flow) in a PostingExecution audit record — the
// spec's "approved journal" input is this platform's VALIDATED status;
// posting a still-PENDING journal is refused rather than silently
// validating it first, since that is a separate, distinctly-authorized
// step this command must not fold in unannounced.
func (h *Handler) PostApprovedJournal(w http.ResponseWriter, r *http.Request) {
	var req domain.PostApprovedJournalRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.JournalID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "journal_id")
		return
	}
	header, _, err := h.store.GetJournal(r.Context(), req.JournalID)
	if err != nil {
		h.log.Error("PostApprovedJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionPostingExecute); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if header.Status != domain.JournalStatusValidated {
		writeError(w, http.StatusUnprocessableEntity, "journal_not_validated",
			"journal must be VALIDATED before it can be posted through the posting engine; current status: "+string(header.Status))
		return
	}
	// ACC-03 gate: this is no longer "any VALIDATED journal" — only one
	// that actually completed the human proposal/approval workflow and had
	// RequestPosting called on it may enter the posting engine. This is
	// the real integration point between ACC-03 and ACC-04 the spec's own
	// "Dependencies: ... ACC-04" line names.
	if header.ApprovalStatus != domain.ApprovalStatusPostingRequested {
		writeError(w, http.StatusUnprocessableEntity, "posting_not_requested",
			"journal must have completed ACC-03's approval workflow and had posting requested; current approval_status: "+string(header.ApprovalStatus))
		return
	}

	// Soft-close override: if the journal was created with a soft-close override
	// reason, allow it through SOFT_CLOSE without requiring a new override at post time.
	// This mirrors the control-account override pattern where the override is
	// declared at journal creation and honored at posting.
	softCloseOverrideReason := ""
	if header.SoftCloseOverrideReason != nil {
		softCloseOverrideReason = *header.SoftCloseOverrideReason
	}

	if !h.recordCertificationReliance(w, r, header, principalID) {
		return
	}
	if !h.refuseFutureDated(w, header) {
		return
	}
	exec := &domain.PostingExecution{
		ExecutionID: uuid.NewString(), TenantID: tenantID, LegalEntityID: header.LegalEntityID, Kind: domain.PostingExecutionKindApprovedJournal,
		Status: domain.PostingExecutionStatusSubmitted, CalculationTrace: "{}", CorrelationID: header.CorrelationID,
		CreatedAt: time.Now().UTC(), CreatedByPrincipalID: principalID,
	}
	if err := h.store.CreatePostingExecution(r.Context(), exec); err != nil {
		h.log.Error("PostApprovedJournal: failed to record posting execution", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	if err := h.closeClient.CheckPeriodOpenAt(r.Context(), header.TenantID, periodRefOf(header)); err != nil {
		switch {
		case errors.Is(err, domain.ErrSoftCloseOverrideRequired) && softCloseOverrideReason != "":
			if !h.checkSoftCloseOverride(w, r, true, softCloseOverrideReason, principalID, header.LegalEntityID) {
				return
			}
			// Override allowed — fall through
		case errors.Is(err, domain.ErrCloseJournalsOnly):
			if !h.closeReviewPostingAllowed(w, r, principalID, header.LegalEntityID,
				closeJournalDesignationOf(header), header.JournalType) {
				h.failExecution(r.Context(), tenantID, exec.ExecutionID, err)
				return
			}
			// Designated close journal, authorized — fall through
		default:
			h.failExecution(r.Context(), tenantID, exec.ExecutionID, err)
			h.writePeriodErr(w, err)
			return
		}
	}
	if err := h.store.TransitionJournal(r.Context(), header.TenantID, req.JournalID,
		domain.JournalStatusValidated, domain.JournalStatusFinalized, principalID); err != nil {
		h.failExecution(r.Context(), tenantID, exec.ExecutionID, err)
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	// Close the loop with ACC-03 — same posture as commitJournal's own
	// call: the ledger commit above is the primary fact and has already
	// happened, so a failure here is logged, not fatal to the response.
	if err := h.store.MarkJournalPosted(r.Context(), header.TenantID, req.JournalID); err != nil {
		h.log.Error("journal finalized but ApprovalStatus could not be advanced to POSTED",
			zap.String("journal_id", req.JournalID), zap.Error(err))
	}

	now := time.Now().UTC()
	if err := h.store.MarkPostingExecutionCommitted(r.Context(), tenantID, exec.ExecutionID, req.JournalID, now); err != nil {
		h.log.Error("journal finalized but the posting execution could not be marked COMMITTED", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "execution_not_recorded",
			"the journal IS finalized ("+req.JournalID+"), but the posting execution could not be marked COMMITTED.")
		return
	}
	exec.Status, exec.JournalID, exec.CommittedAt = domain.PostingExecutionStatusCommitted, &req.JournalID, &now
	header.Status = domain.JournalStatusFinalized
	header.ApprovalStatus = domain.ApprovalStatusPosted
	writeJSON(w, http.StatusOK, exec)
}

// CreateReversalPosting wraps the existing ReverseJournal store primitive
// in its own PostingExecution record. Deliberately its own authorization
// action (actionPostingReverse) — the spec's own words: "reversal
// requires authorized correction command."
func (h *Handler) CreateReversalPosting(w http.ResponseWriter, r *http.Request) {
	var req domain.CreateReversalPostingRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.OriginalJournalID == "" || req.Reason == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "original_journal_id and reason are required")
		return
	}

	header, _, err := h.store.GetJournal(r.Context(), req.OriginalJournalID)
	if err != nil {
		h.log.Error("CreateReversalPosting: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header == nil {
		writeError(w, http.StatusNotFound, "journal_not_found", "")
		return
	}

	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, header.LegalEntityID, actionPostingReverse); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if header.Status != domain.JournalStatusFinalized {
		writeError(w, http.StatusUnprocessableEntity, "only_finalized_reversible", domain.ErrOnlyFinalizedReversible.Error())
		return
	}

	if err := h.closeClient.CheckPeriodOpenAt(r.Context(), header.TenantID, close.PeriodRef{
		LegalEntityID: header.LegalEntityID, PeriodName: header.FiscalPeriod, JournalID: req.OriginalJournalID,
		// SHADOW DATE (site 7, CreateReversalPosting): NO date. The reversing
		// header built below never sets PostingDate (it is zero), and the
		// original's date is not the date the reversal lands on. Not guessed:
		// the shadow records shadow_skipped{reason="no_date"}.
	}); err != nil {
		if errors.Is(err, domain.ErrSoftCloseOverrideRequired) {
			if !h.checkSoftCloseOverride(w, r, req.OverrideSoftClose, req.SoftCloseOverrideReason, principalID, header.LegalEntityID) {
				return
			}
			// Override allowed — fall through
		} else {
			h.writePeriodErr(w, err)
			return
		}
	}

	correlationID := "posting-reversal:" + req.OriginalJournalID
	exec := &domain.PostingExecution{
		ExecutionID: uuid.NewString(), TenantID: tenantID, LegalEntityID: header.LegalEntityID, Kind: domain.PostingExecutionKindReversal,
		Status: domain.PostingExecutionStatusSubmitted, CalculationTrace: "{}", CorrelationID: correlationID,
		CreatedAt: time.Now().UTC(), CreatedByPrincipalID: principalID,
	}
	if err := h.store.CreatePostingExecution(r.Context(), exec); err != nil {
		h.log.Error("CreateReversalPosting: failed to record posting execution", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	reversalID := req.OriginalJournalID
	reversingHeader := &domain.JournalHeader{
		JournalID:               uuid.NewString(),
		TenantID:                header.TenantID,
		LegalEntityID:           header.LegalEntityID,
		FiscalPeriod:            header.FiscalPeriod,
		Status:                  domain.JournalStatusFinalized,
		ReversalOfJournalID:     &reversalID,
		Description:             "Reversal of " + req.OriginalJournalID + ": " + req.Reason,
		CreatedByPrincipalID:    principalID,
		PostedByPrincipalID:     &principalID,
		CorrelationID:           correlationID,
		SoftCloseOverrideReason: &req.SoftCloseOverrideReason,

		// A reversal inherits the ACC-03 inputs of the journal it neutralizes (same book, currency and document); only its type and
		// its posting date differ. Without them the journal header is incomplete and the ledger refuses it.
		JournalType:      domain.JournalTypeReversal,
		TransactionDate:  header.TransactionDate,
		PostingDate:      h.reversalPostingDate(header),
		CurrencyCode:     header.CurrencyCode,
		BookID:           header.BookID,
		ReportingBasis:   header.ReportingBasis,
		EvidenceRefs:     header.EvidenceRefs,
		EvidenceBundleID: header.EvidenceBundleID,
		AccountingBookID: header.AccountingBookID,
		ReversalReason:   optionalString(req.Reason),
	}
	_, originalLines, err := h.store.GetJournal(r.Context(), req.OriginalJournalID)
	if err != nil {
		h.failExecution(r.Context(), tenantID, exec.ExecutionID, err)
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	reversingLines := make([]domain.JournalLine, len(originalLines))
	for i, l := range originalLines {
		reversingLines[i] = domain.JournalLine{AccountCode: l.AccountCode, DebitAmount: l.CreditAmount, CreditAmount: l.DebitAmount, Description: l.Description,
			TaxCode: l.TaxCode, TaxLogicSnapshotID: l.TaxLogicSnapshotID, Dimensions: l.Dimensions,
			TransactionAmount: l.TransactionAmount, TransactionCcy: l.TransactionCcy, ExchangeRate: l.ExchangeRate, RateRef: l.RateRef, PostingRuleLineRef: l.PostingRuleLineRef, CounterpartyID: l.CounterpartyID, TaxDetailRef: l.TaxDetailRef, SourceLineRef: l.SourceLineRef}
	}

	_, _, err = h.store.ReverseJournal(r.Context(), header.TenantID, req.OriginalJournalID, reversingHeader, reversingLines, principalID)
	if err != nil {
		h.failExecution(r.Context(), tenantID, exec.ExecutionID, err)
		if errors.Is(err, domain.ErrInvalidTransition) {
			writeError(w, http.StatusUnprocessableEntity, "only_finalized_reversible", domain.ErrOnlyFinalizedReversible.Error())
			return
		}
		if errors.Is(err, domain.ErrJournalHasCorrections) {
			writeError(w, http.StatusConflict, "journal_has_corrections", err.Error())
			return
		}
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}

	now := time.Now().UTC()
	if err := h.store.MarkPostingExecutionCommitted(r.Context(), tenantID, exec.ExecutionID, reversingHeader.JournalID, now); err != nil {
		h.log.Error("reversal posted but the posting execution could not be marked COMMITTED", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "execution_not_recorded",
			"the reversal journal IS finalized ("+reversingHeader.JournalID+"), but the posting execution could not be marked COMMITTED.")
		return
	}
	exec.Status, exec.JournalID, exec.CommittedAt = domain.PostingExecutionStatusCommitted, &reversingHeader.JournalID, &now
	writeJSON(w, http.StatusCreated, exec)
}

// ReprocessFailedPosting retries a FAILED/QUARANTINED execution.
//
// With a journal (the create succeeded but the commit failed, e.g. a
// transient period-lock race) it retries the commit. Without one it replays
// the request captured when the event was accepted — see replayFailedEvent.
// Resubmitting the source event is not an alternative: a duplicate source
// event returns the prior FAILED result (ACC-04), so before request capture
// such an execution could never be fixed, and it now blocks period close.
func (h *Handler) ReprocessFailedPosting(w http.ResponseWriter, r *http.Request) {
	executionID := chi.URLParam(r, "execution_id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	exec, err := h.store.GetPostingExecution(r.Context(), tenantID, executionID)
	if err != nil {
		h.writePostingExecutionErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, exec.LegalEntityID, actionPostingReprocess); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if exec.Status == domain.PostingExecutionStatusCommitted {
		writeError(w, http.StatusUnprocessableEntity, "already_committed", domain.ErrPostingAlreadyCommitted.Error())
		return
	}
	// A no-journal execution in VALIDATING is under (or was abandoned by) a
	// replay; its claim, not this status check, decides whether to proceed.
	if exec.JournalID == nil && exec.Status == domain.PostingExecutionStatusValidating {
		h.replayFailedEvent(w, r, tenantID, principalID, exec)
		return
	}
	if exec.Status != domain.PostingExecutionStatusFailed && exec.Status != domain.PostingExecutionStatusQuarantined {
		writeError(w, http.StatusUnprocessableEntity, "invalid_transition", domain.ErrInvalidPostingTransition.Error())
		return
	}
	if exec.JournalID == nil {
		h.replayFailedEvent(w, r, tenantID, principalID, exec)
		return
	}

	header, _, err := h.store.GetJournal(r.Context(), *exec.JournalID)
	if err != nil || header == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if header.Status == domain.JournalStatusPending {
		if err := h.commitJournal(r.Context(), header, principalID); err != nil {
			if errors.Is(err, domain.ErrInvalidTransition) {
				if !h.finishedByAnotherReprocess(w, r, header.JournalID) {
					return
				}
			} else {
				h.failExecution(r.Context(), tenantID, executionID, err)
				h.writePeriodErr(w, err)
				return
			}
		}
	} else if header.Status == domain.JournalStatusValidated {
		if err := h.closeClient.CheckPeriodOpenAt(r.Context(), header.TenantID, periodRefOf(header)); err != nil {
			if errors.Is(err, domain.ErrCloseJournalsOnly) &&
				h.closeReviewPostingAllowed(w, r, principalID, header.LegalEntityID,
					closeJournalDesignationOf(header), header.JournalType) {
				// Designated close journal, authorized — fall through
			} else {
				h.failExecution(r.Context(), tenantID, executionID, err)
				if !errors.Is(err, domain.ErrCloseJournalsOnly) {
					h.writePeriodErr(w, err)
				}
				return
			}
		}
		if err := h.store.TransitionJournal(r.Context(), header.TenantID, header.JournalID,
			domain.JournalStatusValidated, domain.JournalStatusFinalized, principalID); err != nil {
			if !errors.Is(err, domain.ErrInvalidTransition) {
				h.failExecution(r.Context(), tenantID, executionID, err)
				writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
				return
			}
			if !h.finishedByAnotherReprocess(w, r, header.JournalID) {
				return
			}
		} else if err := h.store.MarkJournalPosted(r.Context(), header.TenantID, header.JournalID); err != nil {
			h.log.Error("journal finalized on reprocess but ApprovalStatus could not be advanced to POSTED",
				zap.String("journal_id", header.JournalID), zap.Error(err))
		}
	}

	// A concurrent reprocess may already have recorded the commit (ID-12): answer
	// with that record rather than restamping it, so the winner's committed_at stands.
	current, err := h.store.GetPostingExecution(r.Context(), tenantID, executionID)
	if err != nil {
		h.writePostingExecutionErr(w, err)
		return
	}
	if current.Status == domain.PostingExecutionStatusCommitted {
		writeJSON(w, http.StatusOK, current)
		return
	}
	now := time.Now().UTC()
	if err := h.store.MarkPostingExecutionCommitted(r.Context(), tenantID, executionID, *exec.JournalID, now); err != nil {
		h.log.Error("journal committed on reprocess but the posting execution could not be marked COMMITTED", zap.Error(err))
		writeError(w, http.StatusInternalServerError, "execution_not_recorded", "")
		return
	}
	exec.Status, exec.CommittedAt = domain.PostingExecutionStatusCommitted, &now
	writeJSON(w, http.StatusOK, exec)
}

// finishedByAnotherReprocess is called when this reprocess's journal transition
// was refused with ErrInvalidTransition: another request moved the journal
// between this one's read and its write (ID-12). True when that request
// finalized it, so this one answers with the committed result. Otherwise it has
// answered 409 and leaves the execution as it was: the other request decides
// the outcome, and failing the execution here would write over it.
func (h *Handler) finishedByAnotherReprocess(w http.ResponseWriter, r *http.Request, journalID string) bool {
	header, _, err := h.store.GetJournal(r.Context(), journalID)
	if err != nil || header == nil {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return false
	}
	if header.Status == domain.JournalStatusFinalized {
		return true
	}
	writeError(w, http.StatusConflict, "reprocess_in_progress",
		"another reprocess of this execution moved its journal to "+string(header.Status)+"; read the execution and retry")
	return false
}

func (h *Handler) GetPostingExecution(w http.ResponseWriter, r *http.Request) {
	executionID := chi.URLParam(r, "execution_id")
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	exec, err := h.store.GetPostingExecution(r.Context(), tenantID, executionID)
	if err != nil {
		h.writePostingExecutionErr(w, err)
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, exec.LegalEntityID, actionPostingView); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, exec)
}

// ExplainPosting answers ACC-04's own ExplainPosting query — the same
// record GetPostingExecution returns, since CalculationTrace (the "why"
// this execution resolved the way it did) is already carried on the
// execution itself rather than computed separately.
func (h *Handler) ExplainPosting(w http.ResponseWriter, r *http.Request) {
	h.GetPostingExecution(w, r)
}

func (h *Handler) GetPostingBySource(w http.ResponseWriter, r *http.Request) {
	sourceEventID := r.URL.Query().Get("source_event_id")
	if sourceEventID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "source_event_id")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	exec, err := h.store.GetPostingExecutionBySource(r.Context(), tenantID, sourceEventID)
	if err != nil {
		h.writePostingExecutionErr(w, err)
		return
	}
	if err := h.executionReadAllowed(r.Context(), principalID, sourceEventID, exec.LegalEntityID); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if !workloadMayReadExecution(w, r, exec) {
		return
	}
	writeJSON(w, http.StatusOK, exec)
}

// VerifyPostingUniqueness answers whether a source_event_id has already
// produced a posting execution — a plain boolean, never itself the full
// record (GetPostingBySource is the read for that).
func (h *Handler) VerifyPostingUniqueness(w http.ResponseWriter, r *http.Request) {
	sourceEventID := r.URL.Query().Get("source_event_id")
	if sourceEventID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "source_event_id")
		return
	}
	if _, ok := h.requirePrincipal(w, r); !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	_, err := h.store.GetPostingExecutionBySource(r.Context(), tenantID, sourceEventID)
	if err != nil && !errors.Is(err, domain.ErrPostingExecutionNotFound) {
		h.log.Error("VerifyPostingUniqueness: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"exists": err == nil})
}

func (h *Handler) writePostingExecutionErr(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrPostingExecutionNotFound) {
		writeError(w, http.StatusNotFound, "posting_execution_not_found", "")
		return
	}
	h.log.Error("posting execution store unavailable", zap.Error(err))
	writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
}

// ── GET /v1/ledger/entries ───────────────────────────────────────────────────
//
// ACC-05 General Ledger. See migration 000011's doc comment for why this
// reads a physically separate, append-only table rather than
// journal_headers/journal_lines directly.

func (h *Handler) QueryLedger(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", domain.ErrLedgerScopeRequired.Error())
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionLedgerQuery); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	limit, ok := parseLimit(w, q.Get("limit"))
	if !ok {
		return
	}
	filter := domain.QueryLedgerFilter{
		LegalEntityID: legalEntityID,
		BookID:        q.Get("book_id"),
		AccountCode:   q.Get("account_code"),
		FiscalPeriod:  q.Get("fiscal_period"),
		JournalID:     q.Get("journal_id"),
	}
	if !parseLedgerWindow(w, q, &filter) {
		return
	}
	if raw := q.Get("after_entry_seq"); raw != "" {
		after, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || after < 0 {
			writeError(w, http.StatusBadRequest, "invalid_field", "after_entry_seq must be a non-negative integer")
			return
		}
		filter.AfterEntrySeq = &after
	}
	entries, hasMore, err := h.store.QueryLedger(r.Context(), tenantID, filter, limit)
	if err != nil {
		h.log.Error("QueryLedger: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if entries == nil {
		entries = []domain.LedgerEntry{}
	}
	page := domain.LedgerEntryPage{Entries: entries}
	if hasMore && len(entries) > 0 {
		last := entries[len(entries)-1].EntrySeq
		page.NextCursor = &last
	}
	writeJSON(w, http.StatusOK, page)
}

// parseLedgerWindow reads QueryLedger's optional transaction-date window and
// journal-status narrowing into filter, answering 400 itself on a malformed
// value. Dates are YYYY-MM-DD and inclusive. journal_status is FINALIZED or
// REVERSED: those are the only statuses a journal with ledger entries can be
// in, so any other value could only ever return nothing.
func parseLedgerWindow(w http.ResponseWriter, q url.Values, filter *domain.QueryLedgerFilter) bool {
	for _, f := range []struct {
		param string
		into  *domain.Date
	}{{"transaction_date_from", &filter.TransactionDateFrom}, {"transaction_date_to", &filter.TransactionDateTo}} {
		raw := q.Get(f.param)
		if raw == "" {
			continue
		}
		d, err := domain.ParseDate(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_field", f.param+": "+err.Error())
			return false
		}
		*f.into = d
	}
	if !filter.TransactionDateFrom.IsZero() && !filter.TransactionDateTo.IsZero() &&
		filter.TransactionDateFrom.After(filter.TransactionDateTo.Time) {
		writeError(w, http.StatusBadRequest, "invalid_field", domain.ErrLedgerDateWindow.Error())
		return false
	}
	switch status := domain.JournalStatus(q.Get("journal_status")); status {
	case "":
	case domain.JournalStatusFinalized, domain.JournalStatusReversed:
		filter.JournalStatus = status
	default:
		writeError(w, http.StatusBadRequest, "invalid_field", "journal_status must be FINALIZED or REVERSED")
		return false
	}
	return true
}

// QueryLedgerAsOf is QueryLedger scoped to entries whose entry_seq does not
// exceed the named watermark — a point-in-time reconstruction, since
// ledger_entries is append-only and every entry's own entry_seq is a
// stable, monotonic position that never changes retroactively.
func (h *Handler) QueryLedgerAsOf(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", domain.ErrLedgerScopeRequired.Error())
		return
	}
	watermarkRaw := q.Get("as_of_entry_seq")
	if watermarkRaw == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "as_of_entry_seq")
		return
	}
	watermark, err := strconv.ParseInt(watermarkRaw, 10, 64)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_field", "as_of_entry_seq must be an integer")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionLedgerQuery); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	limit, ok := parseLimit(w, q.Get("limit"))
	if !ok {
		return
	}
	filter := domain.QueryLedgerFilter{
		LegalEntityID: legalEntityID,
		BookID:        q.Get("book_id"),
		AccountCode:   q.Get("account_code"),
		FiscalPeriod:  q.Get("fiscal_period"),
		MaxEntrySeq:   &watermark,
	}
	if !parseLedgerWindow(w, q, &filter) {
		return
	}
	// hasMore is intentionally unused here: QueryLedgerAsOf's response stays
	// the bare array it always was — see domain.LedgerEntryPage's doc
	// comment on why a point-in-time snapshot read does not get a cursor.
	entries, _, err := h.store.QueryLedger(r.Context(), tenantID, filter, limit)
	if err != nil {
		h.log.Error("QueryLedgerAsOf: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	if entries == nil {
		entries = []domain.LedgerEntry{}
	}
	writeJSON(w, http.StatusOK, entries)
}

// QuerySourceEntries has no legal_entity_id requirement — see the store
// method's own comment on why lineage queries are cross-entity by nature.
// Authorization is therefore checked per-entry, against whichever entities
// the trace actually touches, rather than a single upfront scope check.
func (h *Handler) QuerySourceEntries(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	sourceEventID := r.URL.Query().Get("source_event_id")
	if sourceEventID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "source_event_id")
		return
	}
	entries, err := h.store.QuerySourceEntries(r.Context(), tenantID, sourceEventID)
	if err != nil {
		h.log.Error("QuerySourceEntries: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	seenEntities := map[string]bool{}
	for _, e := range entries {
		if seenEntities[e.LegalEntityID] {
			continue
		}
		if err := h.authz.CheckAllowed(r.Context(), principalID, e.LegalEntityID, actionLedgerQuery); err != nil {
			h.writeAuthzErr(w, err)
			return
		}
		seenEntities[e.LegalEntityID] = true
	}
	if entries == nil {
		entries = []domain.LedgerEntry{}
	}
	writeJSON(w, http.StatusOK, entries)
}

// QueryAccountBalance reads the ledger_balances projection.
func (h *Handler) QueryAccountBalance(w http.ResponseWriter, r *http.Request) {
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	legalEntityID := q.Get("legal_entity_id")
	accountCode := q.Get("account_code")
	fiscalPeriod := q.Get("fiscal_period")
	if legalEntityID == "" {
		writeError(w, http.StatusBadRequest, "missing_field", domain.ErrLedgerScopeRequired.Error())
		return
	}
	if accountCode == "" || fiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "account_code and fiscal_period are required")
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, legalEntityID, actionLedgerQuery); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	bal, err := h.store.QueryAccountBalance(r.Context(), tenantID, domain.QueryAccountBalanceRequest{
		LegalEntityID: legalEntityID, BookID: q.Get("book_id"), AccountCode: accountCode, FiscalPeriod: fiscalPeriod,
	})
	if err != nil {
		h.log.Error("QueryAccountBalance: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, bal)
}

// RebuildDerivedBalanceProjection is the spec's own "controlled" command —
// see actionLedgerRebuildBalances' comment.
func (h *Handler) RebuildDerivedBalanceProjection(w http.ResponseWriter, r *http.Request) {
	var req domain.RebuildBalanceProjectionRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.LegalEntityID == "" || req.FiscalPeriod == "" {
		writeError(w, http.StatusBadRequest, "missing_field", "legal_entity_id and fiscal_period are required")
		return
	}
	principalID, ok := h.requirePrincipal(w, r)
	if !ok {
		return
	}
	tenantID, ok := h.requireTenant(w, r)
	if !ok {
		return
	}
	if err := h.authz.CheckAllowed(r.Context(), principalID, req.LegalEntityID, actionLedgerRebuildBalances); err != nil {
		h.writeAuthzErr(w, err)
		return
	}
	if err := h.store.RebuildDerivedBalanceProjection(r.Context(), tenantID, req); err != nil {
		h.log.Error("RebuildDerivedBalanceProjection: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "rebuilt"})
}

// ── helpers ──────────────────────────────────────────────────────────────────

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
	case errors.Is(err, domain.ErrPeriodLocked):
		writeError(w, http.StatusPreconditionFailed, "period_locked", err.Error())
	default:
		h.log.Error("TransitionJournal: store unavailable", zap.Error(err))
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "")
	}
}

func requiredJournalFieldMissing(req domain.CreateJournalRequest) string {
	switch {
	case req.TenantID == "":
		return "tenant_id"
	case req.LegalEntityID == "":
		return "legal_entity_id"
	case req.FiscalPeriod == "":
		return "fiscal_period"
	case req.CorrelationID == "":
		// Required, not optional: correlation_id is the idempotency key
		// that lets a client retry safely after a network timeout without
		// double-posting a journal. An idempotency key nobody's required
		// to send protects nobody.
		return "correlation_id"

	// ACC-03 required business/source inputs. Reported the same way as the
	// fields above so a caller adopting the contract gets one consistent
	// missing_field answer rather than two different refusal shapes.
	case req.JournalType == "":
		return "journal_type"
	case req.TransactionDate.IsZero():
		return "transaction_date"
	case req.PostingDate.IsZero():
		return "posting_date"
	case req.CurrencyCode == "":
		return "currency_code"
	default:
		return ""
	}
}

// invalidJournalInput checks the ACC-03 inputs that are present but wrong,
// as opposed to absent. Returns an empty code when the request is acceptable.
//
// Separate from requiredJournalFieldMissing because "you did not send
// journal_type" and "ACRUAL is not a journal type" are different mistakes and
// a caller can only fix the second if it is told which value was rejected.
func invalidJournalInput(req domain.CreateJournalRequest) (code, detail string) {
	if !domain.ValidJournalType(req.JournalType) {
		return "invalid_journal_type", domain.ErrInvalidJournalType.Error()
	}
	if !domain.ValidCurrencyCode(req.CurrencyCode) {
		return "invalid_currency_code", domain.ErrInvalidCurrency.Error()
	}
	if req.PostingDate.Before(req.TransactionDate.Time) {
		return "invalid_posting_date", domain.ErrPostingBeforeTransaction.Error()
	}
	// Standard §9: a manual journal selects a controlled purpose; free text alone is not enough.
	if req.JournalPurpose != "" && !domain.ValidJournalPurpose(req.JournalPurpose) {
		return "invalid_journal_purpose", "journal_purpose must be one of " + strings.Join(domain.JournalPurposes(), ", ")
	}
	if req.JournalPurpose == "" && domain.PurposeRequired(req.JournalType) {
		return "journal_purpose_required", "a " + string(req.JournalType) + " journal needs a journal_purpose: " + strings.Join(domain.JournalPurposes(), ", ")
	}
	return "", ""
}

func exactlyOneNonZero(debit, credit domain.Amount) bool {
	return (debit.Sign() > 0 && credit.IsZero()) || (credit.Sign() > 0 && debit.IsZero())
}

// mergeEvidenceRefs unions the body's evidence_refs with the §4 envelope's
// X-Evidence-Refs, preserving first-seen order and dropping duplicates.
//
// Union rather than "header wins": the two carry different things in practice.
// A caller posting an invoice-derived journal puts the invoice document on the
// envelope for the whole request, and names the specific supporting schedules
// in the body. Taking only one of them would drop real evidence, and INV-10
// makes evidence a completion condition rather than a nice-to-have.
func mergeEvidenceRefs(body, envelope []string) []string {
	if len(body) == 0 && len(envelope) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(body)+len(envelope))
	out := make([]string, 0, len(body)+len(envelope))
	for _, group := range [][]string{body, envelope} {
		for _, ref := range group {
			if ref == "" || seen[ref] {
				continue
			}
			seen[ref] = true
			out = append(out, ref)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// requirePrincipal reads the caller's identity from X-Principal-Id — set by
// gateway-auth-svc's ForwardAuth verification (or Traefik, in a real
// deployment) after checking the signed IdentityContextEnvelope JWT. This
// service never decodes a JWT itself, matching schema-registry-svc's
// pattern exactly: identity is resolved once, upstream of every backend,
// not re-derived independently by each service (03-microservices.md §9.1
// critical constraint). A request with no resolved principal never passed
// identity verification — fail closed with 401, it is never treated as an
// anonymous/system actor.
func (h *Handler) requirePrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	principalID := r.Header.Get("X-Principal-Id")
	if principalID == "" {
		writeError(w, http.StatusUnauthorized, "identity_missing", domain.ErrIdentityMissing.Error())
		return "", false
	}
	return principalID, true
}

// requireTenant reads the caller's verified tenant scope from X-Tenant-Id, set
// by the same gateway ForwardAuth step that sets X-Principal-Id (see
// internal/middleware.TenantContext). A request with no verified tenant scope
// never passed that verification, and is refused rather than served under a
// tenant it names itself — the whole point of the header is that it is the one
// tenant claim in the request the caller did not write.
func (h *Handler) requireTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	tenantID := svcmiddleware.TenantFromContext(r.Context())
	if tenantID == "" {
		writeError(w, http.StatusUnauthorized, "tenant_scope_missing", domain.ErrTenantScopeMissing.Error())
		return "", false
	}
	return tenantID, true
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type errorResponse struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

func writeError(w http.ResponseWriter, status int, code, detail string) {
	writeJSON(w, status, errorResponse{Error: code, Detail: detail})
}

// maxRequestBytes caps a JSON request body. A bare json.Decoder reads until EOF,
// so without this a single request can make the service allocate whatever the
// client is willing to send -- no auth needed, and nothing in the metrics to
// distinguish it from load.
const maxRequestBytes = 256 << 10 // 256 KiB

// decodeJSON reads a size-capped JSON body, answering 413 rather than 400 when
// the cap is what stopped it: "too large" and "malformed" are different faults
// and a caller can only act on the difference.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}

// decodeOptionalJSON behaves like decodeJSON but treats a genuinely empty body
// as "no fields supplied". DeactivateAccount accepted no body at all before
// expected_version/reason existed, so an empty body must keep working; a
// malformed non-empty body is still a 400.
func decodeOptionalJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_json", err.Error())
		return false
	}
	return true
}
