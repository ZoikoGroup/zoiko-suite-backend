package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// ── helpers ───────────────────────────────────────────────────────────────────

// scanRun reads one reconciliation_runs row into a domain.ReconciliationRun.
func scanRun(row interface{ Scan(...any) error }, r *domain.ReconciliationRun) error {
	var status string
	if err := row.Scan(
		&r.RunID, &r.TenantID, &r.LegalEntityID, &r.BankAccountID, &r.StatementDate,
		&status, &r.PolicyID, &r.PolicyVersion, &r.MaxUnmatchedCount, &r.MaxUnmatchedPct,
		&r.MaxUnresolvedAmount, &r.PolicyCurrency,
		&r.PopulationID, &r.PopulationVersion,
		&r.CertifiedByPrincipalID, &r.CertifiedAt,
		&r.SupersededByRunID, &r.PriorRunID,
		&r.CreatedByPrincipalID, &r.CreatedAt, &r.UpdatedAt, &r.CorrelationID,
		&r.GLCashAccountCode, &r.Version,
	); err != nil {
		return err
	}
	r.Status = domain.ReconciliationRunStatus(status)
	return nil
}

const runSelectColumns = `
	run_id, tenant_id, legal_entity_id, bank_account_id, statement_date::text,
	status, policy_id, policy_version, max_unmatched_count, max_unmatched_pct,
	max_unresolved_amount, policy_currency,
	population_id, population_version,
	certified_by_principal_id, certified_at,
	superseded_by_run_id, prior_run_id,
	created_by_principal_id, created_at, updated_at, correlation_id,
	gl_cash_account_code, version
`

func scanPolicy(row interface{ Scan(...any) error }, p *domain.ReconciliationPolicy) error {
	return row.Scan(
		&p.PolicyID, &p.TenantID, &p.LegalEntityID, &p.PolicyVersion,
		&p.MaxUnmatchedCount, &p.MaxUnmatchedPct, &p.MaxUnresolvedAmount, &p.Currency,
		&p.Rationale, &p.EffectiveFrom, &p.EffectiveTo,
		&p.CreatedByPrincipalID, &p.CreatedAt,
	)
}

const policySelectColumns = `
	policy_id, tenant_id, legal_entity_id, policy_version,
	max_unmatched_count, max_unmatched_pct, max_unresolved_amount, currency,
	rationale, effective_from::text, effective_to::text,
	created_by_principal_id, created_at
`

// activeRunStatuses are statuses that count as "active" for policy-widening
// checks: if any run in these statuses is bound to a policy, a new wider
// policy cannot be created.
var activeRunStatuses = []string{
	string(domain.RunStatusRunning),
	string(domain.RunStatusExceptionsOpen),
	string(domain.RunStatusReperformed),
	string(domain.RunStatusReadyForCertification),
}

// terminalRunStatuses are statuses where a new run for the same account+date
// may be started (the prior run is done).
var terminalRunStatuses = []string{
	string(domain.RunStatusCertified),
	string(domain.RunStatusFailed),
	string(domain.RunStatusSuperseded),
}

// ── StartRun ─────────────────────────────────────────────────────────────────

// StartRun creates a new DRAFT run. Idempotent on (tenant_id,
// bank_account_id, statement_date, correlation_id): a retry with the same
// correlation_id returns the existing run unchanged (created=false).
// Returns ErrRunAlreadyExists if a non-terminal run already exists for
// the account+date with a DIFFERENT correlation_id.
func (s *PgStore) StartRun(ctx context.Context, tenantID string, req domain.StartRunRequest, principalID string) (*domain.ReconciliationRun, bool, error) {
	var run domain.ReconciliationRun
	var created bool

	// BR-17b: migration 000027's partial unique index is the serialisation point. Two concurrent
	// StartRun calls can both pass the check below; the loser's INSERT raises a unique violation. It
	// is retried once so that it reads the winner's run: an idempotent retry then gets that run back
	// (same correlation id) instead of a spurious conflict, and a genuine duplicate gets a clear 409.
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		err = s.startRunOnce(ctx, tenantID, req, principalID, &run, &created)
		if !isLiveRunConflict(err) {
			break
		}
	}
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return &run, created, nil
}

// isLiveRunConflict: err is the one-live-run index refusing a second live run for an account-day.
func isLiveRunConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "uq_reconciliation_runs_live"
}

func (s *PgStore) startRunOnce(ctx context.Context, tenantID string, req domain.StartRunRequest, principalID string, runOut *domain.ReconciliationRun, createdOut *bool) error {
	var run domain.ReconciliationRun
	var created bool

	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		// BR-17c: starting a run is a run-level operation on the account and day.
		if err := s.lockAccountDay(ctx, tx, tenantID, req.BankAccountID, req.StatementDate, accountLockExclusive); err != nil {
			return err
		}
		// 1. Check for a live run for the same account+date. BR-17b: a CERTIFIED run is live too
		// (the day already has its certificate); a day is corrected by superseding that run, not by
		// starting another one beside it.
		row := tx.QueryRow(ctx, `
			SELECT `+runSelectColumns+`
			FROM reconciliation_runs
			WHERE tenant_id = $1
			  AND bank_account_id = $2
			  AND statement_date = $3
			  AND status NOT IN ('FAILED','SUPERSEDED')
			ORDER BY created_at DESC
			LIMIT 1
		`, tenantID, req.BankAccountID, req.StatementDate)

		existing := domain.ReconciliationRun{}
		err := scanRun(row, &existing)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			// Active run exists. BR-11a: never hand one entity's run to a
			// caller who asked (and was authorized) for another entity, even
			// on an otherwise-identical idempotent retry.
			if existing.LegalEntityID != req.LegalEntityID {
				return domain.ErrEntityScopeMismatch
			}
			if existing.CorrelationID == req.CorrelationID && req.CorrelationID != "" {
				// Idempotent retry: same correlation_id → return original.
				run = existing
				created = false
				return nil
			}
			if existing.Status == domain.RunStatusCertified {
				return fmt.Errorf("%w: run %s is already CERTIFIED for this account and date; supersede it to reperform",
					domain.ErrRunAlreadyExists, existing.RunID)
			}
			return fmt.Errorf("%w: run %s (%s) is already live for this account and date",
				domain.ErrRunAlreadyExists, existing.RunID, existing.Status)
		}

		// 2. No active run — insert a new DRAFT.
		runRow := tx.QueryRow(ctx, `
			INSERT INTO reconciliation_runs (
				tenant_id, legal_entity_id, bank_account_id, statement_date,
				status, created_by_principal_id, correlation_id, gl_cash_account_code
			) VALUES ($1,$2,$3,$4,'DRAFT',$5,$6,NULLIF(btrim($7), ''))
			RETURNING `+runSelectColumns,
			tenantID, req.LegalEntityID, req.BankAccountID, req.StatementDate,
			principalID, req.CorrelationID, req.GLCashAccountCode,
		)
		if err := scanRun(runRow, &run); err != nil {
			return err
		}
		created = true
		return s.enqueueReconciliationEvent(ctx, tx, "run.started", "reconciliation.run.started",
			tenantID, run.LegalEntityID, run.RunID, principalID, run.CorrelationID, map[string]any{
				"run_id":          run.RunID,
				"tenant_id":       run.TenantID,
				"legal_entity_id": run.LegalEntityID,
				"bank_account_id": run.BankAccountID,
				"statement_date":  run.StatementDate,
				"status":          run.Status,
			})
	}, func() (int, any) { return createdStatus(created), &run })
	if err != nil {
		return err
	}
	*runOut, *createdOut = run, created
	return nil
}

// ── GetRun ───────────────────────────────────────────────────────────────────

func (s *PgStore) GetRun(ctx context.Context, tenantID, runID string) (*domain.ReconciliationRun, error) {
	var run domain.ReconciliationRun
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+runSelectColumns+`
			FROM reconciliation_runs
			WHERE run_id = $1 AND tenant_id = $2
		`, runID, tenantID)
		return scanRun(row, &run)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRunNotFound
		}
		return nil, mapPgError(err)
	}
	return &run, nil
}

// ── FreezePopulation ─────────────────────────────────────────────────────────

