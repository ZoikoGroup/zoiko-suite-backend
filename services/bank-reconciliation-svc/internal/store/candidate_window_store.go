package store

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-04c: the frozen candidate window (migration 000044, SPEC_DEVIATIONS B61).

// CandidateWindowSpec says what window a run needs: its bounds come from the
// pinned governed tolerance and the statement date, its account from the run's
// frozen book side. A run with no tolerance pass, or a tolerance of zero days,
// needs none (ErrCandidateWindowNotNeeded) and the tolerance pass stays dormant.
func (s *PgStore) CandidateWindowSpec(ctx context.Context, tenantID, runID string) (*domain.CandidateWindowSpec, error) {
	var spec *domain.CandidateWindowSpec
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		sp, err := candidateWindowSpecTx(ctx, tx, tenantID, runID)
		spec = sp
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return spec, nil
}

func candidateWindowSpecTx(ctx context.Context, tx pgx.Tx, tenantID, runID string) (*domain.CandidateWindowSpec, error) {
	var entity, statementDate string
	var populationID *string
	err := tx.QueryRow(ctx, `
		SELECT legal_entity_id::text, statement_date::text, population_id::text
		FROM reconciliation_runs WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID).Scan(&entity, &statementDate, &populationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, domain.ErrRunNotFound
	}
	if err != nil {
		return nil, err
	}
	if populationID == nil {
		return nil, domain.ErrRunPopulationNotFrozen
	}
	pin, err := loadPin(ctx, tx, tenantID, runID)
	if err != nil {
		return nil, err
	}
	if pin.Tolerance == nil || pin.Tolerance.DateToleranceDays < 1 {
		return nil, domain.ErrCandidateWindowNotNeeded
	}
	var cash *string
	if err := tx.QueryRow(ctx, `SELECT book_cash_account_code FROM reconciliation_populations
		WHERE population_id = $1::uuid AND tenant_id = $2`, *populationID, tenantID).Scan(&cash); err != nil {
		return nil, err
	}
	if cash == nil || strings.TrimSpace(*cash) == "" {
		return nil, domain.ErrRunPopulationNotFrozen // a bank-only population has no cash account to window
	}
	from, to, err := domain.WindowBounds(statementDate, pin.Tolerance.DateToleranceDays)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", domain.ErrCandidateWindowNotNeeded, err)
	}
	return &domain.CandidateWindowSpec{RunID: runID, LegalEntityID: entity, CashAccountCode: *cash, StatementDate: statementDate,
		DateFrom: from, DateTo: to, ToleranceDays: pin.Tolerance.DateToleranceDays,
		PolicyID: pin.Tolerance.PolicyID, PolicyVersion: pin.Tolerance.PolicyVersion, PolicyDigest: pin.Tolerance.PolicyDigest}, nil
}

const candidateWindowColumns = `window_id::text, run_id::text, population_id::text, cash_account_code, date_from::text, date_to::text,
	tolerance_days, tolerance_policy_id, tolerance_policy_version, tolerance_policy_digest, line_count, total_amount::text,
	window_hash, source_watermark, source, frozen_by, frozen_at`

func scanCandidateWindow(row pgx.Row) (*domain.CandidateWindowSummary, error) {
	var w domain.CandidateWindowSummary
	var total string
	if err := row.Scan(&w.WindowID, &w.RunID, &w.PopulationID, &w.CashAccountCode, &w.DateFrom, &w.DateTo, &w.ToleranceDays,
		&w.PolicyID, &w.PolicyVersion, &w.PolicyDigest, &w.LineCount, &total, &w.WindowHash, &w.SourceWatermark, &w.Source,
		&w.FrozenBy, &w.FrozenAt); err != nil {
		return nil, err
	}
	t, err := exact.Parse(total)
	if err != nil {
		return nil, err
	}
	w.TotalAmount = t
	return &w, nil
}

// GetCandidateWindow returns the run's frozen window summary, or
// ErrCandidateWindowNotFrozen.
func (s *PgStore) GetCandidateWindow(ctx context.Context, tenantID, runID string) (*domain.CandidateWindowSummary, error) {
	var w *domain.CandidateWindowSummary
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		sum, err := scanCandidateWindow(tx.QueryRow(ctx, `SELECT `+candidateWindowColumns+` FROM reconciliation_candidate_windows
			WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrCandidateWindowNotFrozen
		}
		w = sum
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	return w, nil
}

