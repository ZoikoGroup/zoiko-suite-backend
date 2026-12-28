package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"
	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

type PgStore struct {
	pool        *pgxpool.Pool
	log         *zap.Logger
	eventRegion string
}

type Option func(*PgStore)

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

// enqueueBankAccountEvent builds and enqueues a bank-account.* event.
func (s *PgStore) enqueueBankAccountEvent(ctx context.Context, tx pgx.Tx, fact, legacyType, tenantID, legalEntityID, aggregateID, actorID, correlationID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.treasury.bank-account." + fact,
		LegacyType:      legacyType,
		Service:         "treasury-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "bank-account",
		AggregateID:     aggregateID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s event: %w", fact, err)
	}
	return outbox.Enqueue(ctx, tx, env)
}

// enqueueTreasuryTransferEvent builds and enqueues a treasury-transfer.* event.
//
// TR-16 (A28): every transfer event names the legal entity that pays it
// (the source account's, which BNK-01 never changes in place) and carries
// the transfer's own correlation id, so a consumer can follow one transfer
// from creation to settlement. A transfer created without one (before
// correlation ids were required) is traced by its id.
func (s *PgStore) enqueueTreasuryTransferEvent(ctx context.Context, tx pgx.Tx, fact, legacyType string, t *domain.TreasuryTransfer, actorID string, data map[string]any) error {
	var legalEntityID string
	if err := tx.QueryRow(ctx, `SELECT legal_entity_id FROM bank_accounts WHERE tenant_id=$1 AND bank_account_id=$2`,
		t.TenantID, t.SourceBankAccountID).Scan(&legalEntityID); err != nil || legalEntityID == "" {
		// Not %w: a missing account must not read as the transfer's
		// pgx.ErrNoRows ("not found or wrong state") to the caller.
		return fmt.Errorf("resolve the legal entity of treasury transfer %s: source account %s: %v", t.TransferID, t.SourceBankAccountID, err)
	}
	correlationID := t.CorrelationID
	if correlationID == "" {
		correlationID = t.TransferID
	}
	tenantID, aggregateID := t.TenantID, t.TransferID
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.treasury.treasury-transfer." + fact,
		LegacyType:      legacyType,
		Service:         "treasury-svc",
		SchemaVersion:   treasuryTransferSchemaVersion(fact),
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "treasury-transfer",
		AggregateID:     aggregateID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s event: %w", fact, err)
	}
	return outbox.Enqueue(ctx, tx, env)
}

// treasuryTransferSchemaVersion is the payload schema version of a
// treasury-transfer.* event (contracts/events). ledger-posted is 1.1.0 since
// T8 containment added its settlement and accounting basis (TR-05a).
func treasuryTransferSchemaVersion(fact string) string {
	switch fact {
	case "ledger-posted", "approved", "submitted": // approved/submitted 1.1.0: TR-15b4b's rail_calendar and value_date
		return "1.1.0"
	}
	return "1.0.0"
}

// cashPositionSchemaVersion is the payload schema version of a
// cash-position.* event (contracts/events). calculated is 1.1.0 since TR-09
// added restrictions_unknown, 1.2.0 since TR-08 added translation; became-stale is 1.1.0 since TR-04 added its
// trigger (CALCULATION or AGED) and, for AGED, the timer's fields.
func cashPositionSchemaVersion(fact string) string {
	switch fact {
	case "calculated": // 1.2.0: TR-08's translation_partial and translation_policy_version
		return "1.2.0"
	case "became-stale": // 1.1.0: TR-04's trigger and timer fields
		return "1.1.0"
	}
	return "1.0.0"
}

// enqueueCashPositionEvent builds and enqueues a cash-position.* event.
func (s *PgStore) enqueueCashPositionEvent(ctx context.Context, tx pgx.Tx, fact, legacyType, tenantID, legalEntityID, aggregateID, actorID, correlationID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.treasury.cash-position." + fact,
		LegacyType:      legacyType,
		Service:         "treasury-svc",
		SchemaVersion:   cashPositionSchemaVersion(fact),
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "cash-position",
		AggregateID:     aggregateID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s event: %w", fact, err)
	}
	return outbox.Enqueue(ctx, tx, env)
}

