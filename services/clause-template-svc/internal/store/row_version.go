package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"zoiko.io/clause-template-svc/internal/domain"
)

type expectedVersionKey struct{}

// WithExpectedVersion returns ctx carrying the caller's optional expected_version (>= 1). The store compares it
// with the aggregate's row_version under the row lock, before the change. A context without one means "no check".
func WithExpectedVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, v)
}

// ExpectedVersionFrom returns the expected_version attached by WithExpectedVersion.
func ExpectedVersionFrom(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedVersionKey{}).(int64)
	return v, ok
}

// checkExpected returns a *domain.VersionConflict when the context carries an expected version that is not the
// locked row's current row_version.
func checkExpected(ctx context.Context, current int64) error {
	if want, ok := ExpectedVersionFrom(ctx); ok && want != current {
		return &domain.VersionConflict{Expected: want, Current: current}
	}
	return nil
}

// lockClauseChecked is lockClause plus the expected_version check, for the aggregate a command acts on.
func (s *PgStore) lockClauseChecked(ctx context.Context, tx pgx.Tx, id, tenantID string) (*domain.Clause, error) {
	c, err := s.lockClause(ctx, tx, id, tenantID)
	if err != nil {
		return nil, err
	}
	if err := checkExpected(ctx, c.RowVersion); err != nil {
		return nil, err
	}
	return c, nil
}

// currentRowVersion reads the row_version the trigger assigned to a row this transaction has just updated. table
// and idCol are package constants, never request values.
func currentRowVersion(ctx context.Context, tx pgx.Tx, table, idCol, id, tenantID string) (int64, error) {
	var v int64
	err := tx.QueryRow(ctx, `SELECT row_version FROM `+table+` WHERE `+idCol+` = $1 AND tenant_id = $2`, id, tenantID).Scan(&v)
	return v, err
}
