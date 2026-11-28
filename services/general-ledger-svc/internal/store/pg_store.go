// Package store provides the PostgreSQL implementation of general-ledger-svc's
// persistence layer.
//
// Every write is wrapped in withRLS, which sets app.tenant_id on the
// transaction before running any query — the Row-Level Security policies in
// deployments/migrations/000001_initial_schema.up.sql are real and correctly
// written. But every method ALSO filters explicitly by tenant_id in its own
// SQL, rather than relying on RLS alone: this pool connects as a Postgres
// superuser (DB_USER=postgres, same as every other service in this
// platform), and Postgres superusers unconditionally bypass Row-Level
// Security regardless of policy — see
// https://www.postgresql.org/docs/current/ddl-rowsecurity.html ("the default
// deny policy is not enforced ... for superuser roles"). Found via a genuine
// CI failure (TestPgStore_RLS_TenantIsolation caught real cross-tenant
// leakage on GetJournal, which had no explicit tenant_id filter), not a
// theoretical concern. The explicit filters here are the actual isolation
// guarantee; RLS is defense-in-depth for the day this connects as a
// non-superuser role instead.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
	"zoiko.io/general-ledger-svc/internal/domain"
	svcmiddleware "zoiko.io/general-ledger-svc/internal/middleware"
)

// DefaultListLimit bounds ListJournals when the caller names no limit. A
// general ledger is the one table in this platform guaranteed to grow without
// end, and an unbounded SELECT over it is a slow read that gets slower every
// day it runs — the register that reads it only ever renders a page at a time.
const DefaultListLimit = 200

// MaxListLimit caps what a caller may ask for, so a hand-written limit cannot
// reintroduce the unbounded read this replaced.
const MaxListLimit = 1000

// journalHeaderColumns is the header SELECT list. It is a single const, and
// scanHeaderTargets below is derived from it in the same order, because the
// two drifting apart is the failure mode that hand-written pairs invite: this
// service has four read paths over the same columns.
const journalHeaderColumns = `
	journal_id, tenant_id, legal_entity_id, fiscal_period, status,
	reversal_of_journal_id, description, created_by_principal_id,
	validated_by_principal_id, posted_by_principal_id, reversed_by_principal_id,
	correlation_id, created_at, validated_at, posted_at, reversed_at,
	source_event_id, governance_decision_id,
	journal_type, transaction_date, posting_date, currency_code,
	book_id, reporting_basis, evidence_refs,
	approval_status, approval_fingerprint,
	submitted_at, submitted_by_principal_id,
	approved_at, approved_by_principal_id,
	rejected_at, rejected_by_principal_id, rejection_reason,
	posting_requested_at, posting_requested_by_principal_id,
	correction_of_journal_id, soft_close_override_reason,
	close_journal_designation,
	journal_number, accounting_book_id, source_accounting_event_id, posting_execution_id, journal_hash,
	journal_purpose, correction_kind, reversal_reason, copy_of_journal_id, recurring_template_id,
	withdrawn_at, withdrawn_by_principal_id, withdrawn_reason, reconciliation_case_id, evidence_bundle_id`

// scanHeaderTargets returns scan destinations matching journalHeaderColumns,
// column for column. status and approvalStatus are scanned into plain
// strings and converted by the caller — domain.JournalStatus/ApprovalStatus
// have no sql.Scanner.
//
// journal_type does have one (domain.JournalType.Scan), so it scans directly
// rather than adding a second out-parameter to a signature four read paths
// already share.
func scanHeaderTargets(h *domain.JournalHeader, status, approvalStatus *string) []any {
	return []any{
		&h.JournalID, &h.TenantID, &h.LegalEntityID, &h.FiscalPeriod, status,
		&h.ReversalOfJournalID, &h.Description, &h.CreatedByPrincipalID,
		&h.ValidatedByPrincipalID, &h.PostedByPrincipalID, &h.ReversedByPrincipalID,
		&h.CorrelationID, &h.CreatedAt, &h.ValidatedAt, &h.PostedAt, &h.ReversedAt,
		&h.SourceEventID, &h.GovernanceDecisionID,
		&h.JournalType, &h.TransactionDate, &h.PostingDate, &h.CurrencyCode,
		&h.BookID, &h.ReportingBasis, &h.EvidenceRefs,
		approvalStatus, &h.ApprovalFingerprint,
		&h.SubmittedAt, &h.SubmittedByPrincipalID,
		&h.ApprovedAt, &h.ApprovedByPrincipalID,
		&h.RejectedAt, &h.RejectedByPrincipalID, &h.RejectionReason,
		&h.PostingRequestedAt, &h.PostingRequestedByPrincipalID,
		&h.CorrectionOfJournalID, &h.SoftCloseOverrideReason,
		&h.CloseJournalDesignation,
		&h.JournalNumber, &h.AccountingBookID, &h.SourceAccountingEventID, &h.PostingExecutionID, &h.JournalHash,
		&h.JournalPurpose, &h.CorrectionKind, &h.ReversalReason, &h.CopyOfJournalID, &h.RecurringTemplateID,
		&h.WithdrawnAt, &h.WithdrawnByPrincipalID, &h.WithdrawnReason, &h.ReconciliationCaseID, &h.EvidenceBundleID,
	}
}

const journalLineColumns = `
	journal_line_id, journal_id, line_number, account_code,
	debit_amount::text, credit_amount::text, COALESCE(description, ''),
	tax_code, tax_logic_snapshot_id, dimensions,
	transaction_amount::text, transaction_currency, exchange_rate::text, rate_ref, posting_rule_line_ref, counterparty_id, tax_detail_ref, source_line_ref`

func scanLineTargets(l *domain.JournalLine) []any {
	return []any{
		&l.JournalLineID, &l.JournalID, &l.LineNumber, &l.AccountCode,
		&l.DebitAmount, &l.CreditAmount, &l.Description,
		&l.TaxCode, &l.TaxLogicSnapshotID, &l.Dimensions,
		&l.TransactionAmount, &l.TransactionCcy, &l.ExchangeRate, &l.RateRef, &l.PostingRuleLineRef, &l.CounterpartyID, &l.TaxDetailRef, &l.SourceLineRef,
	}
}

// mapPgError translates the Postgres failures that are really caller mistakes
// into domain errors, so they stop arriving at the handler as "the store is
// unavailable".
//
// journal_id, tenant_id and legal_entity_id are all uuid columns. A mistyped
// id compared against one of them dies inside the driver as SQLSTATE 22P02
// before any row is examined, and used to reach the handler as a generic
// error and answer 503 — a status that sends an operator to look at
// infrastructure over what is a typo in a URL. Same fix, same reasoning, as
// accounts-payable-svc, purchase-request-svc, purchase-order-svc and
// evidence-requirements-svc.
func mapPgError(err error) error {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}
	if pgErr.Code == "22P02" {
		// invalid_text_representation — not a UUID at all.
		return domain.ErrInvalidIdentifier
	}
	// A violated sod_* constraint (migration 000031) is a maker-checker
	// refusal, not an outage: ApproveAccountChange checks first, so reaching
	// the database means a race, and either way the answer is
	// ErrAccountChangeSelfApproval. Same reasoning as financial-close-svc's
	// own sod_* constraints.
	if pgErr.Code == "23514" && strings.HasPrefix(pgErr.ConstraintName, "sod_") {
		return domain.ErrAccountChangeSelfApproval
	}
	// idx_account_change_approvals_pending: at most one outstanding material
	// change per account (migration 000031).
	if pgErr.Code == "23505" && pgErr.ConstraintName == "idx_account_change_approvals_pending" {
		return domain.ErrAccountChangeAlreadyPending
	}
	return err
}

type PgStore struct {
	pool *pgxpool.Pool
	log  *zap.Logger

	// eventRegion is the residencyregion stamped on every journal event.
	// Empty means no region was configured, and every event-emitting write
	// then fails (envelope.New refuses it) rather than emitting an event
	// with a guessed region.
	eventRegion string
}

// Option configures a PgStore.
type Option func(*PgStore)

// WithEventRegion sets the residency region carried by emitted events
// (config EVENT_RESIDENCY_REGION).
func WithEventRegion(region string) Option {
	return func(s *PgStore) { s.eventRegion = region }
}

func New(pool *pgxpool.Pool, log *zap.Logger, opts ...Option) *PgStore {
	s := &PgStore{pool: pool, log: log}
	for _, o := range opts {
		o(s)
	}
	return s
}

// enqueueJournalEvent writes one journal lifecycle event to the transactional
// outbox inside tx, the transaction that made the change it reports.
//
// fact is the past-tense lifecycle fact (created, validated, posted,
// reversed). The canonical type is com.zoikosuite.accounting.journal.<fact>
// (ZS-EVENT-001 §5.1); the pre-standard "journal.<fact>" is kept as the
// legacy event_type so nothing filtering on the old name breaks.
func (s *PgStore) enqueueJournalEvent(ctx context.Context, tx pgx.Tx, fact, tenantID, legalEntityID, journalID, actorID, correlationID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting.journal." + fact,
		LegacyType:      "journal." + fact,
		Service:         "general-ledger-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "journal",
		AggregateID:     journalID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		// Journal facts are financial records of a tenant's books.
		Classification: envelope.Confidential,
		Data:           data,
	})
	if err != nil {
		return fmt.Errorf("build journal.%s event: %w", fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue journal.%s event: %w", fact, err)
	}
	return nil
}

func (s *PgStore) withRLS(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback error discarded intentionally on commit path

	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("set_config app.tenant_id: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func tenantFromCtxOrFallback(ctx context.Context, fallback string) string {
	if t := svcmiddleware.TenantFromContext(ctx); t != "" {
		return t
	}
	return fallback
}

// insertJournal writes one journal header and its lines inside an existing
// transaction, returning created=false if this (tenant_id, correlation_id)
// already produced a journal.
//
// Every nullable header column is written here, not just the ones an ordinary
// PENDING create happens to populate. That was the defect this replaced: the
// INSERT named eleven columns and omitted reversal_of_journal_id and the
// posted_* pair, so a reversing journal — which is born FINALIZED, posted by
// its creator, and pointing at the journal it reverses — silently lost all
// three. The link that makes a reversal traceable to its original was
// generated in memory, returned in the POST response, and then dropped on the
// floor; a GET of the same journal a second later disagreed with the response
// the caller had just been handed.
//
// On conflict h is resolved to the FULL stored header, not just its id: a
// retry must answer with the journal that exists, and the caller's own
// unstored description/status would otherwise be echoed back attached to a
// stranger's journal_id.
// unregisteredAccountCodes answers which of this journal's distinct line
// account codes name no row in this tenant's chart of accounts — ACC-01's
// bootstrap gap (SPEC_DEVIATIONS A9) made observable without refusing
// anything. Returns nil (not an error) when every code is registered, so a
// caller can cheaply skip enriching the event in the common case.
func unregisteredAccountCodes(ctx context.Context, tx pgx.Tx, tenantID string, lines []domain.JournalLine) ([]string, error) {
	seen := map[string]bool{}
	var codes []string
	for _, l := range lines {
		if l.AccountCode == "" || seen[l.AccountCode] {
			continue
		}
		seen[l.AccountCode] = true
		codes = append(codes, l.AccountCode)
	}
	if len(codes) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT account_code FROM chart_of_accounts
		WHERE tenant_id = $1 AND account_code = ANY($2)
	`, tenantID, codes)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	registered := make(map[string]bool, len(codes))
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, err
		}
		registered[code] = true
	}
	if err := rows.Err(); err != nil {
		return nil, mapPgError(err)
	}
	var unregistered []string
	for _, c := range codes {
		if !registered[c] {
			unregistered = append(unregistered, c)
		}
	}
	return unregistered, nil
}

func insertJournal(ctx context.Context, tx pgx.Tx, tenantID string, h *domain.JournalHeader, lines []domain.JournalLine) (resultLines []domain.JournalLine, created bool, err error) {
	now := time.Now().UTC()
	if h.CreatedAt.IsZero() {
		h.CreatedAt = now
	}
	// A journal born FINALIZED — only a reversal is — is posted at the moment
	// it is written. Stamped here so the invariant "no FINALIZED row has a null
	// posted_at" holds at the one place FINALIZED rows are created, and so the
	// timestamp in the response is the one in the table.
	if h.Status == domain.JournalStatusFinalized && h.PostedAt == nil {
		postedAt := now
		h.PostedAt = &postedAt
	}
	// ACC-03's own approval lifecycle defaults to DRAFT — the honest
	// starting state for a proposal nobody has acted on yet. Callers that
	// mean to skip the human workflow set ApprovalStatus explicitly before
	// calling this, so the fallback here never overrides a deliberate
	// choice. A journal born FINALIZED — only a reversal is — is likewise
	// born POSTED: it is itself an authoritative posting the instant it is
	// written, never a draft proposal awaiting approval, matching the
	// PostedAt stamping just above.
	if h.ApprovalStatus == "" {
		if h.Status == domain.JournalStatusFinalized {
			h.ApprovalStatus = domain.ApprovalStatusPosted
		} else {
			h.ApprovalStatus = domain.ApprovalStatusDraft
		}
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO journal_headers (
			journal_id, tenant_id, legal_entity_id, fiscal_period, status,
			reversal_of_journal_id, description, created_by_principal_id,
			validated_by_principal_id, posted_by_principal_id, reversed_by_principal_id,
			correlation_id, created_at, validated_at, posted_at, reversed_at,
			source_event_id, governance_decision_id,
			journal_type, transaction_date, posting_date, currency_code,
			book_id, reporting_basis, evidence_refs, approval_status,
			soft_close_override_reason, close_journal_designation,
			journal_number, accounting_book_id, source_accounting_event_id, posting_execution_id, journal_hash,
			journal_purpose, correction_kind, reversal_reason, copy_of_journal_id, recurring_template_id,
			withdrawn_at, withdrawn_by_principal_id, withdrawn_reason, reconciliation_case_id, evidence_bundle_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,
		          $19, $20, $21, $22, $23, $24, $25, $26, $27, $28,
		          $29, $30, $31, $32, $33, $34, $35, $36, $37, $38, $39, $40, $41, $42, $43)
		ON CONFLICT (tenant_id, correlation_id) WHERE correlation_id != '' DO NOTHING
	`, h.JournalID, tenantID, h.LegalEntityID, h.FiscalPeriod, string(h.Status),
		h.ReversalOfJournalID, h.Description, h.CreatedByPrincipalID,
		h.ValidatedByPrincipalID, h.PostedByPrincipalID, h.ReversedByPrincipalID,
		h.CorrelationID, h.CreatedAt, h.ValidatedAt, h.PostedAt, h.ReversedAt,
		h.SourceEventID, h.GovernanceDecisionID,
		h.JournalType, h.TransactionDate, h.PostingDate, h.CurrencyCode,
		h.BookID, h.ReportingBasis, h.EvidenceRefs, string(h.ApprovalStatus),
		h.SoftCloseOverrideReason, h.CloseJournalDesignation,
		h.JournalNumber, h.AccountingBookID, h.SourceAccountingEventID, h.PostingExecutionID, h.JournalHash,
		h.JournalPurpose, h.CorrectionKind, h.ReversalReason, h.CopyOfJournalID, h.RecurringTemplateID,
		h.WithdrawnAt, h.WithdrawnByPrincipalID, h.WithdrawnReason, h.ReconciliationCaseID, h.EvidenceBundleID)
	if err != nil {
		return nil, false, mapPgError(err)
	}

	if tag.RowsAffected() == 0 {
		// Conflict: an earlier call with this correlation_id already created a
		// journal. Resolve h to that journal in full rather than inserting a
		// duplicate.
		var status, approvalStatus string
		row := tx.QueryRow(ctx, `
			SELECT `+journalHeaderColumns+`
			FROM journal_headers WHERE tenant_id = $1 AND correlation_id = $2
		`, tenantID, h.CorrelationID)
		if err := row.Scan(scanHeaderTargets(h, &status, &approvalStatus)...); err != nil {
			return nil, false, mapPgError(err)
		}
		h.Status = domain.JournalStatus(status)
		h.ApprovalStatus = domain.ApprovalStatus(approvalStatus)

		existing, err := queryLines(ctx, tx, tenantID, h.JournalID)
		if err != nil {
			return nil, false, err
		}
		return existing, false, nil
	}

	h.TenantID = tenantID
	for i := range lines {
		lines[i].JournalLineID = uuid.NewString()
		lines[i].JournalID = h.JournalID
		lines[i].LineNumber = i + 1
		if _, err := tx.Exec(ctx, `
			INSERT INTO journal_lines (
				journal_line_id, journal_id, tenant_id, line_number,
				account_code, debit_amount, credit_amount, description,
				tax_code, tax_logic_snapshot_id, dimensions,
				transaction_amount, transaction_currency, exchange_rate, rate_ref, posting_rule_line_ref, counterparty_id, tax_detail_ref, source_line_ref
			) VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8, $9, $10, $11, $12::numeric, $13, $14::numeric, $15, $16, $17, $18, $19)
		`, lines[i].JournalLineID, h.JournalID, tenantID, lines[i].LineNumber,
			lines[i].AccountCode, lines[i].DebitAmount.String(), lines[i].CreditAmount.String(), lines[i].Description,
			lines[i].TaxCode, lines[i].TaxLogicSnapshotID, lines[i].Dimensions,
			lines[i].TransactionAmount, lines[i].TransactionCcy, lines[i].ExchangeRate, lines[i].RateRef, lines[i].PostingRuleLineRef, lines[i].CounterpartyID, lines[i].TaxDetailRef, lines[i].SourceLineRef); err != nil {
			return nil, false, mapPgError(err)
		}
	}
	return lines, true, nil
}