// FreezePopulation snapshots all current statement lines for the run's
// account+date into an immutable population. Transitions run DRAFT→RUNNING.
// Idempotent: if the run already has a population, returns the existing one.
//
// BR-02a: book is the BOOK side, read from general-ledger-svc for the cash
// account ResolveRunCashAccount named. It is frozen in the same transaction
// as the bank side. The statement lines are re-checked here, inside the
// transaction, against the cash account the book side was read for: a line
// ingested in between with another account would otherwise leave the two
// sides describing different accounts. book may be nil only when the run is
// already frozen (the idempotent return).
//
// BR-11b: bank is the BANK side read from BNK-03 (bnk03 mode), or nil for
// this service's own register (legacy mode). In bnk03 mode the statement's
// lines are projected into statement_lines first (one row per BNK-03 line id,
// never overwritten) and only those lines are frozen; in legacy mode only
// register lines are. The two sources never mix in one population.
func (s *PgStore) FreezePopulation(ctx context.Context, tenantID, runID, principalID, correlationID string, book *domain.BookPopulation, bank *domain.BankPopulation) (*domain.ReconciliationPopulation, bool, error) {
	var pop domain.ReconciliationPopulation
	var created bool

	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		// BR-17c: freezing reads the day's lines and books and writes the population; no writer may slip in.
		if err := s.lockRunAccountDay(ctx, tx, tenantID, runID, accountLockExclusive); err != nil {
			return err
		}
		// 1. Load run.
		runRow := tx.QueryRow(ctx, `
			SELECT `+runSelectColumns+`
			FROM reconciliation_runs
			WHERE run_id = $1 AND tenant_id = $2
		`, runID, tenantID)
		var run domain.ReconciliationRun
		if err := scanRun(runRow, &run); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRunNotFound
			}
			return err
		}

		// 2. Already frozen → return existing population.
		if run.PopulationID != nil {
			popRow := tx.QueryRow(ctx, `
				SELECT population_id, run_id, tenant_id, legal_entity_id, bank_account_id,
				       statement_date::text, snapshot_version, line_count, total_amount_cents,
				       bank_population_hash, frozen_at, frozen_by_principal_id,
				       source_watermark, policy_id, correlation_id, total_amount, hash_version,
			       population_sides, book_cash_account_code, book_line_count, book_total_amount,
			       book_population_hash, book_watermark, book_source,
			       bank_source, bank_statement_id, bank_source_watermark, bank_source_query, bank_excluded_statements::text
				FROM reconciliation_populations
				WHERE population_id = $1 AND tenant_id = $2
			`, *run.PopulationID, tenantID)
			if err := scanPopulation(popRow, &pop); err != nil {
				return err
			}
			created = false
			return nil
		}

		// BR-13: the caller freezes the version of the run they read (If-Match). After the idempotent replay
		// above, which must still answer a retry whose version has since moved.
		if err := domain.CheckExpectedVersion(ctx, run.Version); err != nil {
			return err
		}
		if run.Status != domain.RunStatusDraft {
			return domain.ErrRunInvalidTransition
		}
		if book == nil || book.CashAccountCode == "" {
			return domain.ErrRunCashAccountUnknown
		}
		// BR-11b: in bnk03 mode, project the statement's lines first. The
		// source filter below then selects exactly them (or, in legacy mode,
		// exactly the register's lines): $N is NULL for legacy, else the BNK-03
		// statement id.
		var bnk03Statement any
		if bank != nil {
			if err := projectBankLines(ctx, tx, tenantID, &run, book.CashAccountCode, bank); err != nil {
				return err
			}
			bnk03Statement = bank.StatementID
		}

		// BR-11a, defence in depth: migration 000021 stops new mis-scoped
		// lines, but a line stored for another entity before it must never be
		// frozen into this run (and certified under this run's entity).
		var foreignLines bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM statement_lines
			               WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3
			                 AND legal_entity_id <> $4::uuid
			                 AND `+lineSourceFilter("$5")+`)
		`, tenantID, run.BankAccountID, run.StatementDate, run.LegalEntityID, bnk03Statement).Scan(&foreignLines); err != nil {
			return err
		}
		if foreignLines {
			return domain.ErrEntityScopeMismatch
		}
		if run.GLCashAccountCode != nil && *run.GLCashAccountCode != book.CashAccountCode {
			return domain.ErrCashAccountConflict
		}

		// 3. Load all statement lines for this run's scope.
		rows, err := tx.Query(ctx, `
			SELECT statement_line_id, amount, currency_code, bank_reference,
			       status, created_at, statement_date, COALESCE(gl_cash_account_code, '')
			FROM statement_lines
			WHERE tenant_id = $1
			  AND bank_account_id = $2
			  AND statement_date = $3
			  AND `+lineSourceFilter("$4")+`
		`, tenantID, run.BankAccountID, run.StatementDate, bnk03Statement)
		if err != nil {
			return err
		}
		defer rows.Close()

		var lineItems []domain.PopulationLineItem
		total := new(big.Rat)
		var latestWatermark *time.Time

		for rows.Next() {
			var lineID, currencyCode, bankRef, status string
			var amount exact.Decimal
			var createdAt time.Time
			var stmtDate time.Time
			var cashAccount string
			if err := rows.Scan(&lineID, &amount, &currencyCode, &bankRef, &status, &createdAt, &stmtDate, &cashAccount); err != nil {
				return err
			}
			if cashAccount != "" && cashAccount != book.CashAccountCode {
				return domain.ErrCashAccountConflict
			}
			total.Add(total, amount.Rat())

			// Row hash: deterministic canonical serialization, recipe
			// domain.PopulationHashVersion (2): the exact canonical amount, never
			// cents through float64 (BR-01). Recipe 1 hashed "%d" cents here.
			h := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%s|%s|%s", lineID, amount.String(), currencyCode, bankRef, status)))
			rowHash := fmt.Sprintf("%x", h)
			lineAmount := amount

			if latestWatermark == nil || createdAt.After(*latestWatermark) {
				t := createdAt
				latestWatermark = &t
			}

			lineItems = append(lineItems, domain.PopulationLineItem{
				TenantID:        tenantID,
				StatementLineID: lineID,
				SourceSystem:    "bank-reconciliation-svc",
				SourceRecordID:  lineID,
				TransactionDate: stmtDate,
				Amount:          &lineAmount,
				AmountCents:     exactCents(amount),
				Currency:        currencyCode,
				BankReference:   bankRef,
				LineStatus:      status,
				Included:        true,
				RowHash:         rowHash,
				SourceWatermark: &createdAt,
			})
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// 4. Compute population hash and the exact control total. A total
		// beyond the money columns' capacity can't be recorded exactly, so the
		// freeze fails rather than storing a rounded figure.
		popHash := domain.HashPopulationLines(lineItems)
		lineCount := len(lineItems)
		totalAmount, err := exact.FromRat(total)
		if err != nil {
			return fmt.Errorf("freeze population: control total: %w", err)
		}

		// 4b. The BOOK side: its exact total and hash, computed from the
		// items exactly as they will be stored.
		bookTotal := new(big.Rat)
		for _, it := range book.Items {
			bookTotal.Add(bookTotal, it.Amount.Rat())
		}
		bookTotalAmount, err := exact.FromRat(bookTotal)
		if err != nil {
			return fmt.Errorf("freeze population: book control total: %w", err)
		}
		bookHash := domain.HashBookItems(book.Items)

		// 5. Write population row (BR-11b: with where its bank side came from).
		bankSrc, err := bankSourceColumns(bank)
		if err != nil {
			return err
		}
		// BR-02b: a BNK-03 bank side freezes the balance proof's evidence with
		// it (the row is append-only, so it is written now or never).
		bal, err := balanceEvidenceColumns(&run, book, bank)
		if err != nil {
			return err
		}
		popRow := tx.QueryRow(ctx, `
			INSERT INTO reconciliation_populations (
				run_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
				snapshot_version, line_count, total_amount_cents, bank_population_hash,
				frozen_by_principal_id, source_watermark, policy_id, correlation_id,
				total_amount, hash_version,
				population_sides, book_cash_account_code, book_line_count, book_total_amount,
				book_population_hash, book_watermark, book_source,
				bank_source, bank_statement_id, bank_source_watermark, bank_source_query, bank_excluded_statements,
				statement_currency, statement_opening_balance, statement_closing_balance,
				book_balances, book_balance_watermark, book_balance_query
			) VALUES ($1,$2,$3,$4,$5,1,$6,$7,$8,$9,$10,$11,$12,$13,$14,2,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25::jsonb,
			          $26,$27::numeric,$28::numeric,$29::jsonb,$30,$31)
			RETURNING population_id, run_id, tenant_id, legal_entity_id, bank_account_id,
			          statement_date::text, snapshot_version, line_count, total_amount_cents,
			          bank_population_hash, frozen_at, frozen_by_principal_id,
			          source_watermark, policy_id, correlation_id, total_amount, hash_version,
			       population_sides, book_cash_account_code, book_line_count, book_total_amount,
			       book_population_hash, book_watermark, book_source,
			       bank_source, bank_statement_id, bank_source_watermark, bank_source_query, bank_excluded_statements::text
		`,
			runID, tenantID, run.LegalEntityID, run.BankAccountID, run.StatementDate,
			lineCount, exactCents(totalAmount), popHash,
			principalID, latestWatermark, run.PolicyID, correlationID,
			totalAmount, domain.PopulationHashVersion,
			book.CashAccountCode, len(book.Items), bookTotalAmount,
			bookHash, book.Watermark, book.Source,
			bankSrc.label, bankSrc.statementID, bankSrc.watermark, bankSrc.query, bankSrc.excluded,
			bal.currency, bal.opening, bal.closing, bal.bookBalances, bal.watermark, bal.query,
		)
		if err := scanPopulation(popRow, &pop); err != nil {
			return err
		}

		// 6. Write population line items.
		for _, item := range lineItems {
			if _, err := tx.Exec(ctx, `
				INSERT INTO reconciliation_population_lines (
					population_id, tenant_id, statement_line_id, source_system,
					source_record_id, transaction_date, amount_cents, currency,
					bank_reference, line_status, included, row_hash, source_watermark,
					amount
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
			`,
				pop.PopulationID, tenantID, item.StatementLineID, item.SourceSystem,
				item.SourceRecordID, item.TransactionDate, item.AmountCents, item.Currency,
				item.BankReference, item.LineStatus, item.Included, item.RowHash, item.SourceWatermark,
				item.Amount,
			); err != nil {
				return err
			}
		}

		// 6b. Write the BOOK side's items.
		for _, it := range book.Items {
			if _, err := tx.Exec(ctx, `
				INSERT INTO reconciliation_book_population_lines (
					population_id, tenant_id, record_id, journal_id, reference,
					account_code, amount, currency, transaction_date, row_hash
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9::date,$10)
			`,
				pop.PopulationID, tenantID, it.RecordID, it.JournalID, it.Reference,
				it.AccountCode, it.Amount, it.Currency, it.TransactionDate, domain.BookItemRowHash(it),
			); err != nil {
				return err
			}
		}

		// 7. Advance run: set population_id, increment population_version, status→RUNNING.
		if _, err := tx.Exec(ctx, `
			UPDATE reconciliation_runs
			SET population_id = $1, population_version = 1,
			    status = 'RUNNING', updated_at = now()
			WHERE run_id = $2 AND tenant_id = $3
		`, pop.PopulationID, runID, tenantID); err != nil {
			return err
		}

		created = true
		return nil
	}, func() (int, any) { return createdStatus(created), &pop })
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return &pop, created, nil
}

// matchedJournalsCTE lists the journals that are the counterpart of a MATCHED
// bank line in population $1 (tenant $2), single-journal or many-to-one
// (BR-02a). A BOOK item whose journal isn't in it exists only in the books.
// Shared by the unresolved count and the unresolved exposure so the two can
// never disagree about what "matched" means.
const matchedJournalsCTE = `
			WITH matched_journals AS (
				-- BR-03a: the journals of confirmed match groups holding a line
				-- of this population (single, many-to-one and back-filled
				-- matches alike).
				SELECT DISTINCT bk.ref_id AS journal_id
				FROM bank_match_group_bank_items bi
				JOIN bank_match_groups g ON g.match_group_id = bi.match_group_id AND g.status = 'CONFIRMED'
				JOIN bank_match_group_book_items bk ON bk.match_group_id = g.match_group_id AND bk.ref_type = 'JOURNAL'
				JOIN reconciliation_population_lines pl ON pl.statement_line_id = bi.statement_line_id
				WHERE pl.population_id = $1 AND pl.tenant_id = $2::uuid AND pl.included = TRUE
				  AND bi.tenant_id = $2::uuid AND bi.active
			)`

// ResolveRunCashAccount names the GL cash account whose postings form the
// run's BOOK side (BR-02a): the account the run was started with, or else the
// one every statement line in the run's scope names. Lines that disagree
// with each other or with the run are a conflict; a run with no account and
// no lines naming one can't be reconciled to the books at all. Read before
// general-ledger-svc is called; FreezePopulation re-checks it in its own
// transaction.
func (s *PgStore) ResolveRunCashAccount(ctx context.Context, tenantID, runID string) (string, error) {
	var account string
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var runAccount *string
		var bankAccountID, statementDate string
		if err := tx.QueryRow(ctx, `
			SELECT gl_cash_account_code, bank_account_id, statement_date::text
			FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2
		`, runID, tenantID).Scan(&runAccount, &bankAccountID, &statementDate); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRunNotFound
			}
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT gl_cash_account_code
			FROM statement_lines
			WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3::date
			  AND source_system = 'bank-reconciliation-svc' -- BR-11b: the register only; bnk03 runs name their account
			  AND gl_cash_account_code IS NOT NULL AND btrim(gl_cash_account_code) <> ''
		`, tenantID, bankAccountID, statementDate)
		if err != nil {
			return err
		}
		defer rows.Close()
		var lineAccounts []string
		for rows.Next() {
			var a string
			if err := rows.Scan(&a); err != nil {
				return err
			}
			lineAccounts = append(lineAccounts, a)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		switch {
		case len(lineAccounts) > 1:
			return domain.ErrCashAccountConflict
		case runAccount != nil && len(lineAccounts) == 1 && lineAccounts[0] != *runAccount:
			return domain.ErrCashAccountConflict
		case runAccount != nil:
			account = *runAccount
		case len(lineAccounts) == 1:
			account = lineAccounts[0]
		default:
			return domain.ErrRunCashAccountUnknown
		}
		return nil
	})
	if err != nil {
		return "", mapPgError(err)
	}
	return account, nil
}