// enqueueFXExposureEvent builds and enqueues an fx-exposure.* event.
func (s *PgStore) enqueueFXExposureEvent(ctx context.Context, tx pgx.Tx, fact, legacyType, tenantID, legalEntityID, aggregateID, actorID, correlationID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.treasury.fx-exposure." + fact,
		LegacyType:      legacyType,
		Service:         "treasury-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "fx-exposure",
		AggregateID:     aggregateID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s event: %w", fact, err)
	}
	return outbox.Enqueue(ctx, tx, env)
}

// enqueueEffectiveCashEvent builds and enqueues effective cash / liquidity events.
func (s *PgStore) enqueueEffectiveCashEvent(ctx context.Context, tx pgx.Tx, fact, legacyType, tenantID, legalEntityID, aggregateID, actorID, correlationID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.treasury.effective-cash." + fact,
		LegacyType:      legacyType,
		Service:         "treasury-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   legalEntityID,
		AggregateType:   "effective-cash",
		AggregateID:     aggregateID,
		CorrelationID:   correlationID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Internal,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s event: %w", fact, err)
	}
	return outbox.Enqueue(ctx, tx, env)
}

func (s *PgStore) withRLS(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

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

// bankAccountColumns is every bank-account read's projection. The last
// column is the account's CURRENT row in bank_account_identifier_tokens
// (migration 000015) — the real vault token, or '' when the account has
// none (domain.BankAccount.Tokenized). It is a correlated subquery on the
// unaliased table name, the same idiom banking-connector-svc's bnk02Columns
// uses, so the same projection works in SELECT ... FROM bank_accounts and
// in INSERT/UPDATE bank_accounts ... RETURNING alike.
const bankAccountColumns = `
	bank_account_id, tenant_id, legal_entity_id, account_name,
	masked_account_number, bank_identifier, currency_code, account_status,
	branch_ref, country, account_type, requested_operational_use, token_version,
	created_by_principal_id, suspend_reason, close_reason, created_at, updated_at, row_version,
	COALESCE((SELECT t.account_number_token FROM bank_account_identifier_tokens t
		WHERE t.bank_account_id = bank_accounts.bank_account_id AND t.superseded_by IS NULL), '')`

// scanBankAccount reads one bankAccountColumns row. TR-13: a masked
// account number stored before masking was enforced, as the caller sent
// it, is masked here, so no read (and nothing written from what was read)
// carries a real number.
func scanBankAccount(row pgx.Row, acct *domain.BankAccount) error {
	if err := row.Scan(&acct.BankAccountID, &acct.TenantID, &acct.LegalEntityID, &acct.AccountName,
		&acct.MaskedAccountNumber, &acct.BankIdentifier, &acct.CurrencyCode, &acct.AccountStatus,
		&acct.BranchRef, &acct.Country, &acct.AccountType, &acct.RequestedOperationalUse, &acct.TokenVersion,
		&acct.CreatedByPrincipalID, &acct.SuspendReason, &acct.CloseReason, &acct.CreatedAt, &acct.UpdatedAt, &acct.RowVersion,
		&acct.AccountNumberToken); err != nil {
		return err
	}
	acct.MaskedAccountNumber = domain.DisplayMaskedAccountNumber(acct.MaskedAccountNumber)
	return nil
}

// insertIdentifierToken writes acct's CURRENT token row (migration 000015)
// in tx, and supersedes whatever row previously stood for this account (a
// no-op UPDATE when there was none) — the same insert-then-supersede intent
// recordAccountHistory already uses for bank_account_history, but SUPERSEDE
// FIRST here: idx_bank_account_identifier_tokens_current is a unique partial
// index on (bank_account_id) WHERE superseded_by IS NULL, so inserting the
// new current row before clearing the old one's "current" status would
// violate it. The new token_id is generated client-side so the UPDATE can
// reference it before the row introducing it exists. source is WRITE for a
// brand-new account tokenized at RegisterBankAccount, ROTATION for
// RotateAccountIdentifierToken.
func insertIdentifierToken(ctx context.Context, tx pgx.Tx, acct *domain.BankAccount, source string) error {
	newTokenID := uuid.New().String()
	if _, err := tx.Exec(ctx, `
		UPDATE bank_account_identifier_tokens SET superseded_by = $1
		WHERE bank_account_id = $2 AND superseded_by IS NULL`,
		newTokenID, acct.BankAccountID); err != nil {
		return fmt.Errorf("supersede prior identifier token: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO bank_account_identifier_tokens (token_id, bank_account_id, tenant_id, account_number_token, source)
		VALUES ($1, $2, $3, $4, $5)`,
		newTokenID, acct.BankAccountID, acct.TenantID, acct.AccountNumberToken, source); err != nil {
		return fmt.Errorf("insert identifier token: %w", err)
	}
	return nil
}

// CreateBankAccount registers a new bank account. Idempotent on
// (tenant_id, correlation_id) when a correlation_id is supplied — a
// retried request returns the original row (created=false) rather than a
// second account.
func (s *PgStore) CreateBankAccount(ctx context.Context, acct *domain.BankAccount) (bool, error) {
	tenantID := tenantFromCtxOrFallback(ctx, acct.TenantID)
	now := time.Now().UTC()

	// The handler sets this BEFORE calling CreateBankAccount, only when
	// TOKENIZATION_ENFORCED. scanBankAccount's RETURNING projection below
	// would otherwise overwrite it with '' — no token row exists yet at
	// that point — so it is captured here and restored after the scan.
	pendingToken := acct.AccountNumberToken

	created := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			INSERT INTO bank_accounts (
				bank_account_id, tenant_id, legal_entity_id, account_name,
				masked_account_number, bank_identifier, currency_code, account_status,
				branch_ref, country, account_type, requested_operational_use,
				correlation_id, created_by_principal_id,
				created_at, updated_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
			ON CONFLICT (tenant_id, correlation_id) WHERE correlation_id <> '' DO NOTHING
			RETURNING `+bankAccountColumns,
			acct.BankAccountID, tenantID, acct.LegalEntityID, acct.AccountName,
			acct.MaskedAccountNumber, acct.BankIdentifier, acct.CurrencyCode, acct.AccountStatus,
			acct.BranchRef, acct.Country, acct.AccountType, acct.RequestedOperationalUse,
			acct.CorrelationID, acct.CreatedByPrincipalID,
			now, now)
		if err := scanBankAccount(row, acct); err == nil {
			created = true
			// Write the real token row now, in the same transaction as the
			// account itself, so a tokenized account is never left without
			// one.
			if pendingToken != "" {
				acct.AccountNumberToken = pendingToken
				if err := insertIdentifierToken(ctx, tx, acct, "WRITE"); err != nil {
					return err
				}
			}
			// The initial history entry — without this, GetBankAccountAsOf
			// has no row to return for any timestamp before the first
			// amendment, even though the account genuinely existed then.
			if err := s.recordAccountHistory(ctx, tx, acct, acct.CreatedByPrincipalID); err != nil {
				return err
			}
			// Enqueue bank_account.created event
			return s.enqueueBankAccountEvent(ctx, tx, "created", "bank_account.created", tenantID, acct.LegalEntityID, acct.BankAccountID, acct.CreatedByPrincipalID, acct.CorrelationID, map[string]any{
				"bank_account_id": acct.BankAccountID,
				"tenant_id":       acct.TenantID,
				"legal_entity_id": acct.LegalEntityID,
				"account_status":  acct.AccountStatus,
			})
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Conflict: a prior call with the same correlation_id already
		// created the account. Re-select it so the caller gets the real
		// row back rather than the half-populated one it sent in.
		return scanBankAccount(tx.QueryRow(ctx, `SELECT `+bankAccountColumns+`
			FROM bank_accounts WHERE tenant_id = $1 AND correlation_id = $2`, tenantID, acct.CorrelationID), acct)
	})
	return created, err
}

// GetBankAccount retrieves a bank account by ID, tenant-scoped.
func (s *PgStore) GetBankAccount(ctx context.Context, bankAccountID string) (*domain.BankAccount, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var acct domain.BankAccount
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+bankAccountColumns+`
			FROM bank_accounts
			WHERE bank_account_id = $1 AND tenant_id = $2
		`, bankAccountID, tenantID)
		return scanBankAccount(row, &acct)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &acct, nil
}