func queryLines(ctx context.Context, tx pgx.Tx, tenantID, journalID string) ([]domain.JournalLine, error) {
	rows, err := tx.Query(ctx, `
		SELECT `+journalLineColumns+`
		FROM journal_lines WHERE journal_id = $1 AND tenant_id = $2 ORDER BY line_number ASC
	`, journalID, tenantID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()

	var lines []domain.JournalLine
	for rows.Next() {
		var l domain.JournalLine
		if err := rows.Scan(scanLineTargets(&l)...); err != nil {
			return nil, mapPgError(err)
		}
		lines = append(lines, l)
	}
	return lines, mapPgError(rows.Err())
}

// CreateJournal inserts a journal header (status PENDING) and all of its
// lines in a single transaction. Balance validation (sum debits == sum
// credits) happens at ValidateJournal, not here — PENDING is deliberately
// allowed to be unbalanced, matching the Tri-Phase Commit spec's intent that
// Pending is a draft state.
//
// The row is written under the tenant this request is scoped to, which is the
// verified X-Tenant-Id when there is one — NOT the tenant_id in the request
// body. The two used to be able to disagree: withRLS set app.tenant_id from
// the context while the INSERT wrote h.TenantID from the body, so a caller
// verified as tenant A could file a journal owned by tenant B. Under a
// superuser connection RLS does not stop that (see the package comment), and
// the row was then invisible to the tenant who created it and live in a ledger
// they had no relationship with. The handler additionally refuses the mismatch
// outright; this is the second lock on the same door.
//
// Idempotent on (tenant_id, correlation_id): a retried call with the same
// correlation_id resolves h to the original journal and returns its actual
// lines (created=false) instead of inserting a duplicate — a client retry
// after a network timeout must not double-post a journal. The returned
// lines slice reflects whichever journal (new or pre-existing) the call
// resolved to; it is not necessarily the same length as the input lines.
func (s *PgStore) CreateJournal(ctx context.Context, h *domain.JournalHeader, lines []domain.JournalLine) (resultLines []domain.JournalLine, created bool, err error) {
	tenantID := tenantFromCtxOrFallback(ctx, h.TenantID)

	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var innerErr error
		resultLines, created, innerErr = insertJournal(ctx, tx, tenantID, h, lines)
		if innerErr != nil {
			return innerErr
		}
		if !created {
			return nil
		}

		createdData := map[string]any{
			"journal_id":      h.JournalID,
			"tenant_id":       h.TenantID,
			"legal_entity_id": h.LegalEntityID,
			"fiscal_period":   h.FiscalPeriod,
		}
		// Soft-close override is evidence: migration 000015's own doc comment
		// promises it is "emitted in the JournalCreated outbox event for audit
		// traceability" — a soft-close exception must be independently
		// discoverable from the event stream, not only by querying this row.
		if h.SoftCloseOverrideReason != nil && *h.SoftCloseOverrideReason != "" {
			createdData["soft_close_override_reason"] = *h.SoftCloseOverrideReason
		}
		// The designation is the evidence that CLOSE_REVIEW's admission was
		// based on a named close workflow, not on the caller's permission
		// alone. Emit it alongside the created fact.
		if h.CloseJournalDesignation != nil && *h.CloseJournalDesignation != "" {
			createdData["close_journal_designation"] = *h.CloseJournalDesignation
		}
		// SPEC_DEVIATIONS A9 (general-ledger-svc): an account code this
		// journal posted to but the chart has never heard of is still
		// deliberately let through (the bootstrap gap — see
		// checkAccountRestrictions' own comment) rather than refused. This
		// does not change that; it makes the fact observable, so real usage
		// can be measured before any enforcement is considered. Enriches the
		// existing "created" event rather than inventing a second one, the
		// same pattern soft_close_override_reason/close_journal_designation
		// already use.
		if unregistered, err := unregisteredAccountCodes(ctx, tx, tenantID, lines); err != nil {
			return err
		} else if len(unregistered) > 0 {
			createdData["unregistered_account_codes"] = unregistered
			s.log.Warn("journal posted to unregistered account code(s)",
				zap.String("journal_id", h.JournalID), zap.String("tenant_id", h.TenantID),
				zap.Strings("account_codes", unregistered))
		}
		if err := s.enqueueJournalEvent(ctx, tx, "created", h.TenantID, h.LegalEntityID,
			h.JournalID, h.CreatedByPrincipalID, h.CorrelationID, createdData); err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return resultLines, created, nil
}

// ReverseJournal creates the reversing journal AND marks the original REVERSED
// in one transaction.
//
// These were two independent calls — CreateJournal, then TransitionJournal —
// and the gap between them is a double-counted ledger. The reversing journal
// is born FINALIZED, so if the transition that follows it failed (a dropped
// connection, a pod evicted mid-request, or simply the original no longer
// being FINALIZED), the books were left holding both the original posting and
// its inverse as live, final entries, with the original still reversible
// again. Nothing in the service ever reconciled that state, and no error the
// caller saw distinguished it from the reversal having been refused outright.
//
// Committing both in one transaction makes the outcome binary: either the
// original is REVERSED and its inverse exists, or neither happened. The UPDATE
// keeps the atomic WHERE status = 'FINALIZED' guard, so a concurrent second
// reversal loses the race and rolls back rather than posting an orphan.
//
// created=false means this correlation_id already reversed something — a
// retry. reversing is then resolved to the stored reversing journal and the
// original is left exactly as it is (already REVERSED), rather than reporting
// a successful retry as an invalid transition.
func (s *PgStore) ReverseJournal(
	ctx context.Context,
	tenantID, originalJournalID string,
	reversing *domain.JournalHeader,
	reversingLines []domain.JournalLine,
	actorPrincipalID string,
) (resultLines []domain.JournalLine, created bool, err error) {
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var innerErr error
		resultLines, created, innerErr = insertJournal(ctx, tx, tenantID, reversing, reversingLines)
		if innerErr != nil {
			return innerErr
		}
		if !created {
			return nil
		}
		if err := assertPeriodOpen(ctx, tx, tenantID, reversing.LegalEntityID, reversing.FiscalPeriod); err != nil {
			return err
		}

		// A reversal of a kernel posting is itself an execution: it records who reversed what, why and under which
		// rule version the original was posted (standard §11, §31.1).
		if reversing.PostingExecutionID != nil {
			reason := ""
			if reversing.ReversalReason != nil {
				reason = *reversing.ReversalReason
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO posting_executions (execution_id, tenant_id, legal_entity_id, kind, status, calculation_trace, correlation_id,
					created_at, created_by_principal_id, committed_at, journal_id, accounting_event_id, accounting_book_id, posting_basis,
					posting_rule_set_id, rule_version, proposal_hash)
				SELECT $1::uuid, h.tenant_id, h.legal_entity_id, 'KERNEL_REVERSAL', 'COMMITTED',
				       jsonb_build_object('reversal_of', h.journal_id, 'reason', $5::text, 'correction_kind', $6::text),
				       $3, $4, $2, $4, $7::uuid, h.source_accounting_event_id, h.accounting_book_id, 'REVERSAL',
				       l.posting_rule_set_id, l.rule_version, l.proposal_hash
				FROM journal_headers h
				LEFT JOIN event_posting_links l ON l.tenant_id = h.tenant_id AND l.journal_id = h.journal_id
				WHERE h.tenant_id = $8::uuid AND h.journal_id = $9::uuid`,
				*reversing.PostingExecutionID, actorPrincipalID, reversing.CorrelationID, time.Now().UTC(), reason,
				reversing.CorrectionKind, reversing.JournalID, tenantID, originalJournalID); err != nil {
				return mapPgError(err)
			}
		}

		var origLegalEntityID, origCorrelationID string
		err = tx.QueryRow(ctx, `
			UPDATE journal_headers
			SET status = $1, reversed_by_principal_id = $2, reversed_at = $3
			WHERE journal_id = $4 AND status = $5 AND tenant_id = $6
			RETURNING legal_entity_id::text, correlation_id
		`, string(domain.JournalStatusReversed), actorPrincipalID, time.Now().UTC(),
			originalJournalID, string(domain.JournalStatusFinalized), tenantID).
			Scan(&origLegalEntityID, &origCorrelationID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// The original is not FINALIZED any more. Returning an error rolls
				// the transaction back, taking the reversing journal with it.
				return domain.ErrInvalidTransition
			}
			return mapPgError(err)
		}

		if origCorrelationID == "" {
			origCorrelationID = reversing.CorrelationID
		}
		if origLegalEntityID == "" {
			origLegalEntityID = reversing.LegalEntityID
		}

		if err := s.enqueueJournalEvent(ctx, tx, "reversed", tenantID, origLegalEntityID,
			originalJournalID, actorPrincipalID, origCorrelationID, map[string]any{
				"journal_id":           originalJournalID,
				"reversing_journal_id": reversing.JournalID,
			}); err != nil {
			return err
		}

		// AK-INV-003 / AK-INV-001: the reversing journal is born FINALIZED, so
		// it never passes through TransitionJournal's FINALIZED branch. Append
		// its ledger entries here, in the same transaction, so the ledger holds
		// the neutralizing rows atomically with the REVERSED flip. No separate
		// journal.posted event: journal.reversed above is the reversal's event
		// (outbox_atomicity_test pins that contract).
		if err := appendLedgerEntries(ctx, tx, tenantID, reversing.JournalID); err != nil {
			return err
		}
		if _, err := sealJournal(ctx, tx, tenantID, reversing.JournalID); err != nil {
			return err
		}

		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return resultLines, created, nil
}

// GetJournal returns a journal header plus its lines. Returns (nil, nil, nil)
// if not found — including when the caller's tenant scope doesn't match the
// journal's tenant.
//
// The tenant_id column is filtered explicitly here, not left to RLS alone:
// the pool connects as a Postgres superuser (same posture as every other
// service in this platform), and Postgres superusers unconditionally bypass
// Row-Level Security regardless of policy — RLS alone provides no real
// isolation guarantee under this connection. Found via a genuine CI failure
// (TestPgStore_RLS_TenantIsolation caught real cross-tenant leakage), not
// theoretical.
func (s *PgStore) GetJournal(ctx context.Context, journalID string) (*domain.JournalHeader, []domain.JournalLine, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, nil, nil
	}

	var h domain.JournalHeader
	var status, approvalStatus string
	var lines []domain.JournalLine

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+journalHeaderColumns+`
			FROM journal_headers WHERE journal_id = $1 AND tenant_id = $2
		`, journalID, tenantID)
		if err := row.Scan(scanHeaderTargets(&h, &status, &approvalStatus)...); err != nil {
			return mapPgError(err)
		}
		h.Status = domain.JournalStatus(status)
		h.ApprovalStatus = domain.ApprovalStatus(approvalStatus)

		// Read in the same transaction as the header. Two transactions could
		// see a journal's header from before a write and its lines from after.
		var err error
		lines, err = queryLines(ctx, tx, tenantID, journalID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, nil
	}
	if errors.Is(err, domain.ErrInvalidIdentifier) {
		// Not a UUID, so it cannot name a journal that exists. Absent, not
		// broken — the same answer an unknown id gets, which is also what
		// another tenant's journal gets.
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &h, lines, nil
}

// GetJournalByCorrelationID resolves an idempotency key to the journal it
// created, within one tenant. Returns (nil, nil, nil) when the key has not been
// used. Backed by the same partial unique index that makes creation idempotent,
// so at most one row can match.
func (s *PgStore) GetJournalByCorrelationID(ctx context.Context, tenantID, correlationID string) (*domain.JournalHeader, []domain.JournalLine, error) {
	if tenantID == "" || correlationID == "" {
		return nil, nil, nil
	}

	var h domain.JournalHeader
	var status, approvalStatus string
	var lines []domain.JournalLine

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+journalHeaderColumns+`
			FROM journal_headers WHERE tenant_id = $1 AND correlation_id = $2
		`, tenantID, correlationID)
		if err := row.Scan(scanHeaderTargets(&h, &status, &approvalStatus)...); err != nil {
			return mapPgError(err)
		}
		h.Status = domain.JournalStatus(status)
		h.ApprovalStatus = domain.ApprovalStatus(approvalStatus)

		var err error
		lines, err = queryLines(ctx, tx, tenantID, h.JournalID)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, domain.ErrInvalidIdentifier) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	return &h, lines, nil
}

// ListJournals returns journal headers matching the given filter (tenant_id
// is required; the others are optional), newest first, bounded by
// filter.Limit.
func (s *PgStore) ListJournals(ctx context.Context, filter domain.ListJournalsFilter) ([]domain.JournalHeader, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultListLimit
	}
	if limit > MaxListLimit {
		limit = MaxListLimit
	}

	var out []domain.JournalHeader
	err := s.withRLS(ctx, filter.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+journalHeaderColumns+`
			FROM journal_headers
			WHERE tenant_id = $1
			  AND ($2 = '' OR legal_entity_id::text = $2)
			  AND ($3 = '' OR fiscal_period = $3)
			  AND ($4 = '' OR status = $4)
			ORDER BY created_at DESC, journal_id DESC
			LIMIT $5
		`, filter.TenantID, filter.LegalEntityID, filter.FiscalPeriod, filter.Status, limit)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var h domain.JournalHeader
			var status, approvalStatus string
			if err := rows.Scan(scanHeaderTargets(&h, &status, &approvalStatus)...); err != nil {
				return mapPgError(err)
			}
			h.Status = domain.JournalStatus(status)
			h.ApprovalStatus = domain.ApprovalStatus(approvalStatus)
			out = append(out, h)
		}
		return mapPgError(rows.Err())
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// TransitionJournal atomically moves a journal from fromStatus to toStatus,
// stamping the actor and timestamp column appropriate to toStatus. Uses
// WHERE status = $fromStatus so the transition and the state-machine check
// are one atomic UPDATE — no separate read, no race window (same pattern as
// tenant-entity-registry-svc's TransitionEntityStatus). Returns
// domain.ErrInvalidTransition if zero rows were affected (either the journal
// doesn't exist or wasn't in fromStatus).
//
// REVERSED is not reachable through here — a reversal must also create the
// reversing journal, and the two are one transaction; see ReverseJournal.
func (s *PgStore) TransitionJournal(ctx context.Context, tenantID, journalID string, fromStatus, toStatus domain.JournalStatus, actorPrincipalID string) error {
	actorColumn, timeColumn := transitionColumns(toStatus)
	query := fmt.Sprintf(`
		UPDATE journal_headers
		SET status = $1, %s = $2, %s = $3
		WHERE journal_id = $4 AND status = $5 AND tenant_id = $6
		RETURNING legal_entity_id::text, correlation_id, fiscal_period
	`, actorColumn, timeColumn)

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var legalEntityID, correlationID, fiscalPeriod string
		err := tx.QueryRow(ctx, query, string(toStatus), actorPrincipalID, time.Now().UTC(), journalID, string(fromStatus), tenantID).
			Scan(&legalEntityID, &correlationID, &fiscalPeriod)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrInvalidTransition
			}
			return mapPgError(err)
		}

		if toStatus == domain.JournalStatusValidated {
			if err := s.enqueueJournalEvent(ctx, tx, "validated", tenantID, legalEntityID,
				journalID, actorPrincipalID, correlationID, map[string]any{
					"journal_id": journalID,
				}); err != nil {
				return err
			}
		} else if toStatus == domain.JournalStatusFinalized {
			// ACC-05: every journal that reaches FINALIZED appends its
			// posted ledger entries in the SAME transaction as the status
			// flip — never a second call a future call site could forget,
			// the same bug class already hit twice this session with
			// MarkJournalPosted. See migration 000011's doc comment.
			if err := assertPeriodOpen(ctx, tx, tenantID, legalEntityID, fiscalPeriod); err != nil {
				return err
			}
			if err := appendLedgerEntries(ctx, tx, tenantID, journalID); err != nil {
				return err
			}
			number, err := sealJournal(ctx, tx, tenantID, journalID)
			if err != nil {
				return err
			}

			if err := s.enqueueJournalEvent(ctx, tx, "posted", tenantID, legalEntityID,
				journalID, actorPrincipalID, correlationID, map[string]any{
					"journal_id":     journalID,
					"journal_number": number,
				}); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, domain.ErrInvalidIdentifier) {
		// A malformed journal_id names nothing, so nothing moved. Reported as a
		// refused transition rather than a dead store, and never as success.
		return domain.ErrInvalidTransition
	}
	if err != nil {
		return err
	}
	return nil
}

func transitionColumns(to domain.JournalStatus) (actorColumn, timeColumn string) {
	switch to {
	case domain.JournalStatusValidated:
		return "validated_by_principal_id", "validated_at"
	case domain.JournalStatusFinalized:
		return "posted_by_principal_id", "posted_at"
	case domain.JournalStatusReversed:
		return "reversed_by_principal_id", "reversed_at"
	default:
		return "posted_by_principal_id", "posted_at"
	}
}

// appendLedgerEntries is ACC-05's AppendPostedJournal — "(internal only)"
// per the spec's own wireframe, so it is never a Store interface method a
// handler can call; it exists purely as TransitionJournal's own side
// effect, run in the same transaction as the PENDING/VALIDATED ->
// FINALIZED flip that calls it. ON CONFLICT DO NOTHING makes it safe to
// call at most once per journal in practice while remaining idempotent in
// principle (the spec's own negative path #2, "duplicate journal append").
func appendLedgerEntries(ctx context.Context, tx pgx.Tx, tenantID, journalID string) error {
	rows, err := tx.Query(ctx, `
		SELECT jl.journal_line_id, jl.line_number, jl.account_code,
		       jl.debit_amount::text, jl.credit_amount::text, jl.dimensions,
		       jh.legal_entity_id, COALESCE(jh.book_id, ''), jh.fiscal_period,
		       jh.currency_code, jh.transaction_date, jh.posting_date,
		       jh.source_event_id, jh.correlation_id, jl.counterparty_id, coa.control_type, jl.transaction_amount::text, jl.transaction_currency
		FROM journal_lines jl
		JOIN journal_headers jh ON jh.journal_id = jl.journal_id
		LEFT JOIN chart_of_accounts coa ON coa.tenant_id = jh.tenant_id AND coa.account_code = jl.account_code
		WHERE jl.journal_id = $1 AND jh.tenant_id = $2
	`, journalID, tenantID)
	if err != nil {
		return mapPgError(err)
	}
	type entryRow struct {
		lineID, accountCode, legalEntityID, bookID, fiscalPeriod, currencyCode, correlationID string
		lineNumber                                                                            int
		debit, credit                                                                         string // exact NUMERIC text, never float64 (ZS-DATA-001 D06)
		dimensions                                                                            domain.Dimensions
		transactionDate, postingDate                                                          domain.Date
		sourceEventID                                                                         *string
		counterparty, controlType, txAmount, txCurrency                                       *string
	}
	var entries []entryRow
	for rows.Next() {
		var e entryRow
		if err := rows.Scan(&e.lineID, &e.lineNumber, &e.accountCode, &e.debit, &e.credit, &e.dimensions,
			&e.legalEntityID, &e.bookID, &e.fiscalPeriod, &e.currencyCode, &e.transactionDate, &e.postingDate,
			&e.sourceEventID, &e.correlationID, &e.counterparty, &e.controlType, &e.txAmount, &e.txCurrency); err != nil {
			rows.Close()
			return mapPgError(err)
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return mapPgError(err)
	}

	now := time.Now().UTC()
	for _, e := range entries {
		if _, err := tx.Exec(ctx, `
			INSERT INTO ledger_entries (
				ledger_entry_id, tenant_id, legal_entity_id, book_id, fiscal_period,
				journal_id, journal_line_id, line_number, account_code,
				debit_amount, credit_amount, currency_code, dimensions,
				transaction_date, posting_date, source_event_id, correlation_id, created_at, counterparty_id, control_type,
				transaction_amount, transaction_currency
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::numeric,$11::numeric,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21::numeric,$22)
			ON CONFLICT (tenant_id, journal_id, journal_line_id) DO NOTHING
		`, uuid.NewString(), tenantID, e.legalEntityID, e.bookID, e.fiscalPeriod,
			journalID, e.lineID, e.lineNumber, e.accountCode,
			e.debit, e.credit, e.currencyCode, e.dimensions,
			e.transactionDate, e.postingDate, e.sourceEventID, e.correlationID, now, e.counterparty, e.controlType, e.txAmount, e.txCurrency); err != nil {
			return mapPgError(err)
		}
	}
	return nil
}

// QueryLedger is ACC-05's own read authority over ledger_entries. Filter's
// LegalEntityID must already be validated non-empty by the caller
// (ErrLedgerScopeRequired) — the spec's own negative path #4, "cross-book
// query leakage." hasMore reports whether more rows exist past the
// returned page (A15's keyset cursor): one extra row is fetched and
// trimmed off, never counted against the caller's own limit, so a full
// page is never indistinguishable from the end of the result.
func (s *PgStore) QueryLedger(ctx context.Context, tenantID string, filter domain.QueryLedgerFilter, limit int) (entries []domain.LedgerEntry, hasMore bool, err error) {
	if limit <= 0 || limit > MaxListLimit {
		limit = DefaultListLimit
	}
	// debit_amount/credit_amount are cast to ::text here, not scanned as
	// NUMERIC directly: pgx's NUMERIC codec loses trailing zero scale for a
	// zero amount when decoding straight into a Go string ('0.00' comes back
	// as '0'), because a zero big.Int carries no record of how many decimal
	// places it had. Postgres's own numeric_out (the ::text cast) always
	// formats with the stored display scale, zero or not, so the cast moves
	// the exact-decimal-string guarantee LedgerEntry.DebitAmount/CreditAmount
	// depend on out of pgx's hands entirely.
	query := `
		SELECT ledger_entry_id, tenant_id, legal_entity_id, book_id, fiscal_period,
		       journal_id, journal_line_id, line_number, account_code,
		       debit_amount::text, credit_amount::text, currency_code, dimensions,
		       transaction_date, posting_date, source_event_id, correlation_id, entry_seq, created_at
		FROM ledger_entries
		WHERE tenant_id = $1 AND legal_entity_id = $2`
	args := []any{tenantID, filter.LegalEntityID}
	if filter.BookID != "" {
		args = append(args, filter.BookID)
		query += fmt.Sprintf(" AND book_id = $%d", len(args))
	}
	if filter.AccountCode != "" {
		args = append(args, filter.AccountCode)
		query += fmt.Sprintf(" AND account_code = $%d", len(args))
	}
	if filter.FiscalPeriod != "" {
		args = append(args, filter.FiscalPeriod)
		query += fmt.Sprintf(" AND fiscal_period = $%d", len(args))
	}
	if filter.JournalID != "" {
		args = append(args, filter.JournalID)
		query += fmt.Sprintf(" AND journal_id = $%d", len(args))
	}
	if filter.MaxEntrySeq != nil {
		args = append(args, *filter.MaxEntrySeq)
		query += fmt.Sprintf(" AND entry_seq <= $%d", len(args))
	}
	if filter.AfterEntrySeq != nil {
		args = append(args, *filter.AfterEntrySeq)
		query += fmt.Sprintf(" AND entry_seq > $%d", len(args))
	}
	if !filter.TransactionDateFrom.IsZero() {
		args = append(args, filter.TransactionDateFrom.Time)
		query += fmt.Sprintf(" AND transaction_date >= $%d", len(args))
	}
	if !filter.TransactionDateTo.IsZero() {
		args = append(args, filter.TransactionDateTo.Time)
		query += fmt.Sprintf(" AND transaction_date <= $%d", len(args))
	}
	if filter.JournalStatus != "" {
		// The journal's current status, one indexed probe per candidate row
		// (journal_headers' primary key), not a second query per entry.
		args = append(args, string(filter.JournalStatus))
		query += fmt.Sprintf(` AND EXISTS (SELECT 1 FROM journal_headers jh
			WHERE jh.journal_id = ledger_entries.journal_id AND jh.tenant_id = ledger_entries.tenant_id AND jh.status = $%d)`, len(args))
	}
	// One extra row past the caller's own limit, trimmed below — the
	// truncation signal, never a page-size change the caller asked for.
	args = append(args, limit+1)
	query += fmt.Sprintf(" ORDER BY entry_seq ASC LIMIT $%d", len(args))

	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.LedgerEntry
			if err := rows.Scan(&e.LedgerEntryID, &e.TenantID, &e.LegalEntityID, &e.BookID, &e.FiscalPeriod,
				&e.JournalID, &e.JournalLineID, &e.LineNumber, &e.AccountCode,
				&e.DebitAmount, &e.CreditAmount, &e.CurrencyCode, &e.Dimensions,
				&e.TransactionDate, &e.PostingDate, &e.SourceEventID, &e.CorrelationID, &e.EntrySeq, &e.CreatedAt); err != nil {
				return mapPgError(err)
			}
			entries = append(entries, e)
		}
		return mapPgError(rows.Err())
	})
	if err != nil {
		return nil, false, err
	}
	if len(entries) > limit {
		entries = entries[:limit]
		hasMore = true
	}
	return entries, hasMore, nil
}

// QuerySourceEntries returns every ledger entry traceable to the given
// source_event_id — ACC-05's own lineage query, distinct from QueryLedger
// in that it deliberately does NOT require legal_entity_id: tracing a
// source fact to its consequences is a cross-entity question by nature
// (e.g. an intercompany event posts to two entities), so it is scoped by
// tenant + the source reference alone.
func (s *PgStore) QuerySourceEntries(ctx context.Context, tenantID, sourceEventID string) ([]domain.LedgerEntry, error) {
	var entries []domain.LedgerEntry
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// See QueryLedger's comment on the same ::text cast: pgx's NUMERIC
		// codec loses display scale for a zero amount when scanned straight
		// into a Go string.
		rows, err := tx.Query(ctx, `
			SELECT ledger_entry_id, tenant_id, legal_entity_id, book_id, fiscal_period,
			       journal_id, journal_line_id, line_number, account_code,
			       debit_amount::text, credit_amount::text, currency_code, dimensions,
			       transaction_date, posting_date, source_event_id, correlation_id, entry_seq, created_at
			FROM ledger_entries
			WHERE tenant_id = $1 AND source_event_id = $2
			ORDER BY entry_seq ASC
		`, tenantID, sourceEventID)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.LedgerEntry
			if err := rows.Scan(&e.LedgerEntryID, &e.TenantID, &e.LegalEntityID, &e.BookID, &e.FiscalPeriod,
				&e.JournalID, &e.JournalLineID, &e.LineNumber, &e.AccountCode,
				&e.DebitAmount, &e.CreditAmount, &e.CurrencyCode, &e.Dimensions,
				&e.TransactionDate, &e.PostingDate, &e.SourceEventID, &e.CorrelationID, &e.EntrySeq, &e.CreatedAt); err != nil {
				return mapPgError(err)
			}
			entries = append(entries, e)
		}
		return mapPgError(rows.Err())
	})
	if err != nil {
		return nil, err
	}
	return entries, nil
}

// QueryAccountBalance reads the ledger_balances projection — the fast
// path, not a live recompute. Returns domain.ErrPostingExecutionNotFound's
// sibling zero-value semantics: a scope with no projection row yet (never
// posted to, or never rebuilt) is reported as a zero balance, not an
// error — an account nobody has posted to genuinely has a zero balance.
func (s *PgStore) QueryAccountBalance(ctx context.Context, tenantID string, req domain.QueryAccountBalanceRequest) (*domain.LedgerBalance, error) {
	bal := &domain.LedgerBalance{
		TenantID: tenantID, LegalEntityID: req.LegalEntityID, BookID: req.BookID,
		AccountCode: req.AccountCode, FiscalPeriod: req.FiscalPeriod,
	}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(debit_total), 0), COALESCE(SUM(credit_total), 0),
			       COALESCE(SUM(net_balance), 0), COALESCE(MAX(watermark_entry_seq), 0)
			FROM ledger_balances
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND book_id = $3
			  AND account_code = $4 AND fiscal_period = $5
		`, tenantID, req.LegalEntityID, req.BookID, req.AccountCode, req.FiscalPeriod)
		return mapPgError(row.Scan(&bal.DebitTotal, &bal.CreditTotal, &bal.NetBalance, &bal.WatermarkEntrySeq))
	})
	if err != nil {
		return nil, err
	}
	return bal, nil
}

