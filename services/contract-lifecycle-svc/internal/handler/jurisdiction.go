package handler

import (
	"context"

	"zoiko.io/contract-lifecycle-svc/internal/jurisdictions"
	"zoiko.io/contract-lifecycle-svc/internal/middleware"
)

// WithJurisdictions wires the jurisdiction code check. Without it every code stays NOT_CHECKED.
func (h *Handler) WithJurisdictions(c jurisdictions.Checker) *Handler {
	h.jurisdictions = c
	return h
}

// checkJurisdiction asks jurisdiction-rules-svc about a code before it is recorded. It never refuses the write: an
// unknown or retired code is recorded as such, and an unreachable service leaves it NOT_CHECKED.
func (h *Handler) checkJurisdiction(ctx context.Context, principalID, code string) string {
	return jurisdictions.Check(ctx, h.jurisdictions, middleware.GetTenantID(ctx), principalID, code)
}
