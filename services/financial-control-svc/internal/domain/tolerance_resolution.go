package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"time"
)

// XC-10 / BR-04a: resolving a governed tolerance for a context.
//
// ListTolerancePolicies returns every version and enforces nothing, so a
// consumer that selects from it (reconciliation-intelligence-svc did, XC-07)
// can apply a pending or future-dated policy. Resolution is the one path that
// is safe to consume: only an APPROVED policy whose effective date has arrived,
// only for a context the policy explicitly permits, with a digest of exactly
// what was resolved so the consumer can keep the evidence and later prove which
// approved tolerance it used without asking this service again.

var (
	// ErrToleranceNotResolved: no approved policy whose effective date has
	// arrived exists for the entity and metric.
	ErrToleranceNotResolved = errorString("no approved, effective tolerance policy exists for this legal entity and metric")
	// ErrContextNotPermitted: the policy in effect does not list the context.
	// An empty list permits nothing: contexts are explicit, never a default.
	ErrContextNotPermitted = errorString("the tolerance policy in effect does not permit this context")
)

var toleranceContextRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,63}$`)

// ValidateToleranceContext: a context is a short upper-case name
// (BANK_RECONCILIATION_MATCHING). Strict on purpose: a typo must be refused
// where it is written, not discovered when nothing can match it.
func ValidateToleranceContext(s string) error {
	if !toleranceContextRe.MatchString(s) {
		return fmt.Errorf("%w: context must be 3 to 64 characters: upper-case letters, digits and underscores, starting with a letter", ErrInvalidArgument)
	}
	return nil
}

// PermitsContext reports whether the policy explicitly lists context. Exact,
// case-sensitive, no wildcard, and an empty list permits nothing.
func (t TolerancePolicy) PermitsContext(context string) bool {
	if context == "" {
		return false
	}
	for _, c := range t.PermittedContexts {
		if c == context {
			return true
		}
	}
	return false
}

// ResolvedTolerance is a policy resolved for a context as of a date, with the
// digest of that resolution. Its JSON is the policy's own fields flattened,
// plus context, as_of and policy_digest.
type ResolvedTolerance struct {
	TolerancePolicy
	Context      string `json:"context"`
	AsOf         string `json:"as_of"`
	PolicyDigest string `json:"policy_digest"`
}

// NewResolvedTolerance wraps p with the context, the date it was resolved for
// and the digest.
func NewResolvedTolerance(p TolerancePolicy, context, asOf string) ResolvedTolerance {
	return ResolvedTolerance{TolerancePolicy: p, Context: context, AsOf: asOf, PolicyDigest: ResolutionDigest(p, context, asOf)}
}

// resolutionDigestInput is the digest's canonical content. Field order is the
// recipe: encoding/json writes struct fields in declaration order. The
// consumer (bank-reconciliation-svc) recomputes this byte for byte, so this
// struct is part of the contract; the test TestResolutionDigest_Recipe writes
// the exact bytes out.
type resolutionDigestInput struct {
	ToleranceID         string   `json:"tolerance_id"`
	TenantID            string   `json:"tenant_id"`
	LegalEntityID       string   `json:"legal_entity_id"`
	Metric              string   `json:"metric"`
	ToleranceVersion    int      `json:"tolerance_version"`
	AbsoluteTolerance   string   `json:"absolute_tolerance"`
	PercentageTolerance string   `json:"percentage_tolerance"`
	PercentageBase      string   `json:"percentage_base"`
	DateToleranceDays   int      `json:"date_tolerance_days"`
	DateBasis           string   `json:"date_basis"`
	Currency            string   `json:"currency"`
	PermittedContexts   []string `json:"permitted_contexts"`
	EffectiveFrom       string   `json:"effective_from"`
	ApprovedBy          string   `json:"approved_by"`
	ApprovedAt          string   `json:"approved_at"`
	Context             string   `json:"context"`
	AsOf                string   `json:"as_of"`
}

// ResolutionDigest is the lower-case hex SHA-256 of the policy as approved and
// of what it was resolved for. permitted_contexts is sorted (its stored order
// is not part of the policy); approved_at is an instant, written as UTC RFC
// 3339 with nanoseconds so the time zone it is rendered in does not matter.
// An unapproved policy has no digest: it can never be resolved.
func ResolutionDigest(p TolerancePolicy, context, asOf string) string {
	if p.ApprovedBy == nil || p.ApprovedAt == nil {
		return ""
	}
	contexts := append([]string{}, p.PermittedContexts...)
	sort.Strings(contexts)
	in := resolutionDigestInput{
		ToleranceID: p.ToleranceID, TenantID: p.TenantID, LegalEntityID: p.LegalEntityID, Metric: p.Metric,
		ToleranceVersion: p.ToleranceVersion, AbsoluteTolerance: p.AbsoluteTolerance, PercentageTolerance: p.PercentageTolerance,
		PercentageBase: p.PercentageBase, DateToleranceDays: p.DateToleranceDays, DateBasis: p.DateBasis, Currency: p.Currency,
		PermittedContexts: contexts, EffectiveFrom: p.EffectiveFrom, ApprovedBy: *p.ApprovedBy,
		ApprovedAt: p.ApprovedAt.UTC().Format(time.RFC3339Nano), Context: context, AsOf: asOf,
	}
	b, err := json.Marshal(in)
	if err != nil {
		return "" // unreachable: every field is a string, an int or a slice of strings
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// validatePermittedContexts: each must be a valid context name, no duplicates.
// No contexts at all is allowed: the policy is then not resolvable for any.
func validatePermittedContexts(contexts []string) error {
	seen := map[string]bool{}
	for _, c := range contexts {
		if err := ValidateToleranceContext(c); err != nil {
			return err
		}
		if seen[c] {
			return fmt.Errorf("%w: permitted context %q is listed twice", ErrInvalidArgument, c)
		}
		seen[c] = true
	}
	return nil
}
