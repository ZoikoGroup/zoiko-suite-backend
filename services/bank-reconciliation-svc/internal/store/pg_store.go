// Package store provides the PostgreSQL implementation of
// bank-reconciliation-svc's persistence layer.
//
// Every write is wrapped in withRLS, which sets app.tenant_id on the
// transaction — the Row-Level Security policy is real and correctly written.
// But every method ALSO filters explicitly by tenant_id in its own SQL,
// rather than relying on RLS alone: this pool connects as a Postgres
// superuser (DB_USER=postgres, same as every other service in this
// platform), and Postgres superusers unconditionally bypass Row-Level
// Security regardless of policy. This was found via genuine CI failures in
// general-ledger-svc and tenant-entity-registry-svc, so this service is
// built with the explicit filter from day one rather than discovering the
// same gap a third time.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
	"zoiko.io/bank-reconciliation-svc/internal/tolerance"
	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
)

type PgStore struct {
	pool *pgxpool.Pool
	log  *zap.Logger

	// eventRegion is the residencyregion stamped on every reconciliation
	// event. Empty means no region was configured, and every event-emitting
	// write then fails (envelope.New refuses it) rather than emitting an
	// event with a guessed region.
	eventRegion string

	// BR-04a: the governed-tolerance source a rule set that references one is
	// pinned against, and the service identity automatic matches are
	// recorded under (never supplied by a caller). Empty/nil fail closed.
	toleranceResolver tolerance.Resolver
	engineIdentity    string

	// BR-13 D1: when true a certification must carry the protected fingerprint (428 otherwise). Off by default until
	// Finance Controls confirms the field schema; a fingerprint that IS supplied is always verified.
	requireFingerprint bool

	// BR-17h D3: when true a CERTIFIED run can no longer be superseded through the plain reperform route; it needs a
	// governed request (request, independent approval, period authorization, execution).
	governedSupersede bool

	// BR-17i D6.2: when true the legacy statement completion takes the account-day lock and refuses an account-day that
	// has a live reconciliation run, so one day can never carry both a run certificate and a legacy one.
	legacyCompleteGuard bool
	// archiveLookup makes an old-key retry consult command_idempotency_archive when the hot row is missing (D7).
	archiveLookup bool
	// requirePredecessorChain (D2.2): certification refuses a run that carries an item across a day that has a statement or run but no certified run.
	requirePredecessorChain bool

	// BR-17c: how long a run-level or item operation waits for the account lock (0 = the default).
	lockWait time.Duration
}

// Option configures a PgStore.
type Option func(*PgStore)

// WithToleranceResolver sets where a pinned rule set's governed tolerance is
// resolved (financial-control-svc).
func WithToleranceResolver(r tolerance.Resolver) Option {
	return func(s *PgStore) { s.toleranceResolver = r }
}

// WithEngineIdentity sets the authenticated service identity the matching
// engine acts as. It is the executed_by of every automatic match, and a
// principal that may never certify a run.
func WithEngineIdentity(id string) Option {
	return func(s *PgStore) { s.engineIdentity = id }
}

// WithRequireCertificationFingerprint makes the protected fingerprint mandatory on certify.
func WithRequireCertificationFingerprint(required bool) Option {
	return func(s *PgStore) { s.requireFingerprint = required }
}

// WithGovernedSupersession turns the D3 governed-supersession rules on in the store.
func WithGovernedSupersession(on bool) Option {
	return func(s *PgStore) { s.governedSupersede = on }
}

// WithPredecessorChain turns the D2.2 completeness check on in the store.
func WithPredecessorChain(on bool) Option {
	return func(s *PgStore) { s.requirePredecessorChain = on }
}

// WithLegacyCompletionGuard makes the legacy statement completion refuse an account-day that has a live run.
func WithIdempotencyArchiveLookup(on bool) Option {
	return func(s *PgStore) { s.archiveLookup = on }
}

func WithLegacyCompletionGuard(on bool) Option {
	return func(s *PgStore) { s.legacyCompleteGuard = on }
}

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

