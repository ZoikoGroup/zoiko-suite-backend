package middleware

import "context"

type correlationCtxKey struct{}

// WithCorrelationID carries the caller's correlation id (X-Correlation-ID) to the store, so an event written in the
// same transaction as a change names the request that caused it (tracker PC-03). Carried like the tenant, so the
// store's method signatures do not each grow a parameter.
func WithCorrelationID(ctx context.Context, correlationID string) context.Context {
	return context.WithValue(ctx, correlationCtxKey{}, correlationID)
}

// CorrelationIDFromContext returns the correlation id set by WithCorrelationID, or "" (the envelope then carries none).
func CorrelationIDFromContext(ctx context.Context) string {
	v, _ := ctx.Value(correlationCtxKey{}).(string)
	return v
}
