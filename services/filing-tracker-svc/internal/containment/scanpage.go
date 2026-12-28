package containment

// Keyset paging for the review sweeps (overdue and due-soon).
//
// A sweep scans ENGAGED switches in a fixed total order (expires_at, tenant_id, id) one page at a time, announcing each page's
// switches before reading the next, so EVERY matching switch is reached in one run no matter how many there are. The id alone
// is only unique within a tenant, so tenant_id is part of the cursor: the order is total and the cursor strictly advances.
// Each switch is still announced in its own tenant-scoped transaction; the page scans are short SELECT-only transactions. A
// sweep never holds a transaction across pages, and never changes a switch.

import (
	"context"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"
)

// DefaultReviewScanPageSize is the number of switches read per page by the review sweeps.
const DefaultReviewScanPageSize = 500

var reviewScanPageSize atomic.Int64

func init() { reviewScanPageSize.Store(DefaultReviewScanPageSize) }

// SetReviewScanPageSize changes the page size of the review sweeps (for tests, so they need not seed hundreds of switches)
// and returns a function that restores the previous value. n < 1 is ignored.
func SetReviewScanPageSize(n int) (restore func()) {
	prev := reviewScanPageSize.Load()
	if n >= 1 {
		reviewScanPageSize.Store(int64(n))
	}
	return func() { reviewScanPageSize.Store(prev) }
}

// scanCursor is the position after the last row of a page; the zero value means "from the start".
type scanCursor struct {
	set       bool
	expiresAt time.Time
	tenantID  string
	id        string
}

// after reports whether c sorts strictly after o in (expires_at, tenant_id, id) order.
func (c scanCursor) after(o scanCursor) bool {
	if !c.expiresAt.Equal(o.expiresAt) {
		return c.expiresAt.After(o.expiresAt)
	}
	// Text ordering here is only a progress guard; the database's own collation produced the page order, so a strictly
	// advancing page can never compare as "not after" unless the key is repeated, which equality below catches.
	return !(c.tenantID == o.tenantID && c.id == o.id)
}

type scanRow struct {
	ref overdueRef
	cur scanCursor
}

// cursorClause returns the keyset condition (empty for the first page) and its arguments; first is the index of its first
// placeholder.
func cursorClause(cur scanCursor, idCol string, first int) (string, []any) {
	if !cur.set {
		return "", nil
	}
	p := func(i int) string { return "$" + strconv.Itoa(first+i) }
	return fmt.Sprintf(" AND (expires_at, tenant_id, %s) > (%s::timestamptz, %s, %s)", idCol, p(0), p(1), p(2)),
		[]any{cur.expiresAt, cur.tenantID, cur.id}
}

// pageThrough reads pages with fetch (size rows at most, after cur) and hands each page's refs to handle before the next page
// is read. cap > 0 bounds the total rows read for the run (the legacy per-kind limit); cap <= 0 reads all. It stops on the
// first page shorter than requested, and fails if a page does not advance the cursor, so it always terminates.
func pageThrough(cap int, fetch func(cur scanCursor, size int) ([]scanRow, error), handle func([]overdueRef) error) error {
	page := int(reviewScanPageSize.Load())
	var cur scanCursor
	remaining := cap
	for {
		size := page
		if cap > 0 && remaining < size {
			size = remaining
		}
		rows, err := fetch(cur, size)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			refs := make([]overdueRef, len(rows))
			for i, r := range rows {
				refs[i] = r.ref
			}
			if err := handle(refs); err != nil {
				return err
			}
		}
		if len(rows) < size {
			return nil
		}
		if cap > 0 {
			if remaining -= len(rows); remaining <= 0 {
				return nil
			}
		}
		next := rows[len(rows)-1].cur
		if cur.set && !next.after(cur) {
			return fmt.Errorf("review sweep page did not advance past (%s, %s, %s)", cur.expiresAt.Format(time.RFC3339Nano), cur.tenantID, cur.id)
		}
		cur = next
	}
}

// scanPageRows runs one page query in its own short SELECT-only transaction under the cross-tenant scan marker (000021).
func (s *Store) scanPageRows(ctx context.Context, wide bool, sqlText string, args []any) ([]scanRow, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.containment_overdue_scan', 'true', true)"); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, sqlText, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []scanRow
	for rows.Next() {
		r := scanRow{ref: overdueRef{tenantWide: wide}, cur: scanCursor{set: true}}
		if err := rows.Scan(&r.ref.tenantID, &r.ref.id, &r.cur.expiresAt); err != nil {
			return nil, err
		}
		r.cur.tenantID, r.cur.id = r.ref.tenantID, r.ref.id
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// reviewKind names the two switch tables a sweep covers.
type reviewKind struct {
	wide                 bool
	table, idCol         string
	auditTable, auditCol string
}

var reviewKinds = []reviewKind{
	{false, "legal_containment_switches", "switch_id", "legal_containment_audit", "switch_id"},
	{true, "legal_tenant_containment", "tenant_switch_id", "legal_tenant_containment_audit", "tenant_switch_id"},
}
