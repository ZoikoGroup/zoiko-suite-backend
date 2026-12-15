package domain

import (
	"context"
	"errors"
)

// BR-13 (remainder), CTO directive D1: a certification binds the protected-field fingerprint of the evidence the
// certifier reviewed (ZS-SVC-E-001 §4). The store recomputes it under the exclusive locks and compares; it never
// trusts a client-computed value as evidence, only as the claim "this is what I reviewed".

var (
	// ErrFingerprintMismatch: the evidence changed (or differs from what was reviewed). Answered 412
	// fingerprint_mismatch; no certificate, no state change, no event.
	ErrFingerprintMismatch = errorString("the evidence changed since it was reviewed; review the new certification preview and certify again")
	// ErrFingerprintRequired: this deployment requires the fingerprint and the request carried none. Answered 428.
	ErrFingerprintRequired = errorString("protected_fingerprint is required to certify; take it from the certification preview")
)

// IsDomainError reports whether err is (or wraps) one of this service's business refusals, as opposed to an
// infrastructure failure. A preview reports the former as blockers and returns the latter as an error.
func IsDomainError(err error) bool {
	var e errorString
	return errors.As(err, &e)
}

type fingerprintKey struct{}

// WithProtectedFingerprint carries the digest the certifier says they reviewed (the request body's
// protected_fingerprint) to the store.
func WithProtectedFingerprint(ctx context.Context, fp string) context.Context {
	return context.WithValue(ctx, fingerprintKey{}, fp)
}

// ProtectedFingerprint returns the digest the caller supplied, if any.
func ProtectedFingerprint(ctx context.Context) (string, bool) {
	v, ok := ctx.Value(fingerprintKey{}).(string)
	return v, ok && v != ""
}

// CertificationPreview is what a reviewer is shown before certifying, computed from one consistent snapshot by the
// same code that certifies. ETag is the run's version at that snapshot (send it as If-Match); ProtectedFingerprint
// is sent back in the certify body. When Eligible is false the evidence cannot be certified as it stands and Blockers
// says why; the fingerprint is then empty, because nothing is certifiable to bind to.
type CertificationPreview struct {
	RunID                string   `json:"run_id"`
	RunVersion           int64    `json:"run_version"`
	Eligible             bool     `json:"eligible"`
	Blockers             []string `json:"blockers,omitempty"`
	ProtectedFingerprint string   `json:"protected_fingerprint,omitempty"`
	FingerprintVersion   int      `json:"fingerprint_version,omitempty"`

	UnresolvedCount          int    `json:"unresolved_count"`
	MatchedLineCount         int    `json:"matched_line_count"`
	BookMatchedCount         int    `json:"book_matched_count"`
	ApprovedItemCount        int    `json:"approved_item_count"`
	ApprovedItemAmount       string `json:"approved_item_amount"`
	BalanceResult            string `json:"balance_result,omitempty"`
	UnexplainedDifference    string `json:"unexplained_difference,omitempty"`
	OpenReconcilingItemCount int    `json:"open_reconciling_item_count"`
}