// RebuildDerivedBalanceProjection is ACC-05's own controlled command —
// "balance projections versioned/rebuildable from entries." It recomputes
// ledger_balances entirely from ledger_entries for the given scope and
// never touches ledger_entries itself, satisfying the spec's own negative
// path #3, "balance projection corrupt while entries intact": whatever
// state ledger_balances was in, this replaces it with a value entries
// alone can reproduce.
func (s *PgStore) RebuildDerivedBalanceProjection(ctx context.Context, tenantID string, req domain.RebuildBalanceProjectionRequest) error {
	now := time.Now().UTC()
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			DELETE FROM ledger_balances
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND book_id = $3 AND fiscal_period = $4
		`, tenantID, req.LegalEntityID, req.BookID, req.FiscalPeriod); err != nil {
			return mapPgError(err)
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO ledger_balances (
				tenant_id, legal_entity_id, book_id, account_code, fiscal_period, dimensions_key,
				debit_total, credit_total, net_balance, watermark_entry_seq, rebuilt_at
			)
			SELECT tenant_id, legal_entity_id, book_id, account_code, fiscal_period,
			       COALESCE(dimensions, '{}'::jsonb)::text,
			       SUM(debit_amount), SUM(credit_amount), SUM(debit_amount - credit_amount),
			       MAX(entry_seq), $5
			FROM ledger_entries
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND book_id = $3 AND fiscal_period = $4
			GROUP BY tenant_id, legal_entity_id, book_id, account_code, fiscal_period, COALESCE(dimensions, '{}'::jsonb)::text
		`, tenantID, req.LegalEntityID, req.BookID, req.FiscalPeriod, now)
		return mapPgError(err)
	})
}

// SumLines returns the total debit and credit amounts for a journal's lines —
// used by the service layer to enforce the double-entry balance invariant
// before allowing a PENDING -> VALIDATED transition.
//
// Both sums are computed by Postgres over the NUMERIC columns and returned as
// exact decimals (ZS-DATA-001 D06), never float64 and never truncated to cents:
// the caller's decision is exact equality, and "* 100 ::bigint" would have called
// 1.001 and 1.002 equal once a column holds more than two decimals.
func (s *PgStore) SumLines(ctx context.Context, tenantID, journalID string) (debitTotal, creditTotal domain.Amount, err error) {
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT COALESCE(SUM(debit_amount), 0)::text,
			       COALESCE(SUM(credit_amount), 0)::text
			FROM journal_lines WHERE journal_id = $1 AND tenant_id = $2
		`, journalID, tenantID)
		return mapPgError(row.Scan(&debitTotal, &creditTotal))
	})
	if err != nil {
		return "", "", err
	}
	return debitTotal, creditTotal, nil
}

// CompileTrialBalance is ACC-15's real, durable trial-balance capability —
// see migration 000006's doc comment. It computes the watermark (the
// highest journal_seq among the FINALIZED/REVERSED journals actually
// included) and each account's net balance in ONE query each, inside the
// same transaction the snapshot is written in — never N+1 per-journal
// fetches, and never a page-size limit to be truncated by (unlike
// ListJournals, which exists for a paginated UI, this reads everything
// that matches directly from the store it already owns).
func (s *PgStore) CompileTrialBalance(ctx context.Context, tenantID, legalEntityID, fiscalPeriod, principalID string) (*domain.TrialBalanceSnapshot, error) {
	snap := &domain.TrialBalanceSnapshot{
		TrialBalanceSnapshotID: uuid.NewString(),
		TenantID:               tenantID,
		LegalEntityID:          legalEntityID,
		FiscalPeriod:           fiscalPeriod,
		CompiledAt:             time.Now().UTC(),
		CompiledByPrincipalID:  principalID,
	}

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(MAX(journal_seq), 0)
			FROM journal_headers
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND fiscal_period = $3
			  AND status IN ('FINALIZED', 'REVERSED')
		`, tenantID, legalEntityID, fiscalPeriod).Scan(&snap.LedgerWatermark); err != nil {
			return mapPgError(err)
		}

		rows, err := tx.Query(ctx, `
			SELECT jl.account_code, SUM(jl.debit_amount - jl.credit_amount) AS net_balance
			FROM journal_lines jl
			JOIN journal_headers jh ON jh.journal_id = jl.journal_id
			WHERE jh.tenant_id = $1 AND jh.legal_entity_id = $2 AND jh.fiscal_period = $3
			  AND jh.status IN ('FINALIZED', 'REVERSED') AND jl.tenant_id = $1
			GROUP BY jl.account_code
			ORDER BY jl.account_code ASC
		`, tenantID, legalEntityID, fiscalPeriod)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var line domain.TrialBalanceLine
			if err := rows.Scan(&line.AccountCode, &line.NetBalance); err != nil {
				return mapPgError(err)
			}
			snap.Lines = append(snap.Lines, line)
		}
		if err := mapPgError(rows.Err()); err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			INSERT INTO trial_balance_snapshots (
				trial_balance_snapshot_id, tenant_id, legal_entity_id, fiscal_period,
				ledger_watermark, compiled_at, compiled_by_principal_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7)
		`, snap.TrialBalanceSnapshotID, tenantID, legalEntityID, fiscalPeriod,
			snap.LedgerWatermark, snap.CompiledAt, principalID); err != nil {
			return mapPgError(err)
		}

		for _, line := range snap.Lines {
			if _, err := tx.Exec(ctx, `
				INSERT INTO trial_balance_lines (trial_balance_snapshot_id, tenant_id, account_code, net_balance)
				VALUES ($1, $2, $3, $4)
			`, snap.TrialBalanceSnapshotID, tenantID, line.AccountCode, line.NetBalance); err != nil {
				return mapPgError(err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return snap, nil
}

// GetTrialBalance returns one previously-compiled snapshot by id, with its
// lines, or domain.ErrTrialBalanceNotFound.
func (s *PgStore) GetTrialBalance(ctx context.Context, tenantID, snapshotID string) (*domain.TrialBalanceSnapshot, error) {
	var snap domain.TrialBalanceSnapshot
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT trial_balance_snapshot_id, tenant_id, legal_entity_id, fiscal_period,
			       ledger_watermark, compiled_at, compiled_by_principal_id
			FROM trial_balance_snapshots
			WHERE trial_balance_snapshot_id = $1 AND tenant_id = $2
		`, snapshotID, tenantID).Scan(
			&snap.TrialBalanceSnapshotID, &snap.TenantID, &snap.LegalEntityID, &snap.FiscalPeriod,
			&snap.LedgerWatermark, &snap.CompiledAt, &snap.CompiledByPrincipalID,
		); err != nil {
			return mapPgError(err)
		}

		rows, err := tx.Query(ctx, `
			SELECT account_code, net_balance FROM trial_balance_lines
			WHERE trial_balance_snapshot_id = $1 AND tenant_id = $2
			ORDER BY account_code ASC
		`, snapshotID, tenantID)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var line domain.TrialBalanceLine
			if err := rows.Scan(&line.AccountCode, &line.NetBalance); err != nil {
				return mapPgError(err)
			}
			snap.Lines = append(snap.Lines, line)
		}
		return mapPgError(rows.Err())
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrTrialBalanceNotFound
	}
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// ── ACC-01 Chart of Accounts ─────────────────────────────────────────────────