// enqueueReconciliationEvent writes one BNK-05 lifecycle event to the
// transactional outbox inside tx, the transaction that made the change it
// reports (ZS-EVENT-001 S:6). Replaces internal/events.Publisher's direct,
// post-commit Kafka write for this fact.
//
// fact is the past-tense lifecycle fact (e.g. "matched", "run.certified").
// The canonical type is com.zoikosuite.banking.reconciliation.<fact>; the
// pre-standard "reconciliation.<fact>" is kept as the legacy event_type so
// nothing filtering on the old name breaks.
func (s *PgStore) enqueueReconciliationEvent(ctx context.Context, tx pgx.Tx, fact, legacyType, tenantID, legalEntityID, aggregateID, actorID, correlationID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.banking.reconciliation." + fact,
		LegacyType:      legacyType,
		Service:         "bank-reconciliation-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "reconciliation",
		AggregateID:     aggregateID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		// Bank reconciliation facts are financial records of a tenant's
		// books.
		Classification: envelope.Confidential,
		Data:           data,
	})
	if err != nil {
		return fmt.Errorf("build reconciliation.%s event: %w", fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue reconciliation.%s event: %w", fact, err)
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

// mapPgError translates driver-level errors that are really caller mistakes
// into domain errors, so they can be answered 400 instead of 503.
//
// 22P02 is an invalid text representation (a malformed UUID), 22007/22008 an
// invalid datetime, 22001 a string longer than the column allows. Without
// this every one of them reached the handler as an opaque error and was
// reported as "store unavailable" — telling the caller the database is down
// when the database is fine and the request was wrong. The same defect was
// found in accounts-payable, purchase-request, purchase-order,
// evidence-requirements, general-ledger and financial-close.
func mapPgError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "22P02", "22007", "22008", "22001":
			return domain.ErrInvalidIdentifier
		case "55P03":
			// BR-17c: lock_not_available: the account lock timed out, or migration 000029's trigger found it
			// held by a certification. Always retryable.
			return domain.ErrReconciliationBusy
		case "23505":
			// BR-03a: migration 000024's exclusivity indexes. Two concurrent
			// claims of one counterpart (or of one line) serialise here.
			switch pgErr.ConstraintName {
			case "uq_bank_match_ref_active":
				return domain.ErrCounterpartAlreadyMatched
			case "uq_bank_match_line_active":
				return domain.ErrInvalidTransition
			// BR-04a: migration 000025.
			// BR-17b: migration 000027's one-live-run index.
			case "uq_reconciliation_runs_live":
				return domain.ErrRunAlreadyExists
			case "uq_matching_rule_sets_name":
				return domain.ErrMatchingRuleSetExists
			case "uq_matching_rule_versions_number":
				return domain.ErrMatchingRuleVersionConflict
			case "reconciliation_run_matching_pins_pkey":
				return domain.ErrRunMatchingRulesPinned
			}
		case "23514":
			// BR-17a: migration 000026's certified-evidence guard (any writer, including raw SQL).
			if pgErr.ConstraintName == "certified_evidence_immutable" {
				return domain.ErrCertifiedEvidenceImmutable
			}
			// BR-17g: migration 000028's guards.
			switch pgErr.ConstraintName {
			case "stale_automatic_proposal":
				return domain.ErrStaleProposal
			case "run_policy_frozen":
				return domain.ErrRunPolicyFrozen
			case "evidence_insert_guard":
				// BR-17d: migration 000030. Never a caller mistake; the service itself takes the locks.
				return domain.ErrEvidenceInsertGuard
			}
			// BR-04a: migration 000025's triggers raise check_violation with a stable marker.
			switch {
			case strings.Contains(pgErr.Message, "matching_rule_backdated"):
				return domain.ErrMatchingRuleBackdated
			case pgErr.ConstraintName == "matching_rule_versions_maker_checker":
				return domain.ErrMatchingRuleSelfApproval
			case strings.Contains(pgErr.Message, "only be pinned to a DRAFT run"):
				return domain.ErrRunNotPinnable
			}
			// BR-11a: migration 000021's account-to-entity guard.
			switch pgErr.ConstraintName {
			case "bank_account_entity_scope":
				return domain.ErrEntityScopeMismatch
			case "bank_account_scope_conflict":
				return domain.ErrBankAccountScopeConflict
			}
		}
	}
	return err
}

func tenantFromCtxOrFallback(ctx context.Context, fallback string) string {
	if t := svcmiddleware.TenantFromContext(ctx); t != "" {
		return t
	}
	return fallback
}

// selectColumns and scanLine are kept adjacent and in the same order on
// purpose: they are one list split in two, and a column added to one but not
// the other is a scan error at runtime rather than a compile error.
const selectColumns = `
	statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
	amount, currency_code, bank_reference, status,
	matched_journal_id, matched_transaction_id, matched_by_principal_id, matched_at,
	exception_reason, flagged_by_principal_id, flagged_at,
	gl_cash_account_code, correlation_id, created_at,
	proposed_journal_id, proposed_transaction_id, proposed_by_principal_id, proposed_at, version
`

func scanLine(row interface{ Scan(...any) error }, l *domain.StatementLine) error {
	var status string
	if err := row.Scan(
		&l.StatementLineID, &l.TenantID, &l.LegalEntityID, &l.BankAccountID, &l.StatementDate,
		&l.Amount, &l.CurrencyCode, &l.BankReference, &status,
		&l.MatchedJournalID, &l.MatchedTransactionID, &l.MatchedByPrincipalID, &l.MatchedAt,
		&l.ExceptionReason, &l.FlaggedByPrincipalID, &l.FlaggedAt,
		&l.GLCashAccountCode, &l.CorrelationID, &l.CreatedAt,
		&l.ProposedJournalID, &l.ProposedTransactionID, &l.ProposedByPrincipalID, &l.ProposedAt, &l.Version,
	); err != nil {
		return err
	}
	l.Status = domain.StatementLineStatus(status)
	return nil
}