func scanPopulation(row interface{ Scan(...any) error }, p *domain.ReconciliationPopulation) error {
	return row.Scan(
		&p.PopulationID, &p.RunID, &p.TenantID, &p.LegalEntityID, &p.BankAccountID,
		&p.StatementDate, &p.SnapshotVersion, &p.LineCount, &p.TotalAmountCents,
		&p.BankPopulationHash, &p.FrozenAt, &p.FrozenByPrincipalID,
		&p.SourceWatermark, &p.PolicyID, &p.CorrelationID,
		&p.TotalAmount, &p.HashVersion,
		&p.PopulationSides, &p.BookCashAccountCode, &p.BookLineCount, &p.BookTotalAmount,
		&p.BookPopulationHash, &p.BookWatermark, &p.BookSource,
		&p.BankSource, &p.BankStatementID, &p.BankSourceWatermark, &p.BankSourceQuery, &p.BankExcludedStatements,
	)
}

// lineSourceFilter is the statement_lines predicate that keeps the two bank
// sources apart (BR-11b): with param NULL (legacy mode) only this service's
// register rows, else only the projected lines of that BNK-03 statement.
func lineSourceFilter(param string) string {
	return `((` + param + `::text IS NULL AND source_system = 'bank-reconciliation-svc') OR source_statement_id = ` + param + `::text)`
}

type bankSourceRow struct {
	label                         string
	statementID, watermark, query any
	excluded                      string
}

// balanceEvidence is what a BNK-03 population records for the balance proof
// (BR-02b); every field nil for a legacy population.
type balanceEvidence struct {
	currency, opening, closing, bookBalances, watermark, query any
}

// balanceEvidenceColumns checks and serialises the balance proof's evidence. A
// BNK-03 bank side must come with the statement's balances and the book
// balance at the statement date on the run's cash account: anything else is a
// wiring fault and the freeze fails (it can't be added later: populations are
// append-only).
func balanceEvidenceColumns(run *domain.ReconciliationRun, book *domain.BookPopulation, bank *domain.BankPopulation) (balanceEvidence, error) {
	if bank == nil {
		return balanceEvidence{}, nil
	}
	b := book.Balance
	// Zero is a valid balance (exact.Decimal's zero is ""), so the
	// statement's currency, which bankpop always sets with its balances, is
	// what shows they were read.
	if b == nil || bank.Currency == "" {
		return balanceEvidence{}, domain.ErrBalanceEvidenceRequired
	}
	if b.AccountCode != book.CashAccountCode {
		return balanceEvidence{}, domain.ErrCashAccountConflict
	}
	if b.AsOf != run.StatementDate || b.Watermark == "" || b.Source == "" {
		return balanceEvidence{}, domain.ErrBalanceEvidenceRequired
	}
	m := make(map[string]string, len(b.Balances))
	for cur, amt := range b.Balances {
		m[cur] = amt.String()
	}
	js, err := json.Marshal(m)
	if err != nil {
		return balanceEvidence{}, err
	}
	return balanceEvidence{currency: bank.Currency, opening: bank.OpeningBalance.String(), closing: bank.ClosingBalance.String(),
		bookBalances: string(js), watermark: b.Watermark, query: b.Source}, nil
}

// bankSourceColumns is what a population records about its bank side.
func bankSourceColumns(bank *domain.BankPopulation) (bankSourceRow, error) {
	if bank == nil {
		return bankSourceRow{label: domain.BankSourceLegacyLabel, excluded: "[]"}, nil
	}
	ex := bank.Excluded
	if ex == nil {
		ex = []domain.ExcludedStatement{}
	}
	b, err := json.Marshal(ex)
	if err != nil {
		return bankSourceRow{}, err
	}
	return bankSourceRow{label: domain.BankSourceBNK03Label, statementID: bank.StatementID,
		watermark: bank.Watermark, query: bank.Source, excluded: string(b)}, nil
}

// projectBankLines writes the BNK-03 statement's lines into statement_lines
// (one row per BNK-03 line id) and proves every row matches its line. A row
// that already exists is never overwritten: it must still say exactly what
// BNK-03 says (BNK-03 lines are immutable), else ErrBankProjectionConflict.
// Projected rows carry no ingested event: ingestion is BNK-03's, and
// banking-connector-svc already emitted it.
func projectBankLines(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.ReconciliationRun, cashAccount string, bank *domain.BankPopulation) error {
	n := len(bank.Lines)
	if n == 0 {
		return nil // a no-activity day: an accepted statement with no lines
	}
	ids, amounts, currencies, refs := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	for i, l := range bank.Lines {
		if _, err := uuid.Parse(l.LineID); err != nil {
			return fmt.Errorf("%w: BNK-03 line id %q is not a UUID", domain.ErrBankSourceInconsistent, l.LineID)
		}
		ids[i], amounts[i], currencies[i], refs[i] = strings.ToLower(l.LineID), l.Amount.String(), l.Currency, l.Reference
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO statement_lines (
			statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
			amount, currency_code, bank_reference, status, gl_cash_account_code, correlation_id,
			source_system, source_statement_id
		)
		SELECT u.id::uuid, $1, $2, $3, $4::date, u.amount::numeric, u.currency, u.ref, 'UNMATCHED', $5,
		       'bnk03:' || u.id, 'banking-connector-svc', $6
		FROM unnest($7::text[], $8::text[], $9::text[], $10::text[]) AS u(id, amount, currency, ref)
		ON CONFLICT (statement_line_id) DO NOTHING
	`, tenantID, run.LegalEntityID, run.BankAccountID, run.StatementDate, cashAccount, bank.StatementID,
		ids, amounts, currencies, refs); err != nil {
		return err
	}
	var agree int
	if err := tx.QueryRow(ctx, `
		SELECT COUNT(*) FILTER (WHERE sl.statement_line_id IS NOT NULL
		         AND sl.legal_entity_id = $2 AND sl.bank_account_id = $3 AND sl.statement_date = $4::date
		         AND sl.amount = u.amount::numeric AND sl.currency_code = u.currency AND sl.bank_reference = u.ref
		         AND sl.source_system = 'banking-connector-svc' AND sl.source_statement_id = $5)
		FROM unnest($6::text[], $7::text[], $8::text[], $9::text[]) AS u(id, amount, currency, ref)
		LEFT JOIN statement_lines sl ON sl.statement_line_id = u.id::uuid AND sl.tenant_id = $1
	`, tenantID, run.LegalEntityID, run.BankAccountID, run.StatementDate, bank.StatementID,
		ids, amounts, currencies, refs).Scan(&agree); err != nil {
		return err
	}
	if agree != n {
		return fmt.Errorf("%w: %d of %d projected lines differ from BNK-03", domain.ErrBankProjectionConflict, n-agree, n)
	}
	return nil
}

// exactCents is the legacy *_cents value of d: exact, or nil when d has no
// exact cents value (more than two decimal places) — never rounded (BR-01).
func exactCents(d exact.Decimal) *int64 {
	c, ok := d.Cents()
	if !ok {
		return nil
	}
	return &c
}

// ── GetPopulation ─────────────────────────────────────────────────────────────

func (s *PgStore) GetPopulation(ctx context.Context, tenantID, populationID string) (*domain.ReconciliationPopulation, error) {
	var pop domain.ReconciliationPopulation
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT population_id, run_id, tenant_id, legal_entity_id, bank_account_id,
			       statement_date::text, snapshot_version, line_count, total_amount_cents,
			       bank_population_hash, frozen_at, frozen_by_principal_id,
			       source_watermark, policy_id, correlation_id, total_amount, hash_version,
			       population_sides, book_cash_account_code, book_line_count, book_total_amount,
			       book_population_hash, book_watermark, book_source,
			       bank_source, bank_statement_id, bank_source_watermark, bank_source_query, bank_excluded_statements::text
			FROM reconciliation_populations
			WHERE population_id = $1 AND tenant_id = $2
		`, populationID, tenantID)
		return scanPopulation(row, &pop)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrPopulationNotFound
		}
		return nil, mapPgError(err)
	}
	return &pop, nil
}

