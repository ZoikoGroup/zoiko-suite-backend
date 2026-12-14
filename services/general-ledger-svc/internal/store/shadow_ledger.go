package store

// Shadow Ledger Equivalence Reports (migration 000040; internal/shadowledger). Read-only towards the ledger: a report
// reads a VALIDATED trial balance dataset and writes only its own evidence rows.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"zoiko.io/eventing/envelope"
	"zoiko.io/eventing/outbox"

	"zoiko.io/general-ledger-svc/internal/domain"
	"zoiko.io/general-ledger-svc/internal/shadowledger"
)

const shadowReportCols = `report_id::text, legal_entity_id::text, fiscal_period, book_id, trial_balance_snapshot_id::text, source_system,
	source_extract_ref, source_extract_hash, lines_hash, tolerance::text, verdict, account_count, matched_count, different_count,
	only_legacy_count, only_zoiko_count, legacy_total_debit::text, legacy_total_credit::text, zoiko_total_debit::text,
	zoiko_total_credit::text, report_hash, created_by, created_at`

func scanShadowReport(row pgx.Row) (*shadowledger.Report, error) {
	var r shadowledger.Report
	var at time.Time
	if err := row.Scan(&r.ReportID, &r.LegalEntityID, &r.FiscalPeriod, &r.BookID, &r.TrialBalanceSnapshotID, &r.SourceSystem,
		&r.SourceExtractRef, &r.SourceExtractHash, &r.LinesHash, &r.Tolerance, &r.Verdict, &r.AccountCount, &r.MatchedCount,
		&r.DifferentCount, &r.OnlyLegacyCount, &r.OnlyZoikoCount, &r.LegacyTotalDebit, &r.LegacyTotalCredit, &r.ZoikoTotalDebit,
		&r.ZoikoTotalCredit, &r.ReportHash, &r.CreatedBy, &at); err != nil {
		return nil, err
	}
	r.CreatedAt = at.UTC().Format(time.RFC3339Nano)
	return &r, nil
}

func loadShadowRows(ctx context.Context, tx pgx.Tx, tenantID string, r *shadowledger.Report) error {
	rows, err := tx.Query(ctx, `SELECT account_code, legacy_accounts, legacy_net::text, zoiko_net::text, difference::text, status
		FROM shadow_equivalence_lines WHERE tenant_id = $1 AND report_id = $2 ORDER BY account_code`, tenantID, r.ReportID)
	if err != nil {
		return mapPgError(err)
	}
	defer rows.Close()
	r.Rows = []shadowledger.Row{}
	for rows.Next() {
		var row shadowledger.Row
		if err := rows.Scan(&row.AccountCode, &row.LegacyAccounts, &row.LegacyNet, &row.ZoikoNet, &row.Difference, &row.Status); err != nil {
			return mapPgError(err)
		}
		r.Rows = append(r.Rows, row)
	}
	return mapPgError(rows.Err())
}

