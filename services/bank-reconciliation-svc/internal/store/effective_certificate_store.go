package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-17h, CTO directive D3.3: the effective-certificate pointer (migration 000043). One row per account-day names the
// certificate that proves it; an amendment keeps the prior certificate as issued and marks the pointer AMENDMENT_PENDING; the
// successor's certification promotes the pointer in the certificate's own transaction.

func appendEffectiveHistory(ctx context.Context, tx pgx.Tx, tenantID, bankAccountID, statementDate, eventType string, from *string, to, runID string, requestID *string, actor string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO effective_run_certificate_history (tenant_id, bank_account_id, statement_date, event_type, from_certificate_id,
			to_certificate_id, run_id, request_id, actor)
		VALUES ($1::uuid, $2::uuid, $3::date, $4, $5::uuid, $6::uuid, $7::uuid, $8::uuid, $9)`,
		tenantID, bankAccountID, statementDate, eventType, from, to, runID, requestID, actor)
	return err
}

// markAmendmentPending is called when a CERTIFIED run is superseded. The pointer keeps naming the run's certificate as issued
// and records the successor. A pointer that does not exist yet (a certificate issued before migration 000043) is created from
// the run's own certificate. Runs that were never certified have no certificate and no pointer.
func markAmendmentPending(ctx context.Context, tx pgx.Tx, tenantID string, original *domain.ReconciliationRun, successorRunID, actor string) error {
	if original.Status != domain.RunStatusCertified {
		return nil
	}
	var certID string
	if err := tx.QueryRow(ctx, `SELECT certificate_id::text FROM reconciliation_certificates
		WHERE run_id = $1 AND tenant_id = $2 ORDER BY certified_at DESC LIMIT 1`, original.RunID, tenantID).Scan(&certID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE effective_run_certificates
		   SET state = 'AMENDMENT_PENDING', successor_run_id = $4, version = version + 1, updated_at = now()
		 WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3 AND state = 'EFFECTIVE' AND run_id = $5`,
		tenantID, original.BankAccountID, original.StatementDate, successorRunID, original.RunID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		// No pointer (older certificate), or one for another run: create/refresh it from this run's certificate.
		if _, err := tx.Exec(ctx, `
			INSERT INTO effective_run_certificates (tenant_id, legal_entity_id, bank_account_id, statement_date, run_id, certificate_id,
				state, successor_run_id)
			VALUES ($1, $2, $3, $4, $5, $6::uuid, 'AMENDMENT_PENDING', $7)
			ON CONFLICT (tenant_id, bank_account_id, statement_date) DO NOTHING`,
			tenantID, original.LegalEntityID, original.BankAccountID, original.StatementDate, original.RunID, certID, successorRunID); err != nil {
			return err
		}
	}
	return appendEffectiveHistory(ctx, tx, tenantID, original.BankAccountID, original.StatementDate, "AMENDMENT_STARTED", &certID, certID, original.RunID, nil, actor)
}

// attachAmendmentRequest records, once, which governed supersession request opened the pending amendment.
func attachAmendmentRequest(ctx context.Context, tx pgx.Tx, tenantID string, original *domain.ReconciliationRun, requestID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE effective_run_certificates SET amendment_request_id = $4::uuid, version = version + 1, updated_at = now()
		 WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3 AND state = 'AMENDMENT_PENDING'
		   AND run_id = $5 AND amendment_request_id IS NULL`,
		tenantID, original.BankAccountID, original.StatementDate, requestID, original.RunID)
	return err
}

// promoteEffectiveCertificate points the account-day at the certificate just issued. It runs inside CertifyRun after the run
// is CERTIFIED. A first certification creates the pointer; a pending amendment's successor promotes it (the prior certificate
// stays in the table, untouched, and in the history). Returns the certificate it replaced, if any.
func promoteEffectiveCertificate(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.ReconciliationRun, certID, actor string) (replaced *string, requestID *string, err error) {
	var curCert string
	var curState string
	var curRequest *string
	err = tx.QueryRow(ctx, `SELECT certificate_id::text, state, amendment_request_id::text FROM effective_run_certificates
		WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3 FOR UPDATE`,
		tenantID, run.BankAccountID, run.StatementDate).Scan(&curCert, &curState, &curRequest)
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `
			INSERT INTO effective_run_certificates (tenant_id, legal_entity_id, bank_account_id, statement_date, run_id, certificate_id, state)
			VALUES ($1, $2, $3, $4, $5, $6::uuid, 'EFFECTIVE')`,
			tenantID, run.LegalEntityID, run.BankAccountID, run.StatementDate, run.RunID, certID); err != nil {
			return nil, nil, err
		}
		return nil, nil, appendEffectiveHistory(ctx, tx, tenantID, run.BankAccountID, run.StatementDate, "CERTIFIED", nil, certID, run.RunID, nil, actor)
	}
	if err != nil {
		return nil, nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE effective_run_certificates
		   SET run_id = $4::uuid, certificate_id = $5::uuid, state = 'EFFECTIVE', amendment_request_id = NULL, successor_run_id = NULL,
		       version = version + 1, updated_at = now()
		 WHERE tenant_id = $1 AND bank_account_id = $2 AND statement_date = $3`,
		tenantID, run.BankAccountID, run.StatementDate, run.RunID, certID); err != nil {
		return nil, nil, err
	}
	if err := appendEffectiveHistory(ctx, tx, tenantID, run.BankAccountID, run.StatementDate, "PROMOTED", &curCert, certID, run.RunID, curRequest, actor); err != nil {
		return nil, nil, err
	}
	return &curCert, curRequest, nil
}

// EffectiveCertificates returns the pointers of an entity's accounts whose statement date falls in the period.
func effectiveCertificates(ctx context.Context, tx pgx.Tx, tenantID, legalEntityID, periodStart, periodEnd string) (map[string][]domain.EffectiveCertificateDigest, error) {
	out := map[string][]domain.EffectiveCertificateDigest{}
	rows, err := tx.Query(ctx, `
		SELECT bank_account_id::text, statement_date::text, run_id::text, certificate_id::text, state, successor_run_id::text
		  FROM effective_run_certificates
		 WHERE tenant_id = $1 AND legal_entity_id = $2 AND statement_date BETWEEN $3::date AND $4::date
		 ORDER BY bank_account_id, statement_date`, tenantID, legalEntityID, periodStart, periodEnd)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var acct string
		var d domain.EffectiveCertificateDigest
		if err := rows.Scan(&acct, &d.StatementDate, &d.RunID, &d.CertificateID, &d.State, &d.SuccessorRunID); err != nil {
			return nil, err
		}
		out[acct] = append(out[acct], d)
	}
	return out, rows.Err()
}

// mergeEventData returns base with extra's keys added.
func mergeEventData(extra, base map[string]any) map[string]any {
	for k, v := range extra {
		base[k] = v
	}
	return base
}
