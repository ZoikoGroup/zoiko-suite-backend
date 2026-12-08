//go:build integration

package store_test

// BR-04a against real Postgres: rule versioning, approval, digest
// verification, and pinning a run to the rules (and the governed tolerance)
// that govern it. The matching engine does not exist yet (BR-04b): nothing
// here decides that two records match.

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
	"zoiko.io/bank-reconciliation-svc/internal/store"
	"zoiko.io/bank-reconciliation-svc/internal/tolerance"
)

// fakeResolver answers as financial-control-svc would, unless fn says otherwise.
type fakeResolver struct {
	calls atomic.Int64
	mu    sync.Mutex
	last  tolerance.Query
	fn    func(q tolerance.Query) (*domain.PinnedTolerance, error)
}

func goodTolerance(q tolerance.Query) *domain.PinnedTolerance {
	p := domain.PinnedTolerance{
		PolicyID: "33333333-3333-3333-3333-333333333333", TenantID: q.TenantID, LegalEntityID: q.LegalEntityID,
		Metric: q.Metric, PolicyVersion: 2, AbsoluteTolerance: "0", PercentageTolerance: "0",
		PercentageBase: "TRANSACTION_AMOUNT", DateToleranceDays: 3, DateBasis: "CALENDAR", Currency: "USD",
		PermittedContexts: []string{q.Context}, EffectiveFrom: "2026-01-01", ApprovedBy: "tol-approver",
		ApprovedAt: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC), Context: q.Context, AsOf: q.AsOf,
	}
	p.PolicyDigest = p.ComputeDigest()
	return &p
}

func (f *fakeResolver) Resolve(_ context.Context, q tolerance.Query) (*domain.PinnedTolerance, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.last = q
	f.mu.Unlock()
	if f.fn != nil {
		return f.fn(q)
	}
	return goodTolerance(q), nil
}

const engineID = "engine-svc"

func ruleStore(res tolerance.Resolver) *store.PgStore {
	return store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"), store.WithToleranceResolver(res), store.WithEngineIdentity(engineID))
}

type rfx struct {
	t              *testing.T
	st             *store.PgStore
	res            *fakeResolver
	tenant, entity string
	ctx            context.Context
}

func newRFX(t *testing.T) *rfx {
	res := &fakeResolver{}
	tenant := newTenant()
	return &rfx{t: t, st: ruleStore(res), res: res, tenant: tenant, entity: newLE(), ctx: svcmiddleware.WithTenant(context.Background(), tenant)}
}

func mustRules(t *testing.T, doc string) domain.MatchingRules {
	t.Helper()
	r, err := domain.ParseMatchingRules([]byte(doc))
	require.NoError(t, err)
	return r
}

func (x *rfx) newSet(name, doc, effective string) (*domain.MatchingRuleSet, *domain.MatchingRuleVersion) {
	x.t.Helper()
	set, v, err := x.st.CreateMatchingRuleSet(x.ctx, x.tenant, "author-1", newCorr(), domain.CreateMatchingRuleSetRequest{
		LegalEntityID: x.entity, Name: name, Rules: mustRules(x.t, doc), EffectiveFrom: effective, Reason: "initial rules"})
	require.NoError(x.t, err)
	return set, v
}

func (x *rfx) approve(setID string, version int64) *domain.MatchingRuleVersion {
	x.t.Helper()
	v, err := x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, setID, version, "approver-1", newCorr())
	require.NoError(x.t, err)
	return v
}

func (x *rfx) approvedSet(name, doc string) (*domain.MatchingRuleSet, *domain.MatchingRuleVersion) {
	x.t.Helper()
	set, v := x.newSet(name, doc, "2026-01-01")
	return set, x.approve(set.RuleSetID, v.Version)
}

func (x *rfx) run() *domain.ReconciliationRun {
	x.t.Helper()
	return mustRun(x.t, x.tenant, x.entity, newAcct(), "2026-11-30", "creator-1")
}

func (x *rfx) bind(runID, setID string) (*domain.RunMatchingPin, bool, error) {
	return x.st.BindMatchingRules(x.ctx, x.tenant, runID, "binder-1", newCorr(), domain.BindMatchingRulesRequest{RuleSetID: setID})
}

