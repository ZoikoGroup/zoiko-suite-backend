package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// eventRowVersion reads the row_version of the aggregate an event is about, inside the transaction that wrote it, so
// the event states the version the commit publishes for that write (A10 aggregaterowversion). It is nil, never a
// guess, when the row cannot be read or carries no version. table and idColumn are package constants, never input.
func eventRowVersion(ctx context.Context, tx pgx.Tx, table, idColumn, id, tenantID string) (*int64, error) {
	v, err := currentRowVersion(ctx, tx, table, idColumn, id, tenantID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if v < 1 {
		return nil, nil
	}
	return &v, nil
}
