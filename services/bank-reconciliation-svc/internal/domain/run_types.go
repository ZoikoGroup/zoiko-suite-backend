package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// ReconciliationRunStatus is the lifecycle of a reconciliation run.
type ReconciliationRunStatus string

const (
	RunStatusDraft                 ReconciliationRunStatus = "DRAFT"
	RunStatusRunning               ReconciliationRunStatus = "RUNNING"
	RunStatusExceptionsOpen        ReconciliationRunStatus = "EXCEPTIONS_OPEN"
	RunStatusReperformed           ReconciliationRunStatus = "REPERFORMED"
	RunStatusReadyForCertification ReconciliationRunStatus = "READY_FOR_CERTIFICATION"
	RunStatusCertified             ReconciliationRunStatus = "CERTIFIED"
	RunStatusFailed                ReconciliationRunStatus = "FAILED"
	RunStatusSuperseded            ReconciliationRunStatus = "SUPERSEDED"
)

type ReconciliationRun struct {
	RunID               string                  `json:"run_id"`
	TenantID            string                  `json:"tenant_id"`
	LegalEntityID       string                  `json:"legal_entity_id"`
	BankAccountID       string                  `json:"bank_account_id"`
	StatementDate       string                  `json:"statement_date"`
	Status              ReconciliationRunStatus `json:"status"`
	PolicyID            *string                 `json:"policy_id,omitempty"`
	PolicyVersion       *int                    `json:"policy_version,omitempty"`
	MaxUnmatchedCount   int                     `json:"max_unmatched_count"`
	MaxUnmatchedPct     exact.Decimal           `json:"max_unmatched_pct"`
	MaxUnresolvedAmount exact.Decimal           `json:"max_unresolved_amount"`
	PolicyCurrency      string                  `json:"policy_currency,omitempty"`
	// GLCashAccountCode is the general-ledger cash account this bank account
	// posts to, read for the BOOK side at freeze (BR-02a). Set on start, or
	// derived at freeze from the statement lines (which must agree).
	GLCashAccountCode      *string    `json:"gl_cash_account_code,omitempty"`
	PopulationID           *string    `json:"population_id,omitempty"`
	PopulationVersion      int        `json:"population_version"`
	CertifiedByPrincipalID *string    `json:"certified_by_principal_id,omitempty"`
	CertifiedAt            *time.Time `json:"certified_at,omitempty"`
	SupersededByRunID      *string    `json:"superseded_by_run_id,omitempty"`
	PriorRunID             *string    `json:"prior_run_id,omitempty"`
	CreatedByPrincipalID   string     `json:"created_by_principal_id"`
	CreatedAt              time.Time  `json:"created_at"`
	UpdatedAt              time.Time  `json:"updated_at"`
	CorrelationID          string     `json:"correlation_id"`
	// Version is the aggregate version the ETag carries (ZS-API-001 §10): advanced by the database on every change.
	Version int64 `json:"version"`
}

type StartRunRequest struct {
	TenantID      string `json:"tenant_id"`
	LegalEntityID string `json:"legal_entity_id"`
	BankAccountID string `json:"bank_account_id"`
	StatementDate string `json:"statement_date"`
	CorrelationID string `json:"correlation_id"`
	// GLCashAccountCode is optional; without it the freeze derives the cash
	// account from the statement lines and refuses if there are none.
	GLCashAccountCode string `json:"gl_cash_account_code,omitempty"`
}

type ReconciliationPolicy struct {
	PolicyID             string        `json:"policy_id"`
	TenantID             string        `json:"tenant_id"`
	LegalEntityID        string        `json:"legal_entity_id"`
	PolicyVersion        int           `json:"policy_version"`
	MaxUnmatchedCount    int           `json:"max_unmatched_count"`
	MaxUnmatchedPct      exact.Decimal `json:"max_unmatched_pct"`
	MaxUnresolvedAmount  exact.Decimal `json:"max_unresolved_amount"`
	Currency             string        `json:"currency"`
	Rationale            string        `json:"rationale"`
	EffectiveFrom        string        `json:"effective_from"`
	EffectiveTo          *string       `json:"effective_to,omitempty"`
	CreatedByPrincipalID string        `json:"created_by_principal_id"`
	CreatedAt            time.Time     `json:"created_at"`
}