func (x *rfx) count(sql string, args ...any) int {
	x.t.Helper()
	var n int
	require.NoError(x.t, testPool.QueryRow(context.Background(), sql, args...).Scan(&n))
	return n
}

func (x *rfx) events(aggregateID, fact string) int {
	return x.count(`SELECT COUNT(*) FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE '%' || $3`, x.tenant, aggregateID, fact)
}

func (x *rfx) pins(runID string) int {
	return x.count(`SELECT COUNT(*) FROM reconciliation_run_matching_pins WHERE run_id = $1`, runID)
}

func dbToday(t *testing.T) string {
	t.Helper()
	var d string
	require.NoError(t, testPool.QueryRow(context.Background(), `SELECT CURRENT_DATE::text`).Scan(&d))
	return d
}

// ── publishing and approving ─────────────────────────────────────────────────

func TestRules_PublishCreatesADraftWithItsSealedDigest(t *testing.T) {
	x := newRFX(t)
	set, v := x.newSet("main", exactRulesJSON, "2026-01-01")
	rules := mustRules(t, exactRulesJSON)
	digest, err := rules.Digest()
	require.NoError(t, err)

	require.Equal(t, x.entity, set.LegalEntityID)
	require.Equal(t, int64(1), v.Version)
	require.Equal(t, digest, v.RulesSHA256)
	require.Equal(t, "DRAFT", v.Status)
	require.Nil(t, v.ApprovedBy)
	require.Equal(t, "author-1", v.CreatedBy)
	require.Equal(t, 1, x.events(v.RuleVersionID, "matching-rules.published"))

	got, versions, err := x.st.GetMatchingRuleSet(x.ctx, x.tenant, set.RuleSetID)
	require.NoError(t, err)
	require.Equal(t, set.RuleSetID, got.RuleSetID)
	require.Len(t, versions, 1)
	require.Equal(t, digest, versions[0].RulesSHA256)
}

func TestRules_PublishRefusals(t *testing.T) {
	x := newRFX(t)
	x.newSet("main", exactRulesJSON, "2026-01-01")
	req := domain.CreateMatchingRuleSetRequest{LegalEntityID: x.entity, Name: "main", Rules: mustRules(t, exactRulesJSON), Reason: "again"}
	_, _, err := x.st.CreateMatchingRuleSet(x.ctx, x.tenant, "author-1", newCorr(), req)
	require.ErrorIs(t, err, domain.ErrMatchingRuleSetExists)

	req.Name = "second"
	req.Rules = domain.MatchingRules{} // an empty document
	_, _, err = x.st.CreateMatchingRuleSet(x.ctx, x.tenant, "author-1", newCorr(), req)
	require.ErrorIs(t, err, domain.ErrInvalidMatchingRules)

	req.Rules = mustRules(t, exactRulesJSON)
	req.Reason = "  "
	_, _, err = x.st.CreateMatchingRuleSet(x.ctx, x.tenant, "author-1", newCorr(), req)
	require.Error(t, err)

	req.Reason = "ok"
	req.EffectiveFrom = "not-a-date"
	_, _, err = x.st.CreateMatchingRuleSet(x.ctx, x.tenant, "author-1", newCorr(), req)
	require.Error(t, err)
	require.Equal(t, 1, x.count(`SELECT COUNT(*) FROM matching_rule_sets WHERE tenant_id = $1`, x.tenant), "refused requests leave nothing behind")
}

func TestRules_NewVersionMustBeBasedOnTheLatest(t *testing.T) {
	x := newRFX(t)
	set, _ := x.newSet("main", exactRulesJSON, "2026-01-01")
	one := int64(1)
	v2, err := x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		BasedOnVersion: &one, Rules: mustRules(t, tolRulesJSON), EffectiveFrom: "2026-02-01", Reason: "add date tolerance"})
	require.NoError(t, err)
	require.Equal(t, int64(2), v2.Version)

	// A stale base is refused (someone published v2 since).
	_, err = x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		BasedOnVersion: &one, Rules: mustRules(t, exactRulesJSON), Reason: "stale"})
	require.ErrorIs(t, err, domain.ErrMatchingRuleVersionConflict)
	// A missing base is refused too.
	_, err = x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		Rules: mustRules(t, exactRulesJSON), Reason: "no base"})
	require.ErrorIs(t, err, domain.ErrMatchingRuleVersionConflict)
	// An unknown set.
	two := int64(2)
	_, err = x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, uuid.NewString(), "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		BasedOnVersion: &two, Rules: mustRules(t, exactRulesJSON), Reason: "x"})
	require.ErrorIs(t, err, domain.ErrMatchingRuleSetNotFound)
}