// FreezeCandidateWindow stores what the ledger answered as the run's candidate
// window, once. A second call returns the stored window and writes nothing,
// whatever it carries: frozen evidence is never replaced. The answer must be
// the window the spec asked for (account, bounds), every posting inside it, no
// record twice; anything else is refused whole.
func (s *PgStore) FreezeCandidateWindow(ctx context.Context, tenantID, runID, principal, correlationID string, w *domain.CandidateWindow) (*domain.CandidateWindowSummary, bool, error) {
	principal = strings.TrimSpace(principal)
	if principal == "" || w == nil {
		return nil, false, domain.ErrBookSourceInconsistent
	}
	var out *domain.CandidateWindowSummary
	created := false
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		var status string
		var populationID *string
		err := tx.QueryRow(ctx, `SELECT status, population_id::text FROM reconciliation_runs
			WHERE run_id = $1::uuid AND tenant_id = $2 FOR SHARE`, runID, tenantID).Scan(&status, &populationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrRunNotFound
		}
		if err != nil {
			return err
		}
		switch status {
		case "CERTIFIED", "SUPERSEDED", "FAILED", "REPERFORMED":
			return domain.ErrRunInvalidTransition
		}
		// A retry returns what is stored.
		if existing, err := scanCandidateWindow(tx.QueryRow(ctx, `SELECT `+candidateWindowColumns+` FROM reconciliation_candidate_windows
			WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID)); err == nil {
			out = existing
			return nil
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		spec, err := candidateWindowSpecTx(ctx, tx, tenantID, runID)
		if err != nil {
			return err
		}
		if w.CashAccountCode != spec.CashAccountCode || w.DateFrom != spec.DateFrom || w.DateTo != spec.DateTo {
			return fmt.Errorf("%w: the answer is for %s %s..%s, the run needs %s %s..%s", domain.ErrBookSourceInconsistent,
				w.CashAccountCode, w.DateFrom, w.DateTo, spec.CashAccountCode, spec.DateFrom, spec.DateTo)
		}
		// Which of the ledger's records are also in the as-of book population.
		rows, err := tx.Query(ctx, `SELECT record_id FROM reconciliation_book_population_lines
			WHERE tenant_id = $1 AND population_id = $2::uuid`, tenantID, *populationID)
		if err != nil {
			return err
		}
		inAsOf := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			inAsOf[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		seen := map[string]bool{}
		total := new(big.Rat)
		for _, it := range w.Items {
			if it.RecordID == "" || seen[it.RecordID] || it.TransactionDate < spec.DateFrom || it.TransactionDate > spec.DateTo ||
				strings.TrimSpace(it.JournalID) == "" || it.Amount == "" || strings.TrimSpace(it.Currency) == "" {
				return fmt.Errorf("%w: record %q is duplicated, incomplete or outside the window", domain.ErrBookSourceInconsistent, it.RecordID)
			}
			seen[it.RecordID] = true
			total.Add(total, it.Amount.Rat())
		}
		totalDec, err := exact.FromRat(total)
		if err != nil {
			return err
		}
		var windowID string
		err = tx.QueryRow(ctx, `
			INSERT INTO reconciliation_candidate_windows (tenant_id, run_id, population_id, cash_account_code, date_from, date_to,
				tolerance_days, tolerance_policy_id, tolerance_policy_version, tolerance_policy_digest, line_count, total_amount,
				window_hash, source_watermark, source, frozen_by)
			VALUES ($1, $2::uuid, $3::uuid, $4, $5::date, $6::date, $7, $8, $9, $10, $11, $12::numeric, $13, $14, $15, $16)
			RETURNING window_id::text`,
			tenantID, runID, *populationID, w.CashAccountCode, w.DateFrom, w.DateTo, spec.ToleranceDays, spec.PolicyID, spec.PolicyVersion,
			spec.PolicyDigest, len(w.Items), totalDec.String(), w.Hash(), w.Watermark, w.Source, principal).Scan(&windowID)
		if err != nil {
			return err
		}
		for _, it := range w.Items {
			var posted any
			if it.PostedAt != "" {
				t, perr := time.Parse(time.RFC3339, it.PostedAt)
				if perr != nil {
					return fmt.Errorf("%w: record %q posted_at %q is not RFC 3339", domain.ErrBookSourceInconsistent, it.RecordID, it.PostedAt)
				}
				posted = t.UTC()
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO reconciliation_candidate_window_lines (window_id, tenant_id, record_id, journal_id, reference, account_code,
					amount, currency, transaction_date, posted_at, journal_status, reversal_of, in_as_of)
				VALUES ($1::uuid, $2, $3, $4, $5, $6, $7::numeric, $8, $9::date, $10, $11, $12, $13)`,
				windowID, tenantID, it.RecordID, strings.ToLower(it.JournalID), it.Reference, it.AccountCode, it.Amount.String(), it.Currency,
				it.TransactionDate, posted, it.JournalStatus, strings.ToLower(it.ReversalOf), inAsOf[it.RecordID]); err != nil {
				return err
			}
		}
		sum, err := scanCandidateWindow(tx.QueryRow(ctx, `SELECT `+candidateWindowColumns+` FROM reconciliation_candidate_windows
			WHERE window_id = $1::uuid AND tenant_id = $2`, windowID, tenantID))
		out, created = sum, true
		return err
	})
	if err != nil {
		return nil, false, mapPgError(err)
	}
	return out, created, nil
}

