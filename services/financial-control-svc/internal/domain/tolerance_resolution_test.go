package domain

// XC-10 / BR-04a: a tolerance policy is resolved for a CONTEXT as of a DATE and
// the answer carries a digest that lets the consumer prove it was not altered
// and keep the evidence ("which approved tolerance did this run use") without
// asking this service again. These tests pin the digest recipe and the context
// rules; the resolution query is tested against Postgres in internal/store.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
	"time"
)

func resolvedFixture() (TolerancePolicy, string, string) {
	by := "checker-1"
	at := time.Date(2026, 11, 20, 9, 30, 15, 123456000, time.UTC)
	return TolerancePolicy{
		ToleranceID: "tol-1", TenantID: "t-1", LegalEntityID: "e-1", Metric: "RECONCILIATION_CANDIDATE_DATE_MATCH",
		ToleranceVersion: 3, AbsoluteTolerance: "0.00", PercentageTolerance: "0", PercentageBase: "",
		DateToleranceDays: 3, DateBasis: "CALENDAR", Currency: "EUR",
		PermittedContexts: []string{"BANK_RECONCILIATION_MATCHING", "ADVISORY_CANDIDATE_SEARCH"},
		EffectiveFrom:     "2026-12-01", ApprovedBy: &by, ApprovedAt: &at,
	}, "BANK_RECONCILIATION_MATCHING", "2026-12-03"
}

// The recipe is part of the contract (bank-reconciliation-svc recomputes it),
// so it is written out here byte for byte: a canonical JSON object with these
// keys in this order, permitted_contexts sorted, approved_at as UTC
// RFC 3339 with nanoseconds.
func TestResolutionDigest_Recipe(t *testing.T) {
	p, ctx, asOf := resolvedFixture()
	canonical := `{"tolerance_id":"tol-1","tenant_id":"t-1","legal_entity_id":"e-1",` +
		`"metric":"RECONCILIATION_CANDIDATE_DATE_MATCH","tolerance_version":3,"absolute_tolerance":"0.00",` +
		`"percentage_tolerance":"0","percentage_base":"","date_tolerance_days":3,"date_basis":"CALENDAR","currency":"EUR",` +
		`"permitted_contexts":["ADVISORY_CANDIDATE_SEARCH","BANK_RECONCILIATION_MATCHING"],"effective_from":"2026-12-01",` +
		`"approved_by":"checker-1","approved_at":"2026-11-20T09:30:15.123456Z","context":"BANK_RECONCILIATION_MATCHING","as_of":"2026-12-03"}`
	sum := sha256.Sum256([]byte(canonical))
	want := hex.EncodeToString(sum[:])
	if got := ResolutionDigest(p, ctx, asOf); got != want {
		t.Fatalf("digest %s, want %s (recipe drifted)", got, want)
	}
}

func TestResolutionDigest_ChangesWithEveryField_NotWithContextOrder(t *testing.T) {
	p, ctx, asOf := resolvedFixture()
	base := ResolutionDigest(p, ctx, asOf)
	if len(base) != 64 {
		t.Fatalf("digest %q is not hex sha256", base)
	}
	mutate := map[string]func(*TolerancePolicy, *string, *string){
		"tolerance days":    func(p *TolerancePolicy, _, _ *string) { p.DateToleranceDays = 4 },
		"version":           func(p *TolerancePolicy, _, _ *string) { p.ToleranceVersion = 4 },
		"metric":            func(p *TolerancePolicy, _, _ *string) { p.Metric = "OTHER" },
		"entity":            func(p *TolerancePolicy, _, _ *string) { p.LegalEntityID = "e-2" },
		"tenant":            func(p *TolerancePolicy, _, _ *string) { p.TenantID = "t-2" },
		"absolute":          func(p *TolerancePolicy, _, _ *string) { p.AbsoluteTolerance = "0.01" },
		"percentage":        func(p *TolerancePolicy, _, _ *string) { p.PercentageTolerance = "1" },
		"basis":             func(p *TolerancePolicy, _, _ *string) { p.DateBasis = "BUSINESS" },
		"currency":          func(p *TolerancePolicy, _, _ *string) { p.Currency = "USD" },
		"effective from":    func(p *TolerancePolicy, _, _ *string) { p.EffectiveFrom = "2026-12-02" },
		"approver":          func(p *TolerancePolicy, _, _ *string) { x := "someone-else"; p.ApprovedBy = &x },
		"approval time":     func(p *TolerancePolicy, _, _ *string) { x := p.ApprovedAt.Add(time.Nanosecond); p.ApprovedAt = &x },
		"permitted added":   func(p *TolerancePolicy, _, _ *string) { p.PermittedContexts = append(p.PermittedContexts, "EXTRA") },
		"permitted removed": func(p *TolerancePolicy, _, _ *string) { p.PermittedContexts = p.PermittedContexts[:1] },
		"context":           func(_ *TolerancePolicy, c, _ *string) { *c = "ADVISORY_CANDIDATE_SEARCH" },
		"as of":             func(_ *TolerancePolicy, _, a *string) { *a = "2026-12-04" },
	}
	for name, m := range mutate {
		q, c, a := p, ctx, asOf
		q.PermittedContexts = append([]string(nil), p.PermittedContexts...)
		m(&q, &c, &a)
		if ResolutionDigest(q, c, a) == base {
			t.Errorf("changing %s must change the digest", name)
		}
	}
	// The order permitted contexts are stored in is not part of the policy.
	q := p
	q.PermittedContexts = []string{"ADVISORY_CANDIDATE_SEARCH", "BANK_RECONCILIATION_MATCHING"}
	if ResolutionDigest(q, ctx, asOf) != base {
		t.Error("the order of permitted_contexts must not change the digest")
	}
	// The same policy in another time zone is the same instant.
	zone := time.FixedZone("IST", 5*3600+1800)
	at := p.ApprovedAt.In(zone)
	q = p
	q.ApprovedAt = &at
	if ResolutionDigest(q, ctx, asOf) != base {
		t.Error("approved_at is an instant: its time zone must not change the digest")
	}
}