func TestRules_ConcurrentNewVersionsOnlyOneWins(t *testing.T) {
	x := newRFX(t)
	set, _ := x.newSet("main", exactRulesJSON, "2026-01-01")
	one := int64(1)
	var wg sync.WaitGroup
	var ok, conflict atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
				BasedOnVersion: &one, Rules: mustRules(t, exactRulesJSON), Reason: "race"})
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, domain.ErrMatchingRuleVersionConflict):
				conflict.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int64(1), ok.Load())
	require.Equal(t, int64(7), conflict.Load())
}

func TestRules_ApprovalIsMakerChecker(t *testing.T) {
	x := newRFX(t)
	set, v := x.newSet("main", exactRulesJSON, "2026-01-01")
	_, err := x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, v.Version, "author-1", newCorr())
	require.ErrorIs(t, err, domain.ErrMatchingRuleSelfApproval, "the preparer cannot approve")

	approved := x.approve(set.RuleSetID, v.Version)
	require.Equal(t, "APPROVED", approved.Status)
	require.Equal(t, "approver-1", *approved.ApprovedBy)
	require.Equal(t, 1, x.events(v.RuleVersionID, "matching-rules.approved"))

	_, err = x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, v.Version, "approver-2", newCorr())
	require.ErrorIs(t, err, domain.ErrMatchingRuleVersionApproved, "approval is once")
	require.Equal(t, 1, x.events(v.RuleVersionID, "matching-rules.approved"), "a refused approval emits nothing")

	_, err = x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, 99, "approver-1", newCorr())
	require.ErrorIs(t, err, domain.ErrMatchingRuleVersionNotFound)
	_, err = x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, uuid.NewString(), 1, "approver-1", newCorr())
	require.ErrorIs(t, err, domain.ErrMatchingRuleSetNotFound)
}

func TestRules_ConcurrentApprovalsOnlyOneApproves(t *testing.T) {
	x := newRFX(t)
	set, v := x.newSet("main", exactRulesJSON, "2026-01-01")
	var wg sync.WaitGroup
	var ok atomic.Int64
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, v.Version, "approver-1", newCorr()); err == nil {
				ok.Add(1)
			} else if !errors.Is(err, domain.ErrMatchingRuleVersionApproved) {
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	require.Equal(t, int64(1), ok.Load())
	require.Equal(t, 1, x.events(v.RuleVersionID, "matching-rules.approved"))
}

func TestRules_ApprovalRefusesBackdating(t *testing.T) {
	x := newRFX(t)
	set, _ := x.newSet("main", exactRulesJSON, "2026-06-01")
	x.approve(set.RuleSetID, 1)
	one := int64(1)
	v2, err := x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		BasedOnVersion: &one, Rules: mustRules(t, exactRulesJSON), EffectiveFrom: "2026-03-01", Reason: "backdated"})
	require.NoError(t, err)
	_, err = x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, v2.Version, "approver-1", newCorr())
	require.ErrorIs(t, err, domain.ErrMatchingRuleBackdated)
	require.Equal(t, 0, x.events(v2.RuleVersionID, "matching-rules.approved"))
}

