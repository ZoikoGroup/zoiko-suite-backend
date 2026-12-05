package handler_test

// XC-10 / BR-04a: GET /controls/v1/tolerance-policies/resolve. The one
// resolution path other services use for a governed tolerance: only an
// approved policy whose effective date has arrived, for a permitted context,
// with a digest. (The list endpoint returns every version and enforces
// nothing; consumers must not select from it.)

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/financial-control-svc/internal/domain"
)

type resolveCall struct{ tenant, entity, metric, asOf string }

type resolveState struct {
	policy *domain.TolerancePolicy
	asOf   string
	err    error
	calls  []resolveCall
}

func (f *fakeStore) ResolveTolerancePolicy(_ context.Context, tenantID, entity, metric, asOf string) (*domain.TolerancePolicy, string, error) {
	f.res.calls = append(f.res.calls, resolveCall{tenantID, entity, metric, asOf})
	if f.res.err != nil {
		return nil, "", f.res.err
	}
	if f.res.policy == nil {
		return nil, "", domain.ErrToleranceNotResolved
	}
	return f.res.policy, f.res.asOf, nil
}

func approvedPolicy(contexts ...string) *domain.TolerancePolicy {
	by := "checker-1"
	at := time.Date(2026, 11, 20, 9, 30, 15, 0, time.UTC)
	return &domain.TolerancePolicy{
		ToleranceID: "tol-1", TenantID: "11111111-1111-1111-1111-111111111111", LegalEntityID: "e-1",
		Metric: "RECONCILIATION_CANDIDATE_DATE_MATCH", ToleranceVersion: 3, AbsoluteTolerance: "0", PercentageTolerance: "0",
		DateToleranceDays: 3, DateBasis: "CALENDAR", Currency: "EUR", PermittedContexts: contexts,
		EffectiveFrom: "2026-12-01", ApprovedBy: &by, ApprovedAt: &at,
	}
}

const resolveBase = "/controls/v1/tolerance-policies/resolve"

func resolveURL(extra string) string {
	return resolveBase + "?legal_entity_id=e-1&metric=RECONCILIATION_CANDIDATE_DATE_MATCH&context=BANK_RECONCILIATION_MATCHING" + extra
}

func TestResolveTolerance_ReturnsTheApprovedPolicyWithItsDigest(t *testing.T) {
	s := &fakeStore{}
	s.res.policy = approvedPolicy("BANK_RECONCILIATION_MATCHING")
	s.res.asOf = "2026-12-03"
	a := &fakeAuthz{}
	rr := do(newServer(s, a), http.MethodGet, resolveURL("&as_of=2026-12-03"), "", auth)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())

	var got domain.ResolvedTolerance
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, "tol-1", got.ToleranceID)
	assert.Equal(t, 3, got.ToleranceVersion)
	assert.Equal(t, 3, got.DateToleranceDays)
	assert.Equal(t, "CALENDAR", got.DateBasis)
	assert.Equal(t, "BANK_RECONCILIATION_MATCHING", got.Context)
	assert.Equal(t, "2026-12-03", got.AsOf)
	require.NotNil(t, got.ApprovedBy)
	assert.Equal(t, "checker-1", *got.ApprovedBy)
	// The consumer can recompute the digest from the fields it received.
	assert.Equal(t, domain.ResolutionDigest(got.TolerancePolicy, got.Context, got.AsOf), got.PolicyDigest)
	assert.NotEmpty(t, got.PolicyDigest)

	assert.Equal(t, []resolveCall{{"11111111-1111-1111-1111-111111111111", "e-1", "RECONCILIATION_CANDIDATE_DATE_MATCH", "2026-12-03"}}, s.res.calls)
	assert.Equal(t, []string{"FINCTRL_READ"}, a.actions, "reads are authorized on the entity")
	assert.Equal(t, []string{"e-1"}, a.entity)
}

// as_of is optional: the store resolves for its own current date and says which.
func TestResolveTolerance_DefaultsAsOfToTheStoreDate(t *testing.T) {
	s := &fakeStore{}
	s.res.policy = approvedPolicy("BANK_RECONCILIATION_MATCHING")
	s.res.asOf = "2026-12-05"
	rr := do(newServer(s, &fakeAuthz{}), http.MethodGet, resolveURL(""), "", auth)
	require.Equal(t, http.StatusOK, rr.Code)
	var got domain.ResolvedTolerance
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, "2026-12-05", got.AsOf)
	assert.Equal(t, "", s.res.calls[0].asOf, "no as_of asked: the store decides")
}