const accountColumns = `account_id, tenant_id, account_code, account_name, account_type,
	parent_account_id, is_control_account, direct_posting_restricted, is_intercompany_account, status,
	created_at, created_by_principal_id, version`

func scanAccount(row pgx.Row) (*domain.Account, error) {
	var a domain.Account
	var accountType, status string
	if err := row.Scan(
		&a.AccountID, &a.TenantID, &a.AccountCode, &a.AccountName, &accountType,
		&a.ParentAccountID, &a.IsControlAccount, &a.DirectPostingRestricted, &a.IsIntercompanyAccount, &status,
		&a.CreatedAt, &a.CreatedByPrincipalID, &a.Version,
	); err != nil {
		return nil, err
	}
	a.AccountType = domain.AccountType(accountType)
	a.Status = status
	return &a, nil
}

const accountVersionColumns = `account_version_id, tenant_id, account_id, account_code,
	version, account_name, account_type, parent_account_id, is_control_account,
	direct_posting_restricted, is_intercompany_account, status, effective_from, effective_to, change_kind,
	COALESCE(change_reason, ''), evidence_refs, created_at, created_by_principal_id,
	COALESCE(source_policy_ref, '')`

func scanAccountVersion(row pgx.Row) (*domain.AccountVersion, error) {
	var v domain.AccountVersion
	var accountType string
	if err := row.Scan(
		&v.AccountVersionID, &v.TenantID, &v.AccountID, &v.AccountCode,
		&v.Version, &v.AccountName, &accountType, &v.ParentAccountID, &v.IsControlAccount,
		&v.DirectPostingRestricted, &v.IsIntercompanyAccount, &v.Status, &v.EffectiveFrom, &v.EffectiveTo, &v.ChangeKind,
		&v.ChangeReason, &v.EvidenceRefs, &v.CreatedAt, &v.CreatedByPrincipalID,
		&v.SourcePolicyRef,
	); err != nil {
		return nil, err
	}
	v.AccountType = domain.AccountType(accountType)
	return &v, nil
}

// insertAccountVersion appends one immutable version row. Callers have already
// closed the prior interval (see closeCurrentAccountVersion) in the same
// transaction, so the partial unique index on the open version cannot race.
func insertAccountVersion(ctx context.Context, tx pgx.Tx, v *domain.AccountVersion) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO account_versions (
			account_version_id, tenant_id, account_id, account_code, version,
			account_name, account_type, parent_account_id, is_control_account,
			direct_posting_restricted, is_intercompany_account, status, effective_from, effective_to,
			change_kind, change_reason, evidence_refs, created_at, created_by_principal_id,
			source_policy_ref
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)
	`, v.AccountVersionID, v.TenantID, v.AccountID, v.AccountCode, v.Version,
		v.AccountName, string(v.AccountType), v.ParentAccountID, v.IsControlAccount,
		v.DirectPostingRestricted, v.IsIntercompanyAccount, v.Status, v.EffectiveFrom, v.EffectiveTo,
		v.ChangeKind, nullableString(v.ChangeReason), v.EvidenceRefs, v.CreatedAt, v.CreatedByPrincipalID,
		nullableString(v.SourcePolicyRef))
	return mapPgError(err)
}

func closeCurrentAccountVersion(ctx context.Context, tx pgx.Tx, tenantID, accountID string, at time.Time) error {
	_, err := tx.Exec(ctx, `
		UPDATE account_versions SET effective_to = $1
		WHERE tenant_id = $2 AND account_id = $3 AND effective_to IS NULL
	`, at, tenantID, accountID)
	return mapPgError(err)
}

func nullableString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func accountVersionFromAccount(a *domain.Account, version int64, effectiveFrom time.Time, changeKind, reason, principalID string, evidence []string, sourcePolicyRef string) *domain.AccountVersion {
	return &domain.AccountVersion{
		AccountVersionID:        uuid.NewString(),
		AccountID:               a.AccountID,
		TenantID:                a.TenantID,
		AccountCode:             a.AccountCode,
		Version:                 version,
		AccountName:             a.AccountName,
		AccountType:             a.AccountType,
		ParentAccountID:         a.ParentAccountID,
		IsControlAccount:        a.IsControlAccount,
		DirectPostingRestricted: a.DirectPostingRestricted,
		IsIntercompanyAccount:   a.IsIntercompanyAccount,
		Status:                  a.Status,
		EffectiveFrom:           effectiveFrom,
		ChangeKind:              changeKind,
		ChangeReason:            reason,
		EvidenceRefs:            evidence,
		SourcePolicyRef:         sourcePolicyRef,
		CreatedAt:               time.Now().UTC(),
		CreatedByPrincipalID:    principalID,
	}
}

func (s *PgStore) CreateAccount(ctx context.Context, a *domain.Account) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// The parent, if named, must actually exist in this tenant's chart
		// — a dangling parent_account_id would make the hierarchy this
		// invariant exists to model unreliable from the moment it's created.
		if a.ParentAccountID != nil {
			var exists bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM chart_of_accounts WHERE account_id = $1 AND tenant_id = $2)`,
				*a.ParentAccountID, tenantID).Scan(&exists); err != nil {
				return mapPgError(err)
			}
			if !exists {
				return domain.ErrParentAccountNotFound
			}
		}
		a.Version = 1
		_, err := tx.Exec(ctx, `
			INSERT INTO chart_of_accounts (
				account_id, tenant_id, account_code, account_name, account_type,
				parent_account_id, is_control_account, direct_posting_restricted, is_intercompany_account, status,
				created_at, created_by_principal_id, version
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		`, a.AccountID, tenantID, a.AccountCode, a.AccountName, string(a.AccountType),
			a.ParentAccountID, a.IsControlAccount, a.DirectPostingRestricted, a.IsIntercompanyAccount, a.Status,
			a.CreatedAt, a.CreatedByPrincipalID, a.Version)
		if err != nil {
			return mapPgError(err)
		}
		if err := insertAccountVersion(ctx, tx, accountVersionFromAccount(
			a, 1, a.CreatedAt, "CREATED", "initial version", a.CreatedByPrincipalID, nil, "")); err != nil {
			return err
		}
		return s.enqueueAccountEvent(ctx, tx, "created", tenantID, a.AccountID, a.CreatedByPrincipalID, map[string]any{
			"account_code": a.AccountCode, "account_name": a.AccountName, "account_type": string(a.AccountType),
		})
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return domain.ErrAccountAlreadyExists
		}
		return err
	}
	return nil
}

// accountForUpdate loads the current head row under a row lock. Every
// version-producing command takes this lock before reading the version it is
// about to supersede, so two concurrent writers cannot both append from the
// same expected version.
func accountForUpdate(ctx context.Context, tx pgx.Tx, tenantID, accountCode string) (*domain.Account, error) {
	row := tx.QueryRow(ctx, `SELECT `+accountColumns+` FROM chart_of_accounts
		WHERE tenant_id = $1 AND account_code = $2 FOR UPDATE`, tenantID, accountCode)
	return scanAccount(row)
}

func currentAccountVersionEffectiveFrom(ctx context.Context, tx pgx.Tx, tenantID, accountID string) (time.Time, error) {
	var effectiveFrom time.Time
	err := tx.QueryRow(ctx, `
		SELECT effective_from FROM account_versions
		WHERE tenant_id = $1 AND account_id = $2 AND effective_to IS NULL
	`, tenantID, accountID).Scan(&effectiveFrom)
	return effectiveFrom, err
}

// ── ACC-01 command idempotency ───────────────────────────────────────────────
//
// AmendAccountVersion and ReparentAccount append a version row per call, so a
// retried request could write a second identical version; expected_version
// narrows that race but is not an idempotency key. command_idempotency
// (migration 000017) records the key a successful command ran under,
// following financial-control-svc's table and BeginExecution
// lookup-then-record shape (internal/store/execution.go): look the key up
// first — a matching command and account replays the account as it now stands;
// the same key for a different command or account is a conflict — otherwise
// run the command and record the key in the same transaction as the real
// write. The key is recorded only after the write has succeeded, so a refused
// command never consumes it.

// Command names recorded in command_idempotency.command.
const (
	commandAmendAccount         = "AMEND_ACCOUNT_VERSION"
	commandReparentAccount      = "REPARENT_ACCOUNT"
	commandApproveAccountChange = "APPROVE_ACCOUNT_CHANGE"

	// ACC-02 commands reuse this same table and the same lookup/record
	// helpers. command_idempotency.account_code is a generic claimed-identity
	// column keyed to whichever entity the claiming command operates on — for
	// these four it holds account_mapping_id, not an account_code.
	commandCreateMapping    = "CREATE_MAPPING"
	commandApproveMapping   = "APPROVE_MAPPING"
	commandActivateMapping  = "ACTIVATE_MAPPING"
	commandSupersedeMapping = "SUPERSEDE_MAPPING"
)

// commandIdempotencyRecord is the identity a claimed key was recorded under.
type commandIdempotencyRecord struct {
	Command     string
	AccountCode string
}

// lookupCommandIdempotency answers whether this key has already run, and
// under which command and account. It does not claim anything; the claim is
// the insert that happens after the write.
func lookupCommandIdempotency(ctx context.Context, tx pgx.Tx, tenantID, idempotencyKey string) (commandIdempotencyRecord, bool, error) {
	var rec commandIdempotencyRecord
	err := tx.QueryRow(ctx, `
		SELECT command, account_code FROM command_idempotency
		WHERE tenant_id = $1 AND idempotency_key = $2
	`, tenantID, idempotencyKey).Scan(&rec.Command, &rec.AccountCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return commandIdempotencyRecord{}, false, nil
	}
	if err != nil {
		return commandIdempotencyRecord{}, false, mapPgError(err)
	}
	return rec, true, nil
}

// recordCommandIdempotency claims the key for a command that has just
// succeeded, in the same transaction as the write it protects.
func recordCommandIdempotency(ctx context.Context, tx pgx.Tx, tenantID, idempotencyKey, command, accountCode string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO command_idempotency (tenant_id, idempotency_key, command, account_code)
		VALUES ($1, $2, $3, $4)
	`, tenantID, idempotencyKey, command, accountCode)
	return mapPgError(err)
}

// readAccountForReplay re-reads the account a recorded key belongs to, as the
// account now stands — the same "the entity as it is now" replay
// financial-control-svc returns for a run from BeginExecution.
func readAccountForReplay(ctx context.Context, tx pgx.Tx, tenantID, accountCode string) (*domain.Account, error) {
	a, err := scanAccount(tx.QueryRow(ctx, `
		SELECT `+accountColumns+` FROM chart_of_accounts
		WHERE tenant_id = $1 AND account_code = $2
	`, tenantID, accountCode))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAccountNotFound
	}
	return a, mapPgError(err)
}

// ── ACC-01 maker-checker (SPEC_DEVIATIONS A4/B16) ──────────────────────────
//
// isControlAccountChange answers whether a reparent/amendment touches a
// control account on either side — the only case ACC-01's SoD line requires
// a second, different principal's approval for. cur is the account as it
// stands now; newParentIsControl/proposedIsControl are the one or two facts
// specific to the command being gated.

const accountChangeApprovalColumns = `
	change_id, tenant_id, account_id, account_code, change_kind, expected_version,
	new_parent_account_id, amendment, effective_from, reason, evidence_refs, status,
	proposed_at, proposed_by_principal_id, approved_at, approved_by_principal_id,
	COALESCE(source_policy_ref, '')`

func scanAccountChangeApproval(row pgx.Row) (*domain.AccountChangeApproval, error) {
	var c domain.AccountChangeApproval
	var amendmentJSON []byte
	if err := row.Scan(
		&c.ChangeID, &c.TenantID, &c.AccountID, &c.AccountCode, &c.ChangeKind, &c.ExpectedVersion,
		&c.NewParentAccountID, &amendmentJSON, &c.EffectiveFrom, &c.Reason, &c.EvidenceRefs, &c.Status,
		&c.ProposedAt, &c.ProposedByPrincipalID, &c.ApprovedAt, &c.ApprovedByPrincipalID,
		&c.SourcePolicyRef,
	); err != nil {
		return nil, err
	}
	if len(amendmentJSON) > 0 {
		var a domain.Account
		if err := json.Unmarshal(amendmentJSON, &a); err != nil {
			return nil, fmt.Errorf("unmarshal account_change_approvals.amendment: %w", err)
		}
		c.Amendment = &a
	}
	return &c, nil
}

// insertAccountChangeApproval records a pending material change. It is the
// only write ReparentAccount/AmendAccountVersion make when the gate trips —
// chart_of_accounts and account_versions are left untouched until
// ApproveAccountChange applies the change for real.
func insertAccountChangeApproval(ctx context.Context, tx pgx.Tx, c *domain.AccountChangeApproval) error {
	var amendmentJSON []byte
	if c.Amendment != nil {
		var err error
		amendmentJSON, err = json.Marshal(c.Amendment)
		if err != nil {
			return fmt.Errorf("marshal account_change_approvals.amendment: %w", err)
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO account_change_approvals (
			change_id, tenant_id, account_id, account_code, change_kind, expected_version,
			new_parent_account_id, amendment, effective_from, reason, evidence_refs, status,
			proposed_at, proposed_by_principal_id, source_policy_ref
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,'PENDING',$12,$13,$14)
	`, c.ChangeID, c.TenantID, c.AccountID, c.AccountCode, c.ChangeKind, c.ExpectedVersion,
		c.NewParentAccountID, amendmentJSON, c.EffectiveFrom, nullableString(c.Reason), c.EvidenceRefs,
		c.ProposedAt, c.ProposedByPrincipalID, nullableString(c.SourcePolicyRef))
	return mapPgError(err)
}

