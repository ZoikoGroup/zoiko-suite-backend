package store

// TR-05c3 (CTO directives ZS-FIN-CTO-002 T8, ZS-FIN-CTO-003 Q18; SPEC_DEVIATIONS B49): each leg of a treasury
// transfer carries its own bank evidence and dates; the transfer's single journal waits for both legs on the same bank
// value date; legs on different dates are an accounting exception that holds the journal and blocks the close.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/treasury-svc/internal/domain"
)

// Outcomes of the inbound credit consumer's writes.
const (
	InboundCreditRecorded     = "inbound-credit-recorded"
	InboundCreditDuplicate    = "inbound-credit-duplicate"
	InboundCreditNotTreasurys = "not-a-treasury-account"
	InboundReversalRecorded   = "inbound-credit-reversal-recorded"
	InboundReversalDuplicate  = "inbound-credit-reversal-duplicate"
)

// transferLegColumns reads a leg, with whether Banking reversed its credit, from treasury_transfer_leg_evidence e.
const transferLegColumns = `e.leg, e.legal_entity_id, e.bank_account_id::text, to_char(e.booking_date, 'YYYY-MM-DD'),
	to_char(e.value_date, 'YYYY-MM-DD'), e.evidence_reference, COALESCE(e.payment_id, ''), COALESCE(e.settlement_id, ''),
	EXISTS (SELECT 1 FROM treasury_inbound_transfer_credit_reversals r
	         WHERE r.tenant_id = e.tenant_id AND r.settlement_id = e.settlement_id),
	e.source_event_id, e.recorded_by, e.recorded_at`

func scanTransferLeg(row pgx.Row) (*domain.TransferLeg, error) {
	var l domain.TransferLeg
	if err := row.Scan(&l.Leg, &l.LegalEntityID, &l.BankAccountID, &l.BookingDate, &l.ValueDate, &l.EvidenceReference,
		&l.PaymentID, &l.SettlementID, &l.Reversed, &l.SourceEventID, &l.RecordedBy, &l.RecordedAt); err != nil {
		return nil, err
	}
	return &l, nil
}

