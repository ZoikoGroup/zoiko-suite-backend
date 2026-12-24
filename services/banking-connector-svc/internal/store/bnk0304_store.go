// BNK-03 Statement Ingestion + BNK-04 Transaction Normalization
// persistence. Kept in its own file, same "self-contained composed
// interface" pattern used for every other capability added to an
// existing service in this build.
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/exact"
)

const statementColumns = `
	statement_id, connection_id, tenant_id, statement_format, statement_date, opening_balance, closing_balance, transaction_count, ingested_at,
	content_hash, source_id, import_batch_id, status, quarantine_reason, created_by_principal_id,
	raw_file_document_id, raw_file_checksum_sha256`

func scanStatement(row pgx.Row, s *domain.BankStatement) error {
	return row.Scan(&s.StatementID, &s.ConnectionID, &s.TenantID, &s.StatementFormat, &s.StatementDate, &s.OpeningBalance, &s.ClosingBalance, &s.TransactionCount, &s.IngestedAt,
		&s.ContentHash, &s.SourceID, &s.ImportBatchID, &s.Status, &s.QuarantineReason, &s.CreatedByPrincipalID,
		&s.RawFileDocumentID, &s.RawFileChecksumSHA256)
}

// statementLineColumns is every stored line column, value_date as YYYY-MM-DD text (NULL when the bank gave none).
const statementLineColumns = `line_id, statement_id, tenant_id, line_seq, posted_date, amount, currency, description, raw_reference, bank_code, created_at, to_char(value_date, 'YYYY-MM-DD')`

func scanStatementLine(row pgx.Row, l *domain.StatementLine) error {
	return row.Scan(&l.LineID, &l.StatementID, &l.TenantID, &l.LineSeq, &l.PostedDate, &l.Amount, &l.Currency, &l.Description, &l.RawReference, &l.BankCode, &l.CreatedAt, &l.ValueDate)
}

// IngestStatement is BNK-03's real entry point: a RECEIVED-status header
// plus its immutable evidence lines, written in one transaction.
// Idempotent on (connection_id, content_hash) — a re-uploaded statement
// returns the original import rather than double-ingesting it.
func (p *PgStore) IngestStatement(ctx context.Context, tenantID string, req domain.IngestStatementLinesRequest, actorPrincipalID, correlationID string) (*domain.IngestStatementResult, error) {
	result := &domain.IngestStatementResult{}
	// The handler checks value dates first; this is the store's own guard, since ::date would accept and
	// reinterpret forms the contract refuses (TR-05c1).
	if err := domain.ValidateLineValueDates(req.Lines); err != nil {
		return nil, err
	}
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		statementID := uuid.New().String()
		var s domain.BankStatement
		row := tx.QueryRow(ctx, `
			INSERT INTO bank_statements (
				statement_id, connection_id, tenant_id, statement_format, statement_date, opening_balance, closing_balance, transaction_count, ingested_at,
				content_hash, source_id, import_batch_id, status, created_by_principal_id,
				raw_file_document_id, raw_file_checksum_sha256
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,now(),$9,$10,$11,'RECEIVED',$12,$13,$14)
			ON CONFLICT (connection_id, content_hash) WHERE content_hash <> '' DO NOTHING
			RETURNING `+statementColumns,
			statementID, req.ConnectionID, tenantID, req.StatementFormat, req.StatementDate, req.OpeningBalance, req.ClosingBalance, len(req.Lines),
			req.ContentHash, req.SourceID, req.ImportBatchID, actorPrincipalID,
			req.RawFileDocumentID, req.RawFileChecksumSHA256)
		err := scanStatement(row, &s)
		if err == nil {
			result.Created = true
			// One set-based INSERT for the whole immutable line population.
			// The previous per-line INSERT ... RETURNING loop was a true
			// N+1: one network round trip per statement line, inside the
			// ingest transaction.
			lineIDs := make([]string, len(req.Lines))
			statementIDs := make([]string, len(req.Lines))
			tenantIDs := make([]string, len(req.Lines))
			seqs := make([]int32, len(req.Lines))
			postedDates := make([]time.Time, len(req.Lines))
			// Exact decimal text (XC-04): this went through float8[], and
			// Postgres converts float8 to numeric with 15 significant digits,
			// so the bank's own figures were altered on arrival.
			amounts := make([]string, len(req.Lines))
			currencies := make([]string, len(req.Lines))
			descriptions := make([]string, len(req.Lines))
			rawReferences := make([]string, len(req.Lines))
			bankCodes := make([]string, len(req.Lines))
			valueDates := make([]*string, len(req.Lines)) // nil = the bank gave none (TR-05c1)
			for i, line := range req.Lines {
				lineIDs[i] = uuid.New().String()
				statementIDs[i] = s.StatementID
				tenantIDs[i] = tenantID
				seqs[i] = int32(i + 1)
				postedDates[i] = line.PostedDate
				amounts[i] = line.Amount.String()
				currencies[i] = line.Currency
				descriptions[i] = line.Description
				rawReferences[i] = line.RawReference
				bankCodes[i] = line.BankCode
				valueDates[i] = line.ValueDate
			}
			rows, err := tx.Query(ctx, `
				WITH input AS (
					SELECT *
					FROM unnest(
						$1::text[], $2::text[], $3::text[], $4::int4[], $5::timestamptz[],
						$6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::text[]
					) AS t(line_id, statement_id, tenant_id, line_seq, posted_date, amount, currency, description, raw_reference, bank_code, value_date)
				), inserted AS (
					INSERT INTO bank_statement_lines (line_id, statement_id, tenant_id, line_seq, posted_date, amount, currency, description, raw_reference, bank_code, value_date)
					SELECT line_id, statement_id, tenant_id, line_seq, posted_date, amount::numeric, currency, description, raw_reference, bank_code, value_date::date
					FROM input
					RETURNING line_id, statement_id, tenant_id, line_seq, posted_date, amount, currency, description, raw_reference, bank_code, created_at, value_date
				)
				SELECT `+statementLineColumns+`
				FROM inserted ORDER BY line_seq ASC`,
				lineIDs, statementIDs, tenantIDs, seqs, postedDates, amounts, currencies, descriptions, rawReferences, bankCodes, valueDates)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var l domain.StatementLine
				if err := scanStatementLine(rows, &l); err != nil {
					return err
				}
				result.Lines = append(result.Lines, l)
			}
			if err := rows.Err(); err != nil {
				return err
			}
			result.Statement = s
			if result.Lines == nil {
				// A statement with no lines (a day with no activity) is valid
				// evidence; its event must still carry "lines": [] as the
				// published contract requires, never null (found by XC-04's
				// empty-statement edge case).
				result.Lines = []domain.StatementLine{}
			}
			return p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.bank-statement.ingested", "banking.statement.ingested",
				"bank-statement", s.StatementID, tenantID, "", actorPrincipalID, correlationID, result)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		// Conflict: return the original import and its existing lines.
		row = tx.QueryRow(ctx, `SELECT `+statementColumns+` FROM bank_statements WHERE connection_id=$1 AND content_hash=$2`, req.ConnectionID, req.ContentHash)
		if err := scanStatement(row, &s); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+statementLineColumns+`
			FROM bank_statement_lines WHERE statement_id=$1 AND tenant_id=$2 ORDER BY line_seq ASC`, s.StatementID, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l domain.StatementLine
			if err := scanStatementLine(rows, &l); err != nil {
				return err
			}
			result.Lines = append(result.Lines, l)
		}
		result.Statement = s
		if result.Lines == nil {
			result.Lines = []domain.StatementLine{} // a replayed empty statement: [] not null, as on first ingest
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

// loadStatementLine reads the immutable raw evidence for one line. Every
// canonical write is derived from this row, not from the request body.
func loadStatementLine(ctx context.Context, tx pgx.Tx, tenantID, lineID string) (*domain.StatementLine, error) {
	var l domain.StatementLine
	err := scanStatementLine(tx.QueryRow(ctx, `
		SELECT `+statementLineColumns+`
		FROM bank_statement_lines WHERE line_id=$1 AND tenant_id=$2`, lineID, tenantID), &l)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrStatementLineNotFound
		}
		return nil, err
	}
	return &l, nil
}

