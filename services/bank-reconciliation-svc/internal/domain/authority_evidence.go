package domain

import (
	"context"
	"sort"
	"strings"
	"time"
)

// BR-17j (CTO directive D1): a certification records the authority it was issued under, not just who clicked.
// ZS-IAM-001 §8.2/§20 require a material decision's evidence (decision id, policy set version, matched grants,
// obligations, reason codes, expiry) to be persisted and reconstructable; the Reconciliation Control Framework's
// ControlCertification adds the certifier's authority snapshot and the segregation-of-duties outcome.

var (
	// ErrCertificateAuthorityNotFound: the run has no certificate, or it predates BR-17j (never back-filled).
	ErrCertificateAuthorityNotFound = errorString("no authority evidence is recorded for this run's certificate")
	// ErrAuthorityDecisionExpired: the authorization decision the certification relied on has lapsed by the time
	// the certificate would be written. Authority is revalidated at execution, never assumed from earlier.
	ErrAuthorityDecisionExpired = errorString("the authorization decision for this certification has expired; authorize again")
	// ErrUnmetObligation: the policy decision carries an obligation this service cannot satisfy. A PEP never
	// downgrades an obligation (ZS-IAM-001), so the action is refused.
	ErrUnmetObligation = errorString("the authorization decision carries an obligation this service cannot satisfy")
)

// AuthorityDecision is the PDP's decision for the certify action, as returned by authorization-svc.
type AuthorityDecision struct {
	DecisionID       string     `json:"decision_id"`
	DecisionBasis    string     `json:"decision_basis,omitempty"`
	PolicySetVersion string     `json:"policy_set_version,omitempty"`
	Obligations      []string   `json:"obligations"`
	ReasonCodes      []string   `json:"reason_codes"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	DecidedAt        time.Time  `json:"decided_at"`
}

// CertificateAuthorityEvidence is the stored, append-only record of the authority and independence a certificate
// was issued under.
type CertificateAuthorityEvidence struct {
	CertificateID    string             `json:"certificate_id"`
	RunID            string             `json:"run_id"`
	Certifier        string             `json:"certifier"`
	RunVersion       int64              `json:"run_version"`
	Decision         *AuthorityDecision `json:"authority_decision,omitempty"`
	DecisionCaptured bool               `json:"decision_captured"`
	SoDResult        string             `json:"sod_result"`
	PreparersChecked []string           `json:"preparers_checked"`
	CertifiedAt      time.Time          `json:"certified_at"`
	// PeriodAuthorizationRef is the fresh close-service grant a governed successor was certified under (D3.2).
	PeriodAuthorizationRef *string `json:"period_authorization_ref,omitempty"`
}

// knownObligation reports whether this service understands (and so honours or safely ignores) an obligation.
// REQUIRE_INDEPENDENT_REVIEW is satisfied by the certifier-independence rule that always runs; REQUIRE_RECENT_AUTHN
// is enforced by the PDP itself (a stale session is STEP_UP, not GRANTED); the rest are evidence tags and notices
// that this service records verbatim.
func knownObligation(o string) bool {
	switch o {
	case "REQUIRE_INDEPENDENT_REVIEW", "REQUIRE_RECENT_AUTHN", "ENTITY_DORMANT_REVIEW", "RECORD_HIGH_RISK_EVIDENCE":
		return true
	}
	return strings.HasPrefix(o, "COMPENSATING_CONTROL:") || strings.HasPrefix(o, "EVIDENCE_TAG:")
}

// CheckObligations fails closed on any obligation this service does not understand.
func (d *AuthorityDecision) CheckObligations() error {
	for _, o := range d.Obligations {
		if !knownObligation(o) {
			return ErrUnmetObligation
		}
	}
	return nil
}

// CheckLive refuses a decision that has expired at instant now.
func (d *AuthorityDecision) CheckLive(now time.Time) error {
	if d.ExpiresAt != nil && !now.Before(*d.ExpiresAt) {
		return ErrAuthorityDecisionExpired
	}
	return nil
}

// SortedUnique returns a sorted, de-duplicated copy of ids (the preparer set as recorded).
func SortedUnique(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

type authorityKey struct{}

// WithAuthorityDecision carries the PDP decision for the certify action to the store.
func WithAuthorityDecision(ctx context.Context, d AuthorityDecision) context.Context {
	return context.WithValue(ctx, authorityKey{}, d)
}

// AuthorityDecisionFrom returns the decision the handler captured, if any.
func AuthorityDecisionFrom(ctx context.Context) (AuthorityDecision, bool) {
	d, ok := ctx.Value(authorityKey{}).(AuthorityDecision)
	return d, ok
}