// GetAccountChangeApproval is the minimal read a caller needs to display or
// act on a pending change — ACC-01's spec names no query for this, the same
// necessary-plumbing addition ACC-02's GetMappingByID already made for its
// own governed lifecycle.
func (s *PgStore) GetAccountChangeApproval(ctx context.Context, tenantID, changeID string) (*domain.AccountChangeApproval, error) {
	var out *domain.AccountChangeApproval
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		c, err := scanAccountChangeApproval(tx.QueryRow(ctx, `
			SELECT `+accountChangeApprovalColumns+` FROM account_change_approvals
			WHERE tenant_id = $1 AND change_id = $2
		`, tenantID, changeID))
		if err != nil {
			return mapPgError(err)
		}
		out = c
		return nil
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAccountChangeNotFound
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ApproveAccountChange applies a pending reparent or amendment: it is the
// second half of ReparentAccount/AmendAccountVersion's apply logic, run
// under a fresh row lock once a different principal has signed off. The
// pending row is re-validated against the account's CURRENT state (not just
// the state captured at proposal time), because the account may have moved
// on in between: a stale expected_version is refused exactly as a direct
// ReparentAccount/AmendAccountVersion call would refuse it.
func (s *PgStore) ApproveAccountChange(ctx context.Context, tenantID, changeID, principalID, idempotencyKey string) (*domain.Account, bool, error) {
	var out *domain.Account
	replay := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claimed, claimedOK, err := lookupCommandIdempotency(ctx, tx, tenantID, idempotencyKey)
		if err != nil {
			return err
		}
		if claimedOK {
			if claimed.Command != commandApproveAccountChange || claimed.AccountCode != changeID {
				return fmt.Errorf("%w: key was claimed by %s on %s",
					domain.ErrIdempotencyKeyConflict, claimed.Command, claimed.AccountCode)
			}
			replay = true
			change, err := scanAccountChangeApproval(tx.QueryRow(ctx, `
				SELECT `+accountChangeApprovalColumns+` FROM account_change_approvals
				WHERE tenant_id = $1 AND change_id = $2
			`, tenantID, changeID))
			if err != nil {
				return mapPgError(err)
			}
			replayed, err := readAccountForReplay(ctx, tx, tenantID, change.AccountCode)
			if err != nil {
				return err
			}
			out = replayed
			return nil
		}

		change, err := scanAccountChangeApproval(tx.QueryRow(ctx, `
			SELECT `+accountChangeApprovalColumns+` FROM account_change_approvals
			WHERE tenant_id = $1 AND change_id = $2 FOR UPDATE
		`, tenantID, changeID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAccountChangeNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		if change.Status != domain.AccountChangeStatusPending {
			return domain.ErrAccountChangeNotPending
		}
		if change.ProposedByPrincipalID == principalID {
			return domain.ErrAccountChangeSelfApproval
		}

		cur, err := accountForUpdate(ctx, tx, tenantID, change.AccountCode)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAccountNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		if cur.Version != change.ExpectedVersion {
			return domain.ErrAccountVersionConflict
		}

		updated := *cur
		changeKind := change.ChangeKind
		switch changeKind {
		case domain.AccountChangeKindReparented:
			updated.ParentAccountID = change.NewParentAccountID
		case domain.AccountChangeKindAmended:
			if change.Amendment == nil {
				return fmt.Errorf("account change %s is AMENDED with no amendment payload", changeID)
			}
			updated.AccountName = change.Amendment.AccountName
			updated.AccountType = change.Amendment.AccountType
			updated.ParentAccountID = change.Amendment.ParentAccountID
			updated.IsControlAccount = change.Amendment.IsControlAccount
			updated.DirectPostingRestricted = change.Amendment.DirectPostingRestricted
			updated.IsIntercompanyAccount = change.Amendment.IsIntercompanyAccount
			updated.Status = change.Amendment.Status
		default:
			return fmt.Errorf("account change %s has unknown change_kind %q", changeID, changeKind)
		}
		updated.Version = cur.Version + 1

		if err := closeCurrentAccountVersion(ctx, tx, tenantID, cur.AccountID, change.EffectiveFrom); err != nil {
			return err
		}
		if err := insertAccountVersion(ctx, tx, accountVersionFromAccount(
			&updated, updated.Version, change.EffectiveFrom, changeKind, change.Reason, change.ProposedByPrincipalID, change.EvidenceRefs, change.SourcePolicyRef)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE chart_of_accounts
			SET account_name = $1, account_type = $2, parent_account_id = $3,
			    is_control_account = $4, direct_posting_restricted = $5, is_intercompany_account = $6, status = $7, version = $8
			WHERE tenant_id = $9 AND account_code = $10 AND version = $11
		`, updated.AccountName, string(updated.AccountType), updated.ParentAccountID,
			updated.IsControlAccount, updated.DirectPostingRestricted, updated.IsIntercompanyAccount, updated.Status,
			updated.Version, tenantID, change.AccountCode, cur.Version)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrAccountVersionConflict
		}

		now := time.Now().UTC()
		tag, err = tx.Exec(ctx, `
			UPDATE account_change_approvals
			SET status = 'APPROVED', approved_at = $1, approved_by_principal_id = $2
			WHERE tenant_id = $3 AND change_id = $4 AND status = 'PENDING'
		`, now, principalID, tenantID, changeID)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrAccountChangeNotPending
		}
		if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandApproveAccountChange, changeID); err != nil {
			return err
		}

		fact := "hierarchy-changed"
		if changeKind == domain.AccountChangeKindAmended {
			fact = "amended"
		}
		if err := s.enqueueAccountEvent(ctx, tx, fact, tenantID, cur.AccountID, change.ProposedByPrincipalID, map[string]any{
			"account_code": change.AccountCode, "reason": change.Reason, "approved_by_principal_id": principalID,
		}); err != nil {
			return err
		}
		out = &updated
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, replay, nil
}

// AmendAccountVersion appends a new immutable version and advances the head
// row in the same transaction. The head row is a projection for existing
// readers; history lives only in account_versions. expectedVersion, when
// non-zero, is an optimistic-concurrency guard and is checked under the row
// lock, not before it.
//
// idempotencyKey is the caller's Idempotency-Key. A key already recorded for
// this command and account replays the account as it now stands and appends
// nothing; a key recorded for a different command or account is a conflict;
// an unrecorded key runs the amendment and is recorded in the same
// transaction. The second return value is true when the call replayed.
//
// When the account is a control account now or would become one (either
// side of the change), this does not apply the amendment: it records a
// pending domain.AccountChangeApproval instead (the returned account is
// unchanged) and a different principal must call ApproveAccountChange —
// ACC-01's SoD line, "Creator cannot approve material control-account or
// hierarchy change" (SPEC_DEVIATIONS A4/B16). An ordinary account's
// amendment is completely unaffected by this gate.
func (s *PgStore) AmendAccountVersion(
	ctx context.Context,
	tenantID, accountCode, idempotencyKey string,
	expectedVersion int64,
	effectiveFrom time.Time,
	a *domain.Account,
	reason string,
	evidenceRefs []string,
	sourcePolicyRef string,
	principalID string,
) (*domain.Account, *domain.AccountChangeApproval, bool, error) {
	var out *domain.Account
	var pending *domain.AccountChangeApproval
	replay := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claimed, claimedOK, err := lookupCommandIdempotency(ctx, tx, tenantID, idempotencyKey)
		if err != nil {
			return err
		}
		if claimedOK {
			if claimed.Command != commandAmendAccount || claimed.AccountCode != accountCode {
				return fmt.Errorf("%w: key was claimed by %s on %s",
					domain.ErrIdempotencyKeyConflict, claimed.Command, claimed.AccountCode)
			}
			replay = true
			replayed, err := readAccountForReplay(ctx, tx, tenantID, accountCode)
			if err != nil {
				return err
			}
			out = replayed
			return nil
		}

		cur, err := accountForUpdate(ctx, tx, tenantID, accountCode)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAccountNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		if expectedVersion > 0 && cur.Version != expectedVersion {
			return domain.ErrAccountVersionConflict
		}

		effective := effectiveFrom
		if effective.IsZero() {
			effective = time.Now().UTC()
		}
		currentEffectiveFrom, err := currentAccountVersionEffectiveFrom(ctx, tx, tenantID, cur.AccountID)
		if errors.Is(err, pgx.ErrNoRows) {
			// A pre-000016 row should have been backfilled; this fallback keeps
			// the command usable even if a row was inserted outside the service.
			currentEffectiveFrom = cur.CreatedAt
		} else if err != nil {
			return mapPgError(err)
		}
		if effective.Before(currentEffectiveFrom) {
			return domain.ErrAccountEffectiveDate
		}

		updated := *cur
		updated.AccountName = a.AccountName
		updated.AccountType = a.AccountType
		updated.ParentAccountID = a.ParentAccountID
		updated.IsControlAccount = a.IsControlAccount
		updated.DirectPostingRestricted = a.DirectPostingRestricted
		updated.IsIntercompanyAccount = a.IsIntercompanyAccount
		updated.Status = a.Status

		// Material-change gate (SPEC_DEVIATIONS A4/B16 of this service,
		// extended for intercompany-accounting-svc's own A5): a control
		// account on either side of the change already requires the second
		// principal. IsIntercompanyAccount changing — on either side — is
		// the same kind of high-risk reclassification (it would silently
		// move a line in or out of intercompany-accounting-svc's
		// line-level match) and gets the same gate, not a parallel one.
		if cur.IsControlAccount || updated.IsControlAccount || cur.IsIntercompanyAccount != updated.IsIntercompanyAccount {
			if strings.TrimSpace(reason) == "" {
				return domain.ErrAccountChangeReasonRequired
			}
			change := &domain.AccountChangeApproval{
				ChangeID:              uuid.NewString(),
				TenantID:              tenantID,
				AccountID:             cur.AccountID,
				AccountCode:           accountCode,
				ChangeKind:            domain.AccountChangeKindAmended,
				ExpectedVersion:       cur.Version,
				Amendment:             &updated,
				EffectiveFrom:         effective,
				Reason:                reason,
				EvidenceRefs:          evidenceRefs,
				SourcePolicyRef:       sourcePolicyRef,
				Status:                domain.AccountChangeStatusPending,
				ProposedAt:            time.Now().UTC(),
				ProposedByPrincipalID: principalID,
			}
			if err := insertAccountChangeApproval(ctx, tx, change); err != nil {
				return err
			}
			if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandAmendAccount, accountCode); err != nil {
				return err
			}
			out = cur
			pending = change
			return nil
		}

		updated.Version = cur.Version + 1
		if err := closeCurrentAccountVersion(ctx, tx, tenantID, cur.AccountID, effective); err != nil {
			return err
		}
		if err := insertAccountVersion(ctx, tx, accountVersionFromAccount(
			&updated, updated.Version, effective, "AMENDED", reason, principalID, evidenceRefs, sourcePolicyRef)); err != nil {
			return err
		}

		tag, err := tx.Exec(ctx, `
			UPDATE chart_of_accounts
			SET account_name = $1, account_type = $2, parent_account_id = $3,
			    is_control_account = $4, direct_posting_restricted = $5, is_intercompany_account = $6,
			    status = $7, version = $8
			WHERE tenant_id = $9 AND account_code = $10 AND version = $11
		`, updated.AccountName, string(updated.AccountType), updated.ParentAccountID,
			updated.IsControlAccount, updated.DirectPostingRestricted, updated.IsIntercompanyAccount, updated.Status,
			updated.Version, tenantID, accountCode, cur.Version)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrAccountVersionConflict
		}
		if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandAmendAccount, accountCode); err != nil {
			return err
		}
		out = &updated
		return nil
	})
	if err != nil {
		return nil, nil, false, err
	}
	return out, pending, replay, nil
}

// GetAccountAsOf reconstructs the account version in force at asOf. The
// interval is half-open [effective_from, effective_to): the version that
// started exactly at asOf is the one that applies, and the one whose
// effective_to equals asOf has already been superseded.
func (s *PgStore) GetAccountAsOf(ctx context.Context, tenantID, accountCode string, asOf time.Time) (*domain.AccountVersion, error) {
	var version *domain.AccountVersion
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+accountVersionColumns+`
			FROM account_versions
			WHERE tenant_id = $1 AND account_code = $2
			  AND effective_from <= $3
			  AND (effective_to IS NULL OR effective_to > $3)
			ORDER BY effective_from DESC, version DESC
			LIMIT 1`, tenantID, accountCode, asOf)
		var err error
		version, err = scanAccountVersion(row)
		return mapPgError(err)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAccountNotFound
	}
	if err != nil {
		return nil, err
	}
	return version, nil
}

func (s *PgStore) GetAccountByCode(ctx context.Context, tenantID, accountCode string) (*domain.Account, error) {
	var a *domain.Account
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+accountColumns+` FROM chart_of_accounts WHERE tenant_id = $1 AND account_code = $2`,
			tenantID, accountCode)
		var err error
		a, err = scanAccount(row)
		return mapPgError(err)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAccountNotFound
	}
	if err != nil {
		return nil, err
	}
	return a, nil
}

func (s *PgStore) ListAccounts(ctx context.Context, tenantID string) ([]domain.Account, error) {
	var out []domain.Account
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+accountColumns+` FROM chart_of_accounts WHERE tenant_id = $1 ORDER BY account_code ASC`, tenantID)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			a, err := scanAccount(rows)
			if err != nil {
				return mapPgError(err)
			}
			out = append(out, *a)
		}
		return mapPgError(rows.Err())
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ── ACC-02 Account Mapping ───────────────────────────────────────────────────

// SetAccountMapping records a new effective-dated mapping for mappingKey,
// atomically superseding any prior current mapping for the same key —
// never a destructive overwrite (migration 000008's doc comment). Fails
// if accountCode does not name an existing ACTIVE account: ACC-02 must
// never map a business concept onto an account that can't be posted to.
func (s *PgStore) SetAccountMapping(ctx context.Context, m *domain.AccountMapping) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		isHighRisk, err := targetAccountHighRisk(ctx, tx, tenantID, m.AccountCode)
		if err != nil {
			return err
		}
		// SetAccountMapping is the ungoverned one-step path, kept only for
		// mappings onto ordinary accounts. A mapping onto a control account
		// must go through CreateMapping/ApproveMapping/ActivateMapping so
		// the maker-checker requirement below actually applies to it —
		// returning ErrMappingHighRiskRequiresGovernedLifecycle here (not
		// silently accepting it) is what makes that requirement real.
		if isHighRisk {
			return domain.ErrMappingHighRiskRequiresGovernedLifecycle
		}

		// SetAccountMapping never accepts a scope — it is the legacy,
		// ungoverned path kept only for ordinary tenant-wide mappings; a
		// scoped mapping must go through CreateMapping.
		now := m.EffectiveFrom
		if err := supersedeActiveMapping(ctx, tx, tenantID, m.MappingKey, nil, nil, m.AccountMappingID, now); err != nil {
			return err
		}

		m.Status = domain.AccountMappingStatusActive
		m.IsHighRisk = false
		m.ApprovedAt = &now
		m.ApprovedByPrincipalID = m.CreatedByPrincipalID
		m.ActivatedAt = &now
		_, err = tx.Exec(ctx, `
			INSERT INTO account_mappings (
				account_mapping_id, tenant_id, mapping_key, account_code,
				effective_from, effective_to, created_at, created_by_principal_id,
				status, is_high_risk, approved_at, approved_by_principal_id, activated_at
			) VALUES ($1, $2, $3, $4, $5, NULL, $6, $7, $8, $9, $10, $11, $12)
		`, m.AccountMappingID, tenantID, m.MappingKey, m.AccountCode,
			m.EffectiveFrom, m.CreatedAt, m.CreatedByPrincipalID,
			m.Status, m.IsHighRisk, m.ApprovedAt, m.ApprovedByPrincipalID, m.ActivatedAt)
		return mapPgError(err)
	})
}

// targetAccountHighRisk validates that accountCode names an existing ACTIVE
// account (ACC-02 must never map onto an account that can't be posted to)
// and answers whether it is a control account — the "where configured"
// qualifier for ACC-02's high-risk maker-checker requirement.
func targetAccountHighRisk(ctx context.Context, tx pgx.Tx, tenantID, accountCode string) (bool, error) {
	var status string
	var isControlAccount bool
	err := tx.QueryRow(ctx, `SELECT status, is_control_account FROM chart_of_accounts WHERE tenant_id = $1 AND account_code = $2`,
		tenantID, accountCode).Scan(&status, &isControlAccount)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, domain.ErrMappingTargetAccountInvalid
	}
	if err != nil {
		return false, mapPgError(err)
	}
	if status != "ACTIVE" {
		return false, domain.ErrMappingTargetAccountInvalid
	}
	return isControlAccount, nil
}

// supersedeActiveMapping marks the current ACTIVE mapping for this EXACT
// scope tuple (mappingKey, legalEntityID, bookID — nil/nil is tenant-wide)
// SUPERSEDED, pointing it at replacementID. It must run, and commit its
// UPDATE, before the replacement's own row is inserted/updated to ACTIVE in
// the same transaction — idx_account_mappings_active_scoped (migration
// 000030) allows only one ACTIVE row per (tenant, mapping_key, scope) at a
// time, so doing this out of order would make the replacement's own
// activation fail the index instead of cleanly superseding the old row.
// Matching on the exact scope (not just mappingKey) is what lets a
// tenant-wide and an entity-scoped mapping for the same key coexist ACTIVE
// deliberately, rather than one superseding the other.
func supersedeActiveMapping(ctx context.Context, tx pgx.Tx, tenantID, mappingKey string, legalEntityID, bookID *string, replacementID string, at time.Time) error {
	_, err := tx.Exec(ctx, `
		UPDATE account_mappings
		SET status = $1, effective_to = $2, superseded_at = $2, superseded_by_mapping_id = $3
		WHERE tenant_id = $4 AND mapping_key = $5 AND status = $6
		  AND legal_entity_id IS NOT DISTINCT FROM $7 AND book_id IS NOT DISTINCT FROM $8
	`, domain.AccountMappingStatusSuperseded, at, replacementID, tenantID, mappingKey, domain.AccountMappingStatusActive,
		legalEntityID, bookID)
	return mapPgError(err)
}

const accountMappingColumns = `
	account_mapping_id, tenant_id, mapping_key, account_code,
	effective_from, effective_to, created_at, created_by_principal_id,
	status, is_high_risk, approved_at, approved_by_principal_id,
	activated_at, superseded_at, superseded_by_mapping_id,
	reason, legal_entity_id, book_id
`

func scanAccountMapping(row pgx.Row) (*domain.AccountMapping, error) {
	var m domain.AccountMapping
	var approvedBy sql.NullString
	var reason sql.NullString
	err := row.Scan(
		&m.AccountMappingID, &m.TenantID, &m.MappingKey, &m.AccountCode,
		&m.EffectiveFrom, &m.EffectiveTo, &m.CreatedAt, &m.CreatedByPrincipalID,
		&m.Status, &m.IsHighRisk, &m.ApprovedAt, &approvedBy,
		&m.ActivatedAt, &m.SupersededAt, &m.SupersededByMappingID,
		&reason, &m.LegalEntityID, &m.BookID,
	)
	if err != nil {
		return nil, err
	}
	m.ApprovedByPrincipalID = approvedBy.String
	m.Reason = reason.String
	return &m, nil
}

// GetCurrentAccountMapping resolves the TENANT-WIDE ACTIVE mapping for
// mappingKey — unchanged in meaning since before migration 000030 added
// scoping, and every existing caller (the live posting path among them)
// keeps resolving exactly as it always has. GetCurrentAccountMappingScoped
// is the scope-aware resolution a caller that actually has a legal entity
// and book in hand should use instead.
func (s *PgStore) GetCurrentAccountMapping(ctx context.Context, tenantID, mappingKey string) (*domain.AccountMapping, error) {
	var m *domain.AccountMapping
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		m, err = scanAccountMapping(tx.QueryRow(ctx, `
			SELECT `+accountMappingColumns+`
			FROM account_mappings
			WHERE tenant_id = $1 AND mapping_key = $2 AND status = $3
			  AND legal_entity_id IS NULL AND book_id IS NULL
		`, tenantID, mappingKey, domain.AccountMappingStatusActive))
		return mapPgError(err)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAccountMappingNotFound
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// GetCurrentAccountMappingScoped is ACC-02's ResolveAccountMapping query,
// scope-aware: it tries the most specific ACTIVE mapping first and falls
// back to progressively less specific ones — entity+book, then entity-only,
// then tenant-wide — rather than requiring an exact scope match. This IS
// ACC-02's "mapping precedence" (spec: "Server-resolved / derived context:
// mapping precedence"): precedence is derived from specificity, not a
// caller-supplied number, so a more specific mapping overrides a more
// general one for the same key without the general one ever needing to be
// touched. legalEntityID/bookID empty means "resolve tenant-wide only" —
// equivalent to GetCurrentAccountMapping.
func (s *PgStore) GetCurrentAccountMappingScoped(ctx context.Context, tenantID, mappingKey, legalEntityID, bookID string) (*domain.AccountMapping, error) {
	var m *domain.AccountMapping
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tiers := [][2]string{}
		if legalEntityID != "" && bookID != "" {
			tiers = append(tiers, [2]string{legalEntityID, bookID})
		}
		if legalEntityID != "" {
			tiers = append(tiers, [2]string{legalEntityID, ""})
		}
		tiers = append(tiers, [2]string{"", ""})

		for _, tier := range tiers {
			var entityArg, bookArg any
			if tier[0] != "" {
				entityArg = tier[0]
			}
			if tier[1] != "" {
				bookArg = tier[1]
			}
			row, err := scanAccountMapping(tx.QueryRow(ctx, `
				SELECT `+accountMappingColumns+`
				FROM account_mappings
				WHERE tenant_id = $1 AND mapping_key = $2 AND status = $3
				  AND legal_entity_id IS NOT DISTINCT FROM $4 AND book_id IS NOT DISTINCT FROM $5
			`, tenantID, mappingKey, domain.AccountMappingStatusActive, entityArg, bookArg))
			if err == nil {
				m = row
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return mapPgError(err)
			}
		}
		return pgx.ErrNoRows
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAccountMappingNotFound
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// GetMappingAsOf reconstructs which mapping version was ACTIVE for
// mappingKey at asOf, reading across both ACTIVE and SUPERSEDED rows (a
// DRAFT or APPROVED row was never resolvable and never belongs in this
// answer). The interval is half-open [effective_from, effective_to), the
// same convention as ACC-01's GetAccountAsOf.
func (s *PgStore) GetMappingAsOf(ctx context.Context, tenantID, mappingKey string, asOf time.Time) (*domain.AccountMapping, error) {
	var m *domain.AccountMapping
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		m, err = scanAccountMapping(tx.QueryRow(ctx, `
			SELECT `+accountMappingColumns+`
			FROM account_mappings
			WHERE tenant_id = $1 AND mapping_key = $2
			  AND status IN ($3, $4)
			  AND effective_from <= $5
			  AND (effective_to IS NULL OR effective_to > $5)
			ORDER BY effective_from DESC
			LIMIT 1
		`, tenantID, mappingKey, domain.AccountMappingStatusActive, domain.AccountMappingStatusSuperseded, asOf))
		return mapPgError(err)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrAccountMappingNotFound
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

func (s *PgStore) GetMappingByID(ctx context.Context, tenantID, mappingID string) (*domain.AccountMapping, error) {
	var m *domain.AccountMapping
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		m, err = scanAccountMapping(tx.QueryRow(ctx, `
			SELECT `+accountMappingColumns+`
			FROM account_mappings WHERE tenant_id = $1 AND account_mapping_id = $2
		`, tenantID, mappingID))
		return mapPgError(err)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrMappingNotFoundByID
	}
	if err != nil {
		return nil, err
	}
	return m, nil
}

// ListMappingAmbiguities answers ACC-02's ListAmbiguities query: mapping keys
// with more than one ACTIVE mapping. idx_account_mappings_active (migration
// 000029) makes this structurally impossible, so this always returns empty
// in a database this service created — it exists as the honest answer to
// the query the spec requires, not a check load-bearing for correctness.
func (s *PgStore) ListMappingAmbiguities(ctx context.Context, tenantID string) ([]string, error) {
	var out []string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// Grouped by the full scope tuple idx_account_mappings_active_scoped
		// enforces uniqueness over, not just mapping_key — a tenant-wide and
		// an entity-scoped ACTIVE mapping for the same key are two
		// DELIBERATELY coexisting rows, not an ambiguity.
		rows, err := tx.Query(ctx, `
			SELECT mapping_key FROM account_mappings
			WHERE tenant_id = $1 AND status = $2
			GROUP BY mapping_key, legal_entity_id, book_id HAVING COUNT(*) > 1
		`, tenantID, domain.AccountMappingStatusActive)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var key string
			if err := rows.Scan(&key); err != nil {
				return mapPgError(err)
			}
			out = append(out, key)
		}
		return mapPgError(rows.Err())
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) ListAccountMappings(ctx context.Context, tenantID string) ([]domain.AccountMapping, error) {
	var out []domain.AccountMapping
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+accountMappingColumns+`
			FROM account_mappings
			WHERE tenant_id = $1 AND status = $2
			ORDER BY mapping_key ASC
		`, tenantID, domain.AccountMappingStatusActive)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			m, err := scanAccountMapping(rows)
			if err != nil {
				return mapPgError(err)
			}
			out = append(out, *m)
		}
		return mapPgError(rows.Err())
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ── ACC-02 governed lifecycle: CreateMapping / ApproveMapping /
// ActivateMapping / SupersedeMapping ─────────────────────────────────────────

// mappingIdempotencyRecord looks up idempotencyKey against command_idempotency,
// refusing it (ErrIdempotencyKeyConflict) if it was already claimed by a
// different command or a different mapping, and otherwise reporting whether
// it was already claimed by THIS command and mapping (a replay).
func mappingIdempotencyRecord(ctx context.Context, tx pgx.Tx, tenantID, idempotencyKey, command, mappingID string) (replay bool, err error) {
	claimed, ok, err := lookupCommandIdempotency(ctx, tx, tenantID, idempotencyKey)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if claimed.Command != command || claimed.AccountCode != mappingID {
		return false, fmt.Errorf("%w: key was claimed by %s on mapping %s", domain.ErrIdempotencyKeyConflict, claimed.Command, claimed.AccountCode)
	}
	return true, nil
}

// CreateMapping drafts a new mapping version. It is never itself eligible
// for resolution (GetCurrentAccountMapping only ever sees status ACTIVE) —
// ApproveMapping and ActivateMapping must both still run.
//
// idempotencyKey is mandatory (ZS-ACC-KERNEL-001's own wireframe: "Mandatory
// controls: Idempotency-Key" on every ACC-02 command) because, unlike
// CreateAccount, nothing about this insert is itself naturally deduplicated —
// several DRAFT rows for the same mapping_key are allowed, so a retried call
// with no idempotency guard would draft a second, distinct mapping rather
// than report the first.
func (s *PgStore) CreateMapping(ctx context.Context, m *domain.AccountMapping, idempotencyKey string) (replay bool, err error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return false, domain.ErrIdentityMissing
	}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claimed, claimedOK, err := lookupCommandIdempotency(ctx, tx, tenantID, idempotencyKey)
		if err != nil {
			return err
		}
		if claimedOK {
			if claimed.Command != commandCreateMapping {
				return fmt.Errorf("%w: key was claimed by %s", domain.ErrIdempotencyKeyConflict, claimed.Command)
			}
			replayed, err := scanAccountMapping(tx.QueryRow(ctx, `
				SELECT `+accountMappingColumns+` FROM account_mappings
				WHERE tenant_id = $1 AND account_mapping_id = $2
			`, tenantID, claimed.AccountCode))
			if err != nil {
				return mapPgError(err)
			}
			// CreateMapping has no caller-supplied resource identity to compare
			// against the way AmendAccountVersion compares accountCode (the new
			// mapping_id is freshly generated every call, retry or not) — so a
			// genuine retry is recognised by content instead: same mapping_key,
			// account_code and scope as what this key originally created. A
			// reuse naming something else is a real conflict, not a replay.
			if replayed.MappingKey != m.MappingKey || replayed.AccountCode != m.AccountCode ||
				!stringPtrEqual(replayed.LegalEntityID, m.LegalEntityID) || !stringPtrEqual(replayed.BookID, m.BookID) {
				return fmt.Errorf("%w: key was already used to draft mapping %s (%s -> %s)",
					domain.ErrIdempotencyKeyConflict, replayed.AccountMappingID, replayed.MappingKey, replayed.AccountCode)
			}
			*m = *replayed
			replay = true
			return nil
		}

		if m.BookID != nil && m.LegalEntityID == nil {
			return domain.ErrMappingBookRequiresEntity
		}
		isHighRisk, err := targetAccountHighRisk(ctx, tx, tenantID, m.AccountCode)
		if err != nil {
			return err
		}
		m.Status = domain.AccountMappingStatusDraft
		m.IsHighRisk = isHighRisk
		_, err = tx.Exec(ctx, `
			INSERT INTO account_mappings (
				account_mapping_id, tenant_id, mapping_key, account_code,
				effective_from, created_at, created_by_principal_id,
				status, is_high_risk, reason, legal_entity_id, book_id
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
		`, m.AccountMappingID, tenantID, m.MappingKey, m.AccountCode,
			m.EffectiveFrom, m.CreatedAt, m.CreatedByPrincipalID, m.Status, m.IsHighRisk,
			nullIfEmpty(m.Reason), m.LegalEntityID, m.BookID)
		if err != nil {
			return mapPgError(err)
		}
		if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandCreateMapping, m.AccountMappingID); err != nil {
			return err
		}
		return s.enqueueMappingEvent(ctx, tx, "created", tenantID, m.AccountMappingID, m.CreatedByPrincipalID, "", ptrToString(m.LegalEntityID), map[string]any{
			"mapping_key": m.MappingKey, "account_code": m.AccountCode, "is_high_risk": m.IsHighRisk,
		})
	})
	return replay, err
}

// stringPtrEqual compares two *string, treating nil as equal only to nil.
func stringPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// nullIfEmpty turns an empty Go string into a SQL NULL rather than storing
// an empty string for an unset optional text field.
func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ptrToString dereferences an optional *string, or "" if nil.
func ptrToString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ApproveMapping advances DRAFT -> APPROVED. For a high-risk mapping, the
// approver must not be the mapping's own author — ACC-02's maker-checker
// requirement for cash/tax/control-account mappings.
//
// idempotencyKey makes a retry safe: without it, a caller whose first
// request succeeded but whose response was lost on the wire would retry
// into ErrMappingNotDraft (the mapping is now APPROVED) and could never
// distinguish "my own retry" from "someone else already approved it".
func (s *PgStore) ApproveMapping(ctx context.Context, tenantID, mappingID, principalID, idempotencyKey, reason string) (_ *domain.AccountMapping, replay bool, err error) {
	var out *domain.AccountMapping
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claimedReplay, err := mappingIdempotencyRecord(ctx, tx, tenantID, idempotencyKey, commandApproveMapping, mappingID)
		if err != nil {
			return err
		}
		if claimedReplay {
			replay = true
			out, err = scanAccountMapping(tx.QueryRow(ctx, `SELECT `+accountMappingColumns+` FROM account_mappings WHERE tenant_id = $1 AND account_mapping_id = $2`, tenantID, mappingID))
			return mapPgError(err)
		}

		m, err := scanAccountMapping(tx.QueryRow(ctx, `
			SELECT `+accountMappingColumns+` FROM account_mappings
			WHERE tenant_id = $1 AND account_mapping_id = $2 FOR UPDATE
		`, tenantID, mappingID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrMappingNotFoundByID
		}
		if err != nil {
			return mapPgError(err)
		}
		if m.Status != domain.AccountMappingStatusDraft {
			return domain.ErrMappingNotDraft
		}
		if m.IsHighRisk && m.CreatedByPrincipalID == principalID {
			return domain.ErrMappingSelfApproval
		}

		now := time.Now().UTC()
		tag, err := tx.Exec(ctx, `
			UPDATE account_mappings
			SET status = $1, approved_at = $2, approved_by_principal_id = $3,
			    reason = COALESCE(NULLIF($7, ''), reason)
			WHERE tenant_id = $4 AND account_mapping_id = $5 AND status = $6
		`, domain.AccountMappingStatusApproved, now, principalID, tenantID, mappingID, domain.AccountMappingStatusDraft, reason)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrMappingNotDraft
		}
		if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandApproveMapping, mappingID); err != nil {
			return err
		}
		m.Status = domain.AccountMappingStatusApproved
		m.ApprovedAt = &now
		m.ApprovedByPrincipalID = principalID
		if reason != "" {
			m.Reason = reason
		}
		out = m
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, replay, nil
}

// ActivateMapping advances APPROVED -> ACTIVE, atomically superseding
// whatever mapping was previously ACTIVE for the SAME scope tuple (if any)
// in the same transaction — see supersedeActiveMapping's ordering note. See
// ApproveMapping's doc comment for why idempotencyKey is required.
func (s *PgStore) ActivateMapping(ctx context.Context, tenantID, mappingID string, effectiveFrom time.Time, idempotencyKey, reason string) (_ *domain.AccountMapping, replay bool, err error) {
	var out *domain.AccountMapping
	var supersededID string
	// mappingKeyForEvidence survives the transaction even if it rolls back —
	// a plain Go variable, not DB state — so a losing activation can still
	// evidence WHICH key the race was over after the error path below runs.
	var mappingKeyForEvidence string
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claimedReplay, err := mappingIdempotencyRecord(ctx, tx, tenantID, idempotencyKey, commandActivateMapping, mappingID)
		if err != nil {
			return err
		}
		if claimedReplay {
			replay = true
			out, err = scanAccountMapping(tx.QueryRow(ctx, `SELECT `+accountMappingColumns+` FROM account_mappings WHERE tenant_id = $1 AND account_mapping_id = $2`, tenantID, mappingID))
			return mapPgError(err)
		}

		m, err := scanAccountMapping(tx.QueryRow(ctx, `
			SELECT `+accountMappingColumns+` FROM account_mappings
			WHERE tenant_id = $1 AND account_mapping_id = $2 FOR UPDATE
		`, tenantID, mappingID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrMappingNotFoundByID
		}
		if err != nil {
			return mapPgError(err)
		}
		mappingKeyForEvidence = m.MappingKey
		if m.Status != domain.AccountMappingStatusApproved {
			return domain.ErrMappingNotApproved
		}

		at := effectiveFrom
		if at.IsZero() {
			at = time.Now().UTC()
		}

		var prevID sql.NullString
		if err := tx.QueryRow(ctx, `
			SELECT account_mapping_id FROM account_mappings
			WHERE tenant_id = $1 AND mapping_key = $2 AND status = $3
			  AND legal_entity_id IS NOT DISTINCT FROM $4 AND book_id IS NOT DISTINCT FROM $5
			FOR UPDATE
		`, tenantID, m.MappingKey, domain.AccountMappingStatusActive, m.LegalEntityID, m.BookID).Scan(&prevID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return mapPgError(err)
		}
		if prevID.Valid {
			supersededID = prevID.String
			if err := supersedeActiveMapping(ctx, tx, tenantID, m.MappingKey, m.LegalEntityID, m.BookID, mappingID, at); err != nil {
				return err
			}
		}

		tag, err := tx.Exec(ctx, `
			UPDATE account_mappings
			SET status = $1, activated_at = $2, effective_from = $2,
			    reason = COALESCE(NULLIF($6, ''), reason)
			WHERE tenant_id = $3 AND account_mapping_id = $4 AND status = $5
		`, domain.AccountMappingStatusActive, at, tenantID, mappingID, domain.AccountMappingStatusApproved, reason)
		if err != nil {
			// idx_account_mappings_active_scoped (migration 000030) is the
			// ONLY unique index this UPDATE's new row can violate: another
			// mapping for the SAME scope tuple raced this one to ACTIVE and
			// won. This is negative path #1 ("two active mappings with same
			// precedence") actually happening — surfaced here as a clean,
			// named refusal rather than a raw constraint-violation 503.
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23505" {
				return domain.ErrMappingActivationConflict
			}
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrMappingNotApproved
		}
		if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandActivateMapping, mappingID); err != nil {
			return err
		}
		m.Status = domain.AccountMappingStatusActive
		m.ActivatedAt = &at
		m.EffectiveFrom = at
		if reason != "" {
			m.Reason = reason
		}
		out = m

		legalEntityID := ptrToString(m.LegalEntityID)
		if err := s.enqueueMappingEvent(ctx, tx, "activated", tenantID, mappingID, "", legalEntityID, "", map[string]any{
			"mapping_key": m.MappingKey, "account_code": m.AccountCode, "superseded_mapping_id": supersededID,
		}); err != nil {
			return err
		}
		if supersededID != "" {
			if err := s.enqueueMappingEvent(ctx, tx, "superseded", tenantID, supersededID, "", legalEntityID, "", map[string]any{
				"mapping_key": m.MappingKey, "superseded_by_mapping_id": mappingID,
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, domain.ErrMappingActivationConflict) {
		// The losing transaction above has already rolled back — this
		// records the detected ambiguity (ACC-02's own MappingAmbiguityDetected
		// event) in a fresh transaction, since nothing from the rolled-back
		// one persists. Evidence recording is best-effort: if it fails, the
		// caller still gets the real ErrMappingActivationConflict, not a
		// masked store error.
		_ = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
			var winnerID string
			_ = tx.QueryRow(ctx, `
				SELECT account_mapping_id FROM account_mappings
				WHERE tenant_id = $1 AND mapping_key = $2 AND status = $3
			`, tenantID, mappingKeyForEvidence, domain.AccountMappingStatusActive).Scan(&winnerID)
			return s.enqueueMappingEvent(ctx, tx, "ambiguity-detected", tenantID, mappingID, "", "", "", map[string]any{
				"mapping_key": mappingKeyForEvidence, "losing_mapping_id": mappingID, "winning_mapping_id": winnerID,
			})
		})
	}
	if err != nil {
		return nil, false, err
	}
	return out, replay, nil
}

// SupersedeMapping retires an ACTIVE mapping directly, with no replacement —
// e.g. a business concept that no longer posts anywhere. ActivateMapping
// handles supersession-by-replacement inline; this is the other negative
// path, retiring one with nothing yet approved to take its place. See
// ApproveMapping's doc comment for why idempotencyKey is required.
func (s *PgStore) SupersedeMapping(ctx context.Context, tenantID, mappingID, principalID, idempotencyKey, reason string) (_ *domain.AccountMapping, replay bool, err error) {
	var out *domain.AccountMapping
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claimedReplay, err := mappingIdempotencyRecord(ctx, tx, tenantID, idempotencyKey, commandSupersedeMapping, mappingID)
		if err != nil {
			return err
		}
		if claimedReplay {
			replay = true
			out, err = scanAccountMapping(tx.QueryRow(ctx, `SELECT `+accountMappingColumns+` FROM account_mappings WHERE tenant_id = $1 AND account_mapping_id = $2`, tenantID, mappingID))
			return mapPgError(err)
		}

		m, err := scanAccountMapping(tx.QueryRow(ctx, `
			SELECT `+accountMappingColumns+` FROM account_mappings
			WHERE tenant_id = $1 AND account_mapping_id = $2 FOR UPDATE
		`, tenantID, mappingID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrMappingNotFoundByID
		}
		if err != nil {
			return mapPgError(err)
		}
		if m.Status != domain.AccountMappingStatusActive {
			return domain.ErrMappingNotActive
		}

		now := time.Now().UTC()
		tag, err := tx.Exec(ctx, `
			UPDATE account_mappings
			SET status = $1, effective_to = $2, superseded_at = $2,
			    reason = COALESCE(NULLIF($6, ''), reason)
			WHERE tenant_id = $3 AND account_mapping_id = $4 AND status = $5
		`, domain.AccountMappingStatusSuperseded, now, tenantID, mappingID, domain.AccountMappingStatusActive, reason)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrMappingNotActive
		}
		if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandSupersedeMapping, mappingID); err != nil {
			return err
		}
		m.Status = domain.AccountMappingStatusSuperseded
		m.EffectiveTo = &now
		m.SupersededAt = &now
		if reason != "" {
			m.Reason = reason
		}
		out = m

		return s.enqueueMappingEvent(ctx, tx, "superseded", tenantID, mappingID, principalID, ptrToString(m.LegalEntityID), "", map[string]any{
			"mapping_key": m.MappingKey, "superseded_by_mapping_id": nil,
		})
	})
	if err != nil {
		return nil, false, err
	}
	return out, replay, nil
}

// enqueueAccountEvent writes one ACC-01 account lifecycle event to the
// transactional outbox (SPEC_DEVIATIONS A5: "AccountCreated; AccountActivated;
// AccountDeactivated; AccountHierarchyChanged" were specified but never
// emitted). Accounts are tenant-scoped, not legal-entity-scoped (A1), so
// legalEntityID is always "", the same posture enqueueMappingEvent already
// takes for ACC-02.
func (s *PgStore) enqueueAccountEvent(ctx context.Context, tx pgx.Tx, fact, tenantID, accountID, actorID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting.account." + fact,
		Service:         "general-ledger-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		AggregateType:   "account",
		AggregateID:     accountID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build account.%s event: %w", fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue account.%s event: %w", fact, err)
	}
	return nil
}

// enqueueMappingEvent writes one ACC-02 mapping lifecycle event to the
// transactional outbox, mirroring enqueueJournalEvent's shape. Mappings are
// tenant-scoped, not legal-entity-scoped, so legalEntityID is always "".
func (s *PgStore) enqueueMappingEvent(ctx context.Context, tx pgx.Tx, fact, tenantID, mappingID, actorID, legalEntityID, correlationID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting.account-mapping." + fact,
		Service:         "general-ledger-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "account-mapping",
		AggregateID:     mappingID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build account-mapping.%s event: %w", fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue account-mapping.%s event: %w", fact, err)
	}
	return nil
}

// changeAccountStatus is the shared implementation of ActivateAccount and
// DeactivateAccount. Both are ordinary status transitions, so each appends a
// new version and advances the head; re-issuing the transition an account is
// already in is an idempotent no-op that writes no version, matching
// DeactivateAccount's pre-versioning tolerance for being called twice.
func (s *PgStore) changeAccountStatus(
	ctx context.Context,
	tenantID, accountCode, newStatus, changeKind string,
	expectedVersion int64,
	effectiveFrom time.Time,
	reason string,
	evidenceRefs []string,
	principalID string,
) (*domain.Account, error) {
	var out *domain.Account
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		cur, err := accountForUpdate(ctx, tx, tenantID, accountCode)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAccountNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		if expectedVersion > 0 && cur.Version != expectedVersion {
			return domain.ErrAccountVersionConflict
		}
		if cur.Status == newStatus {
			out = cur
			return nil
		}

		effective := effectiveFrom
		if effective.IsZero() {
			effective = time.Now().UTC()
		}
		currentEffectiveFrom, err := currentAccountVersionEffectiveFrom(ctx, tx, tenantID, cur.AccountID)
		if errors.Is(err, pgx.ErrNoRows) {
			currentEffectiveFrom = cur.CreatedAt
		} else if err != nil {
			return mapPgError(err)
		}
		if effective.Before(currentEffectiveFrom) {
			return domain.ErrAccountEffectiveDate
		}

		updated := *cur
		updated.Status = newStatus
		updated.Version = cur.Version + 1
		if err := closeCurrentAccountVersion(ctx, tx, tenantID, cur.AccountID, effective); err != nil {
			return err
		}
		if err := insertAccountVersion(ctx, tx, accountVersionFromAccount(
			&updated, updated.Version, effective, changeKind, reason, principalID, evidenceRefs, "")); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE chart_of_accounts SET status = $1, version = $2
			WHERE tenant_id = $3 AND account_code = $4 AND version = $5
		`, updated.Status, updated.Version, tenantID, accountCode, cur.Version)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrAccountVersionConflict
		}
		out = &updated
		return s.enqueueAccountEvent(ctx, tx, strings.ToLower(changeKind), tenantID, cur.AccountID, principalID, map[string]any{
			"account_code": accountCode, "reason": reason,
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PgStore) ActivateAccount(ctx context.Context, tenantID, accountCode string, expectedVersion int64, effectiveFrom time.Time, reason string, evidenceRefs []string, principalID string) (*domain.Account, error) {
	return s.changeAccountStatus(ctx, tenantID, accountCode, "ACTIVE", "ACTIVATED", expectedVersion, effectiveFrom, reason, evidenceRefs, principalID)
}

// ReparentAccount moves an account under a different parent in the chart
// hierarchy. It appends a version and advances the head; it never touches
// journal lines, ledger entries or balances, because those are keyed by
// account_code and the account keeps its code. A reader that summarises by
// parent must use the version history to know which parent applied when.
//
// Three guards are enforced under the row lock:
//   - expected_version, when supplied, must match the head;
//   - the new parent must exist in this tenant's chart and must not be the
//     account itself or one of its descendants (a cycle would make the
//     hierarchy un-walkable);
//   - the effective date cannot precede the currently effective version and
//     cannot be before today's UTC date. The spec blocks backdating a
//     hierarchy change across a closed period; this chart has no legal entity
//     or book on which to ask a close service which periods are open, so the
//     conservative interpretation is to refuse backdating outright.
//
// idempotencyKey is the caller's Idempotency-Key. A key already recorded for
// this command and account replays the account as it now stands and appends
// nothing; a key recorded for a different command or account is a conflict;
// an unrecorded key runs the move and is recorded in the same transaction.
// The second return value is true when the call replayed.
//
// When the account being moved, or the parent it is moving under, is a
// control account, this does not move it: it records a pending
// domain.AccountChangeApproval instead (the returned account is unchanged)
// and a different principal must call ApproveAccountChange — ACC-01's SoD
// line, "Creator cannot approve material control-account or hierarchy
// change" (SPEC_DEVIATIONS A4/B16). Reparenting between two ordinary,
// non-control accounts is completely unaffected by this gate.
func (s *PgStore) ReparentAccount(
	ctx context.Context,
	tenantID, accountCode, idempotencyKey string,
	parentAccountID *string,
	expectedVersion int64,
	effectiveFrom time.Time,
	reason string,
	evidenceRefs []string,
	sourcePolicyRef string,
	principalID string,
) (*domain.Account, *domain.AccountChangeApproval, bool, error) {
	var out *domain.Account
	var pending *domain.AccountChangeApproval
	replay := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		claimed, claimedOK, err := lookupCommandIdempotency(ctx, tx, tenantID, idempotencyKey)
		if err != nil {
			return err
		}
		if claimedOK {
			if claimed.Command != commandReparentAccount || claimed.AccountCode != accountCode {
				return fmt.Errorf("%w: key was claimed by %s on %s",
					domain.ErrIdempotencyKeyConflict, claimed.Command, claimed.AccountCode)
			}
			replay = true
			replayed, err := readAccountForReplay(ctx, tx, tenantID, accountCode)
			if err != nil {
				return err
			}
			out = replayed
			return nil
		}

		cur, err := accountForUpdate(ctx, tx, tenantID, accountCode)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrAccountNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		if expectedVersion > 0 && cur.Version != expectedVersion {
			return domain.ErrAccountVersionConflict
		}

		parentIsControl := false
		if parentAccountID != nil {
			if *parentAccountID == cur.AccountID {
				return domain.ErrAccountHierarchyCycle
			}
			var parentExists bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS(SELECT 1 FROM chart_of_accounts WHERE tenant_id = $1 AND account_id = $2),
				       COALESCE((SELECT is_control_account FROM chart_of_accounts WHERE tenant_id = $1 AND account_id = $2), FALSE)
			`, tenantID, *parentAccountID).Scan(&parentExists, &parentIsControl); err != nil {
				return mapPgError(err)
			}
			if !parentExists {
				return domain.ErrParentAccountNotFound
			}

			var createsCycle bool
			if err := tx.QueryRow(ctx, `
				WITH RECURSIVE ancestors AS (
					SELECT account_id, parent_account_id FROM chart_of_accounts
					WHERE tenant_id = $1 AND account_id = $2
					UNION ALL
					SELECT c.account_id, c.parent_account_id
					FROM chart_of_accounts c
					JOIN ancestors a ON c.account_id = a.parent_account_id
					WHERE c.tenant_id = $1
				)
				SELECT EXISTS(SELECT 1 FROM ancestors WHERE account_id = $3)
			`, tenantID, *parentAccountID, cur.AccountID).Scan(&createsCycle); err != nil {
				return mapPgError(err)
			}
			if createsCycle {
				return domain.ErrAccountHierarchyCycle
			}
		}

		sameParent := (cur.ParentAccountID == nil && parentAccountID == nil) ||
			(cur.ParentAccountID != nil && parentAccountID != nil && *cur.ParentAccountID == *parentAccountID)
		if sameParent {
			out = cur
			return nil
		}

		effective := effectiveFrom
		if effective.IsZero() {
			effective = time.Now().UTC()
		}
		todayUTC := time.Now().UTC().Truncate(24 * time.Hour)
		if effective.Before(todayUTC) {
			return domain.ErrAccountHierarchyBackdated
		}
		currentEffectiveFrom, err := currentAccountVersionEffectiveFrom(ctx, tx, tenantID, cur.AccountID)
		if errors.Is(err, pgx.ErrNoRows) {
			currentEffectiveFrom = cur.CreatedAt
		} else if err != nil {
			return mapPgError(err)
		}
		if effective.Before(currentEffectiveFrom) {
			return domain.ErrAccountEffectiveDate
		}

		// Same gate as AmendAccountVersion, extended the same way: reparenting
		// an account already classified IsIntercompanyAccount is a material
		// hierarchy change for the same reason a control account's reparent
		// is — it changes where that account sits without touching the flag
		// itself, so it belongs here, not folded into "flag is changing"
		// (reparent never changes the flag).
		if cur.IsControlAccount || parentIsControl || cur.IsIntercompanyAccount {
			if strings.TrimSpace(reason) == "" {
				return domain.ErrAccountChangeReasonRequired
			}
			change := &domain.AccountChangeApproval{
				ChangeID:              uuid.NewString(),
				TenantID:              tenantID,
				AccountID:             cur.AccountID,
				AccountCode:           accountCode,
				ChangeKind:            domain.AccountChangeKindReparented,
				ExpectedVersion:       cur.Version,
				NewParentAccountID:    parentAccountID,
				EffectiveFrom:         effective,
				Reason:                reason,
				EvidenceRefs:          evidenceRefs,
				SourcePolicyRef:       sourcePolicyRef,
				Status:                domain.AccountChangeStatusPending,
				ProposedAt:            time.Now().UTC(),
				ProposedByPrincipalID: principalID,
			}
			if err := insertAccountChangeApproval(ctx, tx, change); err != nil {
				return err
			}
			if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandReparentAccount, accountCode); err != nil {
				return err
			}
			out = cur
			pending = change
			return nil
		}

		updated := *cur
		updated.ParentAccountID = parentAccountID
		updated.Version = cur.Version + 1
		if err := closeCurrentAccountVersion(ctx, tx, tenantID, cur.AccountID, effective); err != nil {
			return err
		}
		if err := insertAccountVersion(ctx, tx, accountVersionFromAccount(
			&updated, updated.Version, effective, "REPARENTED", reason, principalID, evidenceRefs, sourcePolicyRef)); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			UPDATE chart_of_accounts SET parent_account_id = $1, version = $2
			WHERE tenant_id = $3 AND account_code = $4 AND version = $5
		`, updated.ParentAccountID, updated.Version, tenantID, accountCode, cur.Version)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrAccountVersionConflict
		}
		if err := recordCommandIdempotency(ctx, tx, tenantID, idempotencyKey, commandReparentAccount, accountCode); err != nil {
			return err
		}
		out = &updated
		return s.enqueueAccountEvent(ctx, tx, "hierarchy-changed", tenantID, cur.AccountID, principalID, map[string]any{
			"account_code": accountCode, "new_parent_account_id": parentAccountID, "reason": reason,
		})
	})
	if err != nil {
		return nil, nil, false, err
	}
	return out, pending, replay, nil
}

func (s *PgStore) DeactivateAccount(ctx context.Context, tenantID, accountCode string, expectedVersion int64, effectiveFrom time.Time, reason string, evidenceRefs []string, principalID string) (*domain.Account, error) {
	return s.changeAccountStatus(ctx, tenantID, accountCode, "INACTIVE", "DEACTIVATED", expectedVersion, effectiveFrom, reason, evidenceRefs, principalID)
}

// ── ACC-04 (Posting Engine) ───────────────────────────────────────────────────

const postingExecutionColumns = `
	execution_id, tenant_id, legal_entity_id, kind, source_event_id, idempotency_key,
	status, journal_id, calculation_trace::text, failure_reason, correlation_id,
	created_at, created_by_principal_id, committed_at, request_payload::text`

func scanPostingExecution(row pgx.Row) (*domain.PostingExecution, error) {
	var e domain.PostingExecution
	var payload *string
	if err := row.Scan(
		&e.ExecutionID, &e.TenantID, &e.LegalEntityID, &e.Kind, &e.SourceEventID, &e.IdempotencyKey,
		&e.Status, &e.JournalID, &e.CalculationTrace, &e.FailureReason, &e.CorrelationID,
		&e.CreatedAt, &e.CreatedByPrincipalID, &e.CommittedAt, &payload,
	); err != nil {
		return nil, err
	}
	if payload != nil {
		e.RequestPayload = []byte(*payload)
	}
	return &e, nil
}

// CreatePostingExecution inserts a new execution in SUBMITTED status.
// Idempotent on the migration's own UNIQUE(tenant_id, source_event_id)
// partial index — a replayed PostAccountingEvent for the same
// source_event_id is caught by GetPostingExecutionBySource before this is
// ever called, so this method itself simply fails loudly (mapPgError) on
// the rare race where two concurrent callers both lost that check.
func (s *PgStore) CreatePostingExecution(ctx context.Context, e *domain.PostingExecution) error {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return domain.ErrIdentityMissing
	}
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// NULL rather than an empty document when nothing was captured, so
		// "no request to replay" is unambiguous.
		var payload any
		if len(e.RequestPayload) > 0 {
			payload = string(e.RequestPayload)
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO posting_executions (
				execution_id, tenant_id, legal_entity_id, kind, source_event_id, idempotency_key,
				status, calculation_trace, correlation_id, created_at, created_by_principal_id,
				request_payload
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, $11, $12::jsonb)
		`, e.ExecutionID, tenantID, e.LegalEntityID, e.Kind, e.SourceEventID, e.IdempotencyKey,
			e.Status, e.CalculationTrace, e.CorrelationID, e.CreatedAt, e.CreatedByPrincipalID,
			payload)
		return mapPgError(err)
	})
}

func (s *PgStore) GetPostingExecution(ctx context.Context, tenantID, executionID string) (*domain.PostingExecution, error) {
	var e *domain.PostingExecution
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+postingExecutionColumns+` FROM posting_executions WHERE tenant_id = $1 AND execution_id = $2`, tenantID, executionID)
		var err error
		e, err = scanPostingExecution(row)
		return mapPgError(err)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPostingExecutionNotFound
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}

// GetPostingExecutionBySource is ACC-04's own idempotency check — the
// spec's own negative path, "Duplicate source event," relies on this
// returning the PRIOR execution rather than a caller creating a second
// one for the same source_event_id.
func (s *PgStore) GetPostingExecutionBySource(ctx context.Context, tenantID, sourceEventID string) (*domain.PostingExecution, error) {
	var e *domain.PostingExecution
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+postingExecutionColumns+` FROM posting_executions WHERE tenant_id = $1 AND source_event_id = $2`, tenantID, sourceEventID)
		var err error
		e, err = scanPostingExecution(row)
		return mapPgError(err)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrPostingExecutionNotFound
	}
	if err != nil {
		return nil, err
	}
	return e, nil
}

// MarkPostingExecutionCommitted records the terminal success outcome —
// the journal this execution produced. No fromStatus guard: this is
// always the one terminal write a given execution makes, called exactly
// once per successful attempt (initial or reprocessed).
// ReprocessClaimTimeout is how long a reprocess claim (status VALIDATING)
// holds before another reprocess may take it over. Far longer than one replay
// takes; it exists only so a claim abandoned by a crashed process does not
// strand the execution in VALIDATING for ever.
const ReprocessClaimTimeout = 15 * time.Minute

// ClaimPostingExecutionForReprocess moves a FAILED or QUARANTINED execution
// to VALIDATING in one conditional UPDATE, so of two concurrent reprocesses
// exactly one proceeds — without it both could replay the request and post
// the same source fact twice. Also takes over a VALIDATING claim older than
// ReprocessClaimTimeout. Reports false when the execution is in neither state.
func (s *PgStore) ClaimPostingExecutionForReprocess(ctx context.Context, tenantID, executionID string, now time.Time) (bool, error) {
	var claimed bool
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE posting_executions
			   SET status = 'VALIDATING', reprocess_claimed_at = $3
			 WHERE tenant_id = $1 AND execution_id = $2
			   AND (status IN ('FAILED', 'QUARANTINED')
			        OR (status = 'VALIDATING' AND reprocess_claimed_at IS NOT NULL
			            AND reprocess_claimed_at < $4))`,
			tenantID, executionID, now, now.Add(-ReprocessClaimTimeout))
		claimed = tag.RowsAffected() == 1
		return mapPgError(err)
	})
	return claimed, err
}

