package handler

import (
	"context"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

// ObligationReader reads the obligation position of a set of contracts from
// obligation-tracking-svc.
type ObligationReader interface {
	Rollup(ctx context.Context, tenantID, principalID string, contractIDs []string) (map[string]domain.ObligationRollup, error)
}

// WithObligations wires the delivery axis of the commercial register.
func (h *Handler) WithObligations(o ObligationReader) *Handler {
	h.obligations = o
	return h
}
