package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/exact"
)

// D5: inbound settlement confirmation (migration 014; SPEC_DEVIATIONS B-IN1).

// InboundSettlementStore is Banking's confirmation of inbound money.
type InboundSettlementStore interface {
	// ConfirmInboundSettlement confirms (or, for the same bank event seen twice, records as a duplicate) one credit.
	// created is false when the transaction was already confirmed (a retry).
	ConfirmInboundSettlement(ctx context.Context, p domain.ConfirmInboundSettlementParams) (s *domain.InboundSettlement, created bool, err error)
	ReverseInboundSettlement(ctx context.Context, p domain.ReverseInboundSettlementParams) (r *domain.InboundSettlementReversal, created bool, err error)
	GetInboundSettlement(ctx context.Context, tenantID, settlementID string) (*domain.InboundSettlement, error)
	// InboundSettlementLegalEntity resolves the owning legal entity of a canonical transaction's settlement subject for
	// authorization; for a settlement id it resolves the settlement's own entity.
	InboundSettlementLegalEntity(ctx context.Context, tenantID, settlementID string) (string, error)
}

const settlementColumns = `settlement_id, tenant_id, legal_entity_id, bank_account_id, transaction_id, transaction_version, settlement_key,
	classification, status, identified, customer_reference, provider_alias, amount, currency, value_date::text, booking_date::text,
	COALESCE(duplicate_of, ''), reason, confirmed_by, confirmed_at, to_char(bank_value_date, 'YYYY-MM-DD')`

func scanSettlement(row pgx.Row) (*domain.InboundSettlement, error) {
	var s domain.InboundSettlement
	err := row.Scan(&s.SettlementID, &s.TenantID, &s.LegalEntityID, &s.BankAccountID, &s.TransactionID, &s.TransactionVersion, &s.SettlementKey,
		&s.Classification, &s.Status, &s.Identified, &s.CustomerReference, &s.ProviderAlias, &s.Amount, &s.Currency, &s.ValueDate, &s.BookingDate,
		&s.DuplicateOf, &s.Reason, &s.ConfirmedBy, &s.ConfirmedAt, &s.BankValueDate)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}

