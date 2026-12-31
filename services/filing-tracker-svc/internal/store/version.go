package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	"zoiko.io/filing-tracker-svc/internal/domain"
)

type expectedVersionKey struct{}

// WithExpectedVersion carries the caller's optional expected_version to the store. The store compares it with the
// aggregate's row_version inside the transaction, under the row lock, before changing anything. A context without
// it (or with n < 1) leaves every command behaving as before.
func WithExpectedVersion(ctx context.Context, n int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, n)
}

// checkExpectedVersion returns a *domain.VersionConflictError when the context carries an expected version that is
// not the current row_version.
func checkExpectedVersion(ctx context.Context, current int64) error {
	n, ok := ctx.Value(expectedVersionKey{}).(int64)
	if !ok || n == current {
		return nil
	}
	return &domain.VersionConflictError{Expected: n, Current: current}
}

// lockFilingVersion locks the filing requirement row, then compares the context's expected version (if any) with
// the row's row_version. It returns the current row_version.
func lockFilingVersion(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
	var v int64
	if err := tx.QueryRow(ctx, `SELECT row_version FROM filing_requirements WHERE filing_id = $1 FOR UPDATE`, id).Scan(&v); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, domain.ErrRequirementNotFound
		}
		return 0, err
	}
	return v, checkExpectedVersion(ctx, v)
}

// ExpectedVersionFrom returns the expected version the context carries, for tests and diagnostics.
func ExpectedVersionFrom(ctx context.Context) (int64, bool) {
	n, ok := ctx.Value(expectedVersionKey{}).(int64)
	return n, ok
}