// ── AdvanceRunStatus ──────────────────────────────────────────────────────────

func (s *PgStore) AdvanceRunStatus(ctx context.Context, tenantID, runID string, from, to domain.ReconciliationRunStatus) error {
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `
			UPDATE reconciliation_runs
			SET status = $1, updated_at = now()
			WHERE run_id = $2 AND tenant_id = $3 AND status = $4
		`, string(to), runID, tenantID, string(from))
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrRunInvalidTransition
		}
		return nil
	})
	return mapPgError(err)
}

// ── CreatePolicy ─────────────────────────────────────────────────────────────

// CreatePolicy creates a new immutable policy version.
// The new policy CANNOT widen thresholds while an active run is bound to
// a policy with stricter values.
func (s *PgStore) CreatePolicy(ctx context.Context, tenantID string, req domain.CreatePolicyRequest, principalID string) (*domain.ReconciliationPolicy, error) {
	var pol domain.ReconciliationPolicy
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		// 1. Every policy bound to an active run for this legal entity is a
		// constraint, not just the newest one. A run bound to an older,
		// stricter policy must not have its tolerance widened underneath it
		// just because a newer, looser policy also exists.
		rows, err := tx.Query(ctx, `
			SELECT p.max_unmatched_count, p.max_unmatched_pct,
			       p.max_unresolved_amount, p.currency
			FROM reconciliation_runs r
			JOIN reconciliation_policies p ON p.policy_id = r.policy_id
			WHERE r.tenant_id = $1
			  AND r.legal_entity_id = $2
			  AND r.status = ANY($3)
			  AND r.policy_id IS NOT NULL
		`, tenantID, req.LegalEntityID, activeRunStatuses)
		if err != nil {
			return err
		}
		for rows.Next() {
			var boundCount int
			var boundPct, boundAmount exact.Decimal
			var boundCurrency string
			if err := rows.Scan(&boundCount, &boundPct, &boundAmount, &boundCurrency); err != nil {
				rows.Close()
				return err
			}
			if req.MaxUnmatchedCount > boundCount || req.MaxUnmatchedPct.Cmp(boundPct) > 0 {
				rows.Close()
				return domain.ErrPolicyWouldWidenActiveRun
			}
			// A currency change makes the two amounts incomparable. The
			// service has no FX basis, so it cannot prove the new amount is
			// not wider; refuse while a run is bound rather than guess.
			if req.Currency != boundCurrency {
				rows.Close()
				return domain.ErrPolicyWouldWidenActiveRun
			}
			if req.MaxUnresolvedAmount.Cmp(boundAmount) > 0 {
				rows.Close()
				return domain.ErrPolicyWouldWidenActiveRun
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		// 2. Assign next version number for this tenant+legal_entity.
		var maxVersion int
		vRow := tx.QueryRow(ctx, `
			SELECT COALESCE(MAX(policy_version),0)
			FROM reconciliation_policies
			WHERE tenant_id = $1 AND legal_entity_id = $2
		`, tenantID, req.LegalEntityID)
		if err := vRow.Scan(&maxVersion); err != nil {
			return err
		}
		nextVersion := maxVersion + 1

		// 3. Insert.
		polRow := tx.QueryRow(ctx, `
			INSERT INTO reconciliation_policies (
				tenant_id, legal_entity_id, policy_version,
				max_unmatched_count, max_unmatched_pct, max_unresolved_amount,
				currency, rationale, effective_from, created_by_principal_id
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			RETURNING `+policySelectColumns,
			tenantID, req.LegalEntityID, nextVersion,
			req.MaxUnmatchedCount, req.MaxUnmatchedPct, req.MaxUnresolvedAmount,
			req.Currency, req.Rationale, req.EffectiveFrom, principalID,
		)
		return scanPolicy(polRow, &pol)
	}, func() (int, any) { return 201, &pol })
	if err != nil {
		return nil, mapPgError(err)
	}
	return &pol, nil
}

// ── GetCurrentPolicy ─────────────────────────────────────────────────────────

func (s *PgStore) GetCurrentPolicy(ctx context.Context, tenantID, legalEntityID string) (*domain.ReconciliationPolicy, error) {
	var pol domain.ReconciliationPolicy
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+policySelectColumns+`
			FROM reconciliation_policies
			WHERE tenant_id = $1 AND legal_entity_id = $2
			ORDER BY policy_version DESC
			LIMIT 1
		`, tenantID, legalEntityID)
		return scanPolicy(row, &pol)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrPolicyNotFound
		}
		return nil, mapPgError(err)
	}
	return &pol, nil
}

// ── GetPolicy ────────────────────────────────────────────────────────────────

func (s *PgStore) GetPolicy(ctx context.Context, tenantID, policyID string) (*domain.ReconciliationPolicy, error) {
	var pol domain.ReconciliationPolicy
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT `+policySelectColumns+`
			FROM reconciliation_policies
			WHERE policy_id = $1 AND tenant_id = $2
		`, policyID, tenantID)
		return scanPolicy(row, &pol)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrPolicyNotFound
		}
		return nil, mapPgError(err)
	}
	return &pol, nil
}

// ── BindPolicy ────────────────────────────────────────────────────────────────

// BindPolicy attaches a policy to a DRAFT run. Once the run moves past DRAFT
// the policy reference is locked.
func (s *PgStore) BindPolicy(ctx context.Context, tenantID, runID, policyID string) (*domain.ReconciliationRun, error) {
	var run domain.ReconciliationRun
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		// Verify policy belongs to tenant.
		var polVersion int
		var maxCount int
		var maxPct, maxAmount exact.Decimal
		var currency, policyEntity string
		polRow := tx.QueryRow(ctx, `
			SELECT policy_version, max_unmatched_count, max_unmatched_pct,
			       max_unresolved_amount, currency, legal_entity_id::text
			FROM reconciliation_policies
			WHERE policy_id = $1 AND tenant_id = $2
		`, policyID, tenantID)
		if err := polRow.Scan(&polVersion, &maxCount, &maxPct, &maxAmount, &currency, &policyEntity); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrPolicyNotFound
			}
			return err
		}
		// BR-11a: a run is governed only by its own entity's policy.
		var runEntity string
		var runVersion int64
		if err := tx.QueryRow(ctx, `SELECT legal_entity_id::text, version FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2 FOR UPDATE`,
			runID, tenantID).Scan(&runEntity, &runVersion); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRunNotFound
			}
			return err
		}
		// BR-13: the caller binds a policy to the version of the run they read (If-Match), under the row lock.
		if err := domain.CheckExpectedVersion(ctx, runVersion); err != nil {
			return err
		}
		if runEntity != policyEntity {
			return domain.ErrEntityScopeMismatch
		}

		tag, err := tx.Exec(ctx, `
			UPDATE reconciliation_runs
			SET policy_id = $1, policy_version = $2,
			    max_unmatched_count = $3, max_unmatched_pct = $4,
			    max_unresolved_amount = $5, policy_currency = $6,
			    updated_at = now()
			WHERE run_id = $7 AND tenant_id = $8 AND status = 'DRAFT'
		`, policyID, polVersion, maxCount, maxPct, maxAmount, currency, runID, tenantID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrRunInvalidTransition
		}

		row := tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2`, runID, tenantID)
		return scanRun(row, &run)
	}, func() (int, any) { return 200, &run })
	if err != nil {
		return nil, mapPgError(err)
	}
	return &run, nil
}