// A stored document that no longer hashes to its sealed digest is never used:
// not approved, not pinned. The database forbids editing, so the test lifts the
// trigger to simulate what a privileged tamperer could do.
func tamper(t *testing.T, versionID string) {
	t.Helper()
	ctx := context.Background()
	for _, sql := range []string{
		`ALTER TABLE matching_rule_versions DISABLE TRIGGER trg_guard_matching_rule_version`,
		`UPDATE matching_rule_versions SET rules = jsonb_set(rules, '{passes,0,id}', '"TAMPERED"') WHERE rule_version_id = '` + versionID + `'`,
		`ALTER TABLE matching_rule_versions ENABLE TRIGGER trg_guard_matching_rule_version`,
	} {
		_, err := testPool.Exec(ctx, sql)
		require.NoError(t, err)
	}
}

func TestRules_TamperedDraftCannotBeApproved(t *testing.T) {
	x := newRFX(t)
	set, v := x.newSet("main", exactRulesJSON, "2026-01-01")
	tamper(t, v.RuleVersionID)
	_, err := x.st.ApproveMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, v.Version, "approver-1", newCorr())
	require.ErrorIs(t, err, domain.ErrMatchingRulesIntegrity)
	require.Equal(t, 0, x.events(v.RuleVersionID, "matching-rules.approved"))
}

func TestRules_TamperedApprovedVersionCannotBePinned(t *testing.T) {
	x := newRFX(t)
	set, v := x.approvedSet("main", exactRulesJSON)
	tamper(t, v.RuleVersionID)
	run := x.run()
	_, _, err := x.bind(run.RunID, set.RuleSetID)
	require.ErrorIs(t, err, domain.ErrMatchingRulesIntegrity)
	require.Equal(t, 0, x.pins(run.RunID))
	// Reading shows it too.
	_, _, err = x.st.GetMatchingRuleSet(x.ctx, x.tenant, set.RuleSetID)
	require.ErrorIs(t, err, domain.ErrMatchingRulesIntegrity)
}

func TestRules_TenantIsolation(t *testing.T) {
	x := newRFX(t)
	set, _ := x.newSet("main", exactRulesJSON, "2026-01-01")
	other := svcmiddleware.WithTenant(context.Background(), newTenant())
	_, _, err := x.st.GetMatchingRuleSet(other, newTenant(), set.RuleSetID)
	require.ErrorIs(t, err, domain.ErrMatchingRuleSetNotFound)
	_, err = x.st.ApproveMatchingRuleVersion(other, newTenant(), set.RuleSetID, 1, "approver-1", newCorr())
	require.ErrorIs(t, err, domain.ErrMatchingRuleSetNotFound)
}

// ── pinning ──────────────────────────────────────────────────────────────────

func TestBind_ExactOnlyRulesPinWithoutFinancialControl(t *testing.T) {
	x := newRFX(t)
	set, v := x.approvedSet("exact", exactRulesJSON)
	run := x.run()
	pin, created, err := x.bind(run.RunID, set.RuleSetID)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, v.RuleVersionID, pin.RuleVersionID)
	require.Equal(t, int64(1), pin.RuleVersion)
	require.Equal(t, v.RulesSHA256, pin.RulesSHA256)
	require.Equal(t, dbToday(t), pin.ResolutionDate)
	require.Equal(t, "binder-1", pin.PinnedBy)
	require.Nil(t, pin.Tolerance, "an exact-only rule set pins no tolerance")
	require.Zero(t, x.res.calls.Load(), "an exact-only rule set never asks financial-control")
	require.Equal(t, 1, x.events(run.RunID, "matching-rules.pinned"))
}