// transferLegsInTx reads a transfer's legs: the debit, the live credit, the reversed credits, and what they mean.
func transferLegsInTx(ctx context.Context, tx pgx.Tx, tenantID, transferID string) (*domain.TransferLegs, error) {
	out := &domain.TransferLegs{TransferID: transferID, ReversedCredits: []*domain.TransferLeg{}}
	rows, err := tx.Query(ctx, `SELECT `+transferLegColumns+` FROM treasury_transfer_leg_evidence e
		WHERE e.tenant_id = $1 AND e.transfer_id::text = $2 ORDER BY e.recorded_at`, tenantID, transferID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		l, err := scanTransferLeg(rows)
		if err != nil {
			return nil, err
		}
		switch {
		case l.Leg == domain.LegDebit:
			out.Debit = l
		case l.Reversed:
			out.ReversedCredits = append(out.ReversedCredits, l)
		default:
			out.Credit = l
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	d, ok, differ := domain.LegsValueDate(out.Debit, out.Credit)
	if ok {
		out.ValueDate = &d
	}
	if differ {
		out.Exception = &domain.LegException{Kind: domain.CloseBlockerLegDatesDiffer,
			DebitValueDate: *out.Debit.ValueDate, CreditValueDate: *out.Credit.ValueDate}
	}
	return out, nil
}

// recordDebitLegInTx records the debit leg from payment-status-svc's statement-proven settlement of the payment that
// settled the transfer (TR-05c2), inside the payment-status consumer's inbox transaction. A report about another
// payment, or one without statement evidence, records nothing. The same evidence again is a no-op; other evidence for
// the leg is refused (the delivery is quarantined, never overwritten).
func recordDebitLegInTx(ctx context.Context, tx pgx.Tx, t *domain.TreasuryTransfer, f domain.PaymentFinality) error {
	if !domain.StatementLegEvidence(f) || t.SettlementPaymentID == "" || t.SettlementPaymentID != f.PaymentID {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, *f.SettlementBookingDate); err != nil {
		return fmt.Errorf("%w: booking date %q is not a calendar date", domain.ErrLegEvidenceConflict, *f.SettlementBookingDate)
	}
	if f.SettlementValueDate != nil {
		if _, err := time.Parse(time.DateOnly, *f.SettlementValueDate); err != nil {
			return fmt.Errorf("%w: value date %q is not a calendar date", domain.ErrLegEvidenceConflict, *f.SettlementValueDate)
		}
	}
	var entity string
	if err := tx.QueryRow(ctx, `SELECT legal_entity_id FROM bank_accounts WHERE bank_account_id::text = $1 AND tenant_id = $2`,
		t.SourceBankAccountID, t.TenantID).Scan(&entity); err != nil {
		return fmt.Errorf("paying account %s: %w", t.SourceBankAccountID, err)
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO treasury_transfer_leg_evidence (tenant_id, transfer_id, leg, legal_entity_id, bank_account_id,
			booking_date, value_date, evidence_reference, payment_id, source_event_id, recorded_by)
		VALUES ($1, $2, 'DEBIT', $3, $4::uuid, $5::date, $6::date, $7, $8, $9, $10)
		ON CONFLICT DO NOTHING`,
		t.TenantID, t.TransferID, entity, t.SourceBankAccountID, *f.SettlementBookingDate, f.SettlementValueDate,
		*f.SettlementEvidenceReference, f.PaymentID, f.SourceEventID, systemPaymentStatusActor)
	if err != nil || tag.RowsAffected() == 1 {
		return err
	}
	existing, err := scanTransferLeg(tx.QueryRow(ctx, `SELECT `+transferLegColumns+` FROM treasury_transfer_leg_evidence e
		WHERE e.tenant_id = $1 AND e.transfer_id::text = $2 AND e.leg = 'DEBIT'`, t.TenantID, t.TransferID))
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: statement evidence %s already evidences another transfer's debit", domain.ErrLegEvidenceConflict, *f.SettlementEvidenceReference)
	}
	if err != nil {
		return err
	}
	if existing.EvidenceReference != *f.SettlementEvidenceReference || existing.BookingDate != *f.SettlementBookingDate ||
		!sameDate(existing.ValueDate, f.SettlementValueDate) {
		return fmt.Errorf("%w: the debit leg is evidenced by %s", domain.ErrLegEvidenceConflict, existing.EvidenceReference)
	}
	return nil
}

func sameDate(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// RecordInboundTransferCreditInTx keeps banking-connector-svc's confirmed inbound settlement classified TRANSFER, inside
// the consumer's inbox transaction. A credit into an account treasury does not hold is not treasury's: recorded nowhere.
// The same settlement again is a duplicate; different facts under the same settlement id contradict the evidence and
// are refused.
func (s *PgStore) RecordInboundTransferCreditInTx(ctx context.Context, tx pgx.Tx, c domain.InboundTransferCredit) (string, error) {
	acct, err := s.BankAccountInTx(ctx, tx, c.TenantID, c.BankAccountID)
	if err != nil {
		return "", err
	}
	if acct == nil {
		return InboundCreditNotTreasurys, nil
	}
	if acct.LegalEntityID != c.LegalEntityID {
		return "", fmt.Errorf("%w: settlement %s names legal entity %s, the account is %s's", domain.ErrInboundCreditMismatch,
			c.SettlementID, c.LegalEntityID, acct.LegalEntityID)
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO treasury_inbound_transfer_credits (tenant_id, settlement_id, legal_entity_id, bank_account_id,
			transaction_id, amount, currency_code, booking_date, bank_value_date, customer_reference, source_event_id,
			source_payload_hash)
		VALUES ($1, $2, $3, $4::uuid, $5, $6::numeric, upper($7), $8::date, $9::date, $10, $11, $12)
		ON CONFLICT (tenant_id, settlement_id) DO NOTHING`,
		c.TenantID, c.SettlementID, c.LegalEntityID, acct.BankAccountID, c.TransactionID, c.Amount, c.CurrencyCode,
		c.BookingDate, c.BankValueDate, c.CustomerReference, c.SourceEventID, c.SourcePayloadHash)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 1 {
		return InboundCreditRecorded, nil
	}
	var same bool
	if err := tx.QueryRow(ctx, `
		SELECT legal_entity_id = $3 AND bank_account_id = $4::uuid AND transaction_id = $5 AND amount = $6::numeric
		   AND currency_code = upper($7) AND booking_date = $8::date AND bank_value_date IS NOT DISTINCT FROM $9::date
		  FROM treasury_inbound_transfer_credits WHERE tenant_id = $1 AND settlement_id = $2`,
		c.TenantID, c.SettlementID, c.LegalEntityID, acct.BankAccountID, c.TransactionID, c.Amount, c.CurrencyCode,
		c.BookingDate, c.BankValueDate).Scan(&same); err != nil {
		return "", err
	}
	if !same {
		return "", fmt.Errorf("%w: settlement %s was delivered before with other facts", domain.ErrLegEvidenceConflict, c.SettlementID)
	}
	return InboundCreditDuplicate, nil
}

// RecordInboundTransferCreditReversalInTx keeps Banking's reversal of a TRANSFER credit. It is kept even if the credit
// has not arrived (or is not a treasury account's), so a late credit is never live evidence. The credit row, when
// present, is locked first: a link deciding on that credit waits for the reversal and then sees it.
func (s *PgStore) RecordInboundTransferCreditReversalInTx(ctx context.Context, tx pgx.Tx, r domain.InboundTransferCreditReversal) (string, error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM treasury_inbound_transfer_credits WHERE tenant_id = $1 AND settlement_id = $2 FOR UPDATE`,
		r.TenantID, r.SettlementID); err != nil {
		return "", err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO treasury_inbound_transfer_credit_reversals (tenant_id, settlement_id, reversal_id, reason, source_event_id)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (tenant_id, settlement_id) DO NOTHING`, r.TenantID, r.SettlementID, r.ReversalID, r.Reason, r.SourceEventID)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 1 {
		return InboundReversalRecorded, nil
	}
	return InboundReversalDuplicate, nil
}

// LinkTransferCreditEvidence records a confirmed inbound credit as a sent transfer's credit leg: a person's decision,
// checked here. The credit must be exactly the transfer's amount and currency into its receiving account, not reversed,
// not evidence of another transfer, and the linker must not be the transfer's maker. Linking the live credit again is a
// replay; another credit while one is live is refused; after a reversal a new credit may be linked.
func (s *PgStore) LinkTransferCreditEvidence(ctx context.Context, p domain.LinkCreditEvidenceParams) (*domain.TransferLegs, bool, error) {
	var out *domain.TransferLegs
	replay := false
	err := s.withRLS(ctx, p.TenantID, func(tx pgx.Tx) error {
		var t domain.TreasuryTransfer
		err := scanTreasuryTransfer(tx.QueryRow(ctx, `SELECT `+treasuryTransferColumns+` FROM treasury_transfers
			WHERE transfer_id::text = $1 AND tenant_id = $2 FOR UPDATE`, p.TransferID, p.TenantID), &t)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrTransferNotFound
		}
		if err != nil {
			return err
		}
		legs, err := transferLegsInTx(ctx, tx, p.TenantID, p.TransferID)
		if err != nil {
			return err
		}
		if legs.Credit != nil {
			if legs.Credit.SettlementID == p.SettlementID {
				replay, out = true, legs
				return nil
			}
			return fmt.Errorf("%w: the credit leg is evidenced by %s", domain.ErrLegEvidenceConflict, legs.Credit.EvidenceReference)
		}
		switch t.Status {
		case domain.TransferSubmitted, domain.TransferLedgerPosted, domain.TransferIntercompanyPaired, domain.TransferCompleted:
		default:
			return fmt.Errorf("%w (transfer is %s)", domain.ErrCreditLegNotSent, t.Status)
		}
		if p.ActorPrincipalID == t.MakerPrincipalID {
			return domain.ErrCreditLinkerNotIndependent
		}
		var (
			entity, bookingDate, sourceEventID string
			valueDate                          *string
			matches                            bool
		)
		err = tx.QueryRow(ctx, `
			SELECT legal_entity_id, to_char(booking_date, 'YYYY-MM-DD'), to_char(bank_value_date, 'YYYY-MM-DD'), source_event_id,
			       bank_account_id::text = $3 AND amount = $4::numeric AND currency_code = upper($5)
			  FROM treasury_inbound_transfer_credits
			 WHERE tenant_id = $1 AND settlement_id = $2
			   FOR SHARE`, p.TenantID, p.SettlementID, t.TargetBankAccountID, string(t.Amount), t.CurrencyCode).
			Scan(&entity, &bookingDate, &valueDate, &sourceEventID, &matches)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrInboundCreditNotFound
		}
		if err != nil {
			return err
		}
		// Read after the lock: a reversal recorded meanwhile is seen.
		var reversed bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM treasury_inbound_transfer_credit_reversals
			WHERE tenant_id = $1 AND settlement_id = $2)`, p.TenantID, p.SettlementID).Scan(&reversed); err != nil {
			return err
		}
		if reversed {
			return domain.ErrInboundCreditReversed
		}
		if !matches {
			return domain.ErrInboundCreditMismatch
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO treasury_transfer_leg_evidence (tenant_id, transfer_id, leg, legal_entity_id, bank_account_id,
				booking_date, value_date, evidence_reference, settlement_id, source_event_id, recorded_by)
			VALUES ($1, $2, 'CREDIT', $3, $4::uuid, $5::date, $6::date, $7, $8, $9, $10)`,
			p.TenantID, t.TransferID, entity, t.TargetBankAccountID, bookingDate, valueDate,
			domain.CreditEvidencePrefix+p.SettlementID, p.SettlementID, sourceEventID, p.ActorPrincipalID)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return domain.ErrInboundCreditLinked
		}
		if err != nil {
			return err
		}
		out, err = transferLegsInTx(ctx, tx, p.TenantID, p.TransferID)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return out, replay, nil
}

