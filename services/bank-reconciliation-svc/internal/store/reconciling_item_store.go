package store

// BR-02c: reconciling items (timing differences on frozen BOOK items).
// Declared under maker-checker, approved or rejected by someone else, and
// cleared only by a later run's certified match of the same journal.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

const reconcilingItemColumns = `
	reconciling_item_id, tenant_id, legal_entity_id, bank_account_id, run_id, population_id,
	book_record_id, journal_id, amount, currency, transaction_date::text, category,
	expected_clearing_date::text, reason, evidence_refs, status,
	declared_by_principal_id, declared_at, decided_by_principal_id, decided_at, decision_reason,
	cleared_by_run_id, cleared_at, correlation_id, version`

func scanReconcilingItem(row interface{ Scan(...any) error }, it *domain.ReconcilingItem) error {
	var status string
	if err := row.Scan(
		&it.ReconcilingItemID, &it.TenantID, &it.LegalEntityID, &it.BankAccountID, &it.RunID, &it.PopulationID,
		&it.BookRecordID, &it.JournalID, &it.Amount, &it.Currency, &it.TransactionDate, &it.Category,
		&it.ExpectedClearingDate, &it.Reason, &it.EvidenceRefs, &status,
		&it.DeclaredByPrincipal, &it.DeclaredAt, &it.DecidedByPrincipal, &it.DecidedAt, &it.DecisionReason,
		&it.ClearedByRunID, &it.ClearedAt, &it.CorrelationID, &it.Version,
	); err != nil {
		return err
	}
	it.Status = domain.ReconcilingItemStatus(status)
	if it.EvidenceRefs == nil {
		it.EvidenceRefs = []string{}
	}
	it.Derive(time.Now().UTC())
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// DeclareReconcilingItem declares a timing difference on one frozen,
// unmatched BOOK item of the run. The amount, currency, journal and date come
// from the frozen book population. Idempotent: the same declarer retrying
// with the same correlation_id gets the original (created=false); any other
// second declaration for a book item with a live one is ErrReconcilingItemExists.
func (s *PgStore) DeclareReconcilingItem(ctx context.Context, tenantID, runID, principalID string, req domain.DeclareReconcilingItemRequest) (*domain.ReconcilingItem, bool, error) {
	var item domain.ReconcilingItem
	var created bool
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		// BR-17c: a declaration is evidence a certificate may count; it can't overlap a certification.
		if err := s.lockRunAccountDay(ctx, tx, tenantID, runID, accountLockShared); err != nil {
			return err
		}
		var run domain.ReconciliationRun
		if err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2`, runID, tenantID), &run); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrRunNotFound
			}
			return err
		}
		if err := reconcilableRun(&run); err != nil {
			return err
		}
		var sides int
		if err := tx.QueryRow(ctx, `SELECT population_sides FROM reconciliation_populations WHERE population_id = $1 AND tenant_id = $2::uuid`,
			*run.PopulationID, tenantID).Scan(&sides); err != nil {
			return err
		}
		if sides != 2 {
			return domain.ErrBookPopulationRequired
		}

		// An existing live declaration: the original on a retry, else a conflict.
		existing := tx.QueryRow(ctx, `SELECT `+reconcilingItemColumns+` FROM reconciling_items
			WHERE population_id = $1 AND tenant_id = $2::uuid AND book_record_id = $3 AND status <> 'REJECTED'`,
			*run.PopulationID, tenantID, req.BookRecordID)
		if err := scanReconcilingItem(existing, &item); err == nil {
			if item.CorrelationID == req.CorrelationID && item.DeclaredByPrincipal == principalID && req.CorrelationID != "" {
				return nil
			}
			return domain.ErrReconcilingItemExists
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		// The frozen book item, and proof it is unmatched in this population.
		var journalID, currency, txnDate string
		var amount exact.Decimal
		var matched bool
		err := tx.QueryRow(ctx, matchedJournalsCTE+`
			SELECT b.journal_id, b.amount, b.currency, b.transaction_date::text,
			       EXISTS (SELECT 1 FROM matched_journals mj WHERE mj.journal_id = b.journal_id)
			FROM reconciliation_book_population_lines b
			WHERE b.population_id = $1 AND b.tenant_id = $2::uuid AND b.record_id = $3
		`, *run.PopulationID, tenantID, req.BookRecordID).Scan(&journalID, &amount, &currency, &txnDate, &matched)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && matched) {
			return domain.ErrReconcilingItemNotUnresolved
		}
		if err != nil {
			return err
		}
		// CTO directive D2.4: no double counting. A journal already matched to a bank line anywhere, or already
		// explained by another live item (of a run that is still live), cannot also support this item.
		var inUse bool
		if err := tx.QueryRow(ctx, `SELECT
			EXISTS (SELECT 1 FROM bank_match_group_book_items bk
			        WHERE bk.tenant_id = $1::uuid AND bk.ref_type = 'JOURNAL' AND bk.ref_id = $2 AND bk.active)
			OR EXISTS (SELECT 1 FROM reconciling_items ri
			           JOIN reconciliation_runs r ON r.run_id = ri.run_id AND r.tenant_id = ri.tenant_id
			           WHERE ri.tenant_id = $1::uuid AND ri.journal_id = $2 AND ri.run_id <> $3::uuid
			             AND ri.status IN ('PENDING_APPROVAL', 'APPROVED') AND r.status NOT IN ('SUPERSEDED', 'FAILED'))`,
			tenantID, journalID, runID).Scan(&inUse); err != nil {
			return err
		} else if inUse {
			return domain.ErrReconcilingItemJournalInUse
		}
		if err := domain.ValidateDeclaration(req, amount, run.StatementDate); err != nil {
			return err
		}

		evidence := req.EvidenceRefs
		if evidence == nil {
			evidence = []string{}
		}
		if err := scanReconcilingItem(tx.QueryRow(ctx, `
			INSERT INTO reconciling_items (
				tenant_id, legal_entity_id, bank_account_id, run_id, population_id,
				book_record_id, journal_id, amount, currency, transaction_date,
				category, expected_clearing_date, reason, evidence_refs,
				declared_by_principal_id, correlation_id
			) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10::date,$11,$12::date,$13,$14,$15,$16)
			RETURNING `+reconcilingItemColumns,
			tenantID, run.LegalEntityID, run.BankAccountID, runID, *run.PopulationID,
			req.BookRecordID, journalID, amount, currency, txnDate,
			req.Category, req.ExpectedClearingDate, req.Reason, evidence,
			principalID, req.CorrelationID,
		), &item); err != nil {
			if isUniqueViolation(err) {
				return domain.ErrReconcilingItemExists
			}
			return err
		}
		created = true
		if err := insertReconcilingTransition(ctx, tx, &item, "", item.Status, principalID, req.Reason, nil, req.CorrelationID); err != nil {
			return err
		}
		return s.enqueueReconcilingItemEvent(ctx, tx, "reconciling-item.declared", &item, principalID, req.CorrelationID)
	}, func() (int, any) { return createdStatus(created), &item })
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return &item, created, nil
}

// DecideReconcilingItem approves or rejects a PENDING_APPROVAL item. The
// decider must not be the declarer (maker-checker), a rejection needs a
// reason, and the run must still be open. Repeating the same decision by the
// same principal returns the item unchanged.
func (s *PgStore) DecideReconcilingItem(ctx context.Context, tenantID, itemID, principalID string, approve bool, reason string) (*domain.ReconcilingItem, error) {
	target := domain.ReconcilingItemRejected
	if approve {
		target = domain.ReconcilingItemApproved
	}
	var item domain.ReconcilingItem
	err := s.withRLSResult(ctx, tenantID, func(tx pgx.Tx) error {
		// BR-17c: an approval or rejection is evidence a certificate may count (for this day and every
		// later one); it can't overlap a certification. The run is found through the item.
		var itemRun string
		if err := tx.QueryRow(ctx, `SELECT run_id::text FROM reconciling_items WHERE reconciling_item_id = $1 AND tenant_id = $2::uuid`,
			itemID, tenantID).Scan(&itemRun); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrReconcilingItemNotFound
			}
			return err
		}
		if err := s.lockRunAccountDay(ctx, tx, tenantID, itemRun, accountLockShared); err != nil {
			return err
		}
		if err := scanReconcilingItem(tx.QueryRow(ctx, `SELECT `+reconcilingItemColumns+` FROM reconciling_items
			WHERE reconciling_item_id = $1 AND tenant_id = $2::uuid FOR UPDATE`, itemID, tenantID), &item); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrReconcilingItemNotFound
			}
			return err
		}
		if item.Status == target && item.DecidedByPrincipal != nil && *item.DecidedByPrincipal == principalID {
			return nil // idempotent repeat
		}
		// BR-13: the caller decides the version of the item they read (If-Match), under the row lock.
		if err := domain.CheckExpectedVersion(ctx, int64(item.Version)); err != nil {
			return err
		}
		if item.Status != domain.ReconcilingItemPendingApproval {
			return domain.ErrReconcilingItemInvalidTransition
		}
		if principalID == item.DeclaredByPrincipal {
			return domain.ErrReconcilingItemSelfApproval
		}
		if !approve && len(trimmed(reason)) == 0 {
			return domain.ErrReconcilingItemInvalid
		}
		var run domain.ReconciliationRun
		if err := scanRun(tx.QueryRow(ctx, `SELECT `+runSelectColumns+` FROM reconciliation_runs WHERE run_id = $1 AND tenant_id = $2`, item.RunID, tenantID), &run); err != nil {
			return err
		}
		if err := reconcilableRun(&run); err != nil {
			return err
		}
		var decisionReason *string
		if trimmed(reason) != "" {
			decisionReason = &reason
		}
		if err := scanReconcilingItem(tx.QueryRow(ctx, `
			UPDATE reconciling_items
			SET status = $3, decided_by_principal_id = $4, decided_at = now(), decision_reason = $5, version = version + 1
			WHERE reconciling_item_id = $1 AND tenant_id = $2::uuid AND status = 'PENDING_APPROVAL'
			RETURNING `+reconcilingItemColumns,
			itemID, tenantID, string(target), principalID, decisionReason), &item); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return domain.ErrReconcilingItemInvalidTransition
			}
			return err
		}
		if err := insertReconcilingTransition(ctx, tx, &item, domain.ReconcilingItemPendingApproval, target, principalID, reason, nil, item.CorrelationID); err != nil {
			return err
		}
		fact := "reconciling-item.rejected"
		if approve {
			fact = "reconciling-item.approved"
		}
		return s.enqueueReconcilingItemEvent(ctx, tx, fact, &item, principalID, item.CorrelationID)
	}, func() (int, any) { return 200, &item })
	if err != nil {
		return nil, mapPgError(err)
	}
	return &item, nil
}

// GetReconcilingItem reads one item, with its derived aging.
func (s *PgStore) GetReconcilingItem(ctx context.Context, tenantID, itemID string) (*domain.ReconcilingItem, error) {
	var item domain.ReconcilingItem
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		return scanReconcilingItem(tx.QueryRow(ctx, `SELECT `+reconcilingItemColumns+` FROM reconciling_items
			WHERE reconciling_item_id = $1 AND tenant_id = $2::uuid`, itemID, tenantID), &item)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, domain.ErrReconcilingItemNotFound
		}
		return nil, mapPgError(err)
	}
	return &item, nil
}

// ListReconcilingItems lists items by run or by bank account (one of them is
// required), optionally by status, oldest declaration first.
func (s *PgStore) ListReconcilingItems(ctx context.Context, tenantID string, f domain.ReconcilingItemFilter) ([]domain.ReconcilingItem, error) {
	if f.RunID == "" && f.BankAccountID == "" {
		return nil, domain.ErrReconcilingItemInvalid
	}
	limit := f.Limit
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	var runID, bankAccountID, status any
	if f.RunID != "" {
		runID = f.RunID
	}
	if f.BankAccountID != "" {
		bankAccountID = f.BankAccountID
	}
	if f.Status != "" {
		status = string(f.Status)
	}
	var legalEntityID any
	if f.LegalEntityID != "" {
		legalEntityID = f.LegalEntityID
	}
	var out []domain.ReconcilingItem
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+reconcilingItemColumns+` FROM reconciling_items
			WHERE tenant_id = $1::uuid
			  AND ($2::uuid IS NULL OR run_id = $2::uuid)
			  AND ($3::uuid IS NULL OR bank_account_id = $3::uuid)
			  AND ($4::text IS NULL OR status = $4::text)
			  AND ($6::uuid IS NULL OR legal_entity_id = $6::uuid)
			ORDER BY declared_at, reconciling_item_id
			LIMIT $5`, tenantID, runID, bankAccountID, status, limit, legalEntityID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var it domain.ReconcilingItem
			if err := scanReconcilingItem(rows, &it); err != nil {
				return err
			}
			out = append(out, it)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	if out == nil {
		out = []domain.ReconcilingItem{}
	}
	return out, nil
}

// clearReconcilingItems runs inside CertifyRun: every APPROVED item for the
// same bank account, declared in an earlier population, whose journal this
// run's certified matches now match, becomes CLEARED by this run.
func (s *PgStore) clearReconcilingItems(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.ReconciliationRun, populationID, certifierID, correlationID string) ([]domain.ReconcilingItem, error) {
	rows, err := tx.Query(ctx, matchedJournalsCTE+`
		UPDATE reconciling_items ri
		SET status = 'CLEARED', cleared_by_run_id = $4::uuid, cleared_at = now(), version = version + 1
		WHERE ri.tenant_id = $2::uuid AND ri.bank_account_id = $3::uuid AND ri.legal_entity_id = $6::uuid AND ri.status = 'APPROVED'
		  AND ri.population_id <> $1::uuid
		  -- CTO directive D2.1/D2.2: only an item declared on a CERTIFIED run for a strictly EARLIER date is cleared
		  -- here; same-day and earlier-dated runs use the in-run adjustment or match workflow, never carry-forward.
		  AND ri.run_id IN (SELECT dr.run_id FROM reconciliation_runs dr
		                    WHERE dr.tenant_id = $2::uuid AND dr.status = 'CERTIFIED' AND dr.statement_date < $5::date)
		  AND ri.journal_id IN (SELECT journal_id FROM matched_journals)
		  -- D2.1: same currency as the clearing run's statement (a population with no recorded currency, a legacy register, keeps the item's own).
		  AND ri.currency = COALESCE((SELECT statement_currency FROM reconciliation_populations WHERE population_id = $1::uuid AND tenant_id = $2::uuid), ri.currency)
		  -- D2.4: whole-item clearance at the exact amount; a partial or split allocation needs a policy first.
		  AND EXISTS (SELECT 1 FROM bank_match_group_book_items bk
		              JOIN bank_match_groups g ON g.match_group_id = bk.match_group_id AND g.status = 'CONFIRMED'
		              WHERE bk.tenant_id = $2::uuid AND bk.ref_type = 'JOURNAL' AND bk.ref_id = ri.journal_id
		                AND bk.active AND bk.amount = ri.amount)
		RETURNING `+reconcilingItemColumns,
		populationID, tenantID, run.BankAccountID, run.RunID, run.StatementDate, run.LegalEntityID)
	if err != nil {
		return nil, err
	}
	var cleared []domain.ReconcilingItem
	for rows.Next() {
		var it domain.ReconcilingItem
		if err := scanReconcilingItem(rows, &it); err != nil {
			rows.Close()
			return nil, err
		}
		cleared = append(cleared, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range cleared {
		it := &cleared[i]
		if err := insertReconcilingTransition(ctx, tx, it, domain.ReconcilingItemApproved, domain.ReconcilingItemCleared,
			certifierID, "cleared by a certified match in a later run", &run.RunID, correlationID); err != nil {
			return nil, err
		}
		if err := s.enqueueReconcilingItemEvent(ctx, tx, "reconciling-item.cleared", it, certifierID, correlationID); err != nil {
			return nil, err
		}
	}
	return cleared, nil
}

// reconcilableRun: a run's population can be explained only while the run is
// frozen and neither certified, superseded nor failed.
func reconcilableRun(run *domain.ReconciliationRun) error {
	if run.PopulationID == nil {
		return domain.ErrRunPopulationNotFrozen
	}
	switch run.Status {
	case domain.RunStatusCertified, domain.RunStatusSuperseded, domain.RunStatusFailed:
		return domain.ErrReconcilingItemRunClosed
	}
	return nil
}

func insertReconcilingTransition(ctx context.Context, tx pgx.Tx, it *domain.ReconcilingItem, from, to domain.ReconcilingItemStatus, actor, reason string, runID *string, correlationID string) error {
	var fromStatus, why any
	if from != "" {
		fromStatus = string(from)
	}
	if trimmed(reason) != "" {
		why = reason
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO reconciling_item_transitions (
			reconciling_item_id, tenant_id, from_status, to_status, acted_by_principal_id, reason, run_id, correlation_id
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		it.ReconcilingItemID, it.TenantID, fromStatus, string(to), actor, why, runID, correlationID)
	return err
}

func (s *PgStore) enqueueReconcilingItemEvent(ctx context.Context, tx pgx.Tx, fact string, it *domain.ReconcilingItem, actor, correlationID string) error {
	return s.enqueueReconciliationEvent(ctx, tx, fact, "reconciliation."+fact, it.TenantID, it.LegalEntityID, it.ReconcilingItemID,
		actor, correlationID, map[string]any{
			"reconciling_item_id":    it.ReconcilingItemID,
			"tenant_id":              it.TenantID,
			"legal_entity_id":        it.LegalEntityID,
			"bank_account_id":        it.BankAccountID,
			"run_id":                 it.RunID,
			"journal_id":             it.JournalID,
			"category":               it.Category,
			"amount":                 it.Amount,
			"currency":               it.Currency,
			"expected_clearing_date": it.ExpectedClearingDate,
			"status":                 string(it.Status),
		})
}

func trimmed(s string) string { return strings.TrimSpace(s) }
