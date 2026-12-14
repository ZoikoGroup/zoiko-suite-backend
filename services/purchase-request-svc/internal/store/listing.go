package store

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/purchase-request-svc/internal/domain"
)

func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// requestWhere builds the WHERE body for a filter, tenant predicate first. Every
// user value is a bound parameter. The table is aliased "p".
func requestWhere(f domain.ListRequestsFilter) (string, []any) {
	args := []any{f.TenantID}
	next := func(v any) string {
		args = append(args, v)
		return fmt.Sprintf("$%d", len(args))
	}
	conds := []string{"p.tenant_id = $1"}
	if f.LegalEntityID != "" {
		conds = append(conds, "p.legal_entity_id::text = "+next(f.LegalEntityID))
	}
	statuses := map[string]bool{}
	if f.Status != "" {
		statuses[string(domain.NormalizeStatus(f.Status))] = true
	}
	for _, s := range f.Statuses {
		statuses[string(domain.NormalizeStatus(s))] = true
	}
	if len(statuses) > 0 {
		vals := make([]string, 0, len(statuses))
		for s := range statuses {
			vals = append(vals, s)
		}
		conds = append(conds, "p.status = ANY("+next(vals)+"::text[])")
	}
	if f.BudgetDecision != "" {
		conds = append(conds, "p.budget_decision = "+next(f.BudgetDecision))
	}
	if f.RequestedBy != "" {
		conds = append(conds, "p.requested_by_principal_id = "+next(f.RequestedBy))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		p := next("%" + escapeLike(q) + "%")
		conds = append(conds, "(p.description ILIKE "+p+" OR p.preferred_supplier_ref ILIKE "+p+
			" OR p.cost_center ILIKE "+p+" OR p.project_ref ILIKE "+p+" OR p.budget_ref ILIKE "+p+")")
	}
	return strings.Join(conds, " AND "), args
}

// ListRequests returns every request matching the filter (or one page when
// Limit is set). Lines are included.
func (s *PgStore) ListRequests(ctx context.Context, filter domain.ListRequestsFilter) ([]domain.PurchaseRequest, error) {
	out, _, err := s.ListRequestsPage(ctx, filter)
	return out, err
}

// ListRequestsPage is ListRequests plus the number of matches ignoring Limit and
// Offset. Newest first. Limit 0 means no limit, so callers that never page see
// the whole register as before.
func (s *PgStore) ListRequestsPage(ctx context.Context, filter domain.ListRequestsFilter) ([]domain.PurchaseRequest, int, error) {
	var out []domain.PurchaseRequest
	var total int
	where, args := requestWhere(filter)
	err := s.withRLS(ctx, filter.TenantID, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM purchase_requests p WHERE `+where, args...).Scan(&total); err != nil {
			return mapPgError(err)
		}
		q := `SELECT ` + hdrCols + ` FROM purchase_requests p WHERE ` + where +
			` ORDER BY p.created_at DESC, p.request_id`
		qargs := args
		if filter.Limit > 0 {
			limit := filter.Limit
			if limit > domain.MaxListLimit {
				limit = domain.MaxListLimit
			}
			offset := filter.Offset
			if offset < 0 {
				offset = 0
			}
			qargs = append(append([]any{}, args...), limit, offset)
			q += fmt.Sprintf(` LIMIT $%d OFFSET $%d`, len(qargs)-1, len(qargs))
		}
		rows, err := tx.Query(ctx, q, qargs...)
		if err != nil {
			return mapPgError(err)
		}
		var heads []*domain.PurchaseRequest
		for rows.Next() {
			r, err := scanHeader(rows)
			if err != nil {
				rows.Close()
				return err
			}
			heads = append(heads, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, h := range heads {
			h.Lines, err = s.loadLines(ctx, tx, h.TenantID, h.RequestID)
			if err != nil {
				return err
			}
			out = append(out, *h)
		}
		return nil
	})
	return out, total, err
}

// SummarizeRequests computes the tiles aggregate in one read transaction.
func (s *PgStore) SummarizeRequests(ctx context.Context, tenantID, legalEntityID string, approvalThreshold float64, expiryWindowDays int, now time.Time) (*domain.RequestSummary, error) {
	if expiryWindowDays <= 0 {
		expiryWindowDays = domain.DefaultExpiryWindowDays
	}
	if now.IsZero() {
		now = time.Now()
	}
	out := &domain.RequestSummary{
		ByStatus:               map[domain.RequestStatus]int{},
		PendingValueByCurrency: map[string]float64{},
		ApprovalThreshold:      approvalThreshold,
		ExpiryWindowDays:       expiryWindowDays,
		AsOf:                   now.UTC(),
	}
	horizon := now.UTC().AddDate(0, 0, expiryWindowDays)
	err := s.withRLS(ctx, tenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT status, budget_decision, currency_code,
			       COUNT(*),
			       COALESCE(SUM(amount),0)::float8,
			       COUNT(*) FILTER (WHERE $3::numeric > 0 AND amount > $3::numeric),
			       COUNT(*) FILTER (WHERE converted_purchase_order_id IS NULL),
			       COUNT(*) FILTER (WHERE expires_at IS NOT NULL AND expires_at >= $4::timestamptz AND expires_at <= $5::timestamptz),
			       MIN(submitted_at)
			FROM purchase_requests
			WHERE tenant_id = $1 AND ($2 = '' OR legal_entity_id::text = $2)
			GROUP BY status, budget_decision, currency_code`,
			tenantID, legalEntityID, approvalThreshold, now.UTC(), horizon)
		if err != nil {
			return mapPgError(err)
		}
		defer rows.Close()
		for rows.Next() {
			var st, bd, cur string
			var n, above, unconverted, expiring int
			var sum float64
			var oldest *time.Time
			if err := rows.Scan(&st, &bd, &cur, &n, &sum, &above, &unconverted, &expiring, &oldest); err != nil {
				return err
			}
			status := domain.RequestStatus(st)
			out.Total += n
			out.ByStatus[status] += n
			open := status == domain.RequestStatusDraft || status == domain.RequestStatusPending
			switch status {
			case domain.RequestStatusDraft:
				out.Draft += n
			case domain.RequestStatusPending:
				out.PendingApproval += n
				out.PendingAboveThreshold += above
				out.PendingValueByCurrency[cur] += sum
				if oldest != nil && (out.OldestPendingSubmittedAt == nil || oldest.Before(*out.OldestPendingSubmittedAt)) {
					t := *oldest
					out.OldestPendingSubmittedAt = &t
				}
			case domain.RequestStatusApproved:
				out.ApprovedAwaitingConversion += unconverted
			}
			if open {
				switch domain.BudgetDecision(bd) {
				case domain.BudgetBlocked:
					out.BudgetBlocked += n
				case domain.BudgetNotChecked:
					out.BudgetNotChecked += n
				}
			}
			if open || status == domain.RequestStatusApproved {
				out.ExpiringSoon += expiring
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