// SetPostingExecutionTrace replaces an execution's calculation trace. A replay
// re-resolves account mappings (the failure was often a missing one, since
// fixed), and ExplainPosting must show the resolution that actually posted.
func (s *PgStore) SetPostingExecutionTrace(ctx context.Context, tenantID, executionID, trace string) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE posting_executions SET calculation_trace = $3::jsonb
			 WHERE tenant_id = $1 AND execution_id = $2`, tenantID, executionID, trace)
		return mapPgError(err)
	})
}

// FindJournalIDsBySourceEvent lists journals that carry sourceEventID.
//
// The double-posting guard for a replay: journal_headers has no uniqueness on
// source_event_id, so if the failed attempt's journal write did in fact commit
// (an acknowledgement lost after commit), replaying blindly would post the
// same fact twice. The replay adopts a single existing journal instead.
func (s *PgStore) FindJournalIDsBySourceEvent(ctx context.Context, tenantID, sourceEventID string) ([]string, error) {
	var ids []string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT journal_id::text FROM journal_headers
			 WHERE tenant_id = $1 AND source_event_id = $2
			 ORDER BY created_at`, tenantID, sourceEventID)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

func (s *PgStore) MarkPostingExecutionCommitted(ctx context.Context, tenantID, executionID, journalID string, committedAt time.Time) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE posting_executions SET status = $1, journal_id = $2, committed_at = $3, failure_reason = NULL
			WHERE tenant_id = $4 AND execution_id = $5
		`, domain.PostingExecutionStatusCommitted, journalID, committedAt, tenantID, executionID)
		return mapPgError(err)
	})
}

// MarkPostingExecutionFailed records a failed or quarantined outcome —
// never left silently in an intermediate status, per the spec's own
// state model ("no partial committed state").
func (s *PgStore) MarkPostingExecutionFailed(ctx context.Context, tenantID, executionID, status, reason string) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			UPDATE posting_executions SET status = $1, failure_reason = $2
			WHERE tenant_id = $3 AND execution_id = $4
		`, status, reason, tenantID, executionID)
		return mapPgError(err)
	})
}

