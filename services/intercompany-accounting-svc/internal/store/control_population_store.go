package store

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"zoiko.io/intercompany-accounting-svc/internal/domain"
	svcmiddleware "zoiko.io/intercompany-accounting-svc/internal/middleware"
)

// Scope of the entry-legs population. $1 = tenant_id, $2 = legal_entity_id.
// The tenant predicate is explicit on every table; RLS (app.tenant_id) is
// defence in depth. Amounts stay NUMERIC end to end and are only ever read as
// text.
//
// The target leg only exists once a target journal has been matched, so a
// target scope without target_journal_id is excluded. uuid::text is canonical
// lower-case. Every match_status is returned.
//
// TR-05d2 (SPEC_DEVIATIONS B17): each recorded correction leg is a record of
// its side, record_id '<correction_id>:<leg>', referencing the correction
// journal, with the corrected principal NEGATIVE (it reduces the side's
// intercompany position, as the correction journal does in the ledger). A
// correction whose other side is booked but this side is not is a PENDING
// record with the same id, referencing 'correction:<correction_id>': no
// general-ledger journal carries that reference, so it stays a break, and
// blocks a close gated on this population, until this side books. The target
// side is pending only once the pair has a target journal (before that the
// target leg is not in the population at all).
const entryLegsEntries = `
	SELECT e.intercompany_entry_id::text AS id,
	       e.%[1]s_journal_id::text AS reference,
	       e.amount AS amount,
	       e.currency_code AS currency,
	       (e.created_at AT TIME ZONE 'UTC')::date AS bdate,
	       e.match_status AS status,
	       e.%[2]s_legal_entity_id AS counterparty,
	       e.source_journal_id::text AS source_journal_id,
	       COALESCE(e.target_journal_id::text, '') AS target_journal_id,
	       e.intercompany_entry_id::text AS entry_id,
	       '' AS correction_id,
	       '' AS correction_status
	FROM intercompany_entries e
	WHERE e.tenant_id = $1 AND e.%[1]s_legal_entity_id = $2 AND e.%[1]s_journal_id IS NOT NULL`

const entryLegsRecordedCorrections = `
	SELECT l.correction_id::text || ':%[1]s',
	       l.correction_journal_id::text,
	       -l.amount,
	       l.currency_code,
	       (l.recorded_at AT TIME ZONE 'UTC')::date,
	       e.match_status,
	       e.%[2]s_legal_entity_id,
	       e.source_journal_id::text,
	       COALESCE(e.target_journal_id::text, ''),
	       e.intercompany_entry_id::text,
	       l.correction_id::text,
	       'RECORDED'
	FROM intercompany_correction_legs l
	JOIN intercompany_entries e ON e.intercompany_entry_id = l.intercompany_entry_id AND e.tenant_id = l.tenant_id
	WHERE l.tenant_id = $1 AND l.leg = '%[1]s' AND e.%[1]s_legal_entity_id = $2`

const entryLegsPendingCorrections = `
	SELECT c.correction_id::text || ':%[1]s',
	       'correction:' || c.correction_id::text,
	       -c.%[3]s,
	       c.%[4]s,
	       (c.created_at AT TIME ZONE 'UTC')::date,
	       e.match_status,
	       e.%[2]s_legal_entity_id,
	       e.source_journal_id::text,
	       COALESCE(e.target_journal_id::text, ''),
	       e.intercompany_entry_id::text,
	       c.correction_id::text,
	       'PENDING'
	FROM intercompany_corrections c
	JOIN intercompany_entries e ON e.intercompany_entry_id = c.intercompany_entry_id AND e.tenant_id = c.tenant_id
	WHERE c.tenant_id = $1 AND e.%[1]s_legal_entity_id = $2 AND e.%[1]s_journal_id IS NOT NULL
	  AND EXISTS (SELECT 1 FROM intercompany_correction_legs o
	              WHERE o.tenant_id = c.tenant_id AND o.correction_id = c.correction_id AND o.leg = '%[2]s')
	  AND NOT EXISTS (SELECT 1 FROM intercompany_correction_legs m
	                  WHERE m.tenant_id = c.tenant_id AND m.correction_id = c.correction_id AND m.leg = '%[1]s')`

// entryLegsScope is one side's population: the pair records plus its
// correction records. side is "source" or "target"; other is the opposite.
func entryLegsScope(side, other, principal, currency string) string {
	return fmt.Sprintf(entryLegsEntries, side, other) +
		"\n\tUNION ALL" + fmt.Sprintf(entryLegsRecordedCorrections, side, other) +
		"\n\tUNION ALL" + fmt.Sprintf(entryLegsPendingCorrections, side, other, principal, currency)
}