// assertRawEvidence refuses a caller-supplied date/amount/currency that
// contradicts the raw line. The parameters are optional assertions; the
// canonical insert always uses the raw values returned by loadStatementLine.
func assertRawEvidence(line *domain.StatementLine, date *time.Time, amount *exact.Decimal, currency string) error {
	if date != nil && !date.Equal(line.PostedDate) {
		return domain.ErrTransactionEvidenceMismatch
	}
	if amount != nil && amount.Cmp(line.Amount) != 0 { // exact (XC-04): no float equality
		return domain.ErrTransactionEvidenceMismatch
	}
	if currency != "" && !strings.EqualFold(strings.TrimSpace(currency), line.Currency) {
		return domain.ErrTransactionEvidenceMismatch
	}
	return nil
}

func (p *PgStore) notFoundOrInvalidStatement(ctx context.Context, tenantID, statementID string) error {
	var exists bool
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM bank_statements WHERE statement_id=$1 AND tenant_id=$2)`, statementID, tenantID).Scan(&exists)
	})
	if err != nil {
		return err
	}
	if !exists {
		return domain.ErrStatementNotFound
	}
	return domain.ErrInvalidStatementTransition
}

// ValidateStatement is BNK-03's balance check: it verifies
// opening_balance + sum(all ingested line amounts) equals closing_balance
// before letting the statement reach a state from which it can be ACCEPTED.
// It is not a full completeness check: it does not compare the declared line
// count, account, currency, period or watermark. A mismatch auto-transitions
// the statement straight to QUARANTINED with a reason and is then returned as
// ErrStatementBalanceMismatch, the same fail-closed posture as every other
// evidence-integrity check in this service, so a caller cannot retry their
// way past a bad statement by calling AcceptStatement directly.
// StatementCurrencyContext is the account currency, statement date and status
// of a statement (BR-01b): what the handler needs to resolve the CurrencyRule
// before validating. A statement's currency and date are immutable evidence,
// so resolving the rule outside the validating transaction is safe.
func (p *PgStore) StatementCurrencyContext(ctx context.Context, tenantID, statementID string) (*domain.StatementCurrencyContext, error) {
	var out domain.StatementCurrencyContext
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT c.currency, s.statement_date, s.status
			FROM bank_statements s
			JOIN bank_connections c ON c.connection_id = s.connection_id
			WHERE s.statement_id::text = $1 AND s.tenant_id = $2`, statementID, tenantID).Scan(&out.Currency, &out.StatementDate, &out.Status)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrStatementNotFound
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// maxReasonLines bounds how many offending lines a quarantine reason lists.
const maxReasonLines = 5

func decimals(n int) string {
	if n == 1 {
		return "1 decimal"
	}
	return fmt.Sprintf("%d decimals", n)
}