// ── ACC-03 (Journal Entry: proposal/approval lifecycle) ──────────────────────

// SubmitJournalForApproval moves DRAFT -> PENDING_APPROVAL, stamping who
// submitted it and when.
func (s *PgStore) SubmitJournalForApproval(ctx context.Context, tenantID, journalID, principalID string) error {
	return s.transitionApproval(ctx, tenantID, journalID,
		domain.ApprovalStatusDraft, domain.ApprovalStatusPendingApproval,
		"submitted_by_principal_id", "submitted_at", principalID, "proposed", map[string]any{"submitted_by": principalID})
}

// ApproveJournal moves PENDING_APPROVAL -> APPROVED, recording the
// spec's own named evidence — a permanent fingerprint of exactly what
// content was approved (see migration 000010's doc comment).
func (s *PgStore) ApproveJournal(ctx context.Context, tenantID, journalID, principalID, fingerprint string) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var entity, correlation string
		err := tx.QueryRow(ctx, `
			UPDATE journal_headers
			SET approval_status = $1, approved_by_principal_id = $2, approved_at = $3, approval_fingerprint = $4
			WHERE journal_id = $5 AND approval_status = $6 AND tenant_id = $7
			RETURNING legal_entity_id::text, correlation_id
		`, string(domain.ApprovalStatusApproved), principalID, time.Now().UTC(), fingerprint,
			journalID, string(domain.ApprovalStatusPendingApproval), tenantID).Scan(&entity, &correlation)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidApprovalTransition
		}
		if err != nil {
			return mapPgError(err)
		}
		return s.enqueueJournalEvent(ctx, tx, "approved", tenantID, entity, journalID, principalID, correlation,
			map[string]any{"journal_id": journalID, "approved_by": principalID, "approval_fingerprint": fingerprint})
	})
}