// ListBankAccounts lists registered bank accounts scoped by Tenant & LegalEntity.
func (s *PgStore) ListBankAccounts(ctx context.Context, legalEntityID string) ([]domain.BankAccount, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var out []domain.BankAccount
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+bankAccountColumns+`
			FROM bank_accounts
			WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id = $2)
			ORDER BY created_at DESC
		`, tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var acct domain.BankAccount
			if err := scanBankAccount(rows, &acct); err != nil {
				return err
			}
			out = append(out, acct)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CreateCashBalance inserts a balance trace record.
func (s *PgStore) CreateCashBalance(ctx context.Context, bal *domain.CashBalance) error {
	tenantID := tenantFromCtxOrFallback(ctx, bal.TenantID)
	now := time.Now().UTC()

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO cash_balances (
				balance_id, tenant_id, bank_account_id, ledger_balance,
				available_balance, as_of_timestamp, correlation_id, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`, bal.BalanceID, tenantID, bal.BankAccountID, bal.LedgerBalance.OrZero(),
			bal.AvailableBalance.OrZero(), bal.AsOfTimestamp, bal.CorrelationID, now)
		if err != nil {
			return err
		}
		bal.TenantID = tenantID
		bal.CreatedAt = now
		return nil
	})
}

// InTx implements zoiko.io/eventing/inbox.TxRunner, so PgStore can serve
// directly as the transaction runner the BankStatementAccepted consumer's
// inbox needs — same app.tenant_id RLS convention as withRLS, just exposed
// to a caller outside this package that must run its own effect (writing
// the real cash_balances row) and the inbox's own receipt write in one
// transaction.
func (s *PgStore) InTx(ctx context.Context, tenantID string, fn func(pgx.Tx) error) error {
	return s.withRLS(ctx, tenantID, fn)
}

// CreateCashBalanceInTx is CreateCashBalance's same insert, run inside a
// transaction the caller already owns (the inbox's) instead of opening its
// own — see the inbox.Handler doc comment: a handler must do every write
// through the transaction it is handed, never borrow a second pool
// connection. tenantID/CreatedAt are not re-derived from context here
// because the inbox transaction's app.tenant_id was already set by InTx
// above from the event's own tenant_id, and RLS enforces it regardless of
// what the caller passes as bal.TenantID.
func (s *PgStore) CreateCashBalanceInTx(ctx context.Context, tx pgx.Tx, bal *domain.CashBalance) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO cash_balances (
			balance_id, tenant_id, bank_account_id, ledger_balance,
			available_balance, as_of_timestamp, correlation_id, created_at
		) VALUES ($1, $2, $3, $4, $5, $6, $7, now())
	`, bal.BalanceID, bal.TenantID, bal.BankAccountID, bal.LedgerBalance.OrZero(),
		bal.AvailableBalance.OrZero(), bal.AsOfTimestamp, bal.CorrelationID)
	return err
}

// BankAccountInTx reads one bank account inside a transaction the caller owns (the BankStatementAccepted consumer's
// inbox transaction), with the explicit tenant filter as well as RLS. nil when the tenant has no such account.
func (s *PgStore) BankAccountInTx(ctx context.Context, tx pgx.Tx, tenantID, bankAccountID string) (*domain.BankAccount, error) {
	var acct domain.BankAccount
	err := scanBankAccount(tx.QueryRow(ctx, `SELECT `+bankAccountColumns+`
		FROM bank_accounts WHERE bank_account_id::text = $1 AND tenant_id::text = $2`, bankAccountID, tenantID), &acct)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &acct, nil
}

// GetLatestCashBalance retrieves the latest cash balance snapshot for a bank account.
func (s *PgStore) GetLatestCashBalance(ctx context.Context, bankAccountID string) (*domain.CashBalance, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var bal domain.CashBalance
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT balance_id, tenant_id, bank_account_id, ledger_balance::text,
			       available_balance::text, as_of_timestamp, correlation_id, created_at
			FROM cash_balances
			WHERE bank_account_id = $1 AND tenant_id = $2
			ORDER BY as_of_timestamp DESC, created_at DESC, balance_id DESC
			LIMIT 1
		`, bankAccountID, tenantID)
		return row.Scan(
			&bal.BalanceID, &bal.TenantID, &bal.BankAccountID, &bal.LedgerBalance,
			&bal.AvailableBalance, &bal.AsOfTimestamp, &bal.CorrelationID, &bal.CreatedAt,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &bal, nil
}

// GetLatestCashBalances returns the latest balance of each of the given
// accounts in one query, keyed by bank_account_id; an account with no
// balance on file is simply absent. The cash-position paths used to call
// GetLatestCashBalance once per account, each in its own transaction.
func (s *PgStore) GetLatestCashBalances(ctx context.Context, bankAccountIDs []string) (map[string]*domain.CashBalance, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	out := make(map[string]*domain.CashBalance, len(bankAccountIDs))
	if len(bankAccountIDs) == 0 {
		return out, nil
	}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT ON (bank_account_id)
			       balance_id, tenant_id, bank_account_id, ledger_balance::text,
			       available_balance::text, as_of_timestamp, correlation_id, created_at
			FROM cash_balances
			WHERE tenant_id = $1 AND bank_account_id = ANY($2::uuid[])
			ORDER BY bank_account_id, as_of_timestamp DESC, created_at DESC, balance_id DESC
		`, tenantID, bankAccountIDs)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var bal domain.CashBalance
			if err := rows.Scan(&bal.BalanceID, &bal.TenantID, &bal.BankAccountID, &bal.LedgerBalance,
				&bal.AvailableBalance, &bal.AsOfTimestamp, &bal.CorrelationID, &bal.CreatedAt); err != nil {
				return err
			}
			out[bal.BankAccountID] = &bal
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetLiquidityThreshold registers/replaces minimum liquidity requirements.
func (s *PgStore) SetLiquidityThreshold(ctx context.Context, threshold *domain.LiquidityThreshold) error {
	tenantID := tenantFromCtxOrFallback(ctx, threshold.TenantID)
	now := time.Now().UTC()

	return s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		// UPSERT threshold
		_, err := tx.Exec(ctx, `
			INSERT INTO liquidity_thresholds (
				threshold_id, tenant_id, legal_entity_id, currency_code,
				minimum_required_balance, escalation_email, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (threshold_id) DO UPDATE SET
				minimum_required_balance = EXCLUDED.minimum_required_balance,
				escalation_email = EXCLUDED.escalation_email
		`, threshold.ThresholdID, tenantID, threshold.LegalEntityID, threshold.CurrencyCode,
			threshold.MinimumRequiredBalance.OrZero(), threshold.EscalationEmail, now)
		if err != nil {
			return err
		}
		threshold.TenantID = tenantID
		threshold.CreatedAt = now
		return nil
	})
}