// CreateShadowEquivalenceReport compares a legacy extract with a VALIDATED trial balance dataset and records the
// Equivalence Report and its rows, with a shadow-equivalence.reported event, in one transaction. The same dataset,
// extract, lines and tolerance return the report already made (created false). The request must have passed
// shadowledger.ValidateRequest; tolerance is its parsed value.
func (s *PgStore) CreateShadowEquivalenceReport(ctx context.Context, tenantID string, req shadowledger.Request, tolerance string, principalID string) (*shadowledger.Report, bool, error) {
	var out *shadowledger.Report
	created := false
	linesHash := shadowledger.LinesHash(req.Lines)
	tol, _ := shadowledger.ParseAmount(tolerance)
	tolText := shadowledger.Text(tol)
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		snap, _, err := s.loadTrialBalance(ctx, tx, tenantID, req.TrialBalanceSnapshotID, true)
		if err != nil {
			return err
		}
		// One comparison per dataset at a time, so a retry racing the first request finds its report.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "shadow:"+tenantID+":"+snap.TrialBalanceSnapshotID); err != nil {
			return mapPgError(err)
		}
		existing, err := scanShadowReport(tx.QueryRow(ctx, `SELECT `+shadowReportCols+` FROM shadow_equivalence_reports
			WHERE tenant_id = $1 AND trial_balance_snapshot_id = $2 AND source_extract_hash = $3 AND lines_hash = $4 AND tolerance = $5::numeric`,
			tenantID, snap.TrialBalanceSnapshotID, req.SourceExtractHash, linesHash, tolText))
		if err == nil {
			out = existing
			return loadShadowRows(ctx, tx, tenantID, out)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return mapPgError(err)
		}
		if snap.Status != domain.TrialBalanceValidated {
			return domain.ErrShadowTrialBalanceNotValidated
		}

		zoiko := make([]shadowledger.ZoikoLine, 0, len(snap.Lines))
		for _, l := range snap.Lines {
			zoiko = append(zoiko, shadowledger.ZoikoLine{AccountCode: l.AccountCode, NetBalance: l.NetBalance})
		}
		res := shadowledger.Compare(req.Lines, zoiko, tol)
		r := &shadowledger.Report{
			ReportID: uuid.NewString(), LegalEntityID: snap.LegalEntityID, FiscalPeriod: snap.FiscalPeriod, BookID: snap.BookID,
			TrialBalanceSnapshotID: snap.TrialBalanceSnapshotID, SourceSystem: req.SourceSystem, SourceExtractRef: req.SourceExtractRef,
			SourceExtractHash: req.SourceExtractHash, LinesHash: linesHash, Tolerance: tolText, AccountCount: len(res.Rows),
			CreatedBy: principalID, Result: res,
		}
		r.ReportHash = shadowledger.ReportHash(r.TrialBalanceSnapshotID, r.SourceExtractHash, r.LinesHash, r.Tolerance, res)
		now := time.Now().UTC()
		r.CreatedAt = now.Format(time.RFC3339Nano)

		if _, err := tx.Exec(ctx, `INSERT INTO shadow_equivalence_reports (report_id, tenant_id, legal_entity_id, fiscal_period, book_id,
				trial_balance_snapshot_id, source_system, source_extract_ref, source_extract_hash, lines_hash, tolerance, verdict, account_count,
				matched_count, different_count, only_legacy_count, only_zoiko_count, legacy_total_debit, legacy_total_credit, zoiko_total_debit,
				zoiko_total_credit, report_hash, created_by, created_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11::numeric,$12,$13,$14,$15,$16,$17,$18::numeric,$19::numeric,$20::numeric,$21::numeric,$22,$23,$24)`,
			r.ReportID, tenantID, r.LegalEntityID, r.FiscalPeriod, r.BookID, r.TrialBalanceSnapshotID, r.SourceSystem, r.SourceExtractRef,
			r.SourceExtractHash, r.LinesHash, r.Tolerance, r.Verdict, r.AccountCount, r.MatchedCount, r.DifferentCount, r.OnlyLegacyCount,
			r.OnlyZoikoCount, r.LegacyTotalDebit, r.LegacyTotalCredit, r.ZoikoTotalDebit, r.ZoikoTotalCredit, r.ReportHash, principalID, now); err != nil {
			return mapPgError(err)
		}
		for _, row := range res.Rows {
			if _, err := tx.Exec(ctx, `INSERT INTO shadow_equivalence_lines (report_id, tenant_id, account_code, legacy_accounts, legacy_net, zoiko_net, difference, status)
				VALUES ($1, $2, $3, $4, $5::numeric, $6::numeric, $7::numeric, $8)`,
				r.ReportID, tenantID, row.AccountCode, row.LegacyAccounts, row.LegacyNet, row.ZoikoNet, row.Difference, row.Status); err != nil {
				return mapPgError(err)
			}
		}
		fact := "shadow-equivalence.reported"
		if err := s.enqueueShadowEvent(ctx, tx, fact, tenantID, r, principalID, map[string]any{
			"report_id":                 r.ReportID,
			"trial_balance_snapshot_id": r.TrialBalanceSnapshotID,
			"legal_entity_id":           r.LegalEntityID,
			"fiscal_period":             r.FiscalPeriod,
			"source_system":             r.SourceSystem,
			"source_extract_hash":       r.SourceExtractHash,
			"verdict":                   r.Verdict,
			"account_count":             r.AccountCount,
			"different_count":           r.DifferentCount + r.OnlyLegacyCount + r.OnlyZoikoCount,
			"report_hash":               r.ReportHash,
		}); err != nil {
			return err
		}
		out, created = r, true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return out, created, nil
}

// enqueueShadowEvent writes a com.zoikosuite.accounting.kernel.<fact> event whose aggregate is the report.
func (s *PgStore) enqueueShadowEvent(ctx context.Context, tx pgx.Tx, fact, tenantID string, r *shadowledger.Report, actorID string, data map[string]any) error {
	env, err := envelope.New(envelope.Spec{
		Type:            "com.zoikosuite.accounting.kernel." + fact,
		Service:         "general-ledger-svc",
		SchemaVersion:   "1.0.0",
		OccurredAt:      time.Now().UTC(),
		TenantID:        tenantID,
		LegalEntityID:   r.LegalEntityID,
		AggregateType:   "shadow-equivalence-report",
		AggregateID:     r.ReportID,
		ActorID:         actorID,
		ResidencyRegion: s.eventRegion,
		Classification:  envelope.Confidential,
		Data:            data,
	})
	if err != nil {
		return fmt.Errorf("build %s event: %w", fact, err)
	}
	if err := outbox.Enqueue(ctx, tx, env); err != nil {
		return fmt.Errorf("enqueue %s event: %w", fact, err)
	}
	return nil
}

// GetShadowEquivalenceReport returns one report with its rows.
func (s *PgStore) GetShadowEquivalenceReport(ctx context.Context, tenantID, reportID string) (*shadowledger.Report, error) {
	if _, err := uuid.Parse(reportID); err != nil {
		return nil, domain.ErrShadowReportNotFound
	}
	var out *shadowledger.Report
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		r, err := scanShadowReport(tx.QueryRow(ctx, `SELECT `+shadowReportCols+` FROM shadow_equivalence_reports WHERE tenant_id = $1 AND report_id = $2`, tenantID, reportID))
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrShadowReportNotFound
		}
		if err != nil {
			return mapPgError(err)
		}
		out = r
		return loadShadowRows(ctx, tx, tenantID, out)
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ListShadowEquivalenceReports lists an entity's reports newest first (without rows), optionally for one period, at
// most limit.
func (s *PgStore) ListShadowEquivalenceReports(ctx context.Context, tenantID, legalEntityID, fiscalPeriod string, limit int) ([]shadowledger.Report, error) {
	if limit <= 0 || limit > MaxListLimit {
		limit = DefaultListLimit
	}
	out := []shadowledger.Report{}
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+shadowReportCols+` FROM shadow_equivalence_reports
			WHERE tenant_id = $1 AND legal_entity_id::text = $2 AND ($3 = '' OR fiscal_period = $3)
			ORDER BY created_at DESC, report_id LIMIT $4`, tenantID, legalEntityID, fiscalPeriod, limit)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanShadowReport(rows)
			if err != nil {
				return mapPgError(err)
			}
			r.Rows = nil
			out = append(out, *r)
		}
		return mapPgError(rows.Err())
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