// CreateStatementLine inserts an ingested bank statement line in UNMATCHED status.
// CreateStatementLine inserts an ingested bank statement line in UNMATCHED
// status.
//
// Idempotent on (tenant_id, correlation_id): a retried call (e.g. a client
// timeout on a POST that actually succeeded server-side) hits the partial
// unique index added in 000002 and resolves to the ORIGINAL line — mutating
// *l in place to reflect it — rather than creating a duplicate. Returns
// created=false when the row already existed.
// The tenant the row is written under is the one resolved here, and the SAME
// value is used for the RLS scope, the tenant_id column, and the idempotency
// lookup. It used to be resolved twice: withRLS got the context's verified
// tenant while the INSERT wrote l.TenantID, which the handler took straight
// from the request body. Because this pool connects as a superuser, RLS does
// not stop the mismatch — so a caller could set the header to its own tenant
// and the body to somebody else's and land a row in a register it has no
// rights to. One value, used everywhere, is the fix.
func (s *PgStore) CreateStatementLine(ctx context.Context, l *domain.StatementLine, actorID string) (created bool, err error) {
	tenantID := tenantFromCtxOrFallback(ctx, l.TenantID)
	l.TenantID = tenantID

	err = s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		now := time.Now().UTC()
		tag, err := tx.Exec(ctx, `
			INSERT INTO statement_lines (
				statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
				amount, currency_code, bank_reference, status, gl_cash_account_code,
				correlation_id, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)
			ON CONFLICT (tenant_id, correlation_id) WHERE correlation_id != '' DO NOTHING
		`, l.StatementLineID, tenantID, l.LegalEntityID, l.BankAccountID, l.StatementDate,
			l.Amount, l.CurrencyCode, l.BankReference, string(l.Status), l.GLCashAccountCode,
			l.CorrelationID, now)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// Replay of a prior request with this correlation_id. Re-read the
			// stored row in full — including statement_line_id, which the
			// handler had already generated a fresh uuid for. Returning that
			// unstored id would hand the caller an identifier that 404s on
			// every subsequent call.
			row := tx.QueryRow(ctx, `SELECT `+selectColumns+`
				FROM statement_lines WHERE tenant_id = $1 AND correlation_id = $2
			`, tenantID, l.CorrelationID)
			if err := scanLine(row, l); err != nil {
				return err
			}
			created = false
			return nil
		}
		l.CreatedAt = now
		l.Version = 1
		created = true
		return s.enqueueReconciliationEvent(ctx, tx, "ingested", "statement.ingested",
			tenantID, l.LegalEntityID, l.StatementLineID, actorID, l.CorrelationID, map[string]any{
				"statement_line_id": l.StatementLineID,
				"tenant_id":         tenantID,
				"legal_entity_id":   l.LegalEntityID,
				"bank_account_id":   l.BankAccountID,
				"amount":            l.Amount,
			})
	}, func() (int, any) { return createdStatus(created), l })
	return created, mapPgError(err)
}

// GetStatementLine returns (nil, nil) if not found — including when the
// caller's tenant scope doesn't match the line's tenant (explicit filter,
// not RLS-only — see package doc).
//
// A request carrying NO verified tenant scope is an error, not an absence.
// It used to return (nil, nil) too, so the handler answered 404
// statement_line_not_found — telling a caller who had never been scoped that
// the row does not exist, which is both wrong and quietly reassuring.
func (s *PgStore) GetStatementLine(ctx context.Context, statementLineID string) (*domain.StatementLine, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrTenantScopeMissing
	}

	var l domain.StatementLine
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+selectColumns+`
			FROM statement_lines WHERE statement_line_id = $1 AND tenant_id = $2
		`, statementLineID, tenantID)
		if err := scanLine(row, &l); err != nil {
			return err
		}
		return attachMatchedJournalIDs(ctx, tx, &l)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, mapPgError(err)
	}
	return &l, nil
}