// evaluateCertification runs every check a certification depends on, on the evidence as it stands in tx, and returns
// the figures the certificate and its manifest record. It writes nothing. CertifyRun calls it under the exclusive
// account locks; the certification preview (BR-13, D1) calls it in a read-only snapshot, so what a reviewer is shown
// and what is certified are computed by the same code. The caller supplies the run (loaded, and locked if it will
// write) and the principal whose independence from the preparers is being tested.
func (s *PgStore) evaluateCertification(ctx context.Context, tx pgx.Tx, tenantID, runID, certifierPrincipalID string,
	run *domain.ReconciliationRun) (certifyEvidence, *domain.BalanceProof, error) {
	// 4. Population must be frozen.
	if run.PopulationID == nil {
		return certifyEvidence{}, nil, domain.ErrRunPopulationNotFrozen
	}
	// 4a. BR-02a: and frozen with its BOOK side. A bank-only population
	// (frozen before BR-02a) never enumerated the books, so it can't show
	// that nothing exists only there; it must be reperformed, not certified.
	var sides int
	if err := tx.QueryRow(ctx, `
		SELECT population_sides FROM reconciliation_populations
		WHERE population_id = $1 AND tenant_id = $2::uuid
	`, *run.PopulationID, tenantID).Scan(&sides); err != nil {
		return certifyEvidence{}, nil, err
	}
	if sides != 2 {
		return certifyEvidence{}, nil, domain.ErrBookPopulationRequired
	}

	// 4b. Run-level SoD: the certifier must be independent of EVERYONE who
	// prepared this run — its creator, the principal who froze its
	// population, every proposer and matcher of record in the frozen
	// population, and (through the creator of a reperformed run) whoever
	// reperformed it. Line-level maker-checker already blocks
	// self-confirmation for an individual PENDING_CONFIRMATION match
	// (ConfirmMatch); this is the run-level analogue, using the complete
	// preparer set rather than only the matcher of the last line.
	prepRows, err := tx.Query(ctx, `
		WITH auto AS (
			-- BR-17g: an automatic match belongs to this run's preparation when this run proposed it
			-- OR when it touches a line of this run's population. Keying by run_id alone missed a
			-- match carried over from a superseded run: its engine identity (recorded on the group,
			-- and possibly not the configured one) was outside the successor's preparer set.
			-- Any state counts, rejected and reversed included, as before.
			SELECT g.proposed_by_principal_id AS proposer, g.executed_by_principal_id AS executor,
			       g.decided_by_principal_id AS checker
			FROM bank_match_groups g
			WHERE g.tenant_id = $2::uuid AND g.method = 'AUTOMATIC'
			  AND (g.run_id = $1 OR EXISTS (
			        SELECT 1 FROM bank_match_group_bank_items bi
			        JOIN reconciliation_population_lines pl
			          ON pl.statement_line_id = bi.statement_line_id AND pl.tenant_id = bi.tenant_id
			        WHERE bi.match_group_id = g.match_group_id AND bi.tenant_id = g.tenant_id
			          AND pl.population_id = $3 AND pl.included = TRUE))
		)
		SELECT DISTINCT principal_id
		FROM (
			SELECT created_by_principal_id AS principal_id
			FROM reconciliation_runs
			WHERE run_id = $1 AND tenant_id = $2::uuid
			UNION
			SELECT frozen_by_principal_id
			FROM reconciliation_populations
			WHERE population_id = $3 AND tenant_id = $2::uuid
			UNION
			SELECT sl.matched_by_principal_id
			FROM statement_lines sl
			JOIN reconciliation_population_lines pl ON pl.statement_line_id = sl.statement_line_id
			WHERE pl.population_id = $3 AND pl.tenant_id = $2::uuid AND pl.included = TRUE
			  AND sl.matched_by_principal_id IS NOT NULL
			UNION
			SELECT sl.proposed_by_principal_id
			FROM statement_lines sl
			JOIN reconciliation_population_lines pl ON pl.statement_line_id = sl.statement_line_id
			WHERE pl.population_id = $3 AND pl.tenant_id = $2::uuid AND pl.included = TRUE
			  AND sl.proposed_by_principal_id IS NOT NULL
			UNION
			-- BR-02c: declaring a reconciling item explains part of the
			-- population, so the declarer prepared it.
			SELECT declared_by_principal_id
			FROM reconciling_items
			WHERE population_id = $3 AND tenant_id = $2::uuid AND status <> 'REJECTED'
			UNION
			-- BR-04a: every identity of an automatic match of this run, in
			-- any state: the human preparer, the engine that executed it,
			-- and the human checker of a proposal. Certification stays
			-- attributable to someone who did none of it.
			SELECT proposer FROM auto
			UNION
			SELECT executor FROM auto
			UNION
			SELECT checker FROM auto
			UNION
			-- BR-17h (CTO directive D3): a successor of a governed supersession is certified by someone
			-- independent of whoever requested, approved or executed the amendment.
			SELECT q.requested_by FROM run_supersession_requests q
			WHERE q.successor_run_id = $1 AND q.tenant_id = $2::uuid
			UNION
			SELECT q.decided_by FROM run_supersession_requests q
			WHERE q.successor_run_id = $1 AND q.tenant_id = $2::uuid
			UNION
			SELECT q.executed_by FROM run_supersession_requests q
			WHERE q.successor_run_id = $1 AND q.tenant_id = $2::uuid
		) p
		WHERE principal_id IS NOT NULL AND principal_id <> ''
	`, runID, tenantID, *run.PopulationID)
	if err != nil {
		return certifyEvidence{}, nil, err
	}
	var preparers []string
	for prepRows.Next() {
		var principalID string
		if err := prepRows.Scan(&principalID); err != nil {
			prepRows.Close()
			return certifyEvidence{}, nil, err
		}
		preparers = append(preparers, principalID)
	}
	prepRows.Close()
	if err := prepRows.Err(); err != nil {
		return certifyEvidence{}, nil, err
	}
	// BR-04a: the matching engine's configured service identity never
	// certifies, on any run (a service identity is not an authorized owner).
	if id := strings.TrimSpace(s.engineIdentity); id != "" {
		preparers = append(preparers, id)
	}
	if err := domain.CheckCertifierIndependence(certifierPrincipalID, preparers); err != nil {
		return certifyEvidence{}, nil, err
	}

	// 5. Count every included line that is not MATCHED as unresolved.
	// UNMATCHED, EXCEPTION and PENDING_CONFIRMATION are all unresolved:
	// an exception is an explained-but-unreconciled item, and a pending
	// proposal has not been approved by a checker yet. Counting only
	// UNMATCHED let a run certify with either of those still outstanding.
	var unresolvedCount int
	umRow := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM statement_lines sl
		JOIN reconciliation_population_lines pl ON pl.statement_line_id = sl.statement_line_id
		WHERE pl.population_id = $1 AND pl.tenant_id = $2::uuid AND pl.included = TRUE
		  AND sl.status <> 'MATCHED'
	`, *run.PopulationID, tenantID)
	if err := umRow.Scan(&unresolvedCount); err != nil {
		return certifyEvidence{}, nil, err
	}

	// 5b. BR-02a: every BOOK item must be accounted for too. A book item
	// is matched when its journal is the counterpart of a MATCHED bank
	// line in this population (single-journal or many-to-one). Anything
	// else exists only in the books (a duplicate posting, an uncleared
	// cheque) and is unresolved exactly like an unmatched bank line.
	//
	// BR-02c: an unmatched book item with an APPROVED (or since CLEARED)
	// reconciling item is an explained timing difference, not an
	// unresolved one; the certificate records how many it relied on and
	// their total ("Pass with Approved Exceptions", ZS-CONTROL-001 §7).
	var bookUnresolvedCount, bookMatchedCount, approvedItemCount int
	var approvedItemText string
	if err := tx.QueryRow(ctx, matchedJournalsCTE+`,
		approved AS (
			SELECT book_record_id FROM reconciling_items
			WHERE population_id = $1 AND tenant_id = $2::uuid AND status IN ('APPROVED', 'CLEARED')
		)
		SELECT COUNT(*) FILTER (WHERE mj.journal_id IS NULL AND a.book_record_id IS NULL),
		       COUNT(*) FILTER (WHERE mj.journal_id IS NOT NULL),
		       COUNT(*) FILTER (WHERE mj.journal_id IS NULL AND a.book_record_id IS NOT NULL),
		       COALESCE(SUM(b.amount) FILTER (WHERE mj.journal_id IS NULL AND a.book_record_id IS NOT NULL), 0)::text
		FROM reconciliation_book_population_lines b
		LEFT JOIN matched_journals mj ON mj.journal_id = b.journal_id
		LEFT JOIN approved a ON a.book_record_id = b.record_id
		WHERE b.population_id = $1 AND b.tenant_id = $2::uuid
	`, *run.PopulationID, tenantID).Scan(&bookUnresolvedCount, &bookMatchedCount, &approvedItemCount, &approvedItemText); err != nil {
		return certifyEvidence{}, nil, err
	}
	unresolvedCount += bookUnresolvedCount
	approvedItemAmount, err := exact.Parse(approvedItemText)
	if err != nil {
		return certifyEvidence{}, nil, fmt.Errorf("certify run: approved reconciling item total: %w", err)
	}

	// 6. Count matched lines within the frozen population.
	var matchedCount int
	mRow := tx.QueryRow(ctx, `
		SELECT COUNT(*)
		FROM statement_lines sl
		JOIN reconciliation_population_lines pl ON pl.statement_line_id = sl.statement_line_id
		WHERE pl.population_id = $1 AND pl.tenant_id = $2::uuid AND pl.included = TRUE
		  AND sl.status = 'MATCHED'
	`, *run.PopulationID, tenantID)
	if err := mRow.Scan(&matchedCount); err != nil {
		return certifyEvidence{}, nil, err
	}
	// matchedCount stays the bank lines matched: it is the certificate's
	// matched_line_count. (BR-02a added the book side's matched items to
	// it, which over-reported the certificate; fixed in BR-02c.) The
	// tolerance ratio is over the whole two-sided population.
	populationSize := unresolvedCount + matchedCount + bookMatchedCount + approvedItemCount

	// 6b. CTO directive D2.3: an item nobody has decided is unexplained, however large the policy tolerance.
	var pendingItems int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM reconciling_items
		WHERE population_id = $1 AND tenant_id = $2::uuid AND status = 'PENDING_APPROVAL'`,
		*run.PopulationID, tenantID).Scan(&pendingItems); err != nil {
		return certifyEvidence{}, nil, err
	}
	if pendingItems > 0 {
		return certifyEvidence{}, nil, domain.ErrReconcilingItemsPending
	}

	// 7. Policy check.
	if run.MaxUnmatchedCount >= 0 && unresolvedCount > run.MaxUnmatchedCount {
		// Check pct tolerance only if count check fails.
		totalLines := populationSize
		if totalLines > 0 {
			// Exact ratio (BR-01): unresolved/total as a fraction, never a
			// float64 that 1/3 or 0.3333 can't be held in exactly.
			unmatchedPct := big.NewRat(int64(unresolvedCount), int64(totalLines))
			if unmatchedPct.Cmp(run.MaxUnmatchedPct.Rat()) > 0 {
				return certifyEvidence{}, nil, domain.ErrMaterialResidualBlocked
			}
		} else {
			return certifyEvidence{}, nil, domain.ErrMaterialResidualBlocked
		}
	}

	// 7b. Unresolved exposure, in the currency the run pinned at bind
	// time. MaxUnresolvedAmount was stored on the policy but never
	// applied; a count/per cent tolerance alone lets one enormous
	// exception through. A line in another currency cannot be assessed
	// without an FX basis, so that is refused rather than assumed within
	// tolerance.
	if run.PolicyID != nil {
		// Exact (BR-01): the unresolved exposure is summed as NUMERIC in
		// SQL and read as text, and the limit is the run's pinned exact
		// decimal. Neither side is rounded to cents or passed through
		// float64, which let a run one cent over its limit certify.
		var exposureText string
		var foreignCurrencyCount int
		// BR-02a: the BOOK side's unmatched items are exposure too: a
		// duplicate posting is as material as an unrecorded bank fee.
		exRow := tx.QueryRow(ctx, matchedJournalsCTE+`,
		unresolved AS (
			SELECT sl.amount, sl.currency_code AS currency
			FROM statement_lines sl
			JOIN reconciliation_population_lines pl ON pl.statement_line_id = sl.statement_line_id
			WHERE pl.population_id = $1 AND pl.tenant_id = $2::uuid AND pl.included = TRUE
			  AND sl.status <> 'MATCHED'
			UNION ALL
			SELECT b.amount, b.currency
			FROM reconciliation_book_population_lines b
			LEFT JOIN matched_journals mj ON mj.journal_id = b.journal_id
			WHERE b.population_id = $1 AND b.tenant_id = $2::uuid AND mj.journal_id IS NULL
			  AND NOT EXISTS (
				SELECT 1 FROM reconciling_items ri
				WHERE ri.population_id = b.population_id AND ri.book_record_id = b.record_id
				  AND ri.status IN ('APPROVED', 'CLEARED'))
		)
		SELECT COALESCE(SUM(ABS(amount)), 0)::text,
		       COUNT(*) FILTER (WHERE currency <> $3)::int
		FROM unresolved
		`, *run.PopulationID, tenantID, run.PolicyCurrency)
		if err := exRow.Scan(&exposureText, &foreignCurrencyCount); err != nil {
			return certifyEvidence{}, nil, err
		}
		if foreignCurrencyCount > 0 {
			return certifyEvidence{}, nil, domain.ErrUnresolvedExposureUnassessable
		}
		exposure, ok := new(big.Rat).SetString(exposureText)
		if !ok {
			return certifyEvidence{}, nil, fmt.Errorf("certify run: unreadable unresolved exposure %q", exposureText)
		}
		if exposure.Cmp(run.MaxUnresolvedAmount.Rat()) > 0 {
			return certifyEvidence{}, nil, domain.ErrMaterialResidualBlocked
		}
	}

	// 7c. BR-02b: the balance proof, last, so every earlier refusal keeps
	// its own reason. "Statement closing balance = book cash balance +/-
	// approved reconciling items" (ZS-CONTROL-001 §14), exactly: no
	// tolerance converts a missing or duplicate record into a valid one
	// (invariant 5), and a proof that can't be evaluated is never a pass
	// (§1, negative path 09).
	proof, err := computeBalanceProof(ctx, tx, tenantID, run)
	if err != nil {
		return certifyEvidence{}, nil, err
	}
	if err := s.checkPredecessorChain(ctx, tx, tenantID, run, proof); err != nil {
		return certifyEvidence{}, nil, err
	}
	if !proof.Result.Certifiable() {
		return certifyEvidence{}, nil, balanceProofError(proof)
	}
	return certifyEvidence{
		unresolvedCount: unresolvedCount, matchedCount: matchedCount, bookMatchedCount: bookMatchedCount,
		approvedCount: approvedItemCount, approvedAmount: approvedItemAmount, preparers: preparers,
	}, proof, nil
}