func (p *PgStore) ConfirmInboundSettlement(ctx context.Context, params domain.ConfirmInboundSettlementParams) (*domain.InboundSettlement, bool, error) {
	if err := params.Validate(); err != nil {
		return nil, false, err
	}
	params.CustomerReference = strings.TrimSpace(params.CustomerReference)
	// Two different transactions of one bank event can race to the business-key index: the loser retries once and finds the
	// winner, so it is recorded as the duplicate it is.
	for attempt := 0; ; attempt++ {
		var out *domain.InboundSettlement
		created := false
		err := p.withTenant(ctx, func(tx pgx.Tx) error {
			s, c, err := p.confirmInboundSettlementTx(ctx, tx, params)
			out, created = s, c
			return err
		})
		if err != nil && attempt == 0 && isUniqueViolation(err, "uq_inbound_settlement_business_key") {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		return out, created, nil
	}
}

func (p *PgStore) confirmInboundSettlementTx(ctx context.Context, tx pgx.Tx, params domain.ConfirmInboundSettlementParams) (*domain.InboundSettlement, bool, error) {
	// The canonical transaction, locked: it is final only when NORMALIZED on an ACCEPTED statement.
	var (
		version                 int
		amount                  exact.Decimal
		currency, txnStatus     string
		stmtStatus              string
		posted, txnDate         time.Time
		rawRef, legalEntity, ba string
		bankValueDate           *string // the line's value date; nil when the bank gave none (TR-05c1)
	)
	err := tx.QueryRow(ctx, `
		SELECT t.mapping_version, t.amount, t.currency, t.status, t.transaction_date, l.posted_date, l.raw_reference,
		       s.status, c.legal_entity_id, c.bank_account_id, to_char(t.value_date, 'YYYY-MM-DD')
		FROM bank_transactions_canonical t
		JOIN bank_statement_lines l ON l.line_id = t.statement_line_id
		JOIN bank_statements s ON s.statement_id = l.statement_id
		JOIN bank_connections c ON c.connection_id = s.connection_id
		WHERE t.transaction_id = $1 AND t.tenant_id = $2
		FOR UPDATE OF t`, params.TransactionID, params.TenantID).
		Scan(&version, &amount, &currency, &txnStatus, &txnDate, &posted, &rawRef, &stmtStatus, &legalEntity, &ba, &bankValueDate)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, domain.ErrTransactionNotFound
	}
	if err != nil {
		return nil, false, err
	}

	// A retry: the transaction is already confirmed. The same classification and reference return it; another is a conflict.
	existing, err := scanSettlement(tx.QueryRow(ctx, `SELECT `+settlementColumns+` FROM bank_inbound_settlements
		WHERE tenant_id = $1 AND transaction_id = $2`, params.TenantID, params.TransactionID))
	if err == nil {
		if existing.Status != domain.SettlementDuplicate &&
			(existing.Classification != params.Classification || existing.CustomerReference != params.CustomerReference) {
			return nil, false, domain.ErrSettlementConflict
		}
		return existing, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}

	if txnStatus != "NORMALIZED" || stmtStatus != domain.StatementAccepted {
		return nil, false, domain.ErrSettlementNotFinal
	}
	if amount.Sign() <= 0 {
		return nil, false, domain.ErrSettlementNotACredit
	}
	// valueDate is the transaction's booking date, under D5's name: it is in the settlement key and AR-08's receipt, so it
	// keeps that meaning. The bank's value date is bankValueDate (TR-05c1, banking B17).
	valueDate := txnDate.UTC().Format("2006-01-02")
	bookingDate := posted.UTC().Format("2006-01-02")
	key := domain.SettlementKey(params.TenantID, ba, params.TransactionID, currency, amount, valueDate, rawRef)

	// The same bank event already confirmed under this key: record the duplicate beside it. No event: nothing new happened.
	var original string
	err = tx.QueryRow(ctx, `SELECT settlement_id FROM bank_inbound_settlements
		WHERE tenant_id = $1 AND settlement_key = $2 AND status <> 'DUPLICATE'`, params.TenantID, key).Scan(&original)
	duplicate := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, err
	}

	class, status, identified := params.Classification, domain.SettlementConfirmed, params.CustomerReference != ""
	if params.Classification == domain.ClassCustomerReceipt && !identified {
		status = domain.SettlementUnidentified
	}
	var dupOf any
	if duplicate {
		class, status, dupOf = domain.ClassDuplicate, domain.SettlementDuplicate, original
	}
	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO bank_inbound_settlements (tenant_id, legal_entity_id, bank_account_id, transaction_id, transaction_version, settlement_key,
			classification, status, identified, customer_reference, provider_alias, amount, currency, value_date, booking_date, duplicate_of,
			reason, confirmed_by, correlation_id, bank_value_date)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12::numeric,$13,$14::date,$15::date,$16,$17,$18,$19,$20::date)
		RETURNING settlement_id`,
		params.TenantID, legalEntity, ba, params.TransactionID, version, key, class, status, identified, params.CustomerReference,
		params.ProviderAlias, amount.String(), currency, valueDate, bookingDate, dupOf, params.Reason, params.ActorPrincipalID, params.CorrelationID,
		bankValueDate).Scan(&id); err != nil {
		return nil, false, err
	}
	s, err := scanSettlement(tx.QueryRow(ctx, `SELECT `+settlementColumns+` FROM bank_inbound_settlements WHERE settlement_id = $1 AND tenant_id = $2`, id, params.TenantID))
	if err != nil {
		return nil, false, err
	}
	if !duplicate {
		ev := domain.InboundSettlementConfirmedEvent{SettlementID: s.SettlementID, SettlementKey: s.SettlementKey, TenantID: s.TenantID,
			LegalEntityID: s.LegalEntityID, BankAccountID: s.BankAccountID, TransactionID: s.TransactionID, TransactionVersion: s.TransactionVersion,
			Direction: "CREDIT", Amount: s.Amount, Currency: s.Currency, ValueDate: s.ValueDate, BookingDate: s.BookingDate,
			ConfirmedAt: s.ConfirmedAt.UTC(), ProviderAlias: s.ProviderAlias, Classification: s.Classification, Identified: s.Identified,
			CustomerReference: s.CustomerReference, BankValueDate: s.BankValueDate}
		if err := p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.inbound-settlement.confirmed", "banking.inbound-settlement.confirmed",
			"inbound-settlement", s.SettlementID, s.TenantID, s.LegalEntityID, params.ActorPrincipalID, params.CorrelationID, ev); err != nil {
			return nil, false, err
		}
	}
	return s, true, nil
}

func (p *PgStore) ReverseInboundSettlement(ctx context.Context, params domain.ReverseInboundSettlementParams) (*domain.InboundSettlementReversal, bool, error) {
	if err := params.Validate(); err != nil {
		return nil, false, err
	}
	var out *domain.InboundSettlementReversal
	created := false
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		s, err := scanSettlement(tx.QueryRow(ctx, `SELECT `+settlementColumns+` FROM bank_inbound_settlements
			WHERE settlement_id = $1 AND tenant_id = $2 FOR UPDATE`, params.SettlementID, params.TenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrSettlementNotFound
		}
		if err != nil {
			return err
		}
		if s.Status == domain.SettlementDuplicate {
			return domain.ErrSettlementNotReversible
		}
		if r, err := loadReversal(ctx, tx, params.TenantID, params.SettlementID); err != nil {
			return err
		} else if r != nil {
			out = r
			return nil
		}
		if s.ConfirmedBy == params.ActorPrincipalID {
			return domain.ErrSettlementSelfReversal
		}
		var r domain.InboundSettlementReversal
		if err := tx.QueryRow(ctx, `
			INSERT INTO bank_inbound_settlement_reversals (tenant_id, settlement_id, reason, evidence_reference, reversed_by, correlation_id)
			VALUES ($1,$2,$3,$4,$5,$6)
			RETURNING reversal_id, settlement_id, reason, evidence_reference, reversed_by, reversed_at`,
			params.TenantID, params.SettlementID, params.Reason, params.EvidenceReference, params.ActorPrincipalID, params.CorrelationID).
			Scan(&r.ReversalID, &r.SettlementID, &r.Reason, &r.EvidenceReference, &r.ReversedBy, &r.ReversedAt); err != nil {
			return err
		}
		ev := domain.InboundSettlementReversedEvent{ReversalID: r.ReversalID, SettlementID: s.SettlementID, SettlementKey: s.SettlementKey,
			TenantID: s.TenantID, LegalEntityID: s.LegalEntityID, TransactionID: s.TransactionID, Amount: s.Amount, Currency: s.Currency,
			Classification: s.Classification, Reason: r.Reason, EvidenceReference: r.EvidenceReference, ReversedAt: r.ReversedAt.UTC()}
		if err := p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.inbound-settlement.reversed", "banking.inbound-settlement.reversed",
			"inbound-settlement", s.SettlementID, s.TenantID, s.LegalEntityID, params.ActorPrincipalID, params.CorrelationID, ev); err != nil {
			return err
		}
		out, created = &r, true
		return nil
	})
	if err != nil {
		if isUniqueViolation(err, "inbound_settlement_reversal_once") {
			// A concurrent reversal won: return it.
			if got, gerr := p.GetInboundSettlement(ctx, params.TenantID, params.SettlementID); gerr == nil && got.Reversal != nil {
				return got.Reversal, false, nil
			}
		}
		return nil, false, err
	}
	return out, created, nil
}

func loadReversal(ctx context.Context, tx pgx.Tx, tenantID, settlementID string) (*domain.InboundSettlementReversal, error) {
	var r domain.InboundSettlementReversal
	err := tx.QueryRow(ctx, `SELECT reversal_id, settlement_id, reason, evidence_reference, reversed_by, reversed_at
		FROM bank_inbound_settlement_reversals WHERE tenant_id = $1 AND settlement_id = $2`, tenantID, settlementID).
		Scan(&r.ReversalID, &r.SettlementID, &r.Reason, &r.EvidenceReference, &r.ReversedBy, &r.ReversedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (p *PgStore) GetInboundSettlement(ctx context.Context, tenantID, settlementID string) (*domain.InboundSettlement, error) {
	var out *domain.InboundSettlement
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		s, err := scanSettlement(tx.QueryRow(ctx, `SELECT `+settlementColumns+` FROM bank_inbound_settlements
			WHERE settlement_id = $1 AND tenant_id = $2`, settlementID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrSettlementNotFound
		}
		if err != nil {
			return err
		}
		if s.Reversal, err = loadReversal(ctx, tx, tenantID, settlementID); err != nil {
			return err
		}
		out = s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (p *PgStore) InboundSettlementLegalEntity(ctx context.Context, tenantID, settlementID string) (string, error) {
	var le string
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT legal_entity_id FROM bank_inbound_settlements WHERE settlement_id = $1 AND tenant_id = $2`,
			settlementID, tenantID).Scan(&le)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrSettlementNotFound
	}
	if err != nil {
		return "", fmt.Errorf("resolve settlement entity: %w", err)
	}
	return le, nil
}