func TestBind_ToleranceRulesPinTheGovernedToleranceWithProvenance(t *testing.T) {
	x := newRFX(t)
	set, v := x.approvedSet("tolerant", tolRulesJSON)
	run := x.run()
	pin, created, err := x.bind(run.RunID, set.RuleSetID)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, v.RulesSHA256, pin.RulesSHA256)

	require.EqualValues(t, 1, x.res.calls.Load())
	q := x.res.last
	require.Equal(t, x.tenant, q.TenantID)
	require.Equal(t, "binder-1", q.PrincipalID)
	require.Equal(t, x.entity, q.LegalEntityID)
	require.Equal(t, "BANK_RECON_DATE", q.Metric)
	require.Equal(t, domain.MatchingContext, q.Context)
	require.Equal(t, dbToday(t), q.AsOf, "resolved for the pin date, not the statement date")

	tol := pin.Tolerance
	require.NotNil(t, tol)
	require.Equal(t, "33333333-3333-3333-3333-333333333333", tol.PolicyID)
	require.Equal(t, 2, tol.PolicyVersion)
	require.Equal(t, "BANK_RECON_DATE", tol.Metric)
	require.Equal(t, domain.MatchingContext, tol.Context)
	require.Equal(t, 3, tol.DateToleranceDays)
	require.Equal(t, "CALENDAR", tol.DateBasis)
	require.Equal(t, "tol-approver", tol.ApprovedBy)
	require.Equal(t, "2026-01-01", tol.EffectiveFrom)
	require.Equal(t, dbToday(t), tol.ResolvedAsOf)
	require.Equal(t, []string{domain.MatchingContext}, tol.PermittedContexts)
	require.Len(t, tol.PolicyDigest, 64)

	// The pin is readable later, byte for byte, without asking financial-control.
	x.res.fn = func(tolerance.Query) (*domain.PinnedTolerance, error) { return nil, domain.ErrToleranceUnavailable }
	got, err := x.st.GetRunMatchingPin(x.ctx, x.tenant, run.RunID)
	require.NoError(t, err)
	require.Equal(t, pin, got)
	require.EqualValues(t, 1, x.res.calls.Load())
}

func TestBind_RepeatedBindIsTheSamePinWithNoSecondEvent(t *testing.T) {
	x := newRFX(t)
	set, _ := x.approvedSet("tolerant", tolRulesJSON)
	run := x.run()
	first, created, err := x.bind(run.RunID, set.RuleSetID)
	require.NoError(t, err)
	require.True(t, created)
	calls := x.res.calls.Load()

	// Even if the rules and the tolerance have moved on, and the service is down.
	one := int64(1)
	v2, err := x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		BasedOnVersion: &one, Rules: mustRules(t, tolRulesJSON), EffectiveFrom: "2026-02-01", Reason: "newer"})
	require.NoError(t, err)
	x.approve(set.RuleSetID, v2.Version)
	x.res.fn = func(tolerance.Query) (*domain.PinnedTolerance, error) { return nil, domain.ErrToleranceUnavailable }

	again, created, err := x.bind(run.RunID, set.RuleSetID)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, first, again, "the sealed pin is returned unchanged")
	require.Equal(t, calls, x.res.calls.Load(), "a repeat does not call financial-control")
	require.Equal(t, 1, x.events(run.RunID, "matching-rules.pinned"))
	require.Equal(t, 1, x.pins(run.RunID))
}

func TestBind_PinIgnoresLaterVersionsButANewRunUsesThem(t *testing.T) {
	x := newRFX(t)
	set, v1 := x.approvedSet("main", exactRulesJSON)
	run1 := x.run()
	pin1, _, err := x.bind(run1.RunID, set.RuleSetID)
	require.NoError(t, err)

	one := int64(1)
	v2, err := x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		BasedOnVersion: &one, Rules: mustRules(t, tolRulesJSON), EffectiveFrom: "2026-02-01", Reason: "add tolerance"})
	require.NoError(t, err)
	x.approve(set.RuleSetID, v2.Version)

	// The first run still holds version 1.
	got, err := x.st.GetRunMatchingPin(x.ctx, x.tenant, run1.RunID)
	require.NoError(t, err)
	require.Equal(t, v1.RuleVersionID, got.RuleVersionID)
	require.Equal(t, pin1.RulesSHA256, got.RulesSHA256)

	// A new run (the reperform case) resolves independently: version 2, and its own tolerance.
	run2 := mustRun(t, x.tenant, x.entity, newAcct(), "2026-12-01", "creator-1")
	_, err = x.st.GetRunMatchingPin(x.ctx, x.tenant, run2.RunID)
	require.ErrorIs(t, err, domain.ErrRunMatchingRulesNotPinned, "a new run inherits no pin")
	pin2, created, err := x.bind(run2.RunID, set.RuleSetID)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, v2.RuleVersionID, pin2.RuleVersionID)
	require.NotEqual(t, pin1.RulesSHA256, pin2.RulesSHA256)
	require.NotNil(t, pin2.Tolerance)
	require.Nil(t, pin1.Tolerance)
}