// currencyProblems is BR-01b: every line amount and both balances must fit
// the account currency's minor units on the statement date (a statement
// records cash that actually moved: after rounding, never before), and every
// line must be in the account currency. Significant decimals are counted with
// min_scale (XC-04 stores at least four: 250.0000 is a valid USD amount).
// Nothing is rounded; the problems become the quarantine reason.
func currencyProblems(ctx context.Context, tx pgx.Tx, tenantID, statementID, statementDay string, rule domain.CurrencyRule) ([]string, error) {
	var problems []string
	units := rule.MinorUnits
	if !rule.Known {
		problems = append(problems, fmt.Sprintf("currency %s has no ISO 4217 minor unit in currency-registry-svc on %s", rule.Code, statementDay))
		units = -1 // precision can't be judged; currency mismatches still can
	}
	var precision bool
	if rule.Known {
		var opening, closing string
		var openingScale, closingScale int
		if err := tx.QueryRow(ctx, `
			SELECT trim_scale(opening_balance)::text, min_scale(opening_balance),
			       trim_scale(closing_balance)::text, min_scale(closing_balance)
			FROM bank_statements WHERE statement_id = $1 AND tenant_id = $2`, statementID, tenantID).Scan(
			&opening, &openingScale, &closing, &closingScale); err != nil {
			return nil, err
		}
		if openingScale > units {
			problems = append(problems, fmt.Sprintf("opening_balance %s has %s", opening, decimals(openingScale)))
			precision = true
		}
		if closingScale > units {
			problems = append(problems, fmt.Sprintf("closing_balance %s has %s", closing, decimals(closingScale)))
			precision = true
		}
	}
	rows, err := tx.Query(ctx, `
		SELECT line_seq, trim_scale(amount)::text, min_scale(amount), currency
		FROM bank_statement_lines
		WHERE statement_id = $1 AND tenant_id = $2
		  AND (($3::int >= 0 AND min_scale(amount) > $3::int) OR currency <> $4)
		ORDER BY line_seq`, statementID, tenantID, units, rule.Code)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	listed, more := 0, 0
	for rows.Next() {
		var seq, scale int
		var amount, cur string
		if err := rows.Scan(&seq, &amount, &scale, &cur); err != nil {
			return nil, err
		}
		var parts []string
		if cur != rule.Code {
			parts = append(parts, fmt.Sprintf("line %d is in %s, the account currency is %s", seq, cur, rule.Code))
		}
		if units >= 0 && scale > units {
			parts = append(parts, fmt.Sprintf("line %d amount %s has %s", seq, amount, decimals(scale)))
			precision = true
		}
		for _, p := range parts {
			if listed < maxReasonLines {
				problems = append(problems, p)
				listed++
			} else {
				more++
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if more > 0 {
		problems = append(problems, fmt.Sprintf("and %d more", more))
	}
	if precision {
		problems = append(problems, fmt.Sprintf("%s allows %s (ISO 4217, currency-registry-svc, as of %s)", rule.Code, decimals(units), statementDay))
	}
	return problems, nil
}

func (p *PgStore) ValidateStatement(ctx context.Context, tenantID, statementID, actorPrincipalID, correlationID string, rule domain.CurrencyRule) error {
	var mismatchReason string
	var currencyInvalid bool
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		// XC-04: the guard is an exact identity, decided in SQL over the
		// stored NUMERIC values, with no tolerance. The previous float64 sum
		// with a 0.005 epsilon accepted real sub-cent differences (a 4-fils
		// BHD gap) and quarantined ~3% of exactly balanced statements near
		// 1e13-1e14. BNK-03: "balance inconsistency ... quarantines";
		// ZS-CONTROL-001: a tolerance "never converts missing ... records
		// into valid records". The figures are read as text for the reason.
		var opening, closing, lineSum, expected, status, accountCurrency, statementDay string
		var balanced bool
		if err := tx.QueryRow(ctx, `
			SELECT s.opening_balance::text, s.closing_balance::text, s.status,
			       COALESCE(l.total, 0)::text,
			       (s.opening_balance + COALESCE(l.total, 0))::text,
			       s.opening_balance + COALESCE(l.total, 0) = s.closing_balance,
			       c.currency, to_char(s.statement_date AT TIME ZONE 'UTC', 'YYYY-MM-DD')
			FROM bank_statements s
			JOIN bank_connections c ON c.connection_id = s.connection_id
			LEFT JOIN LATERAL (
				SELECT SUM(amount) AS total FROM bank_statement_lines
				WHERE statement_id = s.statement_id AND tenant_id = s.tenant_id
			) l ON true
			WHERE s.statement_id = $1 AND s.tenant_id = $2`, statementID, tenantID).Scan(
			&opening, &closing, &status, &lineSum, &expected, &balanced, &accountCurrency, &statementDay); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrStatementNotFound
			}
			return err
		}
		if !domain.CanValidateStatement(status) {
			return domain.ErrInvalidStatementTransition
		}
		if rule.Code != accountCurrency {
			return domain.ErrCurrencyRuleMismatch
		}
		// BR-01b first, then XC-04's identity; one quarantine reason names
		// every problem so the file is corrected once.
		problems, err := currencyProblems(ctx, tx, tenantID, statementID, statementDay, rule)
		if err != nil {
			return err
		}
		currencyInvalid = len(problems) > 0
		if !balanced {
			problems = append(problems, fmt.Sprintf("opening_balance (%s) + sum(lines) (%s) = %s does not equal closing_balance (%s)", opening, lineSum, expected, closing))
		}
		if len(problems) > 0 {
			mismatchReason = strings.Join(problems, "; ")
			tag, err := tx.Exec(ctx, `UPDATE bank_statements SET status='QUARANTINED', quarantine_reason=$3 WHERE statement_id=$1 AND tenant_id=$2 AND status='RECEIVED'`, statementID, tenantID, mismatchReason)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return domain.ErrInvalidStatementTransition
			}
			return p.enqueueStatementQuarantinedEvent(ctx, tx, tenantID, statementID, mismatchReason, actorPrincipalID, correlationID)
		}
		tag, err := tx.Exec(ctx, `UPDATE bank_statements SET status='VALIDATING' WHERE statement_id=$1 AND tenant_id=$2 AND status='RECEIVED'`, statementID, tenantID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInvalidStatementTransition
		}
		return nil
	})
	if err != nil {
		return err
	}
	if currencyInvalid {
		return domain.ErrStatementCurrencyInvalid
	}
	if mismatchReason != "" {
		return domain.ErrStatementBalanceMismatch
	}
	return nil
}

// enqueueTransactionConfirmed announces one NORMALIZED transaction on an ACCEPTED statement as bank
// evidence (CanonicalTransactionConfirmedEvent, tracker PY-06). It reads the line, statement and
// connection facts in the caller's transaction, each filtered by tenant explicitly as well as by RLS.
func (p *PgStore) enqueueTransactionConfirmed(ctx context.Context, tx pgx.Tx, tenantID, transactionID, actorPrincipalID, correlationID string) error {
	var ev domain.CanonicalTransactionConfirmedEvent
	var amount exact.Decimal
	err := tx.QueryRow(ctx, `
		SELECT t.transaction_id, t.tenant_id, c.legal_entity_id, s.statement_id, t.statement_line_id, s.connection_id,
		       c.bank_account_id, t.transaction_date, t.amount, t.currency, l.raw_reference, t.mapping_version, to_char(t.value_date, 'YYYY-MM-DD')
		FROM bank_transactions_canonical t
		JOIN bank_statement_lines l ON l.line_id = t.statement_line_id AND l.tenant_id = t.tenant_id
		JOIN bank_statements s ON s.statement_id = l.statement_id AND s.tenant_id = t.tenant_id
		JOIN bank_connections c ON c.connection_id = s.connection_id AND c.tenant_id = t.tenant_id
		WHERE t.tenant_id = $1 AND t.transaction_id = $2 AND t.status = 'NORMALIZED' AND s.status = 'ACCEPTED'`,
		tenantID, transactionID).Scan(&ev.TransactionID, &ev.TenantID, &ev.LegalEntityID, &ev.StatementID, &ev.StatementLineID,
		&ev.ConnectionID, &ev.BankAccountID, &ev.TransactionDate, &amount, &ev.Currency, &ev.RawReference, &ev.MappingVersion, &ev.ValueDate)
	if err != nil {
		return fmt.Errorf("load confirmed transaction %s: %w", transactionID, err)
	}
	ev.Amount = amount.String()
	return p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.canonical-transaction.confirmed", "banking.transaction.confirmed",
		"canonical-transaction", ev.TransactionID, tenantID, ev.LegalEntityID, actorPrincipalID, correlationID, ev)
}