// loadMatchedJournalIDs returns every journal_id recorded against
// statementLineID in statement_line_matched_journals (A2b part 2's
// many-to-one path), in a deterministic order — nil when there are none, so
// a single-journal or canonical match leaves the slice unset rather than an
// empty non-nil one.
func loadMatchedJournalIDs(ctx context.Context, tx pgx.Tx, statementLineID string) ([]string, error) {
	// The line's many-to-one allocation (A2b part 2), plus (BR-03b1) the
	// journals of the live multi-line group it belongs to: every member line
	// reports the journals its group claims. Single-line groups add nothing
	// here, so existing responses are unchanged.
	rows, err := tx.Query(ctx, `
		SELECT journal_id::text AS jid FROM statement_line_matched_journals WHERE statement_line_id = $1
		UNION
		SELECT bk.ref_id
		FROM bank_match_group_bank_items bi
		JOIN bank_match_group_book_items bk ON bk.match_group_id = bi.match_group_id AND bk.active AND bk.ref_type = 'JOURNAL'
		WHERE bi.statement_line_id = $1 AND bi.active
		  AND (SELECT COUNT(*) FROM bank_match_group_bank_items x WHERE x.match_group_id = bi.match_group_id) > 1
		ORDER BY 1`, statementLineID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// attachMatchedJournalIDs loads l's many-to-one allocation, if any, into
// ProposedJournalIDs (while PENDING_CONFIRMATION) or MatchedJournalIDs
// (once MATCHED) — the same phase distinction the scalar
// proposed_journal_id/matched_journal_id columns already carry.
func attachMatchedJournalIDs(ctx context.Context, tx pgx.Tx, l *domain.StatementLine) error {
	ids, err := loadMatchedJournalIDs(ctx, tx, l.StatementLineID)
	if err != nil {
		return err
	}
	switch l.Status {
	case domain.StatementLineStatusPendingConfirmation:
		l.ProposedJournalIDs = ids
	case domain.StatementLineStatusMatched:
		l.MatchedJournalIDs = ids
	}
	return nil
}

// ListStatementLines returns statement lines matching the given filter.
//
// filter.TenantID must be the caller's VERIFIED scope — the handler no longer
// reads it from ?tenant_id. The explicit tenant filter this package's doc
// comment is careful about was, until now, filtering by a value the caller
// supplied, so ?tenant_id=<somebody else> returned their entire bank
// register: every amount, bank reference and reconciliation state.
//
// The result is always non-nil so an empty register encodes as [] and not
// JSON null, and the page is bounded — see domain.DefaultListLimit.
func (s *PgStore) ListStatementLines(ctx context.Context, filter domain.ListStatementLinesFilter) ([]domain.StatementLine, error) {
	if filter.TenantID == "" {
		return nil, domain.ErrTenantScopeMissing
	}
	if len(filter.JournalIDs) > domain.MaxJournalLookupIDs {
		return nil, domain.ErrTooManyJournalIDs
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = domain.DefaultListLimit
	}
	if limit > domain.MaxListLimit {
		limit = domain.MaxListLimit
	}
	// nil, not an empty slice, so the SQL's "$6::uuid[] IS NULL" skips the
	// journal filter entirely for every caller that does not use it — the
	// overwhelmingly common case.
	var journalIDs []string
	if len(filter.JournalIDs) > 0 {
		journalIDs = filter.JournalIDs
	}

	out := make([]domain.StatementLine, 0)
	err := s.withRLS(ctx, filter.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+selectColumns+`
			FROM statement_lines
			WHERE tenant_id = $1
			  AND ($2 = '' OR bank_account_id::text = $2)
			  AND ($3 = '' OR statement_date = $3::date)
			  AND ($4 = '' OR status = $4)
			  AND (
			    $6::uuid[] IS NULL
			    OR matched_journal_id = ANY($6)
			    OR proposed_journal_id = ANY($6)
			    OR EXISTS (
			      SELECT 1 FROM statement_line_matched_journals smj
			      WHERE smj.statement_line_id = statement_lines.statement_line_id
			        AND smj.journal_id = ANY($6)
			    )
			    -- BR-03b1: every line of a live multi-line group claims the group's journals.
			    OR EXISTS (
			      SELECT 1 FROM bank_match_group_bank_items bi
			      JOIN bank_match_group_book_items bk ON bk.match_group_id = bi.match_group_id
			      WHERE bi.statement_line_id = statement_lines.statement_line_id AND bi.active AND bk.active
			        AND bk.ref_type = 'JOURNAL' AND bk.ref_id = ANY($6::uuid[]::text[])
			    )
			  )
			ORDER BY created_at DESC
			LIMIT $5
		`, filter.TenantID, filter.BankAccountID, filter.StatementDate, filter.Status, limit, journalIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		var lines []domain.StatementLine
		for rows.Next() {
			var l domain.StatementLine
			if err := scanLine(rows, &l); err != nil {
				return err
			}
			lines = append(lines, l)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		// Only the journal-lookup path needs the many-to-one allocation: an
		// ordinary list (filter.JournalIDs empty, the common case) stays one
		// query, and a line's scalar matched_journal_id/proposed_journal_id
		// already answers the single-journal case.
		if len(filter.JournalIDs) > 0 {
			for i := range lines {
				if err := attachMatchedJournalIDs(ctx, tx, &lines[i]); err != nil {
					return err
				}
			}
		}
		out = append(out, lines...)
		return nil
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// MatchStatementLine transitions a line from UNMATCHED or EXCEPTION to
// MATCHED, atomically — the fromStatus check, the transition, and the
// tenant scope are one statement, no separate read, no race window. The
// journal itself must already have been verified against general-ledger-svc
// by the caller (internal/handler) before this is invoked; this method only
// persists the outcome.
func (s *PgStore) MatchStatementLine(ctx context.Context, tenantID, statementLineID, journalID, actorPrincipalID string) error {
	err := s.withRLSLine(ctx, tenantID, statementLineID, func(tx pgx.Tx) error {
		l, err := scanMatchLine(tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'MATCHED', matched_journal_id = $1, matched_by_principal_id = $2, matched_at = $3
			WHERE statement_line_id = $4 AND status IN ('UNMATCHED', 'EXCEPTION') AND tenant_id = $5
		`+lineMatchReturning, journalID, actorPrincipalID, time.Now().UTC(), statementLineID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		// BR-03a: the match is a group; a journal already in another active
		// group is refused (no double claim) and this update rolls back.
		if _, err := s.createMatchGroup(ctx, tx, tenantID, l, domain.MatchGroupConfirmed, domain.MatchMethodDirect,
			[]bookRef{journalRef(journalID, l.Amount)}, actorPrincipalID); err != nil {
			return err
		}
		return s.enqueueReconciliationEvent(ctx, tx, "matched", "reconciliation.matched",
			tenantID, l.LegalEntityID, statementLineID, actorPrincipalID, l.CorrelationID, map[string]any{
				"statement_line_id":  statementLineID,
				"matched_journal_id": journalID,
			})
	})
	return mapPgError(err)
}

// FlagException transitions a line from UNMATCHED to EXCEPTION, atomically.
func (s *PgStore) FlagException(ctx context.Context, tenantID, statementLineID, reason, actorPrincipalID string) error {
	err := s.withRLSLine(ctx, tenantID, statementLineID, func(tx pgx.Tx) error {
		var legalEntityID, correlationID string
		err := tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'EXCEPTION', exception_reason = $1, flagged_by_principal_id = $2, flagged_at = $3
			WHERE statement_line_id = $4 AND status = 'UNMATCHED' AND tenant_id = $5
			RETURNING legal_entity_id, correlation_id
		`, reason, actorPrincipalID, time.Now().UTC(), statementLineID, tenantID).Scan(&legalEntityID, &correlationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		return s.enqueueReconciliationEvent(ctx, tx, "exception.raised", "reconciliation.exception.raised",
			tenantID, legalEntityID, statementLineID, actorPrincipalID, correlationID, map[string]any{
				"statement_line_id": statementLineID,
				"reason":            reason,
			})
	})
	return mapPgError(err)
}

// UnmatchWithReason reverts a MATCHED line back to EXCEPTION with a
// mandatory reason — the one correction path for a bad match that doesn't
// require reperforming the whole run. It reuses the same exception_reason
// / flagged_by_principal_id / flagged_at evidence fields FlagException
// already writes: a line entering EXCEPTION always carries the same three
// fields regardless of which transition put it there. The prior
// matched_journal_id/matched_transaction_id/matched_by_principal_id are
// deliberately left in place rather than cleared — they are the historical
// record of what turned out to be a bad match, not something to erase.
//
// This only ever touches the line itself; it does not know or care whether
// the line's run has already been certified. A certificate's
// matched_line_count is a snapshot at certification time (and is itself
// append-only/immutable — see migration 000006), not a live invariant this
// method re-checks, so unmatching a line from an already-certified run's
// population will not update or invalidate that certificate.
func (s *PgStore) UnmatchWithReason(ctx context.Context, tenantID, statementLineID, reason, actorPrincipalID string) error {
	err := s.withRLSLine(ctx, tenantID, statementLineID, func(tx pgx.Tx) error {
		// BR-03b1: unmatching a line of a multi-line group reverses the whole
		// group (one action, one reason, the history kept): a part of a group
		// cannot stay matched.
		if gid, err := multiLineGroupOf(ctx, tx, tenantID, statementLineID); err != nil {
			return err
		} else if gid != "" {
			if err := validateReason(reason); err != nil {
				return err
			}
			_, err := s.decideGroup(ctx, tx, tenantID, gid, actorPrincipalID, reason, domain.MatchGroupReversed)
			return err
		}
		var legalEntityID, correlationID string
		err := tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'EXCEPTION', exception_reason = $1, flagged_by_principal_id = $2, flagged_at = $3
			WHERE statement_line_id = $4 AND status = 'MATCHED' AND tenant_id = $5
			RETURNING legal_entity_id, correlation_id
		`, reason, actorPrincipalID, time.Now().UTC(), statementLineID, tenantID).Scan(&legalEntityID, &correlationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		// BR-03a: the match group is reversed (kept, with who and why); its
		// line and counterparts are released for a new match. The line's
		// many-to-one allocation rows are only the projection of the live
		// match, so they go: the group holds the history, and leaving them
		// made re-proposing the same journals for this line fail.
		if err := s.transitionLineGroup(ctx, tx, tenantID, statementLineID, domain.MatchGroupConfirmed,
			domain.MatchGroupReversed, actorPrincipalID, reason); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM statement_line_matched_journals WHERE statement_line_id = $1 AND tenant_id = $2`,
			statementLineID, tenantID); err != nil {
			return err
		}
		return s.enqueueReconciliationEvent(ctx, tx, "exception.raised", "reconciliation.exception.raised",
			tenantID, legalEntityID, statementLineID, actorPrincipalID, correlationID, map[string]any{
				"statement_line_id": statementLineID,
				"reason":            reason,
			})
	})
	return mapPgError(err)
}

// CountUnmatched returns how many lines are still undecided (UNMATCHED, or PENDING_CONFIRMATION: proposed, no checker yet) for the given
// bank account + statement date — used to decide whether the statement can
// be marked complete. tenantID must be the caller's verified scope.
func (s *PgStore) CountUnmatched(ctx context.Context, tenantID, bankAccountID, statementDate string) (int, error) {
	var count int
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM statement_lines
			WHERE tenant_id = $1 AND bank_account_id = $2::uuid AND statement_date = $3::date AND status IN ('UNMATCHED', 'PENDING_CONFIRMATION')
		`, tenantID, bankAccountID, statementDate).Scan(&count)
	})
	if err != nil {
		return 0, mapPgError(err)
	}
	return count, nil
}

// CountMatched returns how many lines are MATCHED for the given bank
// account + statement date — CompleteStatement's certificate records this
// as matched_line_count.
func (s *PgStore) CountMatched(ctx context.Context, tenantID, bankAccountID, statementDate string) (int, error) {
	var count int
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT COUNT(*) FROM statement_lines
			WHERE tenant_id = $1 AND bank_account_id = $2::uuid AND statement_date = $3::date AND status = 'MATCHED'
		`, tenantID, bankAccountID, statementDate).Scan(&count)
	})
	if err != nil {
		return 0, mapPgError(err)
	}
	return count, nil
}

// StatementLegalEntities returns the distinct legal entities the lines for
// this bank account + statement date belong to.
//
// CompleteStatement authorizes against a legal_entity_id taken from the query
// string, and nothing previously connected that value to the bank account
// being completed. So a caller could name an entity it legitimately holds
// BANKREC_COMPLETE_STATEMENT over, and then complete — and publish
// reconciliation.completed for — a bank account belonging to a different
// entity entirely. An authorization check that is not bound to the resource
// it guards is decoration.
//
// Returned as a set rather than a single value because nothing in the schema
// constrains a bank account to one legal entity; if the data disagrees with
// that assumption the handler must see it rather than silently read the first
// row.
func (s *PgStore) StatementLegalEntities(ctx context.Context, tenantID, bankAccountID, statementDate string) ([]string, error) {
	out := make([]string, 0, 1)
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT legal_entity_id::text FROM statement_lines
			WHERE tenant_id = $1 AND bank_account_id = $2::uuid AND statement_date = $3::date
		`, tenantID, bankAccountID, statementDate)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			out = append(out, id)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// ProposeMatch is the maker-checker manual-match path's "maker" step:
// UNMATCHED/EXCEPTION -> PENDING_CONFIRMATION, recording who proposed
// which journal. It does not touch the matched_* columns at all — those
// are only ever written by ConfirmMatch.
func (s *PgStore) ProposeMatch(ctx context.Context, tenantID, statementLineID, journalID, proposedByPrincipalID string) error {
	err := s.withRLSLine(ctx, tenantID, statementLineID, func(tx pgx.Tx) error {
		l, err := scanMatchLine(tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'PENDING_CONFIRMATION', proposed_journal_id = $1, proposed_by_principal_id = $2, proposed_at = $3
			WHERE statement_line_id = $4 AND status IN ('UNMATCHED', 'EXCEPTION') AND tenant_id = $5
		`+lineMatchReturning, journalID, proposedByPrincipalID, time.Now().UTC(), statementLineID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		// BR-03a: a proposal reserves the journal until it is confirmed or
		// rejected, so two lines can't both be confirmed against it.
		_, err = s.createMatchGroup(ctx, tx, tenantID, l, domain.MatchGroupProposed, domain.MatchMethodMakerChecker,
			[]bookRef{journalRef(journalID, l.Amount)}, proposedByPrincipalID)
		return err
	})
	return mapPgError(err)
}

