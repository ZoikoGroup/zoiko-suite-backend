package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/general-ledger-svc/internal/domain"
)

// Linked corrections (tracker TR-05d1; CTO directive ZS-FIN-CTO-003 Q8; SPEC_DEVIATIONS B34; migration 000044).

// PostCorrectionJournal posts a correcting journal in one transaction: it locks the journal it corrects, plans the lines
// against what is still uncorrected, writes the journal FINALIZED with its link and allocations, takes the period
// fence, appends the ledger entries, seals it, and publishes journal.posted (the correcting journal) and
// journal.adjusted (the original). Either all of it happens or none.
//
// header carries the correcting journal's identity and dates; its lines come from plan. If link.SourceEventID already
// posted a correction, nothing is written and the earlier correcting journal's id is returned with created=false.
func (s *PgStore) PostCorrectionJournal(ctx context.Context, tenantID string, header *domain.JournalHeader, link *domain.JournalCorrection,
	plan domain.CorrectionPlanner) (correctionJournalID string, created bool, err error) {
	if tenantID == "" {
		return "", false, domain.ErrIdentityMissing
	}
	err = s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var prior string
		err := tx.QueryRow(ctx, `SELECT correction_journal_id::text FROM journal_corrections WHERE tenant_id = $1 AND source_event_id = $2`,
			tenantID, link.SourceEventID).Scan(&prior)
		if err == nil {
			correctionJournalID = prior
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return mapPgError(err)
		}

		var orig domain.JournalHeader
		var status, approvalStatus string
		if err := tx.QueryRow(ctx, `SELECT `+journalHeaderColumns+` FROM journal_headers WHERE journal_id = $1 AND tenant_id = $2 FOR UPDATE`,
			link.CorrectsJournalID, tenantID).Scan(scanHeaderTargets(&orig, &status, &approvalStatus)...); err != nil {
			if errors.Is(err, pgx.ErrNoRows) || errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
				return domain.ErrCorrectionOriginalNotFound
			}
			return mapPgError(err)
		}
		orig.Status, orig.ApprovalStatus = domain.JournalStatus(status), domain.ApprovalStatus(approvalStatus)
		origLines, err := queryLines(ctx, tx, tenantID, orig.JournalID)
		if err != nil {
			return err
		}
		corrected, err := correctedByLine(ctx, tx, tenantID, orig.JournalID)
		if err != nil {
			return err
		}
		lines, allocs, err := plan(&orig, origLines, corrected)
		if err != nil {
			return err
		}
		for i := range lines {
			lines[i].LineNumber = i + 1
		}

		header.BookID, header.ReportingBasis, header.AccountingBookID = orig.BookID, orig.ReportingBasis, orig.AccountingBookID
		written, ok, err := insertJournal(ctx, tx, tenantID, header, lines)
		if err != nil {
			return err
		}
		if !ok {
			// The correcting journal's idempotency key is derived from the source event, which no correction has used
			// (checked above): another journal holding it is a conflict, never this request's earlier result.
			return domain.ErrSourceEventConflict
		}
		if _, err := tx.Exec(ctx, `INSERT INTO journal_corrections (correction_journal_id, tenant_id, legal_entity_id, corrects_journal_id,
				correction_type, correction_reason, evidence_ref, source_event_id, created_at, created_by_principal_id,
				accountable_actor_id, created_by_workload)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, NULLIF($11, ''), NULLIF($12, ''))`,
			header.JournalID, tenantID, header.LegalEntityID, orig.JournalID, link.CorrectionType, link.CorrectionReason,
			link.EvidenceRef, link.SourceEventID, time.Now().UTC(), link.CreatedByPrincipalID, link.AccountableActorID,
			link.CreatedByWorkload); err != nil {
			return mapCorrectionError(err)
		}
		allocData := make([]map[string]any, 0, len(allocs))
		for i := range allocs {
			allocs[i].CorrectionLineID = written[allocs[i].CorrectionLineIndex].JournalLineID
			if _, err := tx.Exec(ctx, `INSERT INTO journal_correction_allocations (correction_line_id, tenant_id, correction_journal_id,
					corrects_journal_id, original_line_id, currency_code, amount)
				VALUES ($1, $2, $3, $4, $5, $6, $7)`,
				allocs[i].CorrectionLineID, tenantID, header.JournalID, orig.JournalID, allocs[i].OriginalLineID,
				allocs[i].CurrencyCode, allocs[i].Amount.String()); err != nil {
				return mapCorrectionError(err)
			}
			allocData = append(allocData, map[string]any{"original_line_id": allocs[i].OriginalLineID,
				"correction_line_id": allocs[i].CorrectionLineID, "amount": allocs[i].Amount.String()})
		}

		if err := assertPeriodOpen(ctx, tx, tenantID, header.LegalEntityID, header.FiscalPeriod); err != nil {
			return err
		}
		if err := appendLedgerEntries(ctx, tx, tenantID, header.JournalID); err != nil {
			return err
		}
		number, err := sealJournal(ctx, tx, tenantID, header.JournalID)
		if err != nil {
			return err
		}
		if err := s.enqueueJournalEvent(ctx, tx, "posted", tenantID, header.LegalEntityID, header.JournalID,
			link.CreatedByPrincipalID, header.CorrelationID, map[string]any{
				"journal_id": header.JournalID, "journal_number": number, "journal_type": string(header.JournalType),
				"posting_date": header.PostingDate.String(), "fiscal_period": header.FiscalPeriod,
			}); err != nil {
			return err
		}
		adjusted := map[string]any{
			"journal_id": orig.JournalID, "correction_journal_id": header.JournalID, "correction_type": link.CorrectionType,
			"correction_reason": link.CorrectionReason, "evidence_ref": link.EvidenceRef, "source_event_id": link.SourceEventID,
			"currency_code": header.CurrencyCode, "allocations": allocData,
			"accountable_actor_id": link.AccountableActorID, // TR-05d4b: the person accountable, apart from the creator
		}
		if link.CreatedByWorkload != "" {
			adjusted["created_by_workload"] = link.CreatedByWorkload
		}
		if err := s.enqueueJournalEvent(ctx, tx, "adjusted", tenantID, orig.LegalEntityID, orig.JournalID,
			link.CreatedByPrincipalID, header.CorrelationID, adjusted); err != nil {
			return err
		}
		correctionJournalID, created = header.JournalID, true
		return nil
	})
	if err != nil {
		return "", false, err
	}
	return correctionJournalID, created, nil
}

