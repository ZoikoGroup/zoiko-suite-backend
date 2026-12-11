package domain

import "context"

type expectedVersionKey struct{}

// WithExpectedVersion carries the version the caller says it read (the HTTP If-Match value) to the store, which
// compares it with the aggregate's current version under the row lock (BR-13; ZS-API-001 A-08, §10). It travels in
// the context so that the many callers that do not take part in optimistic concurrency (internal flows, replays,
// tests) are unchanged: a store method with no expected version in its context checks nothing.
func WithExpectedVersion(ctx context.Context, version int64) context.Context {
	return context.WithValue(ctx, expectedVersionKey{}, version)
}

// ExpectedVersion returns the version the caller expects, if it supplied one.
func ExpectedVersion(ctx context.Context) (int64, bool) {
	v, ok := ctx.Value(expectedVersionKey{}).(int64)
	return v, ok
}

// CheckExpectedVersion returns ErrStaleVersion when the caller supplied an expected version and it is not current.
func CheckExpectedVersion(ctx context.Context, current int64) error {
	if want, ok := ExpectedVersion(ctx); ok && want != current {
		return ErrStaleVersion
	}
	return nil
}