// TransferLegs reads a transfer's legs and what they mean for its journal.
func (s *PgStore) TransferLegs(ctx context.Context, tenantID, transferID string) (*domain.TransferLegs, error) {
	var out *domain.TransferLegs
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var err error
		out, err = transferLegsInTx(ctx, tx, tenantID, transferID)
		return err
	})
	return out, err
}

// BankValueDate is the bank value date a transfer's journal is posted on (handler.BankValueDates): both legs evidenced
// on the same one. A missing leg or value date holds the journal (false); legs on different dates hold it as the
// accounting exception (ErrLegValueDatesDiffer).
func (s *PgStore) BankValueDate(ctx context.Context, transfer *domain.TreasuryTransfer) (time.Time, bool, error) {
	legs, err := s.TransferLegs(ctx, transfer.TenantID, transfer.TransferID)
	if err != nil {
		return time.Time{}, false, err
	}
	if legs.Exception != nil {
		return time.Time{}, false, domain.ErrLegValueDatesDiffer
	}
	if legs.ValueDate == nil {
		return time.Time{}, false, nil
	}
	v, err := time.Parse(time.DateOnly, *legs.ValueDate)
	if err != nil {
		return time.Time{}, false, err
	}
	return v, true, nil
}

// ListTreasuryCloseBlockers lists the settled cross-entity transfers, of either of whose entities legalEntityID is
// one, that keep its books from closing through the given date (domain.ClassifyCloseBlocker): every journal not yet
// posted, and a posted one whose live legs now disagree or whose credit was reversed with nothing in its place.
func (s *PgStore) ListTreasuryCloseBlockers(ctx context.Context, tenantID, legalEntityID string, through time.Time) ([]domain.TreasuryCloseBlocker, error) {
	out := []domain.TreasuryCloseBlocker{}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			WITH tr AS (
				SELECT t.transfer_id, t.status, t.amount::text AS amount, t.currency_code, t.settled_at,
				       src.legal_entity_id AS source_entity, tgt.legal_entity_id AS target_entity
				  FROM treasury_transfers t
				  JOIN bank_accounts src ON src.bank_account_id = t.source_bank_account_id AND src.tenant_id = t.tenant_id
				  JOIN bank_accounts tgt ON tgt.bank_account_id = t.target_bank_account_id AND tgt.tenant_id = t.tenant_id
				 WHERE t.tenant_id = $1 AND t.is_cross_entity AND t.settled_at IS NOT NULL
				   AND t.status IN ('SUBMITTED', 'LEDGER_POSTED', 'INTERCOMPANY_PAIRED', 'COMPLETED')
				   AND (src.legal_entity_id = $2 OR tgt.legal_entity_id = $2)
			)
			SELECT tr.transfer_id::text, tr.status, tr.amount, tr.currency_code, tr.settled_at, tr.source_entity, tr.target_entity,
			       d.booking_date IS NOT NULL, COALESCE(to_char(d.booking_date, 'YYYY-MM-DD'), ''), to_char(d.value_date, 'YYYY-MM-DD'),
			       c.booking_date IS NOT NULL, to_char(c.value_date, 'YYYY-MM-DD'),
			       EXISTS (SELECT 1 FROM treasury_transfer_leg_evidence x
			                 JOIN treasury_inbound_transfer_credit_reversals r ON r.tenant_id = x.tenant_id AND r.settlement_id = x.settlement_id
			                WHERE x.tenant_id = $1 AND x.transfer_id = tr.transfer_id AND x.leg = 'CREDIT')
			  FROM tr
			  LEFT JOIN treasury_transfer_leg_evidence d ON d.tenant_id = $1 AND d.transfer_id = tr.transfer_id AND d.leg = 'DEBIT'
			  LEFT JOIN LATERAL (
			       SELECT e.booking_date, e.value_date FROM treasury_transfer_leg_evidence e
			        WHERE e.tenant_id = $1 AND e.transfer_id = tr.transfer_id AND e.leg = 'CREDIT'
			          AND NOT EXISTS (SELECT 1 FROM treasury_inbound_transfer_credit_reversals r
			                           WHERE r.tenant_id = e.tenant_id AND r.settlement_id = e.settlement_id)
			        ORDER BY e.recorded_at DESC LIMIT 1) c ON true
			 WHERE tr.status = 'SUBMITTED'
			    OR (d.value_date IS NOT NULL AND c.value_date IS NOT NULL AND d.value_date <> c.value_date)
			    OR (c.booking_date IS NULL AND EXISTS (SELECT 1 FROM treasury_transfer_leg_evidence x
			                                            WHERE x.tenant_id = $1 AND x.transfer_id = tr.transfer_id AND x.leg = 'CREDIT'))`,
			tenantID, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		throughDay := through.Format(time.DateOnly)
		for rows.Next() {
			var (
				c                    domain.CloseCandidate
				amount, debitBooking string
				debitValue, credVal  *string
				hasDebit, hasCredit  bool
			)
			if err := rows.Scan(&c.TransferID, &c.Status, &amount, &c.CurrencyCode, &c.SettledAt, &c.SourceLegalEntityID,
				&c.TargetLegalEntityID, &hasDebit, &debitBooking, &debitValue, &hasCredit, &credVal, &c.CreditReversed); err != nil {
				return err
			}
			c.Amount = domain.Decimal(amount)
			if hasDebit {
				c.Debit = &domain.TransferLeg{Leg: domain.LegDebit, BookingDate: debitBooking, ValueDate: debitValue}
			}
			if hasCredit {
				c.Credit = &domain.TransferLeg{Leg: domain.LegCredit, ValueDate: credVal}
			}
			if b := domain.ClassifyCloseBlocker(c); b != nil && b.AffectsFrom <= throughDay {
				out = append(out, *b)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	sortCloseBlockers(out)
	return out, nil
}

func sortCloseBlockers(b []domain.TreasuryCloseBlocker) {
	sort.Slice(b, func(i, j int) bool {
		if b[i].AffectsFrom != b[j].AffectsFrom {
			return b[i].AffectsFrom < b[j].AffectsFrom
		}
		return b[i].TransferID < b[j].TransferID
	})
}