// checkWindowCounterpart is RecordEngineMatch's check for a tolerance match: the
// journal must be a posting of THIS run's frozen candidate window, not also of
// the as-of book population, FINALIZED and not a reversal or reversed, in the
// line's currency, for exactly its netted amount, dated 1..N calendar days
// before the line (N from the run's pinned tolerance, never from the caller),
// and not held by a live reconciling item.
func checkWindowCounterpart(ctx context.Context, tx pgx.Tx, tenantID, runID string, pin *domain.RunMatchingPin, line groupLine, r bookRef) error {
	if pin.Tolerance == nil || pin.Tolerance.DateToleranceDays < 1 {
		return domain.ErrEngineMatchInvalid
	}
	var count, currencies, dates int
	var sum, currency, date *string
	var inAsOf, notFinal bool
	err := tx.QueryRow(ctx, `
		SELECT COUNT(*), SUM(l.amount)::text, COUNT(DISTINCT l.currency), MIN(l.currency), COUNT(DISTINCT l.transaction_date), MIN(l.transaction_date)::text,
		       COALESCE(bool_or(l.in_as_of), false),
		       COALESCE(bool_or(l.journal_status <> 'FINALIZED' OR l.reversal_of <> '' OR EXISTS (
		           SELECT 1 FROM reconciliation_candidate_window_lines x
		           WHERE x.window_id = l.window_id AND x.reversal_of <> '' AND lower(x.reversal_of) = lower(l.journal_id))), false)
		FROM reconciliation_candidate_window_lines l
		JOIN reconciliation_candidate_windows w ON w.window_id = l.window_id AND w.tenant_id = l.tenant_id
		WHERE l.tenant_id = $1 AND w.run_id = $2::uuid AND lower(l.journal_id) = $3`,
		tenantID, runID, r.ID).Scan(&count, &sum, &currencies, &currency, &dates, &date, &inAsOf, &notFinal)
	if err != nil {
		return err
	}
	if count == 0 {
		return domain.ErrEngineMatchNotInPopulation
	}
	if inAsOf || notFinal || currencies != 1 || dates != 1 || *currency != line.Currency {
		return domain.ErrEngineMatchInvalid
	}
	frozen, err := exact.Parse(*sum)
	if err != nil {
		return err
	}
	if frozen.Rat().Cmp(r.Amount.Rat()) != 0 {
		return domain.ErrEngineMatchInvalid
	}
	bd, err1 := time.Parse("2006-01-02", line.Date)
	jd, err2 := time.Parse("2006-01-02", *date)
	if err1 != nil || err2 != nil {
		return domain.ErrEngineMatchInvalid
	}
	if diff := int(bd.Sub(jd).Hours() / 24); diff < 1 || diff > pin.Tolerance.DateToleranceDays {
		return domain.ErrEngineMatchInvalid
	}
	var held bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM reconciling_items ri JOIN reconciliation_runs rr ON rr.run_id = ri.run_id
		               WHERE ri.tenant_id = $1 AND lower(ri.journal_id) = $2 AND ri.status <> 'REJECTED'
		                 AND rr.status NOT IN ('SUPERSEDED', 'FAILED'))`, tenantID, r.ID).Scan(&held); err != nil {
		return err
	}
	if held {
		return domain.ErrEngineMatchInvalid
	}
	return nil
}

// loadCandidateWindowTx reads the run's frozen window and re-derives its hash
// from the stored lines: a window whose content no longer matches what was
// frozen is never used (fail closed).
func loadCandidateWindowTx(ctx context.Context, tx pgx.Tx, tenantID, runID string) (*domain.CandidateWindowSummary, []domain.WindowItem, error) {
	sum, err := scanCandidateWindow(tx.QueryRow(ctx, `SELECT `+candidateWindowColumns+` FROM reconciliation_candidate_windows
		WHERE run_id = $1::uuid AND tenant_id = $2`, runID, tenantID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, domain.ErrCandidateWindowNotFrozen
	}
	if err != nil {
		return nil, nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT record_id, journal_id, reference, account_code, amount::text, currency, transaction_date::text,
		       COALESCE(to_char(posted_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'), ''), journal_status, reversal_of, in_as_of
		FROM reconciliation_candidate_window_lines WHERE window_id = $1::uuid AND tenant_id = $2 ORDER BY record_id`, sum.WindowID, tenantID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var items []domain.WindowItem
	for rows.Next() {
		var it domain.WindowItem
		var amount string
		if err := rows.Scan(&it.RecordID, &it.JournalID, &it.Reference, &it.AccountCode, &amount, &it.Currency, &it.TransactionDate,
			&it.PostedAt, &it.JournalStatus, &it.ReversalOf, &it.InAsOf); err != nil {
			return nil, nil, err
		}
		if it.Amount, err = exact.Parse(amount); err != nil {
			return nil, nil, err
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	check := domain.CandidateWindow{CashAccountCode: sum.CashAccountCode, DateFrom: sum.DateFrom, DateTo: sum.DateTo, Items: items}
	if len(items) != sum.LineCount || check.Hash() != sum.WindowHash {
		return nil, nil, domain.ErrCandidateWindowIntegrity
	}
	return sum, items, nil
}

// heldJournalsTx are the journals (lower-case) a live match group or a live
// reconciling item already holds: never offered to the tolerance pass.
func heldJournalsTx(ctx context.Context, tx pgx.Tx, tenantID string, items []domain.WindowItem) (map[string]bool, error) {
	ids := make([]string, 0, len(items))
	for _, it := range items {
		ids = append(ids, strings.ToLower(it.JournalID))
	}
	held := map[string]bool{}
	rows, err := tx.Query(ctx, `
		SELECT ref_id FROM bank_match_group_book_items
		WHERE tenant_id = $1 AND ref_type = 'JOURNAL' AND active AND ref_id = ANY($2::text[])
		UNION
		SELECT lower(ri.journal_id) FROM reconciling_items ri JOIN reconciliation_runs rr ON rr.run_id = ri.run_id
		WHERE ri.tenant_id = $1 AND lower(ri.journal_id) = ANY($2::text[]) AND ri.status <> 'REJECTED'
		  AND rr.status NOT IN ('SUPERSEDED', 'FAILED')`, tenantID, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		held[strings.ToLower(id)] = true
	}
	return held, rows.Err()
}