// A policy with no approver can never be resolved, so it has no digest.
func TestResolutionDigest_UnapprovedHasNone(t *testing.T) {
	p, ctx, asOf := resolvedFixture()
	p.ApprovedBy, p.ApprovedAt = nil, nil
	if got := ResolutionDigest(p, ctx, asOf); got != "" {
		t.Fatalf("an unapproved policy must not produce a digest, got %q", got)
	}
}

// A context is only ever permitted by an exact, explicit entry: an empty list
// permits nothing (decision 2026-12-03: refuse), and there is no wildcard or
// case folding.
func TestPermitsContext(t *testing.T) {
	cases := []struct {
		name      string
		contexts  []string
		ask       string
		permitted bool
	}{
		{"listed", []string{"A_B", "BANK_RECONCILIATION_MATCHING"}, "BANK_RECONCILIATION_MATCHING", true},
		{"not listed", []string{"A_B"}, "BANK_RECONCILIATION_MATCHING", false},
		{"empty list permits nothing", nil, "BANK_RECONCILIATION_MATCHING", false},
		{"empty slice permits nothing", []string{}, "BANK_RECONCILIATION_MATCHING", false},
		{"case differs", []string{"bank_reconciliation_matching"}, "BANK_RECONCILIATION_MATCHING", false},
		{"wildcard is not special", []string{"*"}, "BANK_RECONCILIATION_MATCHING", false},
		{"prefix is not a match", []string{"BANK_RECONCILIATION_MATCHING_X"}, "BANK_RECONCILIATION_MATCHING", false},
		{"asking for nothing", []string{""}, "", false},
	}
	for _, c := range cases {
		if got := (TolerancePolicy{PermittedContexts: c.contexts}).PermitsContext(c.ask); got != c.permitted {
			t.Errorf("%s: PermitsContext(%q) = %v, want %v", c.name, c.ask, got, c.permitted)
		}
	}
}

func TestValidateToleranceContext(t *testing.T) {
	for _, ok := range []string{"BANK_RECONCILIATION_MATCHING", "ABC", "A1_B2", "A" + string(make([]byte, 0)) + "BC"} {
		if err := ValidateToleranceContext(ok); err != nil {
			t.Errorf("%q should be valid: %v", ok, err)
		}
	}
	long := make([]byte, 65)
	for i := range long {
		long[i] = 'A'
	}
	for _, bad := range []string{"", "ab", "lower_case", "HAS SPACE", "HAS-DASH", "1STARTS_WITH_DIGIT", "_LEADING", string(long), "WITH\nNEWLINE"} {
		if err := ValidateToleranceContext(bad); err == nil || !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%q must be refused as an invalid argument, got %v", bad, err)
		}
	}
}

func TestNewResolvedTolerance_CarriesContextAsOfAndDigest(t *testing.T) {
	p, ctx, asOf := resolvedFixture()
	r := NewResolvedTolerance(p, ctx, asOf)
	if r.Context != ctx || r.AsOf != asOf || r.ToleranceID != "tol-1" || r.PolicyDigest != ResolutionDigest(p, ctx, asOf) {
		t.Fatalf("got %+v", r)
	}
}

// A context that could never match a request is refused when the policy is
// created, not discovered when a run cannot pin it: every permitted context
// must itself be a valid context name, without duplicates. No contexts at all
// is allowed (the policy is then simply not resolvable for any context).
func TestCreateTolerancePolicy_ValidatesPermittedContexts(t *testing.T) {
	base := func(contexts ...string) *CreateTolerancePolicyRequest {
		return &CreateTolerancePolicyRequest{LegalEntityID: "e-1", Metric: "M", AbsoluteTolerance: "0", PercentageTolerance: "0",
			Currency: "EUR", Rationale: "r", EffectiveFrom: "2026-01-01", PermittedContexts: contexts}
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("no contexts must stay valid: %v", err)
	}
	if err := base("BANK_RECONCILIATION_MATCHING", "ADVISORY_CANDIDATE_SEARCH").Validate(); err != nil {
		t.Fatalf("valid contexts refused: %v", err)
	}
	for name, ctxs := range map[string][]string{
		"lower case": {"bank_reconciliation_matching"},
		"empty":      {""},
		"duplicate":  {"BANK_RECONCILIATION_MATCHING", "BANK_RECONCILIATION_MATCHING"},
		"has space":  {"BANK RECONCILIATION"},
	} {
		if err := base(ctxs...).Validate(); err == nil || !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: %v must be refused as an invalid argument, got %v", name, ctxs, err)
		}
	}
}