func TestBind_LatestEffectiveVersionWins(t *testing.T) {
	x := newRFX(t)
	set, v1 := x.newSet("main", exactRulesJSON, "2026-01-01")
	x.approve(set.RuleSetID, 1)
	one := int64(1)
	// v2 is approved but dated in the future: it must not govern today.
	v2, err := x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
		BasedOnVersion: &one, Rules: mustRules(t, tolRulesJSON), EffectiveFrom: "2999-01-01", Reason: "future"})
	require.NoError(t, err)
	x.approve(set.RuleSetID, v2.Version)
	pin, _, err := x.bind(x.run().RunID, set.RuleSetID)
	require.NoError(t, err)
	require.Equal(t, v1.RuleVersionID, pin.RuleVersionID)
}

func TestBind_Refusals(t *testing.T) {
	x := newRFX(t)

	draftSet, _ := x.newSet("draft-only", exactRulesJSON, "2026-01-01")
	futureSet, _ := x.newSet("future-only", exactRulesJSON, "2999-01-01")
	x.approve(futureSet.RuleSetID, 1)
	goodSet, _ := x.approvedSet("good", exactRulesJSON)

	t.Run("unapproved version", func(t *testing.T) {
		run := x.run()
		_, _, err := x.bind(run.RunID, draftSet.RuleSetID)
		require.ErrorIs(t, err, domain.ErrNoEffectiveMatchingRules)
		require.Equal(t, 0, x.pins(run.RunID))
	})
	t.Run("future-dated version", func(t *testing.T) {
		run := x.run()
		_, _, err := x.bind(run.RunID, futureSet.RuleSetID)
		require.ErrorIs(t, err, domain.ErrNoEffectiveMatchingRules)
		require.Equal(t, 0, x.pins(run.RunID))
	})
	t.Run("unknown rule set", func(t *testing.T) {
		_, _, err := x.bind(x.run().RunID, uuid.NewString())
		require.ErrorIs(t, err, domain.ErrMatchingRuleSetNotFound)
	})
	t.Run("unknown run", func(t *testing.T) {
		_, _, err := x.bind(uuid.NewString(), goodSet.RuleSetID)
		require.ErrorIs(t, err, domain.ErrRunNotFound)
	})
	t.Run("another entity's rule set", func(t *testing.T) {
		other := &rfx{t: t, st: x.st, res: x.res, tenant: x.tenant, entity: newLE(), ctx: x.ctx}
		foreign, _ := other.approvedSet("foreign", exactRulesJSON)
		run := x.run()
		_, _, err := x.bind(run.RunID, foreign.RuleSetID)
		require.ErrorIs(t, err, domain.ErrMatchingRulesEntityMismatch)
		require.Equal(t, 0, x.pins(run.RunID))
	})
	t.Run("another tenant's rule set", func(t *testing.T) {
		stranger := newRFX(t)
		foreign, _ := stranger.approvedSet("foreign", exactRulesJSON)
		run := x.run()
		_, _, err := x.bind(run.RunID, foreign.RuleSetID)
		require.ErrorIs(t, err, domain.ErrMatchingRuleSetNotFound)
	})
	t.Run("a different rule set on a pinned run", func(t *testing.T) {
		otherSet, _ := x.approvedSet("other", exactRulesJSON)
		run := x.run()
		_, _, err := x.bind(run.RunID, goodSet.RuleSetID)
		require.NoError(t, err)
		_, _, err = x.bind(run.RunID, otherSet.RuleSetID)
		require.ErrorIs(t, err, domain.ErrRunMatchingRulesPinned)
		got, err := x.st.GetRunMatchingPin(x.ctx, x.tenant, run.RunID)
		require.NoError(t, err)
		require.Equal(t, goodSet.RuleSetID, got.RuleSetID, "the original pin is untouched")
	})
	t.Run("a blank rule set id", func(t *testing.T) {
		_, _, err := x.bind(x.run().RunID, "")
		require.Error(t, err)
	})
}