// correctedByLine sums the allocations already recorded against each line of a journal.
func correctedByLine(ctx context.Context, tx pgx.Tx, tenantID, journalID string) (map[string]domain.Amount, error) {
	rows, err := tx.Query(ctx, `SELECT original_line_id::text, sum(amount)::text FROM journal_correction_allocations
		WHERE tenant_id = $1 AND corrects_journal_id = $2 GROUP BY original_line_id`, tenantID, journalID)
	if err != nil {
		return nil, mapPgError(err)
	}
	defer rows.Close()
	out := map[string]domain.Amount{}
	for rows.Next() {
		var id, sum string
		if err := rows.Scan(&id, &sum); err != nil {
			return nil, err
		}
		a, err := domain.ParseAmount(sum)
		if err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}

// mapCorrectionError reports a refusal by migration 000044's guards (another writer got there first) as the domain
// refusal it is.
func mapCorrectionError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case pgErr.Code == "23505" && pgErr.ConstraintName == "idx_journal_corrections_source":
			return domain.ErrSourceEventConflict
		case pgErr.Code == "23505" && pgErr.ConstraintName == "idx_journal_corrections_one_exact",
			pgErr.Code == "P0001" && strings.Contains(pgErr.Message, "exact reversal must be the first"):
			return domain.ErrCorrectionNotExact
		case pgErr.Code == "P0001" && strings.Contains(pgErr.Message, "more than its"):
			return domain.ErrCorrectionExceedsResidual
		case pgErr.Code == "P0001" && strings.Contains(pgErr.Message, "only a FINALIZED journal"):
			return domain.ErrCorrectionOriginalNotPosted
		}
	}
	return mapPgError(err)
}