type CreatePolicyRequest struct {
	TenantID            string        `json:"tenant_id"`
	LegalEntityID       string        `json:"legal_entity_id"`
	MaxUnmatchedCount   int           `json:"max_unmatched_count"`
	MaxUnmatchedPct     exact.Decimal `json:"max_unmatched_pct"`
	MaxUnresolvedAmount exact.Decimal `json:"max_unresolved_amount"`
	Currency            string        `json:"currency"`
	Rationale           string        `json:"rationale"`
	EffectiveFrom       string        `json:"effective_from"`
	CorrelationID       string        `json:"correlation_id"`
}

type ReconciliationPopulation struct {
	PopulationID    string `json:"population_id"`
	RunID           string `json:"run_id"`
	TenantID        string `json:"tenant_id"`
	LegalEntityID   string `json:"legal_entity_id"`
	BankAccountID   string `json:"bank_account_id"`
	StatementDate   string `json:"statement_date"`
	SnapshotVersion int    `json:"snapshot_version"`
	LineCount       int    `json:"line_count"`
	// TotalAmount is the exact sum of the frozen lines (BR-01). TotalAmountCents
	// is the legacy field: exact (never rounded) when every line has at most two
	// decimal places, null otherwise. Populations frozen before BR-01 have only
	// TotalAmountCents.
	TotalAmount        *exact.Decimal `json:"total_amount,omitempty"`
	TotalAmountCents   *int64         `json:"total_amount_cents"`
	BankPopulationHash string         `json:"bank_population_hash"`
	// HashVersion names the recipe BankPopulationHash was computed with, so it
	// can be reproduced: 1 = HashPopulationLinesV1 (cents), 2 = HashPopulationLines.
	HashVersion int `json:"hash_version"`
	// PopulationSides is 2 when the BOOK side was frozen with the bank side
	// (BR-02a), 1 for a bank-only population frozen before it. A one-sided
	// population can't be certified; the run must be reperformed.
	PopulationSides     int            `json:"population_sides"`
	BookCashAccountCode *string        `json:"book_cash_account_code,omitempty"`
	BookLineCount       *int           `json:"book_line_count,omitempty"`
	BookTotalAmount     *exact.Decimal `json:"book_total_amount,omitempty"`
	BookPopulationHash  *string        `json:"book_population_hash,omitempty"`
	BookWatermark       *string        `json:"book_watermark,omitempty"`
	BookSource          *string        `json:"book_source,omitempty"`

	// BR-11b: where the BANK side came from. BankSource is "legacy" (this
	// service's own register) or "BNK-03" (banking-connector-svc's accepted
	// statement, with its id, watermark, the exact reads and any statement in
	// the window deliberately excluded).
	BankSource             string             `json:"bank_source"`
	BankStatementID        *string            `json:"bank_statement_id,omitempty"`
	BankSourceWatermark    *string            `json:"bank_source_watermark,omitempty"`
	BankSourceQuery        *string            `json:"bank_source_query,omitempty"`
	BankExcludedStatements ExcludedStatements `json:"bank_excluded_statements"`
	FrozenAt               time.Time          `json:"frozen_at"`
	FrozenByPrincipalID    string             `json:"frozen_by_principal_id"`
	SourceWatermark        *time.Time         `json:"source_watermark,omitempty"`
	PolicyID               *string            `json:"policy_id,omitempty"`
	CorrelationID          string             `json:"correlation_id"`
}

