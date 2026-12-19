package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

type expectedVersionKey struct{}

// WithExpectedVersion makes the next write command check, under the row lock, that the obligation's row_version is
// v before changing anything; a mismatch fails with domain.VersionConflict. Without it the command behaves as before.
func WithExpectedVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, v)
}

// ExpectedVersionFrom returns the expected row_version attached by WithExpectedVersion.
func ExpectedVersionFrom(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedVersionKey{}).(int64)
	return v, ok
}

// checkVersion refuses a stale write: called on the locked row, before any change.
func checkVersion(ctx context.Context, o *domain.Obligation) error {
	if exp, ok := ExpectedVersionFrom(ctx); ok && exp != o.RowVersion {
		return domain.VersionConflict{Current: o.RowVersion}
	}
	return nil
}

// execUpdate runs an UPDATE of the obligations row and reads back the row_version the trigger assigned into o.
func execUpdate(ctx context.Context, tx pgx.Tx, o *domain.Obligation, sql string, args ...any) error {
	if err := tx.QueryRow(ctx, sql+" RETURNING row_version", args...).Scan(&o.RowVersion); err != nil {
		return err
	}
	o.SettleOverlay()
	return nil
}