var (
	entryLegsSourceScope = entryLegsScope("source", "target", "principal", "currency_code")
	entryLegsTargetScope = entryLegsScope("target", "source", "counterparty_principal", "counterparty_currency_code")
)

// ControlPopulation returns one keyset page of entry-legs plus the whole-set
// watermark and declared totals, all read in ONE REPEATABLE READ, READ ONLY
// transaction so they are mutually consistent. The population is lifetime:
// entries carry no period.
//
// Watermark = '<count>:<md5(string_agg(id|status|amount|reference, ',' ORDER BY id))>'.
func (s *PgStore) ControlPopulation(ctx context.Context, q domain.ControlPopulationQuery) (*domain.ControlPopulationPage, error) {
	var scope string
	switch q.Leg {
	case domain.LegSource:
		scope = entryLegsSourceScope
	case domain.LegTarget:
		scope = entryLegsTargetScope
	default:
		return nil, fmt.Errorf("unknown leg %q", q.Leg)
	}
	if q.TenantID == "" {
		return nil, domain.ErrIdentityMissing
	}
	if ctxTenant := svcmiddleware.TenantFromContext(ctx); ctxTenant != q.TenantID {
		return nil, fmt.Errorf("tenant mismatch between context and query")
	}

	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only; nothing to commit

	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", q.TenantID); err != nil {
		return nil, fmt.Errorf("set tenant context: %w", err)
	}

	args := []any{q.TenantID, q.LegalEntityID}
	out := &domain.ControlPopulationPage{
		Records:        []domain.ControlRecord{},
		DeclaredTotals: domain.ControlDeclaredTotals{Totals: map[string]string{}},
	}

	var count int
	var digest string
	if err := tx.QueryRow(ctx, `WITH scope AS (`+scope+`)
		SELECT count(*),
		       COALESCE(md5(string_agg(id || '|' || status || '|' || amount::text || '|' || reference, ',' ORDER BY id COLLATE "C")), '')
		FROM scope`, args...).Scan(&count, &digest); err != nil {
		return nil, err
	}
	if count > domain.ControlPopulationMaxRecords {
		return nil, domain.ErrPopulationTooLarge
	}
	out.DeclaredTotals.RowCount = count
	out.Watermark = fmt.Sprintf("%d:%s", count, digest)

	trows, err := tx.Query(ctx, `WITH scope AS (`+scope+`)
		SELECT currency, sum(amount)::text FROM scope GROUP BY currency ORDER BY currency`, args...)
	if err != nil {
		return nil, err
	}
	for trows.Next() {
		var cur, total string
		if err := trows.Scan(&cur, &total); err != nil {
			trows.Close()
			return nil, err
		}
		out.DeclaredTotals.Totals[cur] = total
	}
	trows.Close()
	if err := trows.Err(); err != nil {
		return nil, err
	}

	// Fetch limit+1 to learn whether another page exists, without OFFSET.
	pageArgs := append(append([]any{}, args...), q.AfterRecordID, q.Limit+1)
	rows, err := tx.Query(ctx, `WITH scope AS (`+scope+`)
		SELECT id, reference, amount::text, currency, to_char(bdate, 'YYYY-MM-DD'),
		       status, counterparty, source_journal_id, target_journal_id,
		       entry_id, correction_id, correction_status
		FROM scope
		WHERE ($3::text = '' OR id COLLATE "C" > $3::text COLLATE "C")
		ORDER BY id COLLATE "C"
		LIMIT $4`, pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var r domain.ControlRecord
		var status, counterparty, srcJ, tgtJ, entryID, correctionID, correctionStatus string
		if err := rows.Scan(&r.RecordID, &r.Reference, &r.Amount, &r.Currency, &r.Date,
			&status, &counterparty, &srcJ, &tgtJ, &entryID, &correctionID, &correctionStatus); err != nil {
			return nil, err
		}
		r.Attributes = map[string]string{
			"intercompany_entry_id":  entryID,
			"match_status":           status,
			"leg":                    q.Leg,
			"counterparty_entity_id": counterparty,
			"source_journal_id":      srcJ,
			"target_journal_id":      tgtJ,
		}
		if correctionID != "" {
			r.Attributes["correction_id"] = correctionID
			r.Attributes["correction_status"] = correctionStatus
		}
		out.Records = append(out.Records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out.Records) > q.Limit {
		out.Records = out.Records[:q.Limit]
		out.NextCursor = out.Records[q.Limit-1].RecordID // raw id; the handler makes it opaque
	}
	return out, nil
}