// ProposeMultiMatch is ProposeMatch's many-to-one form (A2b part 2):
// UNMATCHED/EXCEPTION -> PENDING_CONFIRMATION, with allocations (one row
// per journal, already verified by the caller against general-ledger-svc)
// recorded in statement_line_matched_journals instead of the scalar
// proposed_journal_id column, which stays NULL for a multi-journal
// proposal.
func (s *PgStore) ProposeMultiMatch(ctx context.Context, tenantID, statementLineID string, allocations []domain.JournalAllocation, proposedByPrincipalID string) error {
	if len(allocations) < 2 {
		return domain.ErrInvalidJournalIDs
	}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		l, err := scanMatchLine(tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'PENDING_CONFIRMATION', proposed_by_principal_id = $1, proposed_at = $2
			WHERE statement_line_id = $3 AND status IN ('UNMATCHED', 'EXCEPTION') AND tenant_id = $4
		`+lineMatchReturning, proposedByPrincipalID, time.Now().UTC(), statementLineID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		refs := make([]bookRef, len(allocations))
		for i, a := range allocations {
			refs[i] = journalRef(a.JournalID, a.NetAmount)
		}
		if _, err := s.createMatchGroup(ctx, tx, tenantID, l, domain.MatchGroupProposed, domain.MatchMethodMakerChecker,
			refs, proposedByPrincipalID); err != nil {
			return err
		}
		for _, a := range allocations {
			if _, err := tx.Exec(ctx, `
				INSERT INTO statement_line_matched_journals (tenant_id, statement_line_id, journal_id, net_amount, net_amount_cents)
				VALUES ($1, $2, $3, $4, $5)
			`, tenantID, statementLineID, a.JournalID, a.NetAmount, exactCents(a.NetAmount)); err != nil {
				return err
			}
		}
		return nil
	})
	return mapPgError(err)
}

// ConfirmMatch is the "checker" step: PENDING_CONFIRMATION -> MATCHED,
// only if confirmingPrincipalID differs from the principal who proposed
// it — fetched and compared before the CAS update runs, the same
// fetch-then-compare self-approval idiom used everywhere else in this
// codebase's maker-checker flows.
func (s *PgStore) ConfirmMatch(ctx context.Context, tenantID, statementLineID, confirmingPrincipalID string) (*domain.StatementLine, error) {
	var l domain.StatementLine
	err := s.withRLSLine(ctx, tenantID, statementLineID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+selectColumns+`
			FROM statement_lines WHERE statement_line_id = $1 AND tenant_id = $2 FOR UPDATE
		`, statementLineID, tenantID)
		if err := scanLine(row, &l); err != nil {
			return err
		}
		if l.Status != domain.StatementLineStatusPendingConfirmation {
			return domain.ErrInvalidTransition
		}
		// BR-03b1: a line of a multi-line group is confirmed with its group.
		if gid, err := multiLineGroupOf(ctx, tx, tenantID, statementLineID); err != nil {
			return err
		} else if gid != "" {
			return domain.ErrMatchGroupUseGroupEndpoint
		}
		if l.ProposedByPrincipalID != nil && *l.ProposedByPrincipalID == confirmingPrincipalID {
			return domain.ErrMatchSelfConfirmation
		}
		proposedJournalIDs, err := loadMatchedJournalIDs(ctx, tx, statementLineID)
		if err != nil {
			return err
		}
		l.ProposedJournalIDs = proposedJournalIDs
		journalID := ""
		if l.ProposedJournalID != nil {
			journalID = *l.ProposedJournalID
		}
		var matchedTxnID *string
		if l.ProposedTransactionID != nil {
			matchedTxnID = l.ProposedTransactionID
		}
		now := time.Now().UTC()
		tag, err := tx.Exec(ctx, `
			UPDATE statement_lines
			SET status = 'MATCHED', matched_journal_id = NULLIF($1, '')::uuid, matched_transaction_id = $2, matched_by_principal_id = $3, matched_at = $4
			WHERE statement_line_id = $5 AND status = 'PENDING_CONFIRMATION' AND tenant_id = $6
		`, journalID, matchedTxnID, confirmingPrincipalID, now, statementLineID, tenantID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInvalidTransition
		}
		// BR-03a: the proposed group is confirmed (the database also refuses
		// a maker-checker group decided by its own proposer).
		if err := s.transitionLineGroup(ctx, tx, tenantID, statementLineID, domain.MatchGroupProposed,
			domain.MatchGroupConfirmed, confirmingPrincipalID, ""); err != nil {
			return err
		}
		l.Status = domain.StatementLineStatusMatched
		if journalID != "" {
			l.MatchedJournalID = &journalID
		}
		l.MatchedTransactionID = matchedTxnID
		l.MatchedByPrincipalID = &confirmingPrincipalID
		l.MatchedAt = &now
		eventPayload := map[string]any{
			"statement_line_id":  statementLineID,
			"matched_journal_id": journalID,
		}
		if len(proposedJournalIDs) > 0 {
			l.MatchedJournalIDs = proposedJournalIDs
			eventPayload["matched_journal_ids"] = proposedJournalIDs
		}
		return s.enqueueReconciliationEvent(ctx, tx, "matched", "reconciliation.matched",
			tenantID, l.LegalEntityID, statementLineID, confirmingPrincipalID, l.CorrelationID, eventPayload)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrStatementLineNotFound
		}
		if errors.Is(err, domain.ErrInvalidTransition) || errors.Is(err, domain.ErrMatchSelfConfirmation) || errors.Is(err, domain.ErrStaleProposal) {
			return nil, err
		}
		return nil, mapPgError(err)
	}
	return &l, nil
}

// RejectProposedMatch lets a checker send a proposed match back for
// correction rather than confirming it — PENDING_CONFIRMATION ->
// EXCEPTION, with the rejection reason recorded in exception_reason so
// it becomes a normal queue item again.
func (s *PgStore) RejectProposedMatch(ctx context.Context, tenantID, statementLineID, reason, actorPrincipalID string) error {
	err := s.withRLSLine(ctx, tenantID, statementLineID, func(tx pgx.Tx) error {
		// BR-03b1: a line of a multi-line group is rejected with its group:
		// a part of a group cannot be sent back on its own.
		if gid, err := multiLineGroupOf(ctx, tx, tenantID, statementLineID); err != nil {
			return err
		} else if gid != "" {
			if err := validateReason(reason); err != nil {
				return err
			}
			_, err := s.decideGroup(ctx, tx, tenantID, gid, actorPrincipalID, reason, domain.MatchGroupRejected)
			return err
		}
		var legalEntityID, correlationID string
		err := tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'EXCEPTION', exception_reason = $1, flagged_by_principal_id = $2, flagged_at = $3,
				proposed_journal_id = NULL, proposed_transaction_id = NULL, proposed_by_principal_id = NULL, proposed_at = NULL
			WHERE statement_line_id = $4 AND status = 'PENDING_CONFIRMATION' AND tenant_id = $5
			RETURNING legal_entity_id, correlation_id
		`, reason, actorPrincipalID, time.Now().UTC(), statementLineID, tenantID).Scan(&legalEntityID, &correlationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		// BR-03a: the proposed group is rejected (kept, with the reason) and
		// releases its journals.
		if err := s.transitionLineGroup(ctx, tx, tenantID, statementLineID, domain.MatchGroupProposed,
			domain.MatchGroupRejected, actorPrincipalID, reason); err != nil {
			return err
		}
		// A withdrawn many-to-one proposal (A2b part 2) is cleared the same
		// way the scalar proposed_journal_id just was. The UPDATE above
		// already moved the parent to EXCEPTION, so the append-only trigger
		// (migration 000015, which only freezes a MATCHED parent's rows)
		// permits this delete.
		if _, err := tx.Exec(ctx, `DELETE FROM statement_line_matched_journals WHERE statement_line_id = $1 AND tenant_id = $2`,
			statementLineID, tenantID); err != nil {
			return err
		}
		return s.enqueueReconciliationEvent(ctx, tx, "exception.raised", "reconciliation.exception.raised",
			tenantID, legalEntityID, statementLineID, actorPrincipalID, correlationID, map[string]any{
				"statement_line_id": statementLineID,
				"reason":            reason,
			})
	})
	if err != nil {
		return mapPgError(err)
	}
	return nil
}