// enqueueConfirmedForStatement announces every NORMALIZED transaction on a statement that has just been
// accepted. The ids are read in full before any event is written: a pgx transaction cannot run a
// second query while rows are still open.
func (p *PgStore) enqueueConfirmedForStatement(ctx context.Context, tx pgx.Tx, tenantID, statementID, actorPrincipalID, correlationID string) error {
	rows, err := tx.Query(ctx, `
		SELECT t.transaction_id
		FROM bank_transactions_canonical t
		JOIN bank_statement_lines l ON l.line_id = t.statement_line_id AND l.tenant_id = t.tenant_id
		WHERE t.tenant_id = $1 AND l.statement_id = $2 AND t.status = 'NORMALIZED'
		ORDER BY l.line_seq`, tenantID, statementID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := p.enqueueTransactionConfirmed(ctx, tx, tenantID, id, actorPrincipalID, correlationID); err != nil {
			return err
		}
	}
	return nil
}

// statementWithConnectionSQL loads one statement joined to its connection
// for the fields that live only on bank_connections (legal_entity_id,
// bank_account_id, currency) — BNK-08's downstream consumer needs these to
// key a cash-position snapshot, and bank_statements itself carries neither.
const statementWithConnectionSQL = `
	SELECT s.statement_id, s.connection_id, s.tenant_id, s.opening_balance, s.closing_balance, s.statement_date,
	       c.legal_entity_id, c.bank_account_id, c.currency
	FROM bank_statements s
	JOIN bank_connections c ON c.connection_id = s.connection_id
	WHERE s.statement_id = $1 AND s.tenant_id = $2`

// AcceptStatement is BNK-03's terminal "this statement's balances are now
// authoritative" transition. It enqueues BankStatementAccepted in the same
// transaction as the status flip — the one event BNK-08 Cash Position
// depends on to ever see a real, non-zero bank balance.
func (p *PgStore) AcceptStatement(ctx context.Context, tenantID, statementID, actorPrincipalID, correlationID string) error {
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE bank_statements SET status='ACCEPTED' WHERE statement_id=$1 AND tenant_id=$2 AND status='VALIDATING'`, statementID, tenantID)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInvalidStatementTransition
		}
		// Every transaction already normalized on this statement becomes bank evidence now (PY-06).
		// The UPDATE above holds the statement row, so a NormalizeTransaction running at the same
		// time either committed before it (and is listed here) or reads ACCEPTED after it (and
		// announces its own transaction): each transaction is announced exactly once.
		if err := p.enqueueConfirmedForStatement(ctx, tx, tenantID, statementID, actorPrincipalID, correlationID); err != nil {
			return err
		}
		var ev domain.BankStatementAcceptedEvent
		if err := tx.QueryRow(ctx, statementWithConnectionSQL, statementID, tenantID).Scan(
			&ev.StatementID, &ev.ConnectionID, &ev.TenantID, &ev.OpeningBalance, &ev.ClosingBalance, &ev.StatementDate,
			&ev.LegalEntityID, &ev.BankAccountID, &ev.Currency); err != nil {
			return err
		}
		ev.AcceptedAt = time.Now().UTC()
		return p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.bank-statement.accepted", "banking.statement.accepted",
			"bank-statement", ev.StatementID, tenantID, ev.LegalEntityID, actorPrincipalID, correlationID, ev)
	})
	if err != nil {
		if errors.Is(err, domain.ErrInvalidStatementTransition) {
			return p.notFoundOrInvalidStatement(ctx, tenantID, statementID)
		}
		return err
	}
	return nil
}

// enqueueStatementQuarantinedEvent loads just enough connection context to
// shape BankStatementQuarantined and enqueues it inside the caller's own
// transaction. Shared by ValidateStatement's auto-quarantine path and the
// explicit QuarantineStatement command — both already hold a row lock on
// the statement they just transitioned.
func (p *PgStore) enqueueStatementQuarantinedEvent(ctx context.Context, tx pgx.Tx, tenantID, statementID, reason, actorPrincipalID, correlationID string) error {
	var ev domain.BankStatementQuarantinedEvent
	ev.QuarantineReason = reason
	if err := tx.QueryRow(ctx, `
		SELECT s.statement_id, s.connection_id, s.tenant_id, c.legal_entity_id, c.bank_account_id
		FROM bank_statements s JOIN bank_connections c ON c.connection_id = s.connection_id
		WHERE s.statement_id=$1 AND s.tenant_id=$2`, statementID, tenantID).
		Scan(&ev.StatementID, &ev.ConnectionID, &ev.TenantID, &ev.LegalEntityID, &ev.BankAccountID); err != nil {
		return err
	}
	return p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.bank-statement.quarantined", "banking.statement.quarantined",
		"bank-statement", ev.StatementID, tenantID, ev.LegalEntityID, actorPrincipalID, correlationID, ev)
}

func (p *PgStore) QuarantineStatement(ctx context.Context, tenantID, statementID, reason, actorPrincipalID, correlationID string) error {
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE bank_statements SET status='QUARANTINED', quarantine_reason=$3 WHERE statement_id=$1 AND tenant_id=$2 AND status IN ('RECEIVED','VALIDATING')`, statementID, tenantID, reason)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return domain.ErrInvalidStatementTransition
		}
		return p.enqueueStatementQuarantinedEvent(ctx, tx, tenantID, statementID, reason, actorPrincipalID, correlationID)
	})
	if err != nil {
		if errors.Is(err, domain.ErrInvalidStatementTransition) {
			return p.notFoundOrInvalidStatement(ctx, tenantID, statementID)
		}
		return err
	}
	return nil
}

func (p *PgStore) ReprocessQuarantinedStatement(ctx context.Context, tenantID, statementID string) error {
	tag, err := p.execWithTenant(ctx, `UPDATE bank_statements SET status='RECEIVED', quarantine_reason='' WHERE statement_id=$1 AND tenant_id=$2 AND status='QUARANTINED'`, statementID, tenantID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return p.notFoundOrInvalidStatement(ctx, tenantID, statementID)
	}
	return nil
}

// execWithTenant is a thin CAS-style helper for the handful of BNK-03/04
// commands that are plain status-column UPDATEs with no extra RETURNING
// payload to scan.
func (p *PgStore) execWithTenant(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error) {
	var tag pgconn.CommandTag
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		var err error
		tag, err = tx.Exec(ctx, sql, args...)
		return err
	})
	return tag, err
}

const canonicalTxnColumns = `
	transaction_id, tenant_id, statement_line_id, mapping_version, transaction_date, amount, currency, category, counterparty, status, superseded_by, created_by_principal_id, created_at,
	to_char(value_date, 'YYYY-MM-DD')`

