package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

// finalStatusSQL mirrors domain.ObligationStatus.IsFinal.
const finalStatusSQL = `('SATISFIED','WAIVED','BREACHED','DISPUTED','SUPERSEDED')`

// obligationWhere builds the WHERE body for a filter, tenant predicate first.
// Every user value is a bound parameter. The table must be aliased "o".
func obligationWhere(f domain.ObligationFilter, tenantID string) (string, []any) {
	args := []any{tenantID}
	next := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	conds := []string{"o.tenant_id = $1"}
	if f.LegalEntityID != "" {
		conds = append(conds, "o.legal_entity_id = "+next(f.LegalEntityID))
	}
	if len(f.Statuses) > 0 {
		vals := make([]string, len(f.Statuses))
		for i, s := range f.Statuses {
			vals[i] = string(s)
		}
		conds = append(conds, "o.status = ANY("+next(vals)+"::text[])")
	}
	if f.SourceType != "" {
		conds = append(conds, "o.source_type = "+next(f.SourceType))
	}
	if f.SourceID != "" {
		conds = append(conds, "o.source_id = "+next(f.SourceID))
	}
	if f.RiskLevel != "" {
		conds = append(conds, "o.risk_level = "+next(string(f.RiskLevel)))
	}
	if f.DueBefore != "" {
		conds = append(conds, "o.due_date <= "+next(f.DueBefore)+"::date")
	}
	if f.DueAfter != "" {
		conds = append(conds, "o.due_date >= "+next(f.DueAfter)+"::date")
	}
	if f.OpenOnly || f.Overdue {
		conds = append(conds, "o.status NOT IN "+finalStatusSQL)
	}
	if f.Overdue {
		now := f.Now
		if now.IsZero() {
			now = time.Now()
		}
		conds = append(conds, "o.due_date < "+next(now.UTC().Format(domain.DateLayout))+"::date")
	}
	return strings.Join(conds, " AND "), args
}

// ListObligations returns one page of obligations matching f, soonest due first,
// and the total number matching.
func (s *PgStore) ListObligations(ctx context.Context, f domain.ObligationFilter) ([]domain.Obligation, int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	where, args := obligationWhere(f, tenantID)

	var total int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM obligations o WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}

	limit := f.Limit
	if limit <= 0 {
		limit = domain.DefaultListLimit
	}
	if limit > domain.MaxListLimit {
		limit = domain.MaxListLimit
	}
	offset := f.Offset
	if offset < 0 {
		offset = 0
	}
	args = append(args, limit, offset)

	rows, err := tx.Query(ctx, `
		SELECT `+obligationColumns+`
		FROM obligations o
		WHERE `+where+fmt.Sprintf(`
		ORDER BY o.due_date ASC, o.created_at DESC, o.obligation_id
		LIMIT $%d OFFSET $%d`, len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var out []domain.Obligation
	for rows.Next() {
		o, err := scanObligation(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, *o)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	rows.Close()
	if err := overlayAll(ctx, tx, out); err != nil {
		return nil, 0, err
	}
	_ = tx.Commit(ctx)
	return out, total, nil
}

// SummarizeObligations computes the tiles aggregate. legalEntityID and sourceID
// narrow it (sourceID gives one contract's position).
func (s *PgStore) SummarizeObligations(ctx context.Context, legalEntityID, sourceID string, dueWindowDays int, now time.Time) (*domain.ObligationSummary, error) {
	if dueWindowDays <= 0 {
		dueWindowDays = domain.DefaultDueWindowDays
	}
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	today := now.UTC().Format(domain.DateLayout)
	horizon := now.UTC().AddDate(0, 0, dueWindowDays).Format(domain.DateLayout)

	out := &domain.ObligationSummary{
		ByStatus:      map[domain.ObligationStatus]int{},
		OpenByRisk:    map[domain.RiskLevel]int{},
		DueWindowDays: dueWindowDays,
		AsOf:          now.UTC(),
	}
	rows, err := tx.Query(ctx, `
		SELECT status, risk_level,
		       COUNT(*),
		       COUNT(*) FILTER (WHERE due_date < $4::date),
		       COUNT(*) FILTER (WHERE due_date >= $4::date AND due_date <= $5::date)
		FROM obligations
		WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id = $2) AND ($3 = '' OR source_id = $3)
		GROUP BY status, risk_level`, tenantID, legalEntityID, sourceID, today, horizon)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var st, risk string
		var n, overdue, soon int
		if err := rows.Scan(&st, &risk, &n, &overdue, &soon); err != nil {
			rows.Close()
			return nil, err
		}
		status := domain.ObligationStatus(st)
		out.Total += n
		out.ByStatus[status] += n
		if status == domain.ObligationStatusCandidate {
			out.AwaitingValidate += n
		}
		if !status.IsFinal() {
			out.Open += n
			out.Overdue += overdue
			out.DueSoon += soon
			out.OpenByRisk[domain.RiskLevel(risk)] += n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = tx.Commit(ctx)
	return out, nil
}

// RollupBySource returns each source's obligation position, most overdue and
// highest risk first. sourceType narrows to CONTRACT or CLAUSE when given, and
// sourceIDs narrows to those sources (empty = all). A source with no obligations
// has no row: absence means none recorded, not zero tracked.
func (s *PgStore) RollupBySource(ctx context.Context, legalEntityID, sourceType string, sourceIDs []string, now time.Time) ([]domain.SourceRollup, error) {
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tenantID, err := s.setRLS(ctx, tx)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
		SELECT source_type, source_id,
		       COUNT(*),
		       COUNT(*) FILTER (WHERE status NOT IN `+finalStatusSQL+`),
		       COUNT(*) FILTER (WHERE status NOT IN `+finalStatusSQL+` AND due_date < $4::date),
		       TO_CHAR(MIN(due_date) FILTER (WHERE status NOT IN `+finalStatusSQL+`), 'YYYY-MM-DD'),
		       MAX(CASE risk_level WHEN 'CRITICAL' THEN 4 WHEN 'HIGH' THEN 3 WHEN 'MEDIUM' THEN 2 WHEN 'LOW' THEN 1 END)
		           FILTER (WHERE status NOT IN `+finalStatusSQL+`)
		FROM obligations
		WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id = $2) AND ($3 = '' OR source_type = $3)
		  AND (cardinality($5::text[]) = 0 OR source_id::text = ANY($5::text[]))
		GROUP BY source_type, source_id
		ORDER BY 5 DESC, 7 DESC NULLS LAST, source_id
		LIMIT 500`, tenantID, legalEntityID, sourceType, now.UTC().Format(domain.DateLayout), nonNilIDs(sourceIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	levels := map[int]domain.RiskLevel{1: domain.RiskLevelLow, 2: domain.RiskLevelMedium, 3: domain.RiskLevelHigh, 4: domain.RiskLevelCritical}
	var out []domain.SourceRollup
	for rows.Next() {
		var r domain.SourceRollup
		var rank *int
		if err := rows.Scan(&r.SourceType, &r.SourceID, &r.Total, &r.Open, &r.Overdue, &r.NextDueDate, &rank); err != nil {
			return nil, err
		}
		if rank != nil {
			lv := levels[*rank]
			r.HighestOpenRisk = &lv
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = tx.Commit(ctx)
	return out, nil
}

// nonNilIDs never returns nil: a nil slice binds as NULL, and cardinality(NULL)
// would make the filter match nothing.
func nonNilIDs(ids []string) []string {
	if ids == nil {
		return []string{}
	}
	return ids
}