// CertifyStatement is CompleteStatement's real persisted evidence step.
// Idempotent on (tenant_id, bank_account_id, statement_date): a repeat
// call returns the ORIGINAL certificate rather than creating a second
// one for the same statement.
func (s *PgStore) CertifyStatement(ctx context.Context, tenantID, legalEntityID, bankAccountID, statementDate, certifiedByPrincipalID, correlationID string, matchedLineCount int) (*domain.ReconciliationCertificate, bool, error) {
	created := false
	var c domain.ReconciliationCertificate
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		if s.legacyCompleteGuard {
			// BR-17i D6.2: no dual-write path. Same lock order as every run-level operation, then refuse when a live run
			// owns the day. A retry of a completion that already happened still returns its certificate.
			if err := s.lockAccountDay(ctx, tx, tenantID, bankAccountID, statementDate, accountLockExclusive); err != nil {
				return err
			}
			var legacyExists, liveRun bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS (SELECT 1 FROM reconciliation_certificates
				               WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3 AND run_id IS NULL),
				       EXISTS (SELECT 1 FROM reconciliation_runs
				               WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3
				                 AND status NOT IN ('SUPERSEDED','FAILED'))
			`, tenantID, bankAccountID, statementDate).Scan(&legacyExists, &liveRun); err != nil {
				return err
			}
			if liveRun && !legacyExists {
				return domain.ErrLegacyCompletionRunInUse
			}
		}
		row := tx.QueryRow(ctx, `
			INSERT INTO reconciliation_certificates (
				certificate_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
				matched_line_count, certified_by_principal_id, correlation_id
			) VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (tenant_id, bank_account_id, statement_date) WHERE run_id IS NULL DO NOTHING
			RETURNING certificate_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
				matched_line_count, certified_by_principal_id, certified_at, correlation_id
		`, tenantID, legalEntityID, bankAccountID, statementDate, matchedLineCount, certifiedByPrincipalID, correlationID)
		var stmtDate time.Time
		err := row.Scan(&c.CertificateID, &c.TenantID, &c.LegalEntityID, &c.BankAccountID, &stmtDate,
			&c.MatchedLineCount, &c.CertifiedByPrincipalID, &c.CertifiedAt, &c.CorrelationID)
		if err == nil {
			c.StatementDate = stmtDate.Format("2006-01-02")
			created = true
			return s.enqueueReconciliationEvent(ctx, tx, "completed", "reconciliation.completed",
				tenantID, legalEntityID, bankAccountID, certifiedByPrincipalID, correlationID, map[string]any{
					"tenant_id":       tenantID,
					"bank_account_id": bankAccountID,
					"statement_date":  statementDate,
				})
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		row = tx.QueryRow(ctx, `
			SELECT certificate_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
				matched_line_count, certified_by_principal_id, certified_at, correlation_id
			FROM reconciliation_certificates WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3
		`, tenantID, bankAccountID, statementDate)
		if err := row.Scan(&c.CertificateID, &c.TenantID, &c.LegalEntityID, &c.BankAccountID, &stmtDate,
			&c.MatchedLineCount, &c.CertifiedByPrincipalID, &c.CertifiedAt, &c.CorrelationID); err != nil {
			return err
		}
		c.StatementDate = stmtDate.Format("2006-01-02")
		return nil
	})
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return &c, created, nil
}

func (s *PgStore) MatchStatementLineWithCanonical(ctx context.Context, tenantID, statementLineID, transactionID, actorPrincipalID string) error {
	err := s.withRLSLine(ctx, tenantID, statementLineID, func(tx pgx.Tx) error {
		l, err := scanMatchLine(tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'MATCHED', matched_transaction_id = $1, matched_by_principal_id = $2, matched_at = $3
			WHERE statement_line_id = $4 AND status IN ('UNMATCHED', 'EXCEPTION') AND tenant_id = $5
		`+lineMatchReturning, transactionID, actorPrincipalID, time.Now().UTC(), statementLineID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		if _, err := s.createMatchGroup(ctx, tx, tenantID, l, domain.MatchGroupConfirmed, domain.MatchMethodDirect,
			[]bookRef{txnRef(transactionID, l.Amount)}, actorPrincipalID); err != nil {
			return err
		}
		return s.enqueueReconciliationEvent(ctx, tx, "matched", "reconciliation.matched",
			tenantID, l.LegalEntityID, statementLineID, actorPrincipalID, l.CorrelationID, map[string]any{
				"statement_line_id":      statementLineID,
				"matched_transaction_id": transactionID,
			})
	})
	if err != nil {
		return mapPgError(err)
	}
	return nil
}

