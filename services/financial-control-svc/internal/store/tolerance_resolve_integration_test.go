//go:build integration

// XC-10 / BR-04a: the tolerance resolution query against real Postgres. Only an
// approved policy whose effective date has arrived resolves; the latest
// effective date governs (then the version); a pending or future-dated version
// never does; the answer is scoped to tenant, entity and metric.
package store_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"zoiko.io/financial-control-svc/internal/domain"
)

const resolveMetric = "RECONCILIATION_CANDIDATE_DATE_MATCH"

func newTol(t *testing.T, tenant, entity, metric, effective string, days int, approve bool, contexts ...string) *domain.TolerancePolicy {
	t.Helper()
	p, err := testStore.CreateTolerancePolicy(ctx, tenant, "maker", domain.CreateTolerancePolicyRequest{
		LegalEntityID: entity, Metric: metric, AbsoluteTolerance: "0", Currency: "EUR", Rationale: "date tolerance",
		DateToleranceDays: days, DateBasis: "CALENDAR", EffectiveFrom: effective, PermittedContexts: contexts})
	require.NoError(t, err)
	if approve {
		p, err = testStore.ApproveTolerancePolicy(ctx, tenant, entity, p.ToleranceID, "checker")
		require.NoError(t, err)
	}
	return p
}

func resolve(t *testing.T, tenant, entity, metric, asOf string) (*domain.TolerancePolicy, string, error) {
	t.Helper()
	return testStore.ResolveTolerancePolicy(ctx, tenant, entity, metric, asOf)
}

// A pending policy is never resolved, however recent: an unapproved (possibly
// widened) tolerance must not govern anything (XC-07's defect, closed here).
func TestResolveTolerance_PendingIsNeverResolved(t *testing.T) {
	tenant, entity := uuid.NewString(), uuid.NewString()
	newTol(t, tenant, entity, resolveMetric, "2026-01-01", 2, true, "BANK_RECONCILIATION_MATCHING")
	pending := newTol(t, tenant, entity, resolveMetric, "2026-02-01", 30, false, "BANK_RECONCILIATION_MATCHING")
	require.Nil(t, pending.ApprovedBy)

	p, _, err := resolve(t, tenant, entity, resolveMetric, "2026-06-01")
	require.NoError(t, err)
	assert.Equal(t, 1, p.ToleranceVersion, "the higher PENDING version must not be resolved")
	assert.Equal(t, 2, p.DateToleranceDays)

	_, err = testStore.ApproveTolerancePolicy(ctx, tenant, entity, pending.ToleranceID, "checker")
	require.NoError(t, err)
	p, _, err = resolve(t, tenant, entity, resolveMetric, "2026-06-01")
	require.NoError(t, err)
	assert.Equal(t, 2, p.ToleranceVersion, "once approved it governs from its effective date")
	assert.Equal(t, 30, p.DateToleranceDays)
}

// Only versions whose effective date has arrived resolve; as_of selects the
// answer for a past or future date.
func TestResolveTolerance_EffectiveDateGoverns(t *testing.T) {
	tenant, entity := uuid.NewString(), uuid.NewString()
	newTol(t, tenant, entity, resolveMetric, "2026-01-01", 1, true, "C_ONE")
	newTol(t, tenant, entity, resolveMetric, "2026-06-01", 5, true, "C_ONE")

	for asOf, wantDays := range map[string]int{"2026-01-01": 1, "2026-05-31": 1, "2026-06-01": 5, "2026-12-31": 5} {
		p, gotAsOf, err := resolve(t, tenant, entity, resolveMetric, asOf)
		require.NoError(t, err, asOf)
		assert.Equal(t, wantDays, p.DateToleranceDays, "as of %s", asOf)
		assert.Equal(t, asOf, gotAsOf)
	}
	_, _, err := resolve(t, tenant, entity, resolveMetric, "2025-12-31")
	assert.ErrorIs(t, err, domain.ErrToleranceNotResolved, "before the first effective date nothing resolves")

	// A version approved today but effective tomorrow does not resolve today.
	// "Today" is the database's date (its time zone is not necessarily UTC).
	var dbToday, tomorrow string
	require.NoError(t, testPool.QueryRow(ctx, `SELECT to_char(CURRENT_DATE, 'YYYY-MM-DD'), to_char(CURRENT_DATE + 1, 'YYYY-MM-DD')`).Scan(&dbToday, &tomorrow))
	newTol(t, tenant, entity, resolveMetric, tomorrow, 9, true, "C_ONE")
	p, today, err := resolve(t, tenant, entity, resolveMetric, "")
	require.NoError(t, err)
	assert.Equal(t, 5, p.DateToleranceDays, "a future-dated version must not resolve early")
	assert.Equal(t, dbToday, today, "no as_of: the store's own current date, reported back")
	p, _, err = resolve(t, tenant, entity, resolveMetric, tomorrow)
	require.NoError(t, err)
	assert.Equal(t, 9, p.DateToleranceDays)
}