func scanCanonicalTxn(row pgx.Row, t *domain.CanonicalTransaction) error {
	var supersededBy *string
	err := row.Scan(&t.TransactionID, &t.TenantID, &t.StatementLineID, &t.MappingVersion, &t.TransactionDate, &t.Amount, &t.Currency, &t.Category, &t.Counterparty, &t.Status, &supersededBy, &t.CreatedByPrincipalID, &t.CreatedAt,
		&t.ValueDate)
	if err != nil {
		return err
	}
	if supersededBy != nil {
		t.SupersededBy = *supersededBy
	}
	return nil
}

// NormalizeTransaction is BNK-04's real entry point — one NORMALIZED
// canonical row per statement line. idx_bank_txn_canonical_active_line
// (migration 004) enforces at most one live (non-SUPERSEDED) row per
// line, so a second attempt on an already-normalized line fails here
// rather than silently creating a duplicate.
//
// The line's category is never a caller-supplied guess: it is resolved
// against bank_transaction_mappings (migration 005) using the line's own
// bank_code evidence. A bank_code with no mapping is automatically routed
// to a mapping exception — idx_mapping_exceptions_open_line (migration
// 004) already guarantees at most one OPEN exception per line, so a
// second normalize attempt on an already-quarantined line reuses the
// existing exception rather than raising a duplicate.
func (p *PgStore) NormalizeTransaction(ctx context.Context, params domain.NormalizeTransactionParams) (*domain.NormalizeTransactionResult, error) {
	var result domain.NormalizeTransactionResult
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		line, err := loadStatementLine(ctx, tx, params.TenantID, params.StatementLineID)
		if err != nil {
			return err
		}
		if err := assertRawEvidence(line, params.TransactionDate, params.Amount, params.Currency); err != nil {
			return err
		}
		bankCode := line.BankCode

		var category string
		err = tx.QueryRow(ctx, `SELECT category FROM bank_transaction_mappings WHERE tenant_id=$1 AND bank_code=$2`, params.TenantID, bankCode).Scan(&category)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			// Unknown bank_code — auto-quarantine, never guess a category.
			// Checked before inserting (not insert-then-recover): a unique
			// violation would abort the whole transaction, and there is no
			// savepoint here to roll back to.
			var e domain.MappingException
			var resolvedTxnID, resolvedBy *string
			var resolvedAt *time.Time
			existingRow := tx.QueryRow(ctx, `SELECT exception_id, tenant_id, statement_line_id, reason, status, raised_by_principal_id, resolved_transaction_id, resolved_by_principal_id, resolved_at, created_at
				FROM mapping_exceptions WHERE statement_line_id=$1 AND status='OPEN'`, params.StatementLineID)
			err = existingRow.Scan(&e.ExceptionID, &e.TenantID, &e.StatementLineID, &e.Reason, &e.Status, &e.RaisedByPrincipalID, &resolvedTxnID, &resolvedBy, &resolvedAt, &e.CreatedAt)
			if err == nil {
				// A second normalize attempt on an already-quarantined line
				// reuses the existing exception rather than raising a
				// duplicate -- no new fact, so no new event either.
				result.QuarantinedException = &e
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			reason := fmt.Sprintf("no code mapping found for bank_code %q", bankCode)
			excRow := tx.QueryRow(ctx, `
				INSERT INTO mapping_exceptions (exception_id, tenant_id, statement_line_id, reason, raised_by_principal_id)
				VALUES ($1,$2,$3,$4,$5)
				RETURNING exception_id, tenant_id, statement_line_id, reason, status, raised_by_principal_id, resolved_transaction_id, resolved_by_principal_id, resolved_at, created_at`,
				uuid.New().String(), params.TenantID, params.StatementLineID, reason, params.ActorPrincipalID)
			if err := excRow.Scan(&e.ExceptionID, &e.TenantID, &e.StatementLineID, &e.Reason, &e.Status, &e.RaisedByPrincipalID, &resolvedTxnID, &resolvedBy, &resolvedAt, &e.CreatedAt); err != nil {
				return err
			}
			result.QuarantinedException = &e
			return p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.mapping-exception.raised", "banking.mapping_exception.raised",
				"mapping-exception", e.ExceptionID, params.TenantID, "", params.ActorPrincipalID, params.CorrelationID, e)
		}

		// Lock the statement row while the transaction is written, so this and AcceptStatement are
		// ordered: see enqueueConfirmedForStatement (PY-06).
		var statementStatus string
		if err := tx.QueryRow(ctx, `SELECT status FROM bank_statements WHERE tenant_id = $1 AND statement_id = $2 FOR SHARE`,
			params.TenantID, line.StatementID).Scan(&statementStatus); err != nil {
			return err
		}

		var t domain.CanonicalTransaction
		row := tx.QueryRow(ctx, `
			INSERT INTO bank_transactions_canonical (transaction_id, tenant_id, statement_line_id, transaction_date, amount, currency, category, counterparty, created_by_principal_id, value_date)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::date)
			RETURNING `+canonicalTxnColumns,
			uuid.New().String(), params.TenantID, params.StatementLineID, line.PostedDate, line.Amount, line.Currency, category, params.Counterparty, params.ActorPrincipalID, line.ValueDate)
		if err := scanCanonicalTxn(row, &t); err != nil {
			return err
		}
		result.Transaction = &t
		if err := p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.canonical-transaction.normalized", "banking.transaction.normalized",
			"canonical-transaction", t.TransactionID, params.TenantID, "", params.ActorPrincipalID, params.CorrelationID, t); err != nil {
			return err
		}
		if statementStatus != domain.StatementAccepted {
			return nil // announced by AcceptStatement when the statement is accepted
		}
		return p.enqueueTransactionConfirmed(ctx, tx, params.TenantID, t.TransactionID, params.ActorPrincipalID, params.CorrelationID)
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// CreateTransactionMapping adds one bank_code -> category dictionary entry
// for a tenant. idx_bank_transaction_mappings_tenant_code (migration 005)
// enforces uniqueness — a duplicate bank_code for the same tenant is
// rejected rather than silently overwriting a mapping NormalizeTransaction
// may already be relying on.
func (p *PgStore) CreateTransactionMapping(ctx context.Context, params domain.CreateTransactionMappingParams) (*domain.TransactionMapping, error) {
	var m domain.TransactionMapping
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			INSERT INTO bank_transaction_mappings (mapping_id, tenant_id, bank_code, category, created_by_principal_id)
			VALUES ($1,$2,$3,$4,$5)
			RETURNING mapping_id, tenant_id, bank_code, category, created_by_principal_id, created_at`,
			uuid.New().String(), params.TenantID, params.BankCode, params.Category, params.ActorPrincipalID)
		return row.Scan(&m.MappingID, &m.TenantID, &m.BankCode, &m.Category, &m.CreatedByPrincipalID, &m.CreatedAt)
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, domain.ErrMappingAlreadyExists
		}
		return nil, err
	}
	return &m, nil
}

// ReNormalizeTransaction supersedes an existing NORMALIZED transaction
// with a corrected one — never edits the prior row's fields (migration
// 004's trigger blocks that), only its superseded_by pointer, in the same
// transaction as inserting the replacement.
func (p *PgStore) ReNormalizeTransaction(ctx context.Context, params domain.ReNormalizeTransactionParams) (*domain.CanonicalTransaction, error) {
	var newTxn domain.CanonicalTransaction
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		var prior domain.CanonicalTransaction
		if err := scanCanonicalTxn(tx.QueryRow(ctx, `SELECT `+canonicalTxnColumns+` FROM bank_transactions_canonical WHERE transaction_id=$1 AND tenant_id=$2`, params.PriorTransactionID, params.TenantID), &prior); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrTransactionNotFound
			}
			return err
		}
		if prior.Status != domain.TxnNormalized {
			return domain.ErrInvalidTransactionTransition
		}
		line, err := loadStatementLine(ctx, tx, params.TenantID, prior.StatementLineID)
		if err != nil {
			return err
		}
		if err := assertRawEvidence(line, params.TransactionDate, params.Amount, params.Currency); err != nil {
			return err
		}
		newID := uuid.New().String()
		// The active-line uniqueness index is on statement_line_id, so the
		// old row must be marked SUPERSEDED first, freeing the slot, before
		// the new row can claim it with the same statement_line_id.
		if _, err := tx.Exec(ctx, `UPDATE bank_transactions_canonical SET status='SUPERSEDED', superseded_by=$2 WHERE transaction_id=$1`, prior.TransactionID, newID); err != nil {
			return err
		}
		row := tx.QueryRow(ctx, `
			INSERT INTO bank_transactions_canonical (transaction_id, tenant_id, statement_line_id, mapping_version, transaction_date, amount, currency, category, counterparty, created_by_principal_id, value_date)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::date)
			RETURNING `+canonicalTxnColumns,
			newID, params.TenantID, prior.StatementLineID, prior.MappingVersion+1, line.PostedDate, line.Amount, line.Currency, params.Category, params.Counterparty, params.ActorPrincipalID, line.ValueDate)
		if err := scanCanonicalTxn(row, &newTxn); err != nil {
			return err
		}
		if err := p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.canonical-transaction.renormalized", "banking.transaction.renormalized",
			"canonical-transaction", newTxn.TransactionID, params.TenantID, "", params.ActorPrincipalID, params.CorrelationID, newTxn); err != nil {
			return err
		}
		// The superseding transaction is a new transaction on the same line; when the statement is
		// already accepted it is announced as evidence too (PY-06). Its raw facts (amount, date,
		// reference) are the line's and unchanged, so a consumer keyed by statement line sees nothing new.
		var statementStatus string
		if err := tx.QueryRow(ctx, `SELECT status FROM bank_statements WHERE tenant_id = $1 AND statement_id = $2 FOR SHARE`,
			params.TenantID, line.StatementID).Scan(&statementStatus); err != nil {
			return err
		}
		if statementStatus != domain.StatementAccepted {
			return nil
		}
		return p.enqueueTransactionConfirmed(ctx, tx, params.TenantID, newTxn.TransactionID, params.ActorPrincipalID, params.CorrelationID)
	})
	if err != nil {
		return nil, err
	}
	return &newTxn, nil
}

func (p *PgStore) QuarantineTransaction(ctx context.Context, params domain.QuarantineTransactionParams) (*domain.MappingException, error) {
	var e domain.MappingException
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			INSERT INTO mapping_exceptions (exception_id, tenant_id, statement_line_id, reason, raised_by_principal_id)
			VALUES ($1,$2,$3,$4,$5)
			RETURNING exception_id, tenant_id, statement_line_id, reason, status, raised_by_principal_id, resolved_transaction_id, resolved_by_principal_id, resolved_at, created_at`,
			uuid.New().String(), params.TenantID, params.StatementLineID, params.Reason, params.ActorPrincipalID)
		var resolvedTxnID, resolvedBy *string
		var resolvedAt *time.Time
		if err := row.Scan(&e.ExceptionID, &e.TenantID, &e.StatementLineID, &e.Reason, &e.Status, &e.RaisedByPrincipalID, &resolvedTxnID, &resolvedBy, &resolvedAt, &e.CreatedAt); err != nil {
			return err
		}
		return p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.mapping-exception.raised", "banking.mapping_exception.raised",
			"mapping-exception", e.ExceptionID, params.TenantID, "", params.ActorPrincipalID, params.CorrelationID, e)
	})
	if err != nil {
		return nil, err
	}
	return &e, nil
}