type PopulationLineItem struct {
	PopulationID    string    `json:"population_id"`
	TenantID        string    `json:"tenant_id"`
	StatementLineID string    `json:"statement_line_id"`
	SourceSystem    string    `json:"source_system"`
	SourceRecordID  string    `json:"source_record_id"`
	TransactionDate time.Time `json:"transaction_date"`
	// Amount is exact (BR-01); nil only on lines frozen before BR-01.
	// AmountCents is legacy: exact when Amount has at most two decimals, else null.
	Amount          *exact.Decimal `json:"amount,omitempty"`
	AmountCents     *int64         `json:"amount_cents"`
	Currency        string         `json:"currency"`
	BankReference   string         `json:"bank_reference"`
	LineStatus      string         `json:"line_status"`
	Included        bool           `json:"included"`
	RowHash         string         `json:"row_hash"`
	SourceWatermark *time.Time     `json:"source_watermark,omitempty"`
}

// BookItem is one frozen general-ledger posting on the run's cash account in
// the statement window (BR-02a): one general-ledger-svc journal line, signed
// like a statement line (positive = money into the account).
type BookItem struct {
	RecordID        string        `json:"record_id"` // journal_line_id
	JournalID       string        `json:"journal_id"`
	Reference       string        `json:"reference"`
	AccountCode     string        `json:"account_code"`
	Amount          exact.Decimal `json:"amount"`
	Currency        string        `json:"currency"`
	TransactionDate string        `json:"transaction_date"` // YYYY-MM-DD
}

// BookPopulation is the BOOK side as read from general-ledger-svc: its items,
// the source's watermark for that exact query, and the query itself (Source)
// so the population can be re-read and reproduced.
type BookPopulation struct {
	CashAccountCode string
	Source          string
	Watermark       string
	Items           []BookItem
	// Balance is the cash account's balance at the statement date (BR-02b),
	// required when the bank side comes from BNK-03 (the balance proof's book
	// figure); nil in legacy mode, where there are no statement balances.
	Balance *BookBalance
}

// BookItemRowHash is one item's evidence hash: every field that identifies
// and values the posting, the amount as exact canonical text.
func BookItemRowHash(it BookItem) string {
	h := sha256.Sum256([]byte(bookItemFields(it)))
	return hex.EncodeToString(h[:])
}

func bookItemFields(it BookItem) string {
	return fmt.Sprintf("%s|%s|%s|%s|%s|%s|%s", it.RecordID, it.JournalID, it.Reference, it.AccountCode,
		it.Amount.String(), it.Currency, it.TransactionDate)
}