// ── CertifyRun ────────────────────────────────────────────────────────────────

// CertifyRun certifies the run if policy thresholds are met. Writes a
// reconciliation_certificates row and transitions run to CERTIFIED.
// Idempotent on the same run_id.
func (s *PgStore) CertifyRun(ctx context.Context, tenantID, runID, certifierPrincipalID, correlationID string) (*domain.ReconciliationCertificate, bool, error) {
	var cert domain.ReconciliationCertificate
	var created bool

	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		// BR-17c: certification reads many tables in separate statements; the exclusive account and
		// account-day locks make those reads one consistent view (every writer has committed or is refused).
		if err := s.lockRunAccountDay(ctx, tx, tenantID, runID, accountLockExclusive); err != nil {
			return err
		}
		// 1. Load and lock the run. Two certifiers racing must serialise here:
		// the second waits, then sees CERTIFIED and returns the original
		// certificate instead of inserting a second one.
		runRow := tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2 FOR UPDATE`, runID, tenantID)
		var run domain.ReconciliationRun
		if err := scanRun(runRow, &run); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRunNotFound
			}
			return err
		}

		// 2. Idempotent: already certified → return existing cert.
		if run.Status == domain.RunStatusCertified {
			certRow := tx.QueryRow(ctx, `
				SELECT certificate_id, tenant_id, legal_entity_id, bank_account_id,
				       statement_date::text, matched_line_count, certified_by_principal_id,
				       certified_at, correlation_id, run_id, population_id, population_version,
				       approved_reconciling_item_count, approved_reconciling_item_amount,
				       `+certBalanceColumns+`
				FROM reconciliation_certificates
				WHERE run_id = $1 AND tenant_id = $2
			`, runID, tenantID)
			if err := certRow.Scan(append([]any{
				&cert.CertificateID, &cert.TenantID, &cert.LegalEntityID, &cert.BankAccountID,
				&cert.StatementDate, &cert.MatchedLineCount, &cert.CertifiedByPrincipalID,
				&cert.CertifiedAt, &cert.CorrelationID,
				&cert.RunID, &cert.PopulationID, &cert.PopulationVersion,
				&cert.ApprovedReconcilingItemCount, &cert.ApprovedReconcilingItemAmount,
			}, certBalanceTargets(&cert)...)...); err != nil {
				return err
			}
			created = false
			return nil
		}

		// 2b. BR-13: the caller certifies the version of the run they read (If-Match), under the row lock.
		// After the idempotent replay above, which must still answer a retry whose version has since moved.
		if err := domain.CheckExpectedVersion(ctx, run.Version); err != nil {
			return err
		}

		// 3. Validate state: must be RUNNING, EXCEPTIONS_OPEN, or READY_FOR_CERTIFICATION.
		switch run.Status {
		case domain.RunStatusRunning, domain.RunStatusExceptionsOpen,
			domain.RunStatusReadyForCertification, domain.RunStatusReperformed:
			// ok
		case domain.RunStatusSuperseded:
			return domain.ErrRunSuperseded
		default:
			return domain.ErrRunInvalidTransition
		}

		// BR-17h, CTO directive D3.2: a governed successor is certified only under a fresh period authorization.
		// The handler consumes the close service's grant; this is the backstop for any other caller of the store.
		if s.governedSupersede {
			var governedSuccessor bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_supersession_requests
				WHERE successor_run_id = $1 AND tenant_id = $2 AND status = 'EXECUTED')`, runID, tenantID).Scan(&governedSuccessor); err != nil {
				return err
			}
			if _, granted := domain.PeriodAuthorizationFrom(ctx); governedSuccessor && !granted {
				return domain.ErrSuccessorCertificationNeedsGrant
			}
		}

		ev, proof, err := s.evaluateCertification(ctx, tx, tenantID, runID, certifierPrincipalID, &run)
		if err != nil {
			return err
		}
		// BR-13 D1: bind the certification to the evidence the certifier reviewed. Recomputed here under the
		// exclusive locks from the same code the preview used; the caller's value is only compared, never stored.
		fp, err := reviewFingerprint(ctx, tx, tenantID, &run, proof, ev)
		if err != nil {
			return err
		}
		claimed, supplied := domain.ProtectedFingerprint(ctx)
		if supplied {
			if claimed != fp {
				return domain.ErrFingerprintMismatch
			}
		} else if s.requireFingerprint {
			return domain.ErrFingerprintRequired
		}
		unresolvedCount, matchedCount, bookMatchedCount := ev.unresolvedCount, ev.matchedCount, ev.bookMatchedCount
		approvedItemCount, approvedItemAmount, preparers := ev.approvedCount, ev.approvedAmount, ev.preparers

		now := time.Now().UTC()

		// 8. Write certificate.
		certRow := tx.QueryRow(ctx, `
			INSERT INTO reconciliation_certificates (
				certificate_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
				matched_line_count, certified_by_principal_id, certified_at,
				correlation_id, run_id, population_id, population_version,
				approved_reconciling_item_count, approved_reconciling_item_amount,
				balance_result, balance_currency, statement_closing_balance, book_balance,
				open_reconciling_item_count, open_reconciling_item_amount, unexplained_difference
			) VALUES (gen_random_uuid(), $1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,
			          $14,$15,$16::numeric,$17::numeric,$18,$19::numeric,$20::numeric)
			RETURNING certificate_id, tenant_id, legal_entity_id, bank_account_id,
			          statement_date::text, matched_line_count, certified_by_principal_id,
			          certified_at, correlation_id, run_id, population_id, population_version,
			          approved_reconciling_item_count, approved_reconciling_item_amount,
			          `+certBalanceColumns+`, evidence_cutoff_seq
		`,
			tenantID, run.LegalEntityID, run.BankAccountID, run.StatementDate,
			// BR-17e: certified_at is replaced by the database clock (clock_timestamp()) by a trigger, and
			// evidence_cutoff_seq is taken from the evidence sequence there too; the value passed is ignored.
			matchedCount, certifierPrincipalID, now,
			correlationID, runID, run.PopulationID, run.PopulationVersion,
			approvedItemCount, approvedItemAmount,
			string(proof.Result), proof.Currency, proof.StatementClosingBalance.String(), proof.BookBalance.String(),
			proof.OpenReconcilingItemCount, proof.OpenReconcilingItemAmount.String(), proof.UnexplainedDifference.String(),
		)
		var evidenceCutoff *int64
		if err := certRow.Scan(append(append([]any{
			&cert.CertificateID, &cert.TenantID, &cert.LegalEntityID, &cert.BankAccountID,
			&cert.StatementDate, &cert.MatchedLineCount, &cert.CertifiedByPrincipalID,
			&cert.CertifiedAt, &cert.CorrelationID,
			&cert.RunID, &cert.PopulationID, &cert.PopulationVersion,
			&cert.ApprovedReconcilingItemCount, &cert.ApprovedReconcilingItemAmount,
		}, certBalanceTargets(&cert)...), &evidenceCutoff)...); err != nil {
			return err
		}
		if evidenceCutoff == nil {
			return fmt.Errorf("certify run: the database did not stamp an evidence cutoff on the certificate")
		}

		// 8a. BR-17j: the authority and independence this certificate was issued under (PDP decision revalidated
		// here, SoD outcome and the preparer set it was tested against), in the same transaction.
		if err := writeCertificateAuthority(ctx, tx, tenantID, &run, &cert, certifierPrincipalID, preparers); err != nil {
			return err
		}

		// 8b. BR-02c: this run's certified matches clear earlier outstanding
		// items for the same bank account whose journal they match. Clearing
		// is the authoritative event (§20), never a status command.
		clearedItems, err := s.clearReconcilingItems(ctx, tx, tenantID, &run, *run.PopulationID, certifierPrincipalID, correlationID)
		if err != nil {
			return err
		}

		// 8c. BR-17e: the evidence this certificate was issued on, as canonical JSON with its digest, in the
		// same transaction and under the same locks. A certificate for a run cannot commit without it.
		manifestDigest, err := writeCertificateManifest(ctx, tx, tenantID, &run, &cert, proof, certifyEvidence{
			unresolvedCount: unresolvedCount, matchedCount: matchedCount, bookMatchedCount: bookMatchedCount,
			approvedCount: approvedItemCount, approvedAmount: approvedItemAmount, preparers: preparers, clearedItems: clearedItems,
		}, *evidenceCutoff, fp)
		if err != nil {
			return err
		}

		// 8d. D1.6: record what basis the certifier certified on (a verified fingerprint, or none), by whom, and the manifest it
		// matched. Append-only, same transaction and locks.
		if err := writeCertificationAttestation(ctx, tx, tenantID, &cert, supplied, fp, run.Version, manifestDigest); err != nil {
			return err
		}

		// 9. Advance run to CERTIFIED.
		if _, err := tx.Exec(ctx, `
			UPDATE reconciliation_runs
			SET status = 'CERTIFIED',
			    certified_by_principal_id = $1, certified_at = $2,
			    updated_at = now()
			WHERE run_id = $3 AND tenant_id = $4
		`, certifierPrincipalID, cert.CertifiedAt, runID, tenantID); err != nil {
			return err
		}

		// 9b. BR-17h D3.3: the effective pointer moves to this certificate, atomically with it (a successor's
		// certification promotes a pending amendment; the prior certificate stays as issued).
		replaced, amendmentRequest, err := promoteEffectiveCertificate(ctx, tx, tenantID, &run, cert.CertificateID, certifierPrincipalID)
		if err != nil {
			return err
		}

		created = true
		promotion := map[string]any{}
		if replaced != nil {
			promotion["promoted_from_certificate_id"] = *replaced
			if amendmentRequest != nil {
				promotion["amendment_request_id"] = *amendmentRequest
			}
		}
		return s.enqueueReconciliationEvent(ctx, tx, "run.certified", "reconciliation.run.certified",
			tenantID, run.LegalEntityID, runID, certifierPrincipalID, correlationID, mergeEventData(promotion, map[string]any{
				"run_id":             runID,
				"certificate_id":     cert.CertificateID,
				"tenant_id":          tenantID,
				"bank_account_id":    run.BankAccountID,
				"statement_date":     run.StatementDate,
				"matched_line_count": cert.MatchedLineCount,
				// BR-02c: the approved timing differences this certificate relied on.
				"approved_reconciling_item_count":  cert.ApprovedReconcilingItemCount,
				"approved_reconciling_item_amount": cert.ApprovedReconcilingItemAmount,
				// BR-02b: the balance proof it relied on.
				"balance_result":               proof.Result,
				"balance_currency":             proof.Currency,
				"statement_closing_balance":    proof.StatementClosingBalance,
				"book_balance":                 proof.BookBalance,
				"open_reconciling_item_count":  proof.OpenReconcilingItemCount,
				"open_reconciling_item_amount": proof.OpenReconcilingItemAmount,
				"unexplained_difference":       proof.UnexplainedDifference,
			}))
	}, func() (int, any) { return createdStatus(created), &cert })
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return &cert, created, nil
}