// ApproveMappingException is BNK-04's maker-checker resolution: it
// creates the real canonical transaction for the previously-quarantined
// line and closes the exception in the same transaction. The approver
// must differ from whoever raised the exception — enforced here, at the
// point of write, not just checked by the caller.
func (p *PgStore) ApproveMappingException(ctx context.Context, params domain.ApproveMappingExceptionParams) (*domain.CanonicalTransaction, error) {
	var t domain.CanonicalTransaction
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		var e domain.MappingException
		var resolvedTxnID, resolvedBy *string
		var resolvedAt *time.Time
		err := tx.QueryRow(ctx, `SELECT exception_id, tenant_id, statement_line_id, reason, status, raised_by_principal_id, resolved_transaction_id, resolved_by_principal_id, resolved_at, created_at
			FROM mapping_exceptions WHERE exception_id=$1 AND tenant_id=$2`, params.ExceptionID, params.TenantID).
			Scan(&e.ExceptionID, &e.TenantID, &e.StatementLineID, &e.Reason, &e.Status, &e.RaisedByPrincipalID, &resolvedTxnID, &resolvedBy, &resolvedAt, &e.CreatedAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrMappingExceptionNotFound
			}
			return err
		}
		if e.Status != "OPEN" {
			return domain.ErrMappingExceptionNotOpen
		}
		if e.RaisedByPrincipalID == params.ApproverPrincipalID {
			return domain.ErrMappingExceptionSelfApproval
		}
		line, err := loadStatementLine(ctx, tx, params.TenantID, e.StatementLineID)
		if err != nil {
			return err
		}
		if err := assertRawEvidence(line, params.TransactionDate, params.Amount, params.Currency); err != nil {
			return err
		}

		txnRow := tx.QueryRow(ctx, `
			INSERT INTO bank_transactions_canonical (transaction_id, tenant_id, statement_line_id, transaction_date, amount, currency, category, counterparty, created_by_principal_id, value_date)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::date)
			RETURNING `+canonicalTxnColumns,
			uuid.New().String(), params.TenantID, e.StatementLineID, line.PostedDate, line.Amount, line.Currency, params.Category, params.Counterparty, params.ApproverPrincipalID, line.ValueDate)
		if err := scanCanonicalTxn(txnRow, &t); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE mapping_exceptions SET status='APPROVED', resolved_transaction_id=$2, resolved_by_principal_id=$3, resolved_at=now() WHERE exception_id=$1`,
			e.ExceptionID, t.TransactionID, params.ApproverPrincipalID); err != nil {
			return err
		}
		return p.enqueueEvent(ctx, tx, "com.zoikosuite.banking.mapping-exception.approved", "banking.mapping_exception.approved",
			"mapping-exception", e.ExceptionID, params.TenantID, "", params.ApproverPrincipalID, params.CorrelationID, t)
	})
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (p *PgStore) GetCanonicalTransaction(ctx context.Context, tenantID, transactionID string) (*domain.CanonicalTransaction, error) {
	var t domain.CanonicalTransaction
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `SELECT `+canonicalTxnColumns+` FROM bank_transactions_canonical WHERE transaction_id=$1 AND tenant_id=$2`, transactionID, tenantID)
		return scanCanonicalTxn(row, &t)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrTransactionNotFound
		}
		return nil, err
	}
	return &t, nil
}

// TransactionLegalEntity resolves the legal entity of the connection whose
// statement line a canonical transaction was normalized from.
func (p *PgStore) TransactionLegalEntity(ctx context.Context, tenantID, transactionID string) (string, error) {
	var le string
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT c.legal_entity_id
			FROM bank_transactions_canonical t
			JOIN bank_statement_lines l ON l.line_id = t.statement_line_id
			JOIN bank_statements s ON s.statement_id = l.statement_id
			JOIN bank_connections c ON c.connection_id = s.connection_id
			WHERE t.transaction_id = $1 AND t.tenant_id = $2`, transactionID, tenantID).Scan(&le)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrTransactionNotFound
	}
	return le, err
}