// The latest EFFECTIVE DATE governs, then the version: a later-numbered
// version dated earlier does not displace the one in effect (DATA-07's rule).
func TestResolveTolerance_LatestEffectiveDateThenVersion(t *testing.T) {
	tenant, entity := uuid.NewString(), uuid.NewString()
	newTol(t, tenant, entity, resolveMetric, "2026-06-01", 5, true, "C_ONE")
	backdated, err := testStore.CreateTolerancePolicy(ctx, tenant, "maker", domain.CreateTolerancePolicyRequest{
		LegalEntityID: entity, Metric: resolveMetric, AbsoluteTolerance: "0", Currency: "EUR", Rationale: "backdated",
		DateToleranceDays: 20, DateBasis: "CALENDAR", EffectiveFrom: "2026-03-01", PermittedContexts: []string{"C_ONE"}})
	if err != nil {
		t.Skipf("this service refuses backdated versions at creation (%v): the ordering rule is then unreachable", err)
	}
	_, err = testStore.ApproveTolerancePolicy(ctx, tenant, entity, backdated.ToleranceID, "checker")
	require.NoError(t, err)
	p, _, err := resolve(t, tenant, entity, resolveMetric, "2026-07-01")
	require.NoError(t, err)
	assert.Equal(t, 5, p.DateToleranceDays, "version 2 is dated earlier than version 1: version 1 stays in effect")
}

func TestResolveTolerance_ScopedToTenantEntityAndMetric(t *testing.T) {
	tenant, entity := uuid.NewString(), uuid.NewString()
	newTol(t, tenant, entity, resolveMetric, "2026-01-01", 3, true, "C_ONE")

	_, _, err := resolve(t, uuid.NewString(), entity, resolveMetric, "2026-06-01")
	assert.ErrorIs(t, err, domain.ErrToleranceNotResolved, "another tenant")
	_, _, err = resolve(t, tenant, uuid.NewString(), resolveMetric, "2026-06-01")
	assert.ErrorIs(t, err, domain.ErrToleranceNotResolved, "another legal entity")
	_, _, err = resolve(t, tenant, entity, "SOME_OTHER_METRIC", "2026-06-01")
	assert.ErrorIs(t, err, domain.ErrToleranceNotResolved, "another metric")
}

// The answer carries the provenance a consumer must keep: the policy id and
// version, the approver and time, the effective date and the permitted
// contexts, exactly as approved.
func TestResolveTolerance_CarriesFullProvenance(t *testing.T) {
	tenant, entity := uuid.NewString(), uuid.NewString()
	created := newTol(t, tenant, entity, resolveMetric, "2026-01-01", 3, true, "BANK_RECONCILIATION_MATCHING", "ADVISORY_CANDIDATE_SEARCH")
	p, asOf, err := resolve(t, tenant, entity, resolveMetric, "2026-06-01")
	require.NoError(t, err)
	assert.Equal(t, created.ToleranceID, p.ToleranceID)
	assert.Equal(t, entity, p.LegalEntityID)
	assert.Equal(t, tenant, p.TenantID)
	assert.Equal(t, 1, p.ToleranceVersion)
	assert.Equal(t, "CALENDAR", p.DateBasis)
	assert.Equal(t, "2026-01-01", p.EffectiveFrom)
	require.NotNil(t, p.ApprovedBy)
	assert.Equal(t, "checker", *p.ApprovedBy)
	require.NotNil(t, p.ApprovedAt)
	assert.ElementsMatch(t, []string{"BANK_RECONCILIATION_MATCHING", "ADVISORY_CANDIDATE_SEARCH"}, p.PermittedContexts)
	assert.Equal(t, "2026-06-01", asOf)
	assert.NotEmpty(t, domain.ResolutionDigest(*p, "BANK_RECONCILIATION_MATCHING", asOf))
}

// Resolution is a read: it changes nothing.
func TestResolveTolerance_ChangesNothing(t *testing.T) {
	tenant, entity := uuid.NewString(), uuid.NewString()
	newTol(t, tenant, entity, resolveMetric, "2026-01-01", 3, true, "C_ONE")
	var before, after string
	q := `SELECT md5(string_agg(tolerance_id::text || tolerance_version::text || COALESCE(approved_by, ''), ',' ORDER BY tolerance_id)) FROM tolerance_policies`
	require.NoError(t, testPool.QueryRow(ctx, q).Scan(&before))
	for i := 0; i < 3; i++ {
		_, _, err := resolve(t, tenant, entity, resolveMetric, "2026-06-01")
		require.NoError(t, err)
	}
	require.NoError(t, testPool.QueryRow(ctx, q).Scan(&after))
	assert.Equal(t, before, after)
}