// ── SupersedeRun ──────────────────────────────────────────────────────────────

// SupersedeRun marks an existing run as SUPERSEDED and creates a new DRAFT
// run for the same account+date. Used when late data arrives after certification
// and reperformance is required. The original run and its certificate are
// preserved (append-only). Returns the new DRAFT run.
func (s *PgStore) SupersedeRun(ctx context.Context, tenantID, existingRunID, principalID, correlationID string) (*domain.ReconciliationRun, error) {
	var newRun domain.ReconciliationRun
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		return s.supersedeInTx(ctx, tx, tenantID, existingRunID, principalID, correlationID, false, &newRun)
	}, func() (int, any) { return 201, &newRun })
	if err != nil {
		return nil, mapPgError(err)
	}

	s.log.Info("run superseded", zap.String("old_run_id", existingRunID), zap.String("new_run_id", newRun.RunID))
	return &newRun, nil
}

// supersedeInTx is the supersede transition inside the caller's transaction, shared by the plain reperform route
// and the governed execution (BR-17h), so the two can never disagree on what superseding means.
func (s *PgStore) supersedeInTx(ctx context.Context, tx pgx.Tx, tenantID, existingRunID, principalID, correlationID string, governed bool, newRun *domain.ReconciliationRun) error {
	// BR-17c: advisory locks first, then the run row, so the order is the same everywhere.
	if err := s.lockRunAccountDay(ctx, tx, tenantID, existingRunID, accountLockExclusive); err != nil {
		return err
	}
	// 1. Load and LOCK the existing run (BR-17b): two concurrent supersedes of one run, or a
	// supersede racing a certification, serialise here, and the loser re-reads the new state.
	runRow := tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2 FOR UPDATE`, existingRunID, tenantID)
	var existing domain.ReconciliationRun
	if err := scanRun(runRow, &existing); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrRunNotFound
		}
		return err
	}
	// BR-17h (CTO directive D3): a CERTIFIED run is amended only through the governed request, and the governed
	// path supersedes nothing else. The plain route keeps working for runs that are not yet certified.
	if existing.Status == domain.RunStatusCertified && !governed && s.governedSupersede {
		return domain.ErrSupersedeRequiresGovernance
	}
	if governed && existing.Status != domain.RunStatusCertified {
		return domain.ErrRunInvalidTransition
	}
	switch existing.Status {
	case domain.RunStatusSuperseded:
		// Idempotent retry: the same correlation id that superseded this run gets its successor back.
		if existing.SupersededByRunID != nil && correlationID != "" {
			var prior domain.ReconciliationRun
			row := tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2`, *existing.SupersededByRunID, tenantID)
			if err := scanRun(row, &prior); err == nil && prior.CorrelationID == correlationID {
				*newRun = prior
				return nil
			}
		}
		return domain.ErrRunSuperseded
	case domain.RunStatusFailed:
		// A FAILED run is not live: there is nothing to supersede, and a successor would start a day
		// that StartRun can already start.
		return domain.ErrRunInvalidTransition
	}

	// 1b. BR-13: the caller supersedes the version of the run they read (If-Match), under the row lock.
	if err := domain.CheckExpectedVersion(ctx, existing.Version); err != nil {
		return err
	}

	// 2. Retire the existing run FIRST (BR-17b): the one-live-run index forbids the successor while
	// the old run is live. superseded_by_run_id is set once the successor exists (step 4).
	if tag, err := tx.Exec(ctx, `
		UPDATE reconciliation_runs SET status = 'SUPERSEDED', updated_at = now()
		WHERE run_id = $1 AND tenant_id = $2 AND status NOT IN ('SUPERSEDED','FAILED')
	`, existingRunID, tenantID); err != nil {
		return err
	} else if tag.RowsAffected() != 1 {
		return domain.ErrRunInvalidTransition
	}

	// 3. Create the successor.
	newRunRow := tx.QueryRow(ctx, `
		INSERT INTO reconciliation_runs (
			tenant_id, legal_entity_id, bank_account_id, statement_date,
			status, prior_run_id, created_by_principal_id, correlation_id,
			policy_id, policy_version, max_unmatched_count, max_unmatched_pct,
			max_unresolved_amount, policy_currency, gl_cash_account_code
		) VALUES ($1,$2,$3,$4,'DRAFT',$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)
		RETURNING `+runSelectColumns,
		tenantID, existing.LegalEntityID, existing.BankAccountID, existing.StatementDate,
		existingRunID, principalID, correlationID,
		existing.PolicyID, existing.PolicyVersion,
		existing.MaxUnmatchedCount, existing.MaxUnmatchedPct,
		existing.MaxUnresolvedAmount, existing.PolicyCurrency,
		// BR-02a: the new run reads the same cash account's book side.
		existing.GLCashAccountCode,
	)
	if err := scanRun(newRunRow, newRun); err != nil {
		return err
	}

	// 3b. BR-17h D3.3: the prior certificate is kept as issued and the account-day's pointer is marked AMENDMENT_PENDING.
	if err := markAmendmentPending(ctx, tx, tenantID, &existing, newRun.RunID, principalID); err != nil {
		return err
	}

	// 4. Point the retired run's superseded_by_run_id at the successor.
	if _, err := tx.Exec(ctx, `
		UPDATE reconciliation_runs
		SET superseded_by_run_id = $1, updated_at = now()
		WHERE run_id = $2 AND tenant_id = $3
	`, newRun.RunID, existingRunID, tenantID); err != nil {
		return err
	}

	// Both events describe the one atomic transition (old run ends,
	// new run begins) — enqueued together so a listener can never see
	// one without the other.
	if err := s.enqueueReconciliationEvent(ctx, tx, "run.reperformed", "reconciliation.run.reperformed",
		tenantID, newRun.LegalEntityID, newRun.RunID, principalID, correlationID, map[string]any{
			"new_run_id":      newRun.RunID,
			"prior_run_id":    existingRunID,
			"tenant_id":       newRun.TenantID,
			"bank_account_id": newRun.BankAccountID,
			"statement_date":  newRun.StatementDate,
		}); err != nil {
		return err
	}
	return s.enqueueReconciliationEvent(ctx, tx, "run.superseded", "reconciliation.run.superseded",
		tenantID, existing.LegalEntityID, existingRunID, existing.CreatedByPrincipalID, existing.CorrelationID, map[string]any{
			"run_id":               existingRunID,
			"superseded_by_run_id": newRun.RunID,
			"tenant_id":            existing.TenantID,
			"bank_account_id":      existing.BankAccountID,
			"statement_date":       existing.StatementDate,
		})
}