// MappingExceptionLegalEntity resolves the legal entity of the connection
// whose statement line a mapping exception was raised against.
func (p *PgStore) MappingExceptionLegalEntity(ctx context.Context, tenantID, exceptionID string) (string, error) {
	var le string
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT c.legal_entity_id
			FROM mapping_exceptions e
			JOIN bank_statement_lines l ON l.line_id = e.statement_line_id
			JOIN bank_statements s ON s.statement_id = l.statement_id
			JOIN bank_connections c ON c.connection_id = s.connection_id
			WHERE e.exception_id = $1 AND e.tenant_id = $2`, exceptionID, tenantID).Scan(&le)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", domain.ErrMappingExceptionNotFound
	}
	return le, err
}

// listCanonicalTransactionsSQL is BNK-04 ListTransactions. bank_account_id
// lives only on bank_connections, so a transaction reaches it through its
// statement line and statement:
//
//	bank_transactions_canonical.statement_line_id -> bank_statement_lines.line_id
//	bank_statement_lines.statement_id             -> bank_statements.statement_id
//	bank_statements.connection_id                 -> bank_connections.connection_id
//
// There is no tenant predicate: all four tables are FORCE ROW LEVEL SECURITY
// on tenant_id = app.tenant_id, which withTenant sets from the verified
// request, so the read sees one tenant's rows by construction and cannot
// disagree with the policy. An empty tenant matches nothing.
//
// Only NORMALIZED rows: a SUPERSEDED version was replaced by a correction and
// a QUARANTINED one is not current truth. amount is cast to text in SQL — a
// NUMERIC(18,4) renders with exactly four places — and scanned into a string,
// so it never passes through float64. Dates bound transaction_date half-open
// in UTC ($4 inclusive, $5 exclusive), which keeps the predicate sargable.
// Keyset by transaction_id in byte order; $7 = limit + 1 tells the caller
// whether another page exists.
const listCanonicalTransactionsSQL = `
	SELECT t.transaction_id, t.tenant_id, c.legal_entity_id, c.connection_id, c.bank_account_id,
	       t.statement_line_id, t.mapping_version, t.transaction_date, t.amount::text,
	       t.currency, t.category, t.counterparty, t.status, to_char(t.value_date, 'YYYY-MM-DD')
	FROM bank_transactions_canonical t
	JOIN bank_statement_lines l ON l.line_id = t.statement_line_id
	JOIN bank_statements s ON s.statement_id = l.statement_id
	JOIN bank_connections c ON c.connection_id = s.connection_id
	WHERE t.status = 'NORMALIZED'
	  AND c.legal_entity_id = $1
	  AND ($2::text = '' OR c.bank_account_id = $2::text)
	  AND ($3::text = '' OR t.currency = $3::text)
	  AND ($4::timestamptz IS NULL OR t.transaction_date >= $4::timestamptz)
	  AND ($5::timestamptz IS NULL OR t.transaction_date < $5::timestamptz)
	  AND ($6::text = '' OR t.transaction_id COLLATE "C" > $6::text COLLATE "C")
	ORDER BY t.transaction_id COLLATE "C"
	LIMIT $7`

// ListCanonicalTransactions returns one keyset page of q's NORMALIZED canonical
// transactions. When more rows exist, NextCursor is the last returned
// transaction_id (the handler makes it opaque); it is empty only when this
// page ends the result.
func (p *PgStore) ListCanonicalTransactions(ctx context.Context, q domain.ListTransactionsQuery) (*domain.CanonicalTransactionPage, error) {
	if q.LegalEntityID == "" {
		return nil, fmt.Errorf("legal_entity_id is required")
	}
	if q.Limit < 1 {
		return nil, fmt.Errorf("limit must be positive")
	}
	page := &domain.CanonicalTransactionPage{Transactions: []domain.CanonicalTransactionListItem{}}
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, listCanonicalTransactionsSQL,
			q.LegalEntityID, q.BankAccountID, q.Currency, q.From, q.ToExclusive, q.AfterTransactionID, q.Limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it domain.CanonicalTransactionListItem
			var bankAccountID string
			if err := rows.Scan(&it.TransactionID, &it.TenantID, &it.LegalEntityID, &it.ConnectionID, &bankAccountID,
				&it.StatementLineID, &it.MappingVersion, &it.TransactionDate, &it.Amount,
				&it.Currency, &it.Category, &it.Counterparty, &it.Status, &it.ValueDate); err != nil {
				return err
			}
			if bankAccountID != "" {
				it.BankAccountID = &bankAccountID
			}
			page.Transactions = append(page.Transactions, it)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(page.Transactions) > q.Limit {
		page.Transactions = page.Transactions[:q.Limit]
		page.NextCursor = page.Transactions[q.Limit-1].TransactionID
	}
	return page, nil
}

// rawLineageSQL joins a canonical transaction back through its immutable
// statement line to the statement and connection it arrived on — the same
// join path as listCanonicalTransactionsSQL, read for one row instead of a
// page. Tenant isolation is RLS's (every table here is FORCE ROW LEVEL
// SECURITY), reinforced by the explicit tenant_id predicate, the same
// belt-and-suspenders posture GetCanonicalTransaction already uses.
const rawLineageSQL = `
	SELECT t.transaction_id, t.tenant_id, t.status, t.mapping_version, t.superseded_by,
	       l.line_id, l.line_seq, l.raw_reference, l.bank_code, l.posted_date,
	       s.statement_id, s.content_hash, s.source_id,
	       c.connection_id, c.legal_entity_id, c.bank_account_id, to_char(l.value_date, 'YYYY-MM-DD')
	FROM bank_transactions_canonical t
	JOIN bank_statement_lines l ON l.line_id = t.statement_line_id
	JOIN bank_statements s ON s.statement_id = l.statement_id
	JOIN bank_connections c ON c.connection_id = s.connection_id
	WHERE t.transaction_id = $1 AND t.tenant_id = $2`

// GetRawLineage is BNK-04's GetRawLineage (table 23/25): the raw evidence
// one canonical transaction was derived from, plus enough of its own
// identity to tie the two together. The caller never supplies a legal
// entity — it isn't known until this row is loaded — so the handler
// authorizes against LegalEntityID only after this returns, the same
// load-then-authorize order requireLegalEntityAuthz uses elsewhere in this
// package.
func (p *PgStore) GetRawLineage(ctx context.Context, tenantID, transactionID string) (*domain.RawLineage, error) {
	var l domain.RawLineage
	var supersededBy *string
	var bankAccountID string
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, rawLineageSQL, transactionID, tenantID)
		return row.Scan(&l.TransactionID, &l.TenantID, &l.Status, &l.MappingVersion, &supersededBy,
			&l.StatementLineID, &l.LineSeq, &l.RawReference, &l.BankCode, &l.PostedDate,
			&l.StatementID, &l.StatementContentHash, &l.StatementSourceID,
			&l.ConnectionID, &l.LegalEntityID, &bankAccountID, &l.ValueDate)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrTransactionNotFound
		}
		return nil, err
	}
	if supersededBy != nil {
		l.SupersededBy = *supersededBy
	}
	if bankAccountID != "" {
		l.BankAccountID = &bankAccountID
	}
	return &l, nil
}

const normalizationVersionSQL = `
	SELECT t.transaction_id, t.tenant_id, t.status, t.mapping_version, c.legal_entity_id
	FROM bank_transactions_canonical t
	JOIN bank_statement_lines l ON l.line_id = t.statement_line_id
	JOIN bank_statements s ON s.statement_id = l.statement_id
	JOIN bank_connections c ON c.connection_id = s.connection_id
	WHERE t.transaction_id = $1 AND t.tenant_id = $2`

// GetNormalizationVersion is BNK-04's GetNormalizationVersion (table 23/25).
// See domain.MappingVersionCaveat / A19 (SPEC_DEVIATIONS.md): mapping_version
// is a per-line re-normalization counter, not a mapping-dictionary/parser/
// schema version, and that limitation rides along in the response itself.
func (p *PgStore) GetNormalizationVersion(ctx context.Context, tenantID, transactionID string) (*domain.NormalizationVersion, error) {
	var v domain.NormalizationVersion
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, normalizationVersionSQL, transactionID, tenantID)
		return row.Scan(&v.TransactionID, &v.TenantID, &v.Status, &v.MappingVersion, &v.LegalEntityID)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrTransactionNotFound
		}
		return nil, err
	}
	v.Caveat = domain.MappingVersionCaveat
	return &v, nil
}

// listMappingExceptionsSQL has no tenant predicate for the same reason
// listCanonicalTransactionsSQL doesn't: mapping_exceptions is FORCE ROW
// LEVEL SECURITY (migration 004) and withTenant has already set
// app.tenant_id for this session. Keyset by exception_id in byte order,
// same pagination shape as ListCanonicalTransactions.
const listMappingExceptionsSQL = `
	SELECT exception_id, tenant_id, statement_line_id, reason, status, raised_by_principal_id,
	       resolved_transaction_id, resolved_by_principal_id, resolved_at, created_at
	FROM mapping_exceptions
	WHERE ($1::text = '' OR status = $1::text)
	  AND ($2::text = '' OR exception_id COLLATE "C" > $2::text COLLATE "C")
	ORDER BY exception_id COLLATE "C"
	LIMIT $3`

// ListMappingExceptions is BNK-04's ListNormalizationExceptions (table 23).
func (p *PgStore) ListMappingExceptions(ctx context.Context, q domain.ListMappingExceptionsQuery) (*domain.MappingExceptionPage, error) {
	if q.Limit < 1 {
		return nil, fmt.Errorf("limit must be positive")
	}
	page := &domain.MappingExceptionPage{Exceptions: []domain.MappingException{}}
	err := p.withTenant(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, listMappingExceptionsSQL, q.Status, q.AfterExceptionID, q.Limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e domain.MappingException
			var resolvedTxnID, resolvedBy *string
			var resolvedAt *time.Time
			if err := rows.Scan(&e.ExceptionID, &e.TenantID, &e.StatementLineID, &e.Reason, &e.Status, &e.RaisedByPrincipalID,
				&resolvedTxnID, &resolvedBy, &resolvedAt, &e.CreatedAt); err != nil {
				return err
			}
			if resolvedTxnID != nil {
				e.ResolvedTransactionID = *resolvedTxnID
			}
			if resolvedBy != nil {
				e.ResolvedByPrincipalID = *resolvedBy
			}
			e.ResolvedAt = resolvedAt
			page.Exceptions = append(page.Exceptions, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if len(page.Exceptions) > q.Limit {
		page.Exceptions = page.Exceptions[:q.Limit]
		page.NextCursor = page.Exceptions[q.Limit-1].ExceptionID
	}
	return page, nil
}
