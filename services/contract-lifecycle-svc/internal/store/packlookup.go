package store

import (
	"context"

	"zoiko.io/contract-lifecycle-svc/internal/packregistry"
)

type packLookupKey struct{}

// WithPackLookup carries the result of the jurisdiction-rules-svc pack lookup the handler made down to
// CertifyIPReviewPackConstraint, which records it. A context without one certifies with pack_lookup_status NOT_CHECKED,
// and an IP review policy is not approved against a constraint that was never looked up (directive S10, L8).
func WithPackLookup(ctx context.Context, r packregistry.Result) context.Context {
	return context.WithValue(ctx, packLookupKey{}, r)
}

func packLookupFrom(ctx context.Context) (packregistry.Result, bool) {
	r, ok := ctx.Value(packLookupKey{}).(packregistry.Result)
	return r, ok
}

// PackLookupOf exposes the lookup carried by ctx (for handler tests and diagnostics).
func PackLookupOf(ctx context.Context) (packregistry.Result, bool) { return packLookupFrom(ctx) }
