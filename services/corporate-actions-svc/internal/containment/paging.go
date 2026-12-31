package containment

// Keyset paging shared by the review-overdue and review-due-soon sweeps.
//
// Both sweeps used to read "ORDER BY expires_at LIMIT 500" per kind, so with more than 500 matching switches the rest were never
// announced. They now walk ALL matching ENGAGED switches, one page at a time. The paging is read-only and changes nothing about
// what is announced: the same event, payload, dedupe key and audit row per switch, one correlation id per run.

import (
	"context"
	"fmt"
	"time"
)

// DefaultScanPageSize is the number of switches one scan page reads (the sweeps' pageSize <= 0 means this value).
const DefaultScanPageSize = 500

// scanCursor is the last row of a page: (expires_at, id, tenant_id) is a total order because the primary key of both tables is
// (id, tenant_id), so "strictly after the cursor" never skips and never repeats a row, including rows with an identical
// expires_at straddling a page boundary.
type scanCursor struct {
	expiresAt  time.Time
	id, tenant string
}

func (c scanCursor) after(o scanCursor) bool {
	if !c.expiresAt.Equal(o.expiresAt) {
		return c.expiresAt.After(o.expiresAt)
	}
	if c.id != o.id {
		return c.id > o.id
	}
	return c.tenant > o.tenant
}

// sweepPaged walks every ENGAGED switch matching cond (SQL over expires_at using the placeholders $1..$len(args)), per-entity
// first and then tenant-wide, one keyset page at a time, and calls announce for each switch right after its page is read. Each
// page is its own short SELECT-only transaction (it names itself with app.containment_overdue_scan, migration 000023); each
// announcement keeps its own per-tenant transaction, so there is no transaction over several switches or pages. A page shorter
// than pageSize is the last. The cursor strictly advances (each page selects strictly after it, and a page that does not
// advance is an error), so the loop terminates. Announcing never modifies a switch, so it cannot move a row across the cursor.
func (s *Store) sweepPaged(ctx context.Context, pageSize int, cond string, args []any, announce func(overdueRef) (bool, error)) (int, error) {
	if pageSize <= 0 {
		pageSize = DefaultScanPageSize
	}
	announced := 0
	for _, k := range []struct {
		table, idCol string
		wide         bool
	}{
		{"legal_containment_switches", "switch_id", false},
		{"legal_tenant_containment", "tenant_switch_id", true},
	} {
		var cur *scanCursor
		for {
			refs, last, err := s.scanPage(ctx, k.table, k.idCol, k.wide, cond, args, cur, pageSize)
			if err != nil {
				return announced, fmt.Errorf("scan %s: %w", k.table, err)
			}
			for _, r := range refs {
				ok, err := announce(r)
				if err != nil {
					return announced, fmt.Errorf("announce switch %s: %w", r.id, err)
				}
				if ok {
					announced++
				}
			}
			if len(refs) < pageSize {
				break
			}
			if cur != nil && !last.after(*cur) {
				return announced, fmt.Errorf("scan cursor did not advance on %s", k.table)
			}
			cur = &last
		}
	}
	return announced, nil
}

// scanPage reads one page of ENGAGED switches matching cond strictly after cur (nil = from the start), in
// (expires_at, id, tenant_id) order, and returns the refs and the cursor of the last row.
func (s *Store) scanPage(ctx context.Context, table, idCol string, wide bool, cond string, args []any, cur *scanCursor, pageSize int) ([]overdueRef, scanCursor, error) {
	var last scanCursor
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, last, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'true', true)"); err != nil {
		return nil, last, err
	}
	n := len(args)
	var curT *time.Time
	var curID, curTenant *string
	if cur != nil {
		curT, curID, curTenant = &cur.expiresAt, &cur.id, &cur.tenant
	}
	sql := fmt.Sprintf(`SELECT tenant_id, %[1]s, expires_at FROM %[2]s WHERE status='ENGAGED' AND %[3]s AND ($%[4]d::timestamptz IS NULL OR (expires_at, %[1]s, tenant_id) > ($%[4]d::timestamptz, $%[5]d::text, $%[6]d::text)) ORDER BY expires_at, %[1]s, tenant_id LIMIT $%[7]d`,
		idCol, table, cond, n+1, n+2, n+3, n+4)
	rows, err := tx.Query(ctx, sql, append(append([]any{}, args...), curT, curID, curTenant, pageSize)...)
	if err != nil {
		return nil, last, err
	}
	defer rows.Close()
	var out []overdueRef
	for rows.Next() {
		r := overdueRef{tenantWide: wide}
		if err := rows.Scan(&r.tenantID, &r.id, &last.expiresAt); err != nil {
			return nil, last, err
		}
		last.id, last.tenant = r.id, r.tenantID
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, last, err
	}
	return out, last, nil
}