func (s *PgStore) ProposeMatchWithCanonical(ctx context.Context, tenantID, statementLineID, transactionID, proposedByPrincipalID string) error {
	err := s.withRLSLine(ctx, tenantID, statementLineID, func(tx pgx.Tx) error {
		l, err := scanMatchLine(tx.QueryRow(ctx, `
			UPDATE statement_lines
			SET status = 'PENDING_CONFIRMATION', proposed_transaction_id = $1, proposed_by_principal_id = $2, proposed_at = $3
			WHERE statement_line_id = $4 AND status IN ('UNMATCHED', 'EXCEPTION') AND tenant_id = $5
		`+lineMatchReturning, transactionID, proposedByPrincipalID, time.Now().UTC(), statementLineID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInvalidTransition
		}
		if err != nil {
			return err
		}
		_, err = s.createMatchGroup(ctx, tx, tenantID, l, domain.MatchGroupProposed, domain.MatchMethodMakerChecker,
			[]bookRef{txnRef(transactionID, l.Amount)}, proposedByPrincipalID)
		return err
	})
	return mapPgError(err)
}

// withSnapshot is withRLS in one REPEATABLE READ, read-only transaction: every statement in fn sees the same committed
// state, so a multi-query read (a certification preview) is internally consistent without taking any lock.
func (s *PgStore) withSnapshot(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only; nothing to keep
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		return fmt.Errorf("set_config app.tenant_id: %w", err)
	}
	return fn(tx)
}