func TestBind_AfterFreezeIsRefused(t *testing.T) {
	x := newRFX(t)
	set, _ := x.approvedSet("main", exactRulesJSON)
	run := x.run()
	freezeLines(t, x.tenant, run, "EUR", "100")
	_, _, err := x.bind(run.RunID, set.RuleSetID)
	require.ErrorIs(t, err, domain.ErrRunNotPinnable)
	require.Equal(t, 0, x.pins(run.RunID))
	require.Equal(t, 0, x.events(run.RunID, "matching-rules.pinned"))
}

func TestBind_CertifiedRunIsRefused(t *testing.T) {
	x := newRFX(t)
	set, _ := x.approvedSet("main", exactRulesJSON)
	run := freshRunWithStatus(t, x.tenant, x.entity, "CERTIFIED")
	_, _, err := x.bind(run, set.RuleSetID)
	require.ErrorIs(t, err, domain.ErrRunNotPinnable)
	sup := freshRunWithStatus(t, x.tenant, x.entity, "SUPERSEDED")
	_, _, err = x.bind(sup, set.RuleSetID)
	require.ErrorIs(t, err, domain.ErrRunNotPinnable)
}

func freshRunWithStatus(t *testing.T, tenant, entity, status string) string {
	return seedRun(t, tenant, entity, newAcct(), "2026-11-30", status, nil, nil)
}

func TestBind_FinancialControlFailuresLeaveNoPin(t *testing.T) {
	for name, failure := range map[string]error{
		"unavailable":           domain.ErrToleranceUnavailable,
		"not configured":        domain.ErrToleranceNotConfigured,
		"context not permitted": domain.ErrToleranceContextNotPermitted,
		"integrity":             domain.ErrToleranceIntegrity,
		"business basis":        domain.ErrToleranceUnsupportedBasis,
	} {
		t.Run(name, func(t *testing.T) {
			x := newRFX(t)
			set, _ := x.approvedSet("tolerant", tolRulesJSON)
			x.res.fn = func(tolerance.Query) (*domain.PinnedTolerance, error) { return nil, failure }
			run := x.run()
			_, _, err := x.bind(run.RunID, set.RuleSetID)
			require.ErrorIs(t, err, failure)
			require.Equal(t, 0, x.pins(run.RunID))
			require.Equal(t, 0, x.events(run.RunID, "matching-rules.pinned"))
			// It recovers once the dependency does.
			x.res.fn = nil
			_, created, err := x.bind(run.RunID, set.RuleSetID)
			require.NoError(t, err)
			require.True(t, created)
		})
	}
}

// The store does not trust the resolver: an answer that is not for this
// query is refused even if the client let it through.
func TestBind_StoreRefusesAnAnswerThatIsNotForTheQuery(t *testing.T) {
	for name, mutate := range map[string]func(p *domain.PinnedTolerance){
		"other as_of":    func(p *domain.PinnedTolerance) { p.AsOf = "2020-01-01" },
		"other metric":   func(p *domain.PinnedTolerance) { p.Metric = "OTHER" },
		"other context":  func(p *domain.PinnedTolerance) { p.Context = "OTHER_CONTEXT" },
		"other entity":   func(p *domain.PinnedTolerance) { p.LegalEntityID = uuid.NewString() },
		"other tenant":   func(p *domain.PinnedTolerance) { p.TenantID = uuid.NewString() },
		"digest altered": func(p *domain.PinnedTolerance) { p.DateToleranceDays = 30 },
		"business basis": func(p *domain.PinnedTolerance) { p.DateBasis = "BUSINESS" },
	} {
		t.Run(name, func(t *testing.T) {
			x := newRFX(t)
			set, _ := x.approvedSet("tolerant", tolRulesJSON)
			x.res.fn = func(q tolerance.Query) (*domain.PinnedTolerance, error) {
				p := goodTolerance(q)
				mutate(p)
				if name != "digest altered" {
					p.PolicyDigest = p.ComputeDigest()
				}
				return p, nil
			}
			run := x.run()
			_, _, err := x.bind(run.RunID, set.RuleSetID)
			require.Error(t, err)
			require.True(t, errors.Is(err, domain.ErrMatchingPinInvalid) || errors.Is(err, domain.ErrToleranceIntegrity) ||
				errors.Is(err, domain.ErrToleranceUnsupportedBasis), err.Error())
			require.Equal(t, 0, x.pins(run.RunID))
		})
	}
}