// JournalCorrections returns a journal's corrections (each with its allocations) and what remains to be corrected of each
// of its lines. found is false when the journal does not exist for the tenant. The links, the allocations and the
// residuals are read from one snapshot (REPEATABLE READ): a correction committed between the reads would otherwise show
// allocations of a link the first read did not see, or residuals that disagree with the corrections listed.
func (s *PgStore) JournalCorrections(ctx context.Context, tenantID, journalID string) (corrections []domain.JournalCorrection, residuals []domain.LineResidual, found bool, err error) {
	if tenantID == "" {
		return nil, nil, false, domain.ErrIdentityMissing
	}
	err = s.withRLSSnapshot(ctx, tenantID, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM journal_headers WHERE tenant_id = $1 AND journal_id = $2)`,
			tenantID, journalID).Scan(&exists); err != nil {
			if errors.Is(mapPgError(err), domain.ErrInvalidIdentifier) {
				return nil
			}
			return mapPgError(err)
		}
		if !exists {
			return nil
		}
		found = true
		rows, err := tx.Query(ctx, `SELECT correction_journal_id::text, tenant_id::text, legal_entity_id::text, corrects_journal_id::text,
				correction_type, correction_reason, evidence_ref, source_event_id, created_by_principal_id,
				COALESCE(accountable_actor_id, created_by_principal_id), COALESCE(created_by_workload, '')
			FROM journal_corrections WHERE tenant_id = $1 AND corrects_journal_id = $2 ORDER BY created_at, correction_journal_id`,
			tenantID, journalID)
		if err != nil {
			return mapPgError(err)
		}
		index := map[string]int{}
		for rows.Next() {
			var c domain.JournalCorrection
			if err := rows.Scan(&c.CorrectionJournalID, &c.TenantID, &c.LegalEntityID, &c.CorrectsJournalID, &c.CorrectionType,
				&c.CorrectionReason, &c.EvidenceRef, &c.SourceEventID, &c.CreatedByPrincipalID, &c.AccountableActorID,
				&c.CreatedByWorkload); err != nil {
				rows.Close()
				return err
			}
			c.Allocations = []domain.CorrectionAllocation{}
			index[c.CorrectionJournalID] = len(corrections)
			corrections = append(corrections, c)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		arows, err := tx.Query(ctx, `SELECT correction_journal_id::text, correction_line_id::text, original_line_id::text, currency_code, amount::text
			FROM journal_correction_allocations WHERE tenant_id = $1 AND corrects_journal_id = $2 ORDER BY correction_line_id`, tenantID, journalID)
		if err != nil {
			return mapPgError(err)
		}
		for arows.Next() {
			var cj, amount string
			var a domain.CorrectionAllocation
			if err := arows.Scan(&cj, &a.CorrectionLineID, &a.OriginalLineID, &a.CurrencyCode, &amount); err != nil {
				arows.Close()
				return err
			}
			if a.Amount, err = domain.ParseAmount(amount); err != nil {
				arows.Close()
				return err
			}
			i, ok := index[cj]
			if !ok {
				arows.Close()
				return fmt.Errorf("allocation of unknown correction %s", cj)
			}
			corrections[i].Allocations = append(corrections[i].Allocations, a)
		}
		arows.Close()
		if err := arows.Err(); err != nil {
			return err
		}
		lines, err := queryLines(ctx, tx, tenantID, journalID)
		if err != nil {
			return err
		}
		corrected, err := correctedByLine(ctx, tx, tenantID, journalID)
		if err != nil {
			return err
		}
		residuals = domain.Residuals(lines, corrected)
		return nil
	})
	if corrections == nil {
		corrections = []domain.JournalCorrection{}
	}
	return corrections, residuals, found, err
}
