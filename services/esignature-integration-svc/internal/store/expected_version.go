package store

import (
	"context"

	"zoiko.io/esignature-integration-svc/internal/domain"
)

type expectedVersionKey struct{}

// WithExpectedVersion records the caller's optional expected_version on the context.
// The store compares it with the aggregate's row_version inside the same transaction,
// under the row lock, before changing anything. Carrying it on the context keeps the
// store interfaces unchanged; a context without it means "no check".
func WithExpectedVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, v)
}

// ExpectedVersion returns the expected row_version and whether the caller supplied one.
func ExpectedVersion(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedVersionKey{}).(int64)
	return v, ok
}

// checkExpectedVersion returns a *domain.VersionConflictError when the caller supplied
// an expected version that differs from current. Absent means no check.
func checkExpectedVersion(ctx context.Context, current int64) error {
	exp, ok := ExpectedVersion(ctx)
	if !ok || exp == current {
		return nil
	}
	return &domain.VersionConflictError{Expected: exp, Current: current}
}
