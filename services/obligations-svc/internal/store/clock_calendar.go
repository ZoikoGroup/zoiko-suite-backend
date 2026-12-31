package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/obligations-svc/internal/domain"
)

// ListCalendar lists one entity's clocks ordered by due instant. now splits the running clocks into upcoming and
// overdue; the stored state is not trusted for that, because a clock past its due instant reads OVERDUE whether
// or not the sweep has run.
func (s *PgStore) ListCalendar(ctx context.Context, f domain.CalendarFilter, now time.Time) ([]*domain.Clock, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	var out []*domain.Clock
	err := s.withTenantTx(ctx, func(tx pgx.Tx, _ string) error {
		q := `SELECT ` + clockColumns + ` FROM obligation_clocks WHERE legal_entity_id = $1`
		args := []any{f.LegalEntityID}
		add := func(cond string, v any) {
			args = append(args, v)
			q += fmt.Sprintf(" AND "+cond, len(args))
		}
		if f.ClockClass != "" {
			add("clock_class = $%d", string(f.ClockClass))
		}
		if f.DueFrom != nil {
			add("due_at >= $%d", *f.DueFrom)
		}
		if f.DueBefore != nil {
			add("due_at < $%d", *f.DueBefore)
		}
		switch f.View {
		case domain.CalendarViewUpcoming:
			q += ` AND clock_state IN ('ACTIVE','DUE_SOON','DUE','OVERDUE')`
			add("due_at >= $%d", now)
		case domain.CalendarViewOverdue:
			q += ` AND clock_state IN ('ACTIVE','DUE_SOON','DUE','OVERDUE')`
			add("due_at < $%d", now)
		}
		if f.AfterDueAt != nil {
			args = append(args, *f.AfterDueAt, f.AfterID)
			q += fmt.Sprintf(" AND (due_at, clock_id) > ($%d, $%d::uuid)", len(args)-1, len(args))
		}
		args = append(args, f.Limit)
		q += fmt.Sprintf(" ORDER BY due_at, clock_id LIMIT $%d", len(args))
		rows, err := tx.Query(ctx, q, args...)
		if err != nil {
			return storeErr(err)
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanClockRow(rows)
			if err != nil {
				return err
			}
			out = append(out, c)
		}
		return storeErr(rows.Err())
	})
	return out, err
}