func TestBind_ConcurrentBindsOfOneRuleSetYieldExactlyOnePin(t *testing.T) {
	x := newRFX(t)
	set, _ := x.approvedSet("tolerant", tolRulesJSON)
	run := x.run()
	var wg sync.WaitGroup
	var created, replayed atomic.Int64
	var mu sync.Mutex
	var pins []*domain.RunMatchingPin
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pin, c, err := x.bind(run.RunID, set.RuleSetID)
			if err != nil {
				t.Errorf("unexpected: %v", err)
				return
			}
			if c {
				created.Add(1)
			} else {
				replayed.Add(1)
			}
			mu.Lock()
			pins = append(pins, pin)
			mu.Unlock()
		}()
	}
	wg.Wait()
	require.Equal(t, int64(1), created.Load())
	require.Equal(t, int64(9), replayed.Load())
	require.Equal(t, 1, x.pins(run.RunID))
	require.Equal(t, 1, x.events(run.RunID, "matching-rules.pinned"))
	for _, p := range pins {
		require.Equal(t, pins[0], p, "every caller sees the same pin")
	}
}

func TestBind_ConcurrentBindsOfDifferentRuleSetsYieldExactlyOnePin(t *testing.T) {
	x := newRFX(t)
	var sets []string
	for _, n := range []string{"a", "b", "c", "d"} {
		s, _ := x.approvedSet(n, exactRulesJSON)
		sets = append(sets, s.RuleSetID)
	}
	run := x.run()
	var wg sync.WaitGroup
	var won, refused atomic.Int64
	for _, id := range sets {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, _, err := x.bind(run.RunID, id)
			switch {
			case err == nil:
				won.Add(1)
			case errors.Is(err, domain.ErrRunMatchingRulesPinned):
				refused.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(id)
	}
	wg.Wait()
	require.Equal(t, int64(1), won.Load())
	require.Equal(t, int64(3), refused.Load())
	require.Equal(t, 1, x.pins(run.RunID))
}

// The version in effect changes between choosing it and sealing the pin
// (another approval lands while financial-control is being asked): the bind
// refuses rather than pin a version that is no longer the one in effect.
func TestBind_RuleResolutionChangedWhilePinningIsRefused(t *testing.T) {
	x := newRFX(t)
	set, _ := x.approvedSet("tolerant", tolRulesJSON)
	run := x.run()
	x.res.fn = func(q tolerance.Query) (*domain.PinnedTolerance, error) {
		one := int64(1)
		v2, err := x.st.CreateMatchingRuleVersion(x.ctx, x.tenant, set.RuleSetID, "author-1", newCorr(), domain.CreateMatchingRuleVersionRequest{
			BasedOnVersion: &one, Rules: mustRules(t, tolRulesJSON), EffectiveFrom: "2026-03-01", Reason: "lands mid-bind"})
		require.NoError(t, err)
		x.approve(set.RuleSetID, v2.Version)
		return goodTolerance(q), nil
	}
	_, _, err := x.bind(run.RunID, set.RuleSetID)
	require.ErrorIs(t, err, domain.ErrRuleResolutionChanged)
	require.Equal(t, 0, x.pins(run.RunID))
	// A retry pins the newer version.
	x.res.fn = nil
	pin, _, err := x.bind(run.RunID, set.RuleSetID)
	require.NoError(t, err)
	require.Equal(t, int64(2), pin.RuleVersion)
}

func TestBind_TenantIsolationOfPins(t *testing.T) {
	x := newRFX(t)
	set, _ := x.approvedSet("main", exactRulesJSON)
	run := x.run()
	_, _, err := x.bind(run.RunID, set.RuleSetID)
	require.NoError(t, err)
	_, err = x.st.GetRunMatchingPin(svcmiddleware.WithTenant(context.Background(), newTenant()), newTenant(), run.RunID)
	require.ErrorIs(t, err, domain.ErrRunMatchingRulesNotPinned)
}