// GetLiquidityThreshold resolves the minimum required cash threshold for a legal entity & currency.
func (s *PgStore) GetLiquidityThreshold(ctx context.Context, legalEntityID, currencyCode string) (*domain.LiquidityThreshold, error) {
	tenantID := svcmiddleware.TenantFromContext(ctx)
	if tenantID == "" {
		return nil, domain.ErrIdentityMissing
	}

	var threshold domain.LiquidityThreshold
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT threshold_id, tenant_id, legal_entity_id, currency_code,
			       minimum_required_balance::text, escalation_email, created_at
			FROM liquidity_thresholds
			WHERE tenant_id = $1 AND legal_entity_id = $2 AND currency_code = $3
			ORDER BY created_at DESC
			LIMIT 1
		`, tenantID, legalEntityID, currencyCode)
		return row.Scan(
			&threshold.ThresholdID, &threshold.TenantID, &threshold.LegalEntityID, &threshold.CurrencyCode,
			&threshold.MinimumRequiredBalance, &threshold.EscalationEmail, &threshold.CreatedAt,
		)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &threshold, nil
}

// ExecuteTransfer (the old BNK-09 implementation) is removed — it only
// moved two internal cash_balances rows and called nothing external. It
// is replaced wholesale by internal/store/bnk09_store.go's real
// maker-checker flow (CreateTreasuryTransfer -> ApproveTreasuryTransfer ->
// ExecuteTreasuryTransfer, the last driven from the handler layer), which
// calls payment-initiation-adapter-svc, and for cross-entity transfers,
// general-ledger-svc and intercompany-accounting-svc. cash_balances
// mutation is no longer part of the transfer path.
