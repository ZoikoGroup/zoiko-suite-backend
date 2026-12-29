package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.uber.org/zap"

	"zoiko.io/payment-status-svc/internal/domain"
)

// Statement evidence (tracker PY-06). See domain/statement.go for the rules and migration 000010 for
// the tables.

// Outcomes ApplyStatementTransaction reports besides the domain.Match* values.
const (
	// StatementNoMatch: the line's reference names no attempt this service knows. Most statement
	// lines are not outgoing payments at all; nothing is written.
	StatementNoMatch = "NO_MATCH"
	// StatementDuplicate: this line was already decided (a redelivery, or a re-normalization of the
	// same line). Nothing is written again.
	StatementDuplicate = "DUPLICATE"
)

// RecordAttemptSubject keeps what one BNK-06 attempt was sent as. It is keyed by the attempt and
// written whether or not a payment row exists yet, so the order BNK-06's event and the caller's
// RecordPaymentStatus arrive in does not matter. A repeat is a no-op: an attempt's subject never
// changes (BNK-06's own trigger freezes it).
func (s *PgStore) RecordAttemptSubject(ctx context.Context, sub domain.AttemptSubject) error {
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO payment_attempt_subjects (tenant_id, attempt_id, legal_entity_id, source_reference, end_to_end_id,
				provider_ref, amount, currency, payer_account_ref)
			VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8, $9)
			ON CONFLICT (tenant_id, attempt_id) DO NOTHING`,
			sub.TenantID, sub.AttemptID, sub.LegalEntityID, sub.SourceReference, sub.EndToEndID, sub.ProviderRef,
			sub.Amount, sub.Currency, sub.PayerAccountRef)
		return err
	})
	if isInvalidUUID(err) || isCheckViolation(err) || isInvalidNumber(err) {
		return fmt.Errorf("%w: %v", domain.ErrInvalidSubject, err)
	}
	if err != nil {
		s.log.Error("pg RecordAttemptSubject failed", zap.Error(err))
		return fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return nil
}

// ApplyStatementTransaction matches one confirmed bank transaction to the payment its reference
// names and applies domain.DecideStatementMatch, all in one transaction with the payment row locked:
// the status change or raised exception, its status event and outbox event, the finality evidence
// for a settlement, and the match row that makes a redelivery a no-op. It returns the outcome and
// the payment it was about (empty for NO_MATCH, DUPLICATE, AMBIGUOUS and UNLINKED).
func (s *PgStore) ApplyStatementTransaction(ctx context.Context, t domain.StatementTransaction, correlationID string) (string, string, error) {
	if strings.TrimSpace(t.RawReference) == "" {
		// Nothing to match by; an empty reference must never equal an attempt's empty one.
		return StatementNoMatch, "", nil
	}
	outcome, paymentID := "", ""
	err := s.withTenant(ctx, func(tx pgx.Tx) error {
		var seen bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM statement_payment_matches
			WHERE tenant_id = $1::uuid AND statement_line_id = $2)`, t.TenantID, t.StatementLineID).Scan(&seen); err != nil {
			return err
		}
		if seen {
			outcome = StatementDuplicate
			return nil
		}

		subjects, err := subjectsForReference(ctx, tx, t)
		if err != nil {
			return err
		}
		switch {
		case len(subjects) == 0:
			outcome = StatementNoMatch
			return nil
		case len(subjects) > 1:
			outcome = domain.MatchAmbiguous
			return insertMatch(ctx, tx, t, nil, "", outcome, fmt.Sprintf("reference names %d attempts", len(subjects)))
		}
		sub := subjects[0]

		payment, n, err := paymentForSubject(ctx, tx, t.TenantID, sub)
		if err != nil {
			return err
		}
		switch {
		case n == 0:
			outcome = domain.MatchUnlinked
			return insertMatch(ctx, tx, t, nil, sub.AttemptID, outcome, "no payment has been recorded for attempt "+sub.AttemptID)
		case payment == nil:
			outcome = domain.MatchAmbiguous
			return insertMatch(ctx, tx, t, nil, sub.AttemptID, outcome, fmt.Sprintf("%d payments carry source reference %q", n, sub.SourceReference))
		}
		paymentID = payment.PaymentID

		var otherLineSettled bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM statement_payment_matches
			WHERE tenant_id = $1::uuid AND payment_id = $2 AND outcome IN ('SETTLED', 'CONFIRMED') AND statement_line_id <> $3)`,
			t.TenantID, payment.PaymentID, t.StatementLineID).Scan(&otherLineSettled); err != nil {
			return err
		}

		var reason string
		outcome, reason = domain.DecideStatementMatch(payment.Status, payment.HasOpenConflict, otherLineSettled, sub, t)
		if err := s.applyStatementOutcome(ctx, tx, t, sub, payment, outcome, reason, correlationID); err != nil {
			return err
		}
		return insertMatch(ctx, tx, t, &payment.PaymentID, sub.AttemptID, outcome, reason)
	})
	if isUniqueViolation(err) && pgConstraint(err) == "uq_statement_payment_matches_line" {
		// The same line decided concurrently by another delivery: that one won, everything here rolled back.
		return StatementDuplicate, "", nil
	}
	if isInvalidUUID(err) || isCheckViolation(err) || isInvalidNumber(err) {
		// A fact about this event (an unparseable id, an amount the column cannot hold): redelivery
		// cannot fix it, and treating it as an outage would stall every later line behind it.
		return "", "", fmt.Errorf("%w: %v", domain.ErrInvalidSubject, err)
	}
	if err != nil {
		s.log.Error("pg ApplyStatementTransaction failed", zap.String("statement_line_id", t.StatementLineID), zap.Error(err))
		return "", "", fmt.Errorf("%w: %v", domain.ErrStoreUnavailable, err)
	}
	return outcome, paymentID, nil
}

// subjectsForReference finds the attempts whose end-to-end id or provider reference is exactly the
// line's bank reference, within the line's tenant and legal entity. Exact equality only: a fuzzy
// match could settle the wrong payment.
func subjectsForReference(ctx context.Context, tx pgx.Tx, t domain.StatementTransaction) ([]domain.AttemptSubject, error) {
	rows, err := tx.Query(ctx, `
		SELECT tenant_id::text, attempt_id, legal_entity_id::text, source_reference, end_to_end_id, provider_ref,
		       amount::text, currency, payer_account_ref
		FROM payment_attempt_subjects
		WHERE tenant_id = $1::uuid AND legal_entity_id = $2::uuid AND (end_to_end_id = $3 OR provider_ref = $3)
		ORDER BY attempt_id`, t.TenantID, t.LegalEntityID, t.RawReference)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.AttemptSubject
	for rows.Next() {
		var sub domain.AttemptSubject
		if err := rows.Scan(&sub.TenantID, &sub.AttemptID, &sub.LegalEntityID, &sub.SourceReference, &sub.EndToEndID,
			&sub.ProviderRef, &sub.Amount, &sub.Currency, &sub.PayerAccountRef); err != nil {
			return nil, err
		}
		out = append(out, sub)
	}
	return out, rows.Err()
}

// paymentForSubject finds and locks the payment an attempt belongs to: the execution state with the
// attempt's source reference in its tenant and legal entity. When a source reference has more than
// one (a payment rejected and paid again under the same instruction), the one whose provider request
// id is the attempt's provider reference is chosen; if that does not single one out, the payment is
// nil and n says how many there were.
func paymentForSubject(ctx context.Context, tx pgx.Tx, tenantID string, sub domain.AttemptSubject) (*domain.PaymentExecutionState, int, error) {
	rows, err := tx.Query(ctx, `SELECT `+stateColumns+` FROM payment_execution_states
		WHERE tenant_id = $1::uuid AND legal_entity_id = $2::uuid AND source_reference = $3
		ORDER BY created_at, payment_id FOR UPDATE`, tenantID, sub.LegalEntityID, sub.SourceReference)
	if err != nil {
		return nil, 0, err
	}
	var all []*domain.PaymentExecutionState
	for rows.Next() {
		p, err := scanState(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		all = append(all, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(all) == 1 {
		return all[0], 1, nil
	}
	var byProvider []*domain.PaymentExecutionState
	for _, p := range all {
		if sub.ProviderRef != "" && p.ProviderRequestID == sub.ProviderRef {
			byProvider = append(byProvider, p)
		}
	}
	if len(byProvider) == 1 {
		return byProvider[0], len(all), nil
	}
	return nil, len(all), nil
}

func (s *PgStore) applyStatementOutcome(ctx context.Context, tx pgx.Tx, t domain.StatementTransaction, sub domain.AttemptSubject,
	p *domain.PaymentExecutionState, outcome, reason, correlationID string) error {
	actor := domain.StatementActor
	evidenceRef := domain.StatementEvidenceReference(t.StatementLineID)
	detail := fmt.Sprintf("%s (statement %s, line %s, transaction %s, reference %q, amount %s %s)",
		reason, t.StatementID, t.StatementLineID, t.TransactionID, t.RawReference, t.Amount, t.Currency)

	switch outcome {
	case domain.MatchSettled:
		updated, err := scanState(tx.QueryRow(ctx, `
			UPDATE payment_execution_states
			SET status = 'SETTLED', finality_source = $3, mapping_version = $4, updated_at = NOW(),
			    settlement_booking_date = $5::date, settlement_value_date = $6::date, settlement_evidence_reference = $7
			WHERE tenant_id = $2::uuid AND payment_id = $1
			RETURNING `+stateColumns,
			p.PaymentID, t.TenantID, domain.FinalitySourceStatement, domain.StatementMappingVersion,
			t.BookingDate(), t.ValueDate, evidenceRef))
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO payment_finality_evidence (
				tenant_id, payment_id, command, provider_reference, bank_reference, reason, effective_at,
				evidence_reference, evidence_hash, mapping_version, finality_source, actor_principal_id, idempotency_key
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
			updated.TenantID, p.PaymentID, domain.CommandConfirmSettlement, sub.ProviderRef, t.RawReference, reason,
			t.TransactionDate, evidenceRef, statementEvidenceHash(t), domain.StatementMappingVersion,
			domain.FinalitySourceStatement, actor, "statement-line:"+t.StatementLineID); err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, updated.TenantID, p.PaymentID, domain.EventPaymentSettled, string(p.Status), string(domain.StatusSettled), "", detail, actor); err != nil {
			return err
		}
		return s.enqueueEvent(ctx, tx, canonicalForLegacy(domain.EventPaymentSettled), domain.EventPaymentSettled,
			"payment-execution-state", p.PaymentID, strOrEmpty(updated.TenantID), updated.LegalEntityID, actor, correlationID, updated)

	case domain.MatchConflict:
		updated, err := scanState(tx.QueryRow(ctx, `
			UPDATE payment_execution_states SET has_open_conflict = TRUE, conflict_reason = $3, updated_at = NOW()
			WHERE tenant_id = $2::uuid AND payment_id = $1
			RETURNING `+stateColumns, p.PaymentID, t.TenantID, reason))
		if err != nil {
			return err
		}
		if err := s.recordEvent(ctx, tx, updated.TenantID, p.PaymentID, domain.EventPaymentStatusConflictRaised, string(p.Status), string(p.Status), "", detail, actor); err != nil {
			return err
		}
		// Its own event, not PAYMENT_STATUS_CONFLICT_RAISED: bank-reconciliation-svc consumes that one and
		// resolves its statement_line_id against its own lines, which this banking-connector-svc line
		// id is not, so it would retry and quarantine every one.
		return s.enqueueEvent(ctx, tx, canonicalForLegacy(domain.EventStatementConflictRaised), domain.EventStatementConflictRaised,
			"payment-execution-state", p.PaymentID, strOrEmpty(updated.TenantID), updated.LegalEntityID, actor, correlationID, map[string]interface{}{
				"payment_id":                 p.PaymentID,
				"provider_request_id":        updated.ProviderRequestID,
				"current_status":             updated.Status,
				"attempt_id":                 sub.AttemptID,
				"bank_statement_id":          t.StatementID,
				"bank_statement_line_id":     t.StatementLineID,
				"bank_transaction_id":        t.TransactionID,
				"bank_account_id":            t.BankAccountID,
				"statement_reference":        t.RawReference,
				"statement_amount":           t.Amount,
				"statement_currency":         t.Currency,
				"statement_transaction_date": t.TransactionDate.UTC().Format("2006-01-02"),
				"conflict_reason":            reason,
			})

	case domain.MatchConfirmed:
		if err := s.recordEvent(ctx, tx, p.TenantID, p.PaymentID, domain.EventStatementConfirmationLinked, string(p.Status), string(p.Status), "", detail, actor); err != nil {
			return err
		}
		if p.SettlementEvidenceReference != nil {
			return nil // already evidenced by a statement line; its dates stand (TR-05c2)
		}
		// A payment settled by a provider or by hand gets its bank dates from the line that confirms it, and says
		// so: whoever posts on the settlement (treasury-svc's held journal) waits for exactly this.
		updated, err := scanState(tx.QueryRow(ctx, `
			UPDATE payment_execution_states
			SET settlement_booking_date = $3::date, settlement_value_date = $4::date, settlement_evidence_reference = $5, updated_at = NOW()
			WHERE tenant_id = $2::uuid AND payment_id = $1 AND settlement_evidence_reference IS NULL
			RETURNING `+stateColumns,
			p.PaymentID, t.TenantID, t.BookingDate(), t.ValueDate, evidenceRef))
		if err != nil {
			return err
		}
		return s.enqueueEvent(ctx, tx, canonicalForLegacy(domain.EventStatementSettlementEvidenced), domain.EventStatementSettlementEvidenced,
			"payment-execution-state", p.PaymentID, strOrEmpty(updated.TenantID), updated.LegalEntityID, actor, correlationID, updated)

	case domain.MatchHeld:
		return s.recordEvent(ctx, tx, p.TenantID, p.PaymentID, domain.EventStatementEvidenceHeld, string(p.Status), string(p.Status), "", detail, actor)
	}
	return fmt.Errorf("unknown statement outcome %q", outcome)
}

func insertMatch(ctx context.Context, tx pgx.Tx, t domain.StatementTransaction, paymentID *string, attemptID, outcome, detail string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO statement_payment_matches (tenant_id, legal_entity_id, statement_line_id, transaction_id, statement_id,
			bank_account_id, transaction_date, amount, currency, raw_reference, payment_id, attempt_id, outcome, detail, actor_principal_id,
			value_date)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::numeric, $9, $10, $11, $12, $13, $14, $15, $16::date)`,
		t.TenantID, t.LegalEntityID, t.StatementLineID, t.TransactionID, t.StatementID, t.BankAccountID, t.TransactionDate,
		t.Amount, t.Currency, t.RawReference, paymentID, attemptID, outcome, detail, domain.StatementActor, t.ValueDate)
	return err
}

// statementEvidenceHash fingerprints the bank facts a statement settlement rests on, in a fixed order,
// so the finality evidence can be checked against the line later. The bank's value date is one of them when
// the line has one (TR-05c2); a line without one hashes exactly as before, so earlier hashes still verify.
func statementEvidenceHash(t domain.StatementTransaction) string {
	facts := []string{
		t.TenantID, t.LegalEntityID, t.StatementID, t.StatementLineID, t.TransactionID, t.BankAccountID,
		t.TransactionDate.UTC().Format(time.RFC3339Nano), t.Amount, strings.ToUpper(t.Currency), t.RawReference,
	}
	if t.ValueDate != nil {
		facts = append(facts, "value_date="+*t.ValueDate)
	}
	canonical := strings.Join(facts, "\x1f")
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:])
}

func isCheckViolation(err error) bool { return pgCode(err) == "23514" }
func isInvalidNumber(err error) bool  { return pgCode(err) == "22P02" || pgCode(err) == "22003" }

func pgCode(err error) string {
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		return pgErr.SQLState()
	}
	return ""
}
