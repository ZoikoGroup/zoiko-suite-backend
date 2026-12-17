package store

import (
	"context"

	"zoiko.io/corporate-actions-svc/internal/domain"
)

type expectedVersionKey struct{}

// WithExpectedVersion carries the caller's optional expected_version to the store call. The store compares it with
// the row's row_version inside the transaction, under the row lock, before it changes anything. A context without
// one means the caller did not ask for the check.
func WithExpectedVersion(ctx context.Context, v int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, v)
}

// ExpectedVersion returns the expected_version the caller sent, if any.
func ExpectedVersion(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedVersionKey{}).(int64)
	return v, ok
}

// CheckExpectedVersion returns a *domain.VersionConflict when the caller sent an expected_version that is not the
// row's current row_version, and nil when it matches or none was sent.
func CheckExpectedVersion(ctx context.Context, current int64) error {
	if want, ok := ExpectedVersion(ctx); ok && want != current {
		return &domain.VersionConflict{Expected: want, Current: current}
	}
	return nil
}
