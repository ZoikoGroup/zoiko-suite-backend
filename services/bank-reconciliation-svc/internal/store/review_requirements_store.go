package store

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-17h, CTO directive D3.4: downstream impact of a governed supersession. See migration 000041.

const reviewColumns = `requirement_id::text, tenant_id::text, legal_entity_id::text, bank_account_id::text, run_id::text,
	caused_by_request_id::text, caused_by_run_id::text, reason, status, resolved_by, resolved_at, resolution_note, created_at`

func scanReview(row interface{ Scan(...any) error }, r *domain.ReviewRequirement) error {
	return row.Scan(&r.RequirementID, &r.TenantID, &r.LegalEntityID, &r.BankAccountID, &r.RunID, &r.CausedByRequestID,
		&r.CausedByRunID, &r.Reason, &r.Status, &r.ResolvedBy, &r.ResolvedAt, &r.ResolutionNote, &r.CreatedAt)
}

// markDownstreamReview records an OPEN review requirement for every later run of the account that relied on the
// superseded run's reconciling items: a run that CLEARED one of them, or a CERTIFIED run dated on or after an item's
// transaction date that carried an APPROVED one forward. It runs inside the execution's transaction and returns the
// affected run ids (empty when none). A DRAFT, FAILED or SUPERSEDED run relied on nothing and is not marked.
func markDownstreamReview(ctx context.Context, tx pgx.Tx, q *domain.SupersessionRequest, original *domain.ReconciliationRun) ([]string, error) {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT r.run_id::text
		  FROM reconciliation_runs r
		 WHERE r.tenant_id = $1 AND r.bank_account_id = $2 AND r.statement_date > $3::date
		   AND r.status NOT IN ('SUPERSEDED','FAILED','DRAFT')
		   AND EXISTS (SELECT 1 FROM reconciling_items ri
		                WHERE ri.tenant_id = $1 AND ri.run_id = $4
		                  AND (ri.cleared_by_run_id = r.run_id
		                       OR (ri.status = 'APPROVED' AND r.status = 'CERTIFIED' AND ri.transaction_date <= r.statement_date)))
		 ORDER BY 1`,
		q.TenantID, original.BankAccountID, original.StatementDate, original.RunID)
	if err != nil {
		return nil, err
	}
	var affected []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		affected = append(affected, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range affected {
		if _, err := tx.Exec(ctx, `
			INSERT INTO run_review_requirements (tenant_id, legal_entity_id, bank_account_id, run_id, caused_by_request_id, caused_by_run_id, reason)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (run_id, caused_by_request_id) DO NOTHING`,
			q.TenantID, q.LegalEntityID, original.BankAccountID, id, q.RequestID, original.RunID,
			"the run relied on reconciling items of run "+original.RunID+" (statement date "+original.StatementDate+"), which was superseded; review its certification"); err != nil {
			return nil, err
		}
	}
	return affected, nil
}

// ListReviewRequirements returns the requirements raised against a run, oldest first.
func (s *PgStore) ListReviewRequirements(ctx context.Context, tenantID, runID string) ([]domain.ReviewRequirement, error) {
	var out []domain.ReviewRequirement
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+reviewColumns+` FROM run_review_requirements
			WHERE tenant_id = $1 AND run_id = $2 ORDER BY created_at, requirement_id`, tenantID, runID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r domain.ReviewRequirement
			if err := scanReview(rows, &r); err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return out, nil
}

// ResolveReviewRequirement closes an OPEN requirement. The resolver must differ from the request's requester and
// executor (checked here for a clear error, and by the database trigger for any other writer). Idempotent only in
// the sense that a second resolution is refused with ErrReviewRequirementResolved.
func (s *PgStore) ResolveReviewRequirement(ctx context.Context, tenantID, runID, requirementID, principalID, note string) (*domain.ReviewRequirement, error) {
	note = strings.TrimSpace(note)
	if note == "" {
		return nil, domain.ErrReviewNoteRequired
	}
	var out domain.ReviewRequirement
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var cur domain.ReviewRequirement
		if err := scanReview(tx.QueryRow(ctx, `SELECT `+reviewColumns+` FROM run_review_requirements
			WHERE requirement_id = $1 AND tenant_id = $2 AND run_id = $3 FOR UPDATE`, requirementID, tenantID, runID), &cur); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrReviewRequirementNotFound
			}
			return err
		}
		if cur.Status != "OPEN" {
			return domain.ErrReviewRequirementResolved
		}
		var requestedBy string
		var executedBy *string
		if err := tx.QueryRow(ctx, `SELECT requested_by, executed_by FROM run_supersession_requests WHERE request_id = $1 AND tenant_id = $2`,
			cur.CausedByRequestID, tenantID).Scan(&requestedBy, &executedBy); err != nil {
			return err
		}
		if principalID == requestedBy || (executedBy != nil && principalID == *executedBy) {
			return domain.ErrReviewResolverNotIndependent
		}
		return scanReview(tx.QueryRow(ctx, `UPDATE run_review_requirements
			SET status = 'RESOLVED', resolved_by = $4, resolved_at = now(), resolution_note = $5
			WHERE requirement_id = $1 AND tenant_id = $2 AND run_id = $3 RETURNING `+reviewColumns,
			requirementID, tenantID, runID, principalID, note), &out)
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return &out, nil
}

// amendmentPendingAccounts returns, for the period, the accounts that have an EXECUTED governed supersession whose
// successor run is not yet CERTIFIED (the amendment is in progress), and the OPEN review requirements per account.
func amendmentPendingAccounts(ctx context.Context, tx pgx.Tx, tenantID, legalEntityID, periodStart, periodEnd string) (pending map[string]bool, review map[string][]string, err error) {
	pending, review = map[string]bool{}, map[string][]string{}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT o.bank_account_id::text
		  FROM run_supersession_requests q
		  JOIN reconciliation_runs o ON o.run_id = q.run_id AND o.tenant_id = q.tenant_id
		  JOIN reconciliation_runs s ON s.run_id = q.successor_run_id AND s.tenant_id = q.tenant_id
		 WHERE q.tenant_id = $1 AND q.legal_entity_id = $2 AND q.status = 'EXECUTED'
		   AND o.statement_date BETWEEN $3::date AND $4::date
		   AND s.status NOT IN ('CERTIFIED','SUPERSEDED','FAILED')`, tenantID, legalEntityID, periodStart, periodEnd)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return nil, nil, err
		}
		pending[a] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	// D3.3: the effective pointer names every pending amendment, governed or not.
	rows, err = tx.Query(ctx, `SELECT DISTINCT bank_account_id::text FROM effective_run_certificates
		WHERE tenant_id = $1 AND legal_entity_id = $2 AND state = 'AMENDMENT_PENDING' AND statement_date BETWEEN $3::date AND $4::date`,
		tenantID, legalEntityID, periodStart, periodEnd)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return nil, nil, err
		}
		pending[a] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = tx.Query(ctx, `
		SELECT v.bank_account_id::text, v.run_id::text
		  FROM run_review_requirements v
		  JOIN reconciliation_runs r ON r.run_id = v.run_id AND r.tenant_id = v.tenant_id
		 WHERE v.tenant_id = $1 AND v.legal_entity_id = $2 AND v.status = 'OPEN'
		   AND r.statement_date BETWEEN $3::date AND $4::date
		 ORDER BY v.bank_account_id, r.statement_date, v.run_id`, tenantID, legalEntityID, periodStart, periodEnd)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var a, run string
		if err := rows.Scan(&a, &run); err != nil {
			return nil, nil, err
		}
		review[a] = append(review[a], run)
	}
	return pending, review, rows.Err()
}

// loadRunInTx reads a run inside the caller's transaction.
func (s *PgStore) loadRunInTx(ctx context.Context, tx pgx.Tx, tenantID, runID string) (*domain.ReconciliationRun, error) {
	var run domain.ReconciliationRun
	if err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2`, runID, tenantID), &run); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrRunNotFound
		}
		return nil, err
	}
	return &run, nil
}