// HashBookItems is the BOOK side's population hash: SHA-256 over every item
// in record_id order ("<record_id>:<fields>" plus a newline each), so it is
// independent of the order the source returned them in and reproducible from
// the stored rows.
func HashBookItems(items []BookItem) string {
	sorted := append([]BookItem(nil), items...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RecordID < sorted[j].RecordID })
	h := sha256.New()
	for _, it := range sorted {
		fmt.Fprintf(h, "%s:%s\n", it.RecordID, bookItemFields(it))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PopulationHashVersion is the recipe HashPopulationLines implements, recorded
// on every population frozen with it.
const PopulationHashVersion = 2

// HashPopulationLines computes a deterministic SHA-256 hash over the
// population (recipe version 2). Each line contributes its exact canonical
// amount (exact.Decimal.String()), so a 3-decimal amount is hashed with every
// digit and nothing passes through float64. Items are sorted by
// statement_line_id so insertion order doesn't matter.
func HashPopulationLines(items []PopulationLineItem) string {
	return hashPopulation(items, func(item PopulationLineItem) string {
		amount := "0"
		if item.Amount != nil {
			amount = item.Amount.String()
		}
		return fmt.Sprintf("%s|%s|%s|%s|%v", item.SourceRecordID, amount, item.Currency, item.LineStatus, item.Included)
	})
}

// HashPopulationLinesV1 is the recipe used before BR-01 (hash_version 1),
// kept so a population frozen then can still be reproduced from its stored
// amount_cents. Never use it for a new population.
func HashPopulationLinesV1(items []PopulationLineItem) string {
	return hashPopulation(items, func(item PopulationLineItem) string {
		var cents int64
		if item.AmountCents != nil {
			cents = *item.AmountCents
		}
		return fmt.Sprintf("%s|%d|%s|%s|%v", item.SourceRecordID, cents, item.Currency, item.LineStatus, item.Included)
	})
}

func hashPopulation(items []PopulationLineItem, fields func(PopulationLineItem) string) string {
	type hashItem struct {
		id     string
		fields string
	}
	hs := make([]hashItem, len(items))
	for i, item := range items {
		hs[i] = hashItem{id: item.StatementLineID, fields: fields(item)}
	}
	sort.Slice(hs, func(i, j int) bool { return hs[i].id < hs[j].id })
	h := sha256.New()
	for _, item := range hs {
		fmt.Fprintf(h, "%s:%s\n", item.id, item.fields)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// AutoMatchCandidate is one caller-supplied line/journal (or line/canonical
// transaction) pairing for RunAutomaticMatching to attempt. Supplying the
// candidate journal/transaction — rather than having the server guess one
// — keeps the same "never guess" posture as the manual match path; what's
// automated here is the verification-and-match step, not the sourcing of
// candidates.
type AutoMatchCandidate struct {
	StatementLineID string `json:"statement_line_id"`
	JournalID       string `json:"journal_id,omitempty"`
	TransactionID   string `json:"transaction_id,omitempty"`
}

type RunAutomaticMatchingRequest struct {
	Candidates []AutoMatchCandidate `json:"candidates"`
}

// AutoMatchResult reports what happened to one candidate. A candidate is
// never silently dropped — it either matched or carries a Reason
// explaining why it didn't, so a caller can tell "verified and matched"
// apart from "skipped because it wasn't actually an UNMATCHED line in this
// run's frozen population" or "failed independent verification."
type AutoMatchResult struct {
	StatementLineID string `json:"statement_line_id"`
	Matched         bool   `json:"matched"`
	Reason          string `json:"reason,omitempty"`
	// Replayed: this candidate was already applied by an earlier attempt of the same batch (same Idempotency-Key);
	// nothing was allocated again.
	Replayed bool `json:"replayed,omitempty"`
	// Retryable: the candidate was not decided because a dependency (the ledger, the banking connector, the
	// database) was unavailable. Resubmitting the same batch with the same key decides it.
	Retryable bool `json:"retryable,omitempty"`
}

type RunAutomaticMatchingResponse struct {
	RunID string `json:"run_id"`
	// OperationID is the batch's deterministic identity: SHA-256 of tenant, principal, route template and
	// Idempotency-Key. The same batch retried carries the same id.
	OperationID  string            `json:"operation_id,omitempty"`
	MatchedCount int               `json:"matched_count"`
	SkippedCount int               `json:"skipped_count"`
	Results      []AutoMatchResult `json:"results"`
	// Incomplete: at least one candidate is Retryable, so this summary is not stored as the batch's result and the
	// same key may be resubmitted to finish the batch.
	Incomplete bool `json:"incomplete,omitempty"`
}

// CheckCertifierIndependence applies the run-level segregation-of-duties rule:
// a certifier must be independent of everyone who prepared the run — started
// it, froze its population, proposed or performed a match in it, or
// reperformed it. preparers is the complete set, not only the last actor, so a
// trivial final step by someone else does not clear the way for the original
// preparer. Mirrors reconciliation-engine-svc's CheckCertifierIndependence.
func CheckCertifierIndependence(actor string, preparers []string) error {
	for _, p := range preparers {
		if p != "" && actor == p {
			return ErrRunSelfCertificationForbidden
		}
	}
	return nil
}

// ErrCertifiedEvidenceImmutable: BR-17a (migration 000026). The write would change a statement
// line, match group, allocation or item that belongs to a CERTIFIED run. The database raises it,
// so it fires for any writer; the fix is to supersede the run, never to retry.
var ErrCertifiedEvidenceImmutable = errorString("the record belongs to a certified reconciliation run and can't be changed; supersede the run to correct it")

// ErrStaleProposal: BR-17g (migration 000028). An automatic match proposal belongs to a run that can no
// longer change (superseded, failed, certified), so it can't be confirmed. Reject it; the current run proposes again.
var ErrStaleProposal = errorString("the automatic proposal belongs to a run that can no longer change; reject it and let the current run propose again")

// ErrEvidenceInsertGuard: BR-17d (migration 000030). A population or certificate row was written from a transaction
// that does not hold the exclusive account locks, or for a run in the wrong state. The service never does this; it
// means a raw writer or a bug, and retrying cannot help.
var ErrEvidenceInsertGuard = errorString("the write is not allowed for the run's state or without the account locks")

// ErrStaleVersion: BR-13 (migration 000032). The caller's expected version (If-Match) is not the aggregate's
// current version: something changed after they read it. Nothing was written; they must re-read and decide again.
// HTTP 412 stale_version (ZS-API-001 §10).
var ErrStaleVersion = errorString("the resource changed since it was read; re-read it and try again")

// ErrReconciliationBusy: BR-17c (migration 000029). Another transaction holds the exclusive account lock (a run for this
// account is being started, frozen, certified or superseded), or this one waited too long for it. Nothing was written;
// retrying shortly succeeds. SQLSTATE 55P03.
var ErrReconciliationBusy = errorString("a reconciliation for this bank account is in progress; retry shortly")

// ErrRunPolicyFrozen: BR-17g (migration 000028). The database refused a change to the policy a run is judged
// against because the run has left DRAFT.
var ErrRunPolicyFrozen = errorString("the run's policy can't be changed once the run has left DRAFT")

// Sentinel errors for the run model.
var (
	ErrRunNotFound                 = errorString("reconciliation run not found")
	ErrRunAlreadyExists            = errorString("a reconciliation run already exists for this account and date")
	ErrRunInvalidTransition        = errorString("reconciliation run is not in a state that permits this action")
	ErrRunAlreadyCertified         = errorString("reconciliation run is already certified")
	ErrRunSuperseded               = errorString("reconciliation run has been superseded")
	ErrRunNotReadyForCertification = errorString("reconciliation run is not ready for certification")
	ErrRunPopulationNotFrozen      = errorString("reconciliation run population has not been frozen")
	ErrPolicyNotFound              = errorString("reconciliation policy not found")
	ErrPolicyWouldWidenActiveRun   = errorString("policy cannot be widened while a reconciliation run is active")
	ErrPopulationNotFound          = errorString("population snapshot not found")
	ErrMaterialResidualBlocked     = errorString("material unmatched residual exceeds policy threshold")

	// BR-02a, the BOOK side.
	// ErrCashAccountConflict: the run's statement lines don't agree on one GL
	// cash account (or disagree with the account the run was started with),
	// so there is no single book side to reconcile against.
	ErrCashAccountConflict = errorString("the run's statement lines do not agree on one gl_cash_account_code")
	// ErrRunCashAccountUnknown: neither the run nor any statement line names
	// the GL cash account, so the book side can't be read.
	ErrRunCashAccountUnknown = errorString("the run has no gl_cash_account_code and no statement line names one; start the run with gl_cash_account_code")
	// ErrBookPopulationRequired: the population was frozen before the book
	// side existed (bank only). It can't be certified; reperform the run.
	ErrBookPopulationRequired = errorString("the population was frozen without its book side; reperform the run to freeze both sides")
	// ErrBookSourceUnavailable / ErrBookSourceInconsistent: general-ledger-svc
	// could not be read, or answered with a population that can't be trusted
	// (no watermark, a watermark or totals that changed mid-read, totals that
	// don't tie to the records). Freezing fails closed on either.
	ErrBookSourceUnavailable  = errorString("general-ledger-svc book population unavailable")
	ErrBookSourceInconsistent = errorString("general-ledger-svc book population is inconsistent")
	// ErrBookSourceForbidden: general-ledger-svc refused the principal who is
	// freezing the run. They need GL_CONTROL_POPULATION_READ on the entity.
	ErrBookSourceForbidden = errorString("general-ledger-svc refused the book population read: the principal needs GL_CONTROL_POPULATION_READ for this legal entity")
	// ErrRunSelfCertificationForbidden is the run-level SoD rule: a
	// principal who prepared the run — created it, froze its population,
	// proposed or performed a match in it, or reperformed it — cannot also
	// certify it. Mirrors the line-level ConfirmMatch self-confirmation
	// block, applied at the run/certification level.
	ErrRunSelfCertificationForbidden = errorString("the certifying principal prepared this reconciliation and cannot also certify it")

	// ErrUnresolvedExposureUnassessable means the run has unresolved lines in
	// a currency other than the one its pinned policy is denominated in.
	// Without an FX basis the service cannot say whether the exposure is
	// within tolerance, so it refuses to certify rather than assume it is.
	ErrUnresolvedExposureUnassessable = errorString("unresolved items include a currency the run's pinned policy does not cover")

	// ErrPeriodLocked/ErrCloseServiceUnavailable back CertifyRun's Wave 13
	// closed-period check (internal/close's client) — certification must
	// fail closed on either: a CLOSED/LOCKED period, or an unreachable/
	// ambiguous financial-close-svc response.
	ErrPeriodLocked            = errorString("the accounting period for this run's statement date is closed or locked")
	ErrCloseServiceUnavailable = errorString("financial-close-svc unavailable")
)

// PeriodReconciliationStatus answers, for every bank account of one legal
// entity, whether the account was reconciled within a period — the input
// period close (ACC-14 "bank recon") needs, which a lookup by run id cannot
// give it.
type PeriodReconciliationStatus struct {
	LegalEntityID string                        `json:"legal_entity_id"`
	PeriodStart   string                        `json:"period_start"`
	PeriodEnd     string                        `json:"period_end"`
	Accounts      []AccountReconciliationStatus `json:"accounts"`
}

// AccountReconciliationStatus is one bank account's position in the period.
// LatestCertified is the run that proves it; LatestRun is the most recent run
// of any status, so a caller can say why the account is not proven ("the 30
// Oct run is EXCEPTIONS_OPEN") rather than only that it is not.
type AccountReconciliationStatus struct {
	BankAccountID   string           `json:"bank_account_id"`
	LatestCertified *RunStatusDigest `json:"latest_certified,omitempty"`
	LatestRun       *RunStatusDigest `json:"latest_run,omitempty"`
	// AmendmentPending (CTO directive D3.3): a governed supersession of a certified run of this account is in progress
	// (its successor is not yet certified). Close must not treat the account as reconciled.
	AmendmentPending bool `json:"amendment_pending,omitempty"`
	// ReviewRequiredRunIDs (D3.4): runs of this account in the period with an OPEN review requirement caused by a
	// supersession. Close completion stays blocked until each is resolved.
	ReviewRequiredRunIDs []string `json:"review_required_run_ids,omitempty"`
	// EffectiveCertificates (D3.3): the effective-certificate pointer of each account-day in the period.
	EffectiveCertificates []EffectiveCertificateDigest `json:"effective_certificates,omitempty"`
}

// EffectiveCertificateDigest is one account-day's pointer: EFFECTIVE proves the day; AMENDMENT_PENDING names the prior
// certificate as issued while SuccessorRunID is being reperformed, and the day is not proven.
type EffectiveCertificateDigest struct {
	StatementDate  string  `json:"statement_date"`
	RunID          string  `json:"run_id"`
	CertificateID  string  `json:"certificate_id"`
	State          string  `json:"state"`
	SuccessorRunID *string `json:"successor_run_id,omitempty"`
}

// RunStatusDigest is the part of a run period close reports and pins.
type RunStatusDigest struct {
	RunID                  string     `json:"run_id"`
	StatementDate          string     `json:"statement_date"`
	Status                 string     `json:"status"`
	CertifiedAt            *time.Time `json:"certified_at,omitempty"`
	CertifiedByPrincipalID *string    `json:"certified_by_principal_id,omitempty"`
}
