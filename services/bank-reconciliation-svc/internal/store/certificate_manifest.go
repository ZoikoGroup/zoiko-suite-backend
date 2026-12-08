package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

// BR-17e (migration 000031): the manifest of a certificate is the evidence it was certified on, written in the
// same transaction as the certificate, under the exclusive account locks, as canonical JSON (RFC 8785) whose
// SHA-256 the database re-verifies. It holds what was TRUE when the certificate was issued (the matches, the
// books, the carried-forward items it counted, the balance proof, the population hashes, the policy and the
// rules in force); nothing in it is a live join, so a later clearing, reversal or supersede cannot change what
// it says. money is a decimal string, never a number.
//
// The schema is versioned. A change to what the manifest contains is a new version, never an edit of version 1:
// a stored manifest is read back as it was written.
const certificateManifestSchema = 1

// certifyEvidence is what CertifyRun computed on the way to the certificate, so the manifest records the very
// values the decision used rather than a second derivation of them.
type certifyEvidence struct {
	unresolvedCount  int
	matchedCount     int
	bookMatchedCount int
	approvedCount    int
	approvedAmount   exact.Decimal
	preparers        []string
	clearedItems     []domain.ReconcilingItem
}

// queryJSON runs a query that returns one jsonb value as text and parses it, keeping numbers as json.Number
// so that canonicalJSON can refuse anything that is not an integer. No row is a JSON null.
func queryJSON(ctx context.Context, tx pgx.Tx, sql string, args ...any) (any, error) {
	var text *string
	if err := tx.QueryRow(ctx, sql, args...).Scan(&text); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	if text == nil {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(*text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func decimalOrNil(d *exact.Decimal) any {
	if d == nil {
		return nil
	}
	return d.String()
}

func ptrIntOrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func ptrStrOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

const manifestTime = "2006-01-02T15:04:05.000000Z"

// buildCertificateManifest assembles the manifest and returns its canonical text and digest.
func buildCertificateManifest(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.ReconciliationRun,
	cert *domain.ReconciliationCertificate, proof *domain.BalanceProof, ev certifyEvidence, cutoff int64) (string, string, error) {
	pop := *run.PopulationID

	population, err := queryJSON(ctx, tx, `SELECT jsonb_build_object(
			'population_id', p.population_id, 'snapshot_version', p.snapshot_version, 'hash_version', p.hash_version,
			'sides', p.population_sides,
			'frozen_at', to_char(p.frozen_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), 'frozen_by', p.frozen_by_principal_id,
			'bank', jsonb_build_object('source', p.bank_source, 'statement_id', p.bank_statement_id,
				'watermark', p.bank_source_watermark, 'line_count', p.line_count, 'total_amount', p.total_amount::text,
				'population_hash', p.bank_population_hash),
			'book', jsonb_build_object('source', p.book_source, 'cash_account_code', p.book_cash_account_code,
				'watermark', p.book_watermark, 'line_count', p.book_line_count, 'total_amount', p.book_total_amount::text,
				'population_hash', p.book_population_hash),
			'statement', jsonb_build_object('currency', p.statement_currency, 'opening_balance', p.statement_opening_balance::text,
				'closing_balance', p.statement_closing_balance::text),
			'book_balances', p.book_balances)::text
		FROM reconciliation_populations p WHERE p.population_id = $1 AND p.tenant_id = $2::uuid`, pop, tenantID)
	if err != nil {
		return "", "", fmt.Errorf("manifest: population: %w", err)
	}

	pin, err := queryJSON(ctx, tx, `SELECT jsonb_build_object(
			'rule_set_id', rule_set_id, 'rule_version_id', rule_version_id, 'rule_version', rule_version, 'rules_sha256', rules_sha256,
			'resolution_date', resolution_date::text, 'pinned_by', pinned_by,
			'tolerance', CASE WHEN tol_policy_id IS NULL THEN NULL ELSE jsonb_build_object(
				'policy_id', tol_policy_id, 'policy_version', tol_policy_version, 'metric', tol_metric, 'context', tol_context,
				'absolute', tol_absolute, 'percentage', tol_percentage, 'percentage_base', tol_percentage_base,
				'date_days', tol_date_days, 'date_basis', tol_date_basis, 'currency', tol_currency,
				'effective_from', tol_effective_from::text, 'approved_by', tol_approved_by, 'digest', tol_digest) END)::text
		FROM reconciliation_run_matching_pins WHERE run_id = $1 AND tenant_id = $2::uuid`, run.RunID, tenantID)
	if err != nil {
		return "", "", fmt.Errorf("manifest: matching pin: %w", err)
	}

	matched, err := queryJSON(ctx, tx, `SELECT COALESCE(jsonb_agg(sl.statement_line_id::text ORDER BY sl.statement_line_id), '[]'::jsonb)::text
		FROM statement_lines sl
		JOIN reconciliation_population_lines pl ON pl.statement_line_id = sl.statement_line_id
		WHERE pl.population_id = $1 AND pl.tenant_id = $2::uuid AND pl.included = TRUE AND sl.status = 'MATCHED'`, pop, tenantID)
	if err != nil {
		return "", "", fmt.Errorf("manifest: matched lines: %w", err)
	}

	groups, err := queryJSON(ctx, tx, `SELECT COALESCE(jsonb_agg(jsonb_build_object(
			'id', g.match_group_id, 'method', g.method, 'decided_by', g.decided_by_principal_id, 'decided_seq', g.decided_seq,
			'run_id', g.run_id, 'executed_by', g.executed_by_principal_id) ORDER BY g.match_group_id), '[]'::jsonb)::text
		FROM bank_match_groups g
		WHERE g.tenant_id = $2::uuid AND g.status = 'CONFIRMED'
		  AND EXISTS (SELECT 1 FROM bank_match_group_bank_items bi
		              JOIN reconciliation_population_lines pl ON pl.statement_line_id = bi.statement_line_id AND pl.tenant_id = bi.tenant_id
		              WHERE bi.match_group_id = g.match_group_id AND bi.active AND pl.population_id = $1 AND pl.included = TRUE)`, pop, tenantID)
	if err != nil {
		return "", "", fmt.Errorf("manifest: groups: %w", err)
	}

	book, err := queryJSON(ctx, tx, matchedJournalsCTE+`,
		approved AS (
			SELECT book_record_id, reconciling_item_id::text AS item_id FROM reconciling_items
			WHERE population_id = $1 AND tenant_id = $2::uuid AND status IN ('APPROVED', 'CLEARED')
		)
		SELECT COALESCE(jsonb_agg(jsonb_build_object(
			'record_id', b.record_id, 'journal_id', b.journal_id, 'amount', b.amount::text,
			'state', CASE WHEN mj.journal_id IS NOT NULL THEN 'MATCHED' WHEN a.book_record_id IS NOT NULL THEN 'APPROVED_ITEM' ELSE 'UNRESOLVED' END,
			'item_id', a.item_id) ORDER BY b.record_id), '[]'::jsonb)::text
		FROM reconciliation_book_population_lines b
		LEFT JOIN matched_journals mj ON mj.journal_id = b.journal_id
		LEFT JOIN approved a ON a.book_record_id = b.record_id
		WHERE b.population_id = $1 AND b.tenant_id = $2::uuid`, pop, tenantID)
	if err != nil {
		return "", "", fmt.Errorf("manifest: book lines: %w", err)
	}

	items := make([]any, 0, len(proof.OpenItems))
	for _, it := range proof.OpenItems {
		items = append(items, map[string]any{
			"id": it.ID, "amount": it.Amount, "currency": it.Currency, "status": it.Status, "journal_id": it.JournalID,
			"declared_in_population": it.DeclaredInPopulationID, "declared_by_run": it.DeclaredByRunID,
			"decided_seq": ptrIntOrNil(it.DecidedSeq), "cleared_seq": ptrIntOrNil(it.ClearedSeq), "cleared_by_run": ptrStrOrNil(it.ClearedByRunID),
		})
	}
	cleared := make([]any, 0, len(ev.clearedItems))
	for _, it := range ev.clearedItems {
		cleared = append(cleared, map[string]any{"id": it.ReconcilingItemID, "amount": it.Amount.String(), "journal_id": it.JournalID, "declared_by_run": it.RunID})
	}
	sort.Slice(cleared, func(i, j int) bool {
		return cleared[i].(map[string]any)["id"].(string) < cleared[j].(map[string]any)["id"].(string)
	})
	preparers := append([]string(nil), ev.preparers...)
	sort.Strings(preparers)
	uniq := preparers[:0]
	for i, p := range preparers {
		if i == 0 || p != preparers[i-1] {
			uniq = append(uniq, p)
		}
	}

	policy := map[string]any{
		"policy_id": ptrStrOrNil(run.PolicyID), "max_unmatched_count": run.MaxUnmatchedCount, "max_unmatched_pct": run.MaxUnmatchedPct.String(),
		"max_unresolved_amount": run.MaxUnresolvedAmount.String(), "currency": run.PolicyCurrency,
	}
	if run.PolicyVersion != nil {
		policy["policy_version"] = *run.PolicyVersion
	} else {
		policy["policy_version"] = nil
	}

	tree := map[string]any{
		"schema_version": certificateManifestSchema,
		"certificate": map[string]any{
			"certificate_id": cert.CertificateID, "tenant_id": cert.TenantID, "legal_entity_id": cert.LegalEntityID,
			"run_id": run.RunID, "population_id": pop, "population_version": run.PopulationVersion,
			"bank_account_id": cert.BankAccountID, "statement_date": cert.StatementDate,
			"certified_by": cert.CertifiedByPrincipalID, "certified_at": cert.CertifiedAt.UTC().Format(manifestTime),
			"evidence_cutoff_seq": cutoff, "correlation_id": cert.CorrelationID,
		},
		"population":          population,
		"policy":              policy,
		"matching_rules":      pin,
		"matched_line_ids":    matched,
		"groups":              groups,
		"book":                book,
		"items":               items,
		"cleared_by_this_run": cleared,
		"balance": map[string]any{
			"result": string(proof.Result), "currency": proof.Currency,
			"statement_opening_balance": decimalOrNil(proof.StatementOpeningBalance), "statement_closing_balance": decimalOrNil(proof.StatementClosingBalance),
			"book_balance": decimalOrNil(proof.BookBalance), "book_balance_watermark": proof.BookBalanceWatermark,
			"open_item_count": proof.OpenReconcilingItemCount, "open_item_amount": proof.OpenReconcilingItemAmount.String(),
			"unexplained_difference": decimalOrNil(proof.UnexplainedDifference),
		},
		"certification": map[string]any{
			"matched_line_count": ev.matchedCount, "book_matched_count": ev.bookMatchedCount, "unresolved_count": ev.unresolvedCount,
			"approved_item_count": ev.approvedCount, "approved_item_amount": ev.approvedAmount.String(), "preparers": uniq,
		},
	}
	text, err := canonicalJSON(tree)
	if err != nil {
		return "", "", fmt.Errorf("manifest: %w", err)
	}
	sum := sha256.Sum256(text)
	return string(text), hex.EncodeToString(sum[:]), nil
}

// writeCertificateManifest stores the manifest of a certificate just inserted in this transaction.
func writeCertificateManifest(ctx context.Context, tx pgx.Tx, tenantID string, run *domain.ReconciliationRun,
	cert *domain.ReconciliationCertificate, proof *domain.BalanceProof, ev certifyEvidence, cutoff int64) error {
	text, digest, err := buildCertificateManifest(ctx, tx, tenantID, run, cert, proof, ev, cutoff)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO reconciliation_certificate_manifests
		(certificate_id, tenant_id, run_id, bank_account_id, statement_date, schema_version, manifest_text, manifest_sha256)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4::uuid, $5::date, $6, $7, $8)`,
		cert.CertificateID, tenantID, run.RunID, run.BankAccountID, run.StatementDate, certificateManifestSchema, text, digest)
	return err
}

// GetCertificateManifest returns the stored manifest of a run's certificate, verifying its digest as it reads.
func (s *PgStore) GetCertificateManifest(ctx context.Context, tenantID, runID string) (*domain.CertificateManifest, error) {
	var m domain.CertificateManifest
	var created time.Time
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `SELECT m.certificate_id::text, m.run_id::text, m.schema_version, m.manifest_text, m.manifest_sha256,
				c.evidence_cutoff_seq, m.created_at
			FROM reconciliation_certificate_manifests m
			JOIN reconciliation_certificates c ON c.certificate_id = m.certificate_id AND c.tenant_id = m.tenant_id
			WHERE m.run_id = $1 AND m.tenant_id = $2::uuid`, runID, tenantID).
			Scan(&m.CertificateID, &m.RunID, &m.SchemaVersion, &m.ManifestText, &m.ManifestSHA256, &m.EvidenceCutoffSeq, &created)
		if errors.Is(err, pgx.ErrNoRows) {
			return domain.ErrCertificateManifestNotFound
		}
		return err
	})
	if err != nil {
		return nil, mapPgError(err)
	}
	sum := sha256.Sum256([]byte(m.ManifestText))
	if hex.EncodeToString(sum[:]) != m.ManifestSHA256 {
		return nil, domain.ErrCertificateManifestCorrupt
	}
	m.CreatedAt = created.UTC()
	return &m, nil
}