// ListUnmatchedLinesInPopulation returns every UNMATCHED statement line
// belonging to a run's frozen population — the same join CertifyRun uses
// to count unmatched lines, reused here so RunAutomaticMatching can only
// ever act on lines that are genuinely part of THIS run's snapshot, not
// on any UNMATCHED line the caller happens to name.
func (s *PgStore) ListUnmatchedLinesInPopulation(ctx context.Context, tenantID, populationID string) ([]domain.StatementLine, error) {
	var lines []domain.StatementLine
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT sl.statement_line_id, sl.tenant_id, sl.legal_entity_id, sl.bank_account_id, sl.statement_date,
			       sl.amount, sl.currency_code, sl.bank_reference, sl.status,
			       sl.matched_journal_id, sl.matched_transaction_id, sl.matched_by_principal_id, sl.matched_at,
			       sl.exception_reason, sl.flagged_by_principal_id, sl.flagged_at,
			       sl.gl_cash_account_code, sl.correlation_id, sl.created_at,
			       sl.proposed_journal_id, sl.proposed_transaction_id, sl.proposed_by_principal_id, sl.proposed_at, sl.version
			FROM statement_lines sl
			JOIN reconciliation_population_lines pl ON pl.statement_line_id = sl.statement_line_id
			WHERE pl.population_id = $1 AND pl.tenant_id = $2::uuid AND pl.included = TRUE
			  AND sl.status = 'UNMATCHED'
		`, populationID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l domain.StatementLine
			if err := scanLine(rows, &l); err != nil {
				return err
			}
			lines = append(lines, l)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return lines, nil
}

// PeriodReconciliationStatus returns, per bank account of the entity with any
// run whose statement date falls in [periodStart, periodEnd]:
//
//   - the latest CERTIFIED, non-superseded run in the period (latest by
//     statement date, then by certification time) — the proof;
//   - the latest run of any status other than SUPERSEDED — the explanation
//     when there is no proof, or the proof is older than the latest attempt.
//
// Accounts with no run in the period are absent; the caller knows the
// entity's accounts (treasury) and reports those as unreconciled.
func (s *PgStore) PeriodReconciliationStatus(ctx context.Context, tenantID, legalEntityID, periodStart, periodEnd string) ([]domain.AccountReconciliationStatus, error) {
	byAccount := map[string]*domain.AccountReconciliationStatus{}
	var order []string
	get := func(id string) *domain.AccountReconciliationStatus {
		if a, ok := byAccount[id]; ok {
			return a
		}
		a := &domain.AccountReconciliationStatus{BankAccountID: id}
		byAccount[id] = a
		order = append(order, id)
		return a
	}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		for _, q := range []struct {
			certified bool
			sql       string
		}{
			{true, `
				SELECT DISTINCT ON (bank_account_id)
				       bank_account_id::text, run_id::text, statement_date::text, status,
				       certified_at, certified_by_principal_id
				  FROM reconciliation_runs
				 WHERE tenant_id = $1 AND legal_entity_id = $2
				   AND statement_date BETWEEN $3::date AND $4::date
				   AND status = 'CERTIFIED' AND superseded_by_run_id IS NULL
				 ORDER BY bank_account_id, statement_date DESC, certified_at DESC NULLS LAST, run_id`},
			{false, `
				SELECT DISTINCT ON (bank_account_id)
				       bank_account_id::text, run_id::text, statement_date::text, status,
				       certified_at, certified_by_principal_id
				  FROM reconciliation_runs
				 WHERE tenant_id = $1 AND legal_entity_id = $2
				   AND statement_date BETWEEN $3::date AND $4::date
				   AND status <> 'SUPERSEDED'
				 ORDER BY bank_account_id, statement_date DESC, created_at DESC, run_id`},
		} {
			rows, err := tx.Query(ctx, q.sql, tenantID, legalEntityID, periodStart, periodEnd)
			if err != nil {
				return err
			}
			for rows.Next() {
				var account string
				var d domain.RunStatusDigest
				if err := rows.Scan(&account, &d.RunID, &d.StatementDate, &d.Status, &d.CertifiedAt, &d.CertifiedByPrincipalID); err != nil {
					rows.Close()
					return err
				}
				digest := d
				if q.certified {
					get(account).LatestCertified = &digest
				} else {
					get(account).LatestRun = &digest
				}
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		// BR-17h D3.3/D3.4: an amendment in progress and the review requirements it raised are close blockers.
		pending, review, err := amendmentPendingAccounts(ctx, tx, tenantID, legalEntityID, periodStart, periodEnd)
		if err != nil {
			return err
		}
		for id := range pending {
			get(id).AmendmentPending = true
		}
		for id, runs := range review {
			get(id).ReviewRequiredRunIDs = runs
		}
		pointers, err := effectiveCertificates(ctx, tx, tenantID, legalEntityID, periodStart, periodEnd)
		if err != nil {
			return err
		}
		for id, p := range pointers {
			get(id).EffectiveCertificates = p
		}
		return nil
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	out := make([]domain.AccountReconciliationStatus, 0, len(order))
	for _, id := range order {
		out = append(out, *byAccount[id])
	}
	return out, nil
}

// ── PreviewCertification ──────────────────────────────────────────────────────

// PreviewCertification shows what certifying the run would certify, without writing anything and without taking the
// account locks (so it never makes a concurrent writer answer "busy"). It runs in one REPEATABLE READ read-only
// snapshot, so the figures, the blockers and the fingerprint describe a single consistent state, and it uses the
// same evaluateCertification and reviewFingerprint code CertifyRun does. A run the evidence of which cannot be
// certified reports its business reasons as blockers; infrastructure errors are errors.
func (s *PgStore) PreviewCertification(ctx context.Context, tenantID, runID, principalID string) (*domain.CertificationPreview, error) {
	out := &domain.CertificationPreview{RunID: runID, ApprovedItemAmount: "0"}
	err := s.withSnapshot(ctx, tenantID, func(tx pgx.Tx) error {
		runRow := tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2`, runID, tenantID)
		var run domain.ReconciliationRun
		if err := scanRun(runRow, &run); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRunNotFound
			}
			return err
		}
		out.RunVersion = run.Version
		switch run.Status {
		case domain.RunStatusRunning, domain.RunStatusExceptionsOpen, domain.RunStatusReadyForCertification, domain.RunStatusReperformed:
		case domain.RunStatusCertified:
			out.Blockers = []string{"the run is already certified"}
			return nil
		case domain.RunStatusSuperseded:
			out.Blockers = []string{domain.ErrRunSuperseded.Error()}
			return nil
		default:
			out.Blockers = []string{domain.ErrRunInvalidTransition.Error()}
			return nil
		}
		ev, proof, err := s.evaluateCertification(ctx, tx, tenantID, runID, principalID, &run)
		if err != nil {
			if domain.IsDomainError(err) {
				out.Blockers = []string{err.Error()}
				return nil
			}
			return err
		}
		fp, err := reviewFingerprint(ctx, tx, tenantID, &run, proof, ev)
		if err != nil {
			return err
		}
		out.Eligible = true
		out.ProtectedFingerprint = fp
		out.FingerprintVersion = fingerprintVersion
		out.UnresolvedCount, out.MatchedLineCount, out.BookMatchedCount = ev.unresolvedCount, ev.matchedCount, ev.bookMatchedCount
		out.ApprovedItemCount, out.ApprovedItemAmount = ev.approvedCount, ev.approvedAmount.String()
		out.BalanceResult = string(proof.Result)
		out.OpenReconcilingItemCount = proof.OpenReconcilingItemCount
		if proof.UnexplainedDifference != nil {
			out.UnexplainedDifference = proof.UnexplainedDifference.String()
		}
		return nil
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}