// RejectJournal moves PENDING_APPROVAL -> REJECTED, a terminal state —
// "rejected/cancelled before posting," per the spec's own state model.
func (s *PgStore) RejectJournal(ctx context.Context, tenantID, journalID, principalID, reason string) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var entity, correlation string
		err := tx.QueryRow(ctx, `
			UPDATE journal_headers
			SET approval_status = $1, rejected_by_principal_id = $2, rejected_at = $3, rejection_reason = $4
			WHERE journal_id = $5 AND approval_status = $6 AND tenant_id = $7
			RETURNING legal_entity_id::text, correlation_id
		`, string(domain.ApprovalStatusRejected), principalID, time.Now().UTC(), reason,
			journalID, string(domain.ApprovalStatusPendingApproval), tenantID).Scan(&entity, &correlation)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidApprovalTransition
		}
		if err != nil {
			return mapPgError(err)
		}
		return s.enqueueJournalEvent(ctx, tx, "rejected", tenantID, entity, journalID, principalID, correlation,
			map[string]any{"journal_id": journalID, "rejected_by": principalID, "reason": reason})
	})
}

// RequestJournalPosting moves APPROVED -> POSTING_REQUESTED — the
// handoff signal to ACC-04: only a POSTING_REQUESTED journal is eligible
// for PostApprovedJournal to actually commit.
func (s *PgStore) RequestJournalPosting(ctx context.Context, tenantID, journalID, principalID string) error {
	return s.transitionApproval(ctx, tenantID, journalID,
		domain.ApprovalStatusApproved, domain.ApprovalStatusPostingRequested,
		"posting_requested_by_principal_id", "posting_requested_at", principalID, "", nil)
}

// MarkJournalPosted moves POSTING_REQUESTED -> POSTED — called by ACC-04's
// own PostApprovedJournal once it actually finalizes the journal, closing
// the loop between the two capabilities. No actor/timestamp columns of
// its own: PostedByPrincipalID/PostedAt (JournalStatus's own fields,
// already stamped by TransitionJournal) already answer who/when.
func (s *PgStore) MarkJournalPosted(ctx context.Context, tenantID, journalID string) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE journal_headers SET approval_status = $1
			WHERE journal_id = $2 AND approval_status = $3 AND tenant_id = $4
		`, string(domain.ApprovalStatusPosted), journalID, string(domain.ApprovalStatusPostingRequested), tenantID)
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInvalidApprovalTransition
		}
		return nil
	})
}

// transitionApproval is the shared guarded UPDATE every simple
// ApprovalStatus move uses — mirrors TransitionJournal's own pattern. A non-empty fact is the lifecycle event the move raises,
// written in the same transaction (standard §33).
func (s *PgStore) transitionApproval(ctx context.Context, tenantID, journalID string, from, to domain.ApprovalStatus, actorColumn, timeColumn, principalID, fact string, data map[string]any) error {
	query := fmt.Sprintf(`
		UPDATE journal_headers
		SET approval_status = $1, %s = $2, %s = $3
		WHERE journal_id = $4 AND approval_status = $5 AND tenant_id = $6
		RETURNING legal_entity_id::text, correlation_id
	`, actorColumn, timeColumn)
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var entity, correlation string
		err := tx.QueryRow(ctx, query, string(to), principalID, time.Now().UTC(), journalID, string(from), tenantID).Scan(&entity, &correlation)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidApprovalTransition
		}
		if err != nil {
			return mapPgError(err)
		}
		if fact == "" {
			return nil
		}
		d := map[string]any{"journal_id": journalID}
		for k, v := range data {
			d[k] = v
		}
		return s.enqueueJournalEvent(ctx, tx, fact, tenantID, entity, journalID, principalID, correlation, d)
	})
}

// AmendDraftJournal replaces a journal's editable header fields and every
// line, in one transaction. Only succeeds from DRAFT or PENDING_APPROVAL
// (enforced by the WHERE clause, not just the handler) — the spec's own
// negative paths #2 ("journal changed after approval") and #4 ("attempt
// edit after posting") are satisfied by there being no other status this
// UPDATE ever matches. Amending a PENDING_APPROVAL journal always resets
// it to DRAFT (see ValidApprovalTransitions's own doc comment) —
// withdrawing a stale approval request rather than leaving one pending
// against content an approver never actually saw.
func (s *PgStore) AmendDraftJournal(ctx context.Context, tenantID, journalID string, h *domain.JournalHeader, lines []domain.JournalLine) error {
	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE journal_headers
			SET description = $1, journal_type = $2, transaction_date = $3, posting_date = $4,
			    currency_code = $5, book_id = $6, reporting_basis = $7, evidence_refs = $8,
			    approval_status = $9
			WHERE journal_id = $10 AND tenant_id = $11 AND approval_status IN ($12, $13)
		`, h.Description, h.JournalType, h.TransactionDate, h.PostingDate,
			h.CurrencyCode, h.BookID, h.ReportingBasis, h.EvidenceRefs,
			string(domain.ApprovalStatusDraft),
			journalID, tenantID, string(domain.ApprovalStatusDraft), string(domain.ApprovalStatusPendingApproval))
		if err != nil {
			return mapPgError(err)
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInvalidApprovalTransition
		}

		if _, err := tx.Exec(ctx, `DELETE FROM journal_lines WHERE journal_id = $1 AND tenant_id = $2`, journalID, tenantID); err != nil {
			return mapPgError(err)
		}
		for i := range lines {
			lines[i].JournalLineID = uuid.NewString()
			lines[i].JournalID = journalID
			lines[i].LineNumber = i + 1
			if _, err := tx.Exec(ctx, `
				INSERT INTO journal_lines (
					journal_line_id, journal_id, tenant_id, line_number,
					account_code, debit_amount, credit_amount, description,
					tax_code, tax_logic_snapshot_id, dimensions
				) VALUES ($1, $2, $3, $4, $5, $6::numeric, $7::numeric, $8, $9, $10, $11)
			`, lines[i].JournalLineID, journalID, tenantID, lines[i].LineNumber,
				lines[i].AccountCode, lines[i].DebitAmount.String(), lines[i].CreditAmount.String(), lines[i].Description,
				lines[i].TaxCode, lines[i].TaxLogicSnapshotID, lines[i].Dimensions); err != nil {
				return mapPgError(err)
			}
		}
		return nil
	})
}