// The point of the endpoint: a policy that does not permit the context is
// refused, whatever else is true of it. An empty list permits nothing.
func TestResolveTolerance_ContextMustBePermitted(t *testing.T) {
	for name, contexts := range map[string][]string{
		"other context only": {"ADVISORY_CANDIDATE_SEARCH"},
		"empty list":         {},
		"nil list":           nil,
		"wrong case":         {"bank_reconciliation_matching"},
	} {
		t.Run(name, func(t *testing.T) {
			s := &fakeStore{}
			s.res.policy = approvedPolicy(contexts...)
			s.res.asOf = "2026-12-03"
			rr := do(newServer(s, &fakeAuthz{}), http.MethodGet, resolveURL(""), "", auth)
			assert.Equal(t, http.StatusUnprocessableEntity, rr.Code, rr.Body.String())
			assert.Contains(t, rr.Body.String(), "context_not_permitted")
			assert.NotContains(t, rr.Body.String(), "policy_digest", "a refused resolution must not hand out a policy")
		})
	}
}

func TestResolveTolerance_NoApprovedEffectivePolicyIs404(t *testing.T) {
	s := &fakeStore{} // the store finds nothing approved and effective
	rr := do(newServer(s, &fakeAuthz{}), http.MethodGet, resolveURL(""), "", auth)
	assert.Equal(t, http.StatusNotFound, rr.Code)
	assert.Contains(t, rr.Body.String(), "tolerance_not_configured")
}

func TestResolveTolerance_RequestValidation(t *testing.T) {
	cases := map[string]string{
		"no entity":        resolveBase + "?metric=M&context=BANK_RECONCILIATION_MATCHING",
		"no metric":        resolveBase + "?legal_entity_id=e-1&context=BANK_RECONCILIATION_MATCHING",
		"no context":       resolveBase + "?legal_entity_id=e-1&metric=M",
		"empty context":    resolveBase + "?legal_entity_id=e-1&metric=M&context=",
		"lower-case ctx":   resolveBase + "?legal_entity_id=e-1&metric=M&context=bank",
		"context w/ space": resolveBase + "?legal_entity_id=e-1&metric=M&context=BANK%20RECON",
		"as_of not a date": resolveURL("&as_of=2026-02-30"),
		"as_of wrong form": resolveURL("&as_of=03/12/2026"),
		"as_of with time":  resolveURL("&as_of=2026-12-03T00:00:00Z"),
		"repeated metric":  resolveURL("&metric=OTHER"),
		"unknown param":    resolveURL("&bogus=1"),
	}
	for name, url := range cases {
		t.Run(name, func(t *testing.T) {
			s := &fakeStore{}
			s.res.policy = approvedPolicy("BANK_RECONCILIATION_MATCHING")
			a := &fakeAuthz{}
			rr := do(newServer(s, a), http.MethodGet, url, "", auth)
			assert.Equal(t, http.StatusBadRequest, rr.Code, rr.Body.String())
			assert.Empty(t, s.res.calls, "an invalid request must not reach the store")
		})
	}
}

func TestResolveTolerance_FailsClosed(t *testing.T) {
	// No tenant, no principal.
	rr := do(newServer(&fakeStore{}, &fakeAuthz{}), http.MethodGet, resolveURL(""), "", map[string]string{"X-Principal-Id": "alice"})
	assert.Equal(t, http.StatusUnauthorized, rr.Code)
	rr = do(newServer(&fakeStore{}, &fakeAuthz{}), http.MethodGet, resolveURL(""), "", map[string]string{"X-Tenant-Id": auth["X-Tenant-Id"]})
	assert.Equal(t, http.StatusUnauthorized, rr.Code)

	// Denied and authorization down: the store is never asked.
	s := &fakeStore{}
	s.res.policy = approvedPolicy("BANK_RECONCILIATION_MATCHING")
	rr = do(newServer(s, &fakeAuthz{err: domain.ErrAuthorizationDenied}), http.MethodGet, resolveURL(""), "", auth)
	assert.Equal(t, http.StatusForbidden, rr.Code)
	rr = do(newServer(s, &fakeAuthz{err: assert.AnError}), http.MethodGet, resolveURL(""), "", auth)
	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
	assert.Empty(t, s.res.calls)

	// Store down.
	s2 := &fakeStore{}
	s2.res.err = assert.AnError
	rr = do(newServer(s2, &fakeAuthz{}), http.MethodGet, resolveURL(""), "", auth)
	assert.Equal(t, http.StatusServiceUnavailable, rr.Code)
}

// The endpoint is read-only: it never writes, and it is not a way to see
// another tenant's policy (the tenant comes from the verified envelope).
func TestResolveTolerance_UsesTheVerifiedTenant(t *testing.T) {
	s := &fakeStore{}
	s.res.policy = approvedPolicy("BANK_RECONCILIATION_MATCHING")
	s.res.asOf = "2026-12-03"
	rr := do(newServer(s, &fakeAuthz{}), http.MethodGet, resolveURL("&tenant_id=22222222-2222-2222-2222-222222222222"), "", auth)
	assert.Equal(t, http.StatusBadRequest, rr.Code, "a tenant is never a request parameter")
	assert.Empty(t, s.res.calls)
}
