package store_test

// Evidence reads (29 Dec 2026) against real Postgres, as a NOSUPERUSER
// NOBYPASSRLS role: history, refusals and the summary are tenant-isolated by
// RLS, scoped by entity or party, and keyset-paged without loss.

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/delegated-authority-svc/internal/domain"
	"zoiko.io/delegated-authority-svc/internal/store"
)

func TestEvidence_HistoryHoldsEveryTransitionInOrder(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool)
	ctx := tenantCtx(testTenantA)
	now := time.Now().UTC().Truncate(time.Second)
	id := uuid.NewString()
	_, err := s.CreateDelegation(ctx, grant(id, "corr-ev-"+id, testEntityA, principalSelf, principalOther, now.Add(-time.Minute), now.Add(48*time.Hour)))
	require.NoError(t, err)

	steps := []struct {
		kind store.TransitionKind
		in   domain.TransitionInput
	}{
		{store.Suspend, domain.TransitionInput{ExpectedVersion: 1, ActorPrincipalID: principalSelf, Reason: "audit hold"}},
		{store.Resume, domain.TransitionInput{ExpectedVersion: 2, ActorPrincipalID: principalSelf}},
		{store.Extend, domain.TransitionInput{ExpectedVersion: 3, ActorPrincipalID: principalSelf, Reason: "cover extended", NewEffectiveTo: now.Add(72 * time.Hour)}},
		{store.Revoke, domain.TransitionInput{ExpectedVersion: 4, ActorPrincipalID: principalSelf, Reason: "back early"}},
	}
	for _, st := range steps {
		_, err := s.Transition(ctx, id, st.kind, st.in)
		require.NoError(t, err, "%s", st.kind)
	}

	hist, err := s.ListHistory(ctx, domain.HistoryFilter{DelegationID: id})
	require.NoError(t, err)
	var got []string
	for i, e := range hist {
		got = append(got, e.Transition)
		require.Equal(t, int64(i+1), e.Version, "versions run 1..n")
		require.Equal(t, testEntityA, e.LegalEntityID)
		require.Equal(t, principalOther, e.DelegatePrincipalID)
	}
	require.Equal(t, []string{"ACTIVATED", "SUSPENDED", "RESUMED", "EXTENDED", "REVOKED"}, got)
	require.NotNil(t, hist[1].Reason)
	require.Equal(t, "audit hold", *hist[1].Reason)
	require.True(t, hist[3].EffectiveTo.Equal(now.Add(72*time.Hour)), "the extension's new window is in its row")

	// Event log: entity scope, party scope, transition filter, keyset pages.
	byEntity, err := s.ListHistory(ctx, domain.HistoryFilter{LegalEntityID: testEntityA, Limit: 500})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(byEntity), 5)
	for i := 1; i < len(byEntity); i++ {
		require.Greater(t, byEntity[i-1].HistoryID, byEntity[i].HistoryID, "newest first")
	}
	other, err := s.ListHistory(ctx, domain.HistoryFilter{SelfPrincipalID: "nobody-" + id, Limit: 500})
	require.NoError(t, err)
	require.Empty(t, other, "a principal party to nothing sees nothing")
	revokes, err := s.ListHistory(ctx, domain.HistoryFilter{LegalEntityID: testEntityA, Transition: "REVOKED", Limit: 500})
	require.NoError(t, err)
	for _, e := range revokes {
		require.Equal(t, "REVOKED", e.Transition)
	}

	seen := map[int64]int{}
	f := domain.HistoryFilter{DelegationID: "", LegalEntityID: testEntityA, Limit: 2}
	for page := 0; page < 50; page++ {
		list, err := s.ListHistory(ctx, f)
		require.NoError(t, err)
		for _, e := range list {
			seen[e.HistoryID]++
		}
		if len(list) < f.Limit {
			break
		}
		f.AfterHistoryID = list[len(list)-1].HistoryID
	}
	require.Len(t, seen, len(byEntity), "keyset pages return every row")
	for hid, n := range seen {
		require.Equal(t, 1, n, "history row %d returned %d times", hid, n)
	}

	// RLS: another tenant reads none of it, even naming the grant.
	cross, err := s.ListHistory(tenantCtx(testTenantB), domain.HistoryFilter{DelegationID: id})
	require.NoError(t, err)
	require.Empty(t, cross)
}

func TestEvidence_RefusalsAreScopedAndPaged(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool)
	ctx := tenantCtx(testTenantA)
	now := time.Now().UTC()
	caller := "caller-" + uuid.NewString()[:8]
	rec := func(reason, entity, delegator string, at time.Time) {
		require.NoError(t, s.RecordRefusedEscalation(ctx, &domain.RefusedEscalation{
			LegalEntityID: entity, CallerPrincipalID: caller, DelegatorPrincipalID: delegator, DelegatePrincipalID: caller,
			ActionType: "PAYMENT_APPROVE", EffectiveFrom: now, EffectiveTo: now.Add(time.Hour), RefusalReason: reason, RefusedAt: at}))
	}
	rec("self_dealing", testEntityA, principalSelf, now.Add(-3*time.Second))
	rec("delegator_mismatch", testEntityA, principalSelf, now.Add(-2*time.Second))
	rec("sod_conflict", testEntityB, principalOther, now.Add(-1*time.Second))

	mine, err := s.ListRefusals(ctx, domain.RefusedEscalationFilter{SelfPrincipalID: caller, Limit: 100})
	require.NoError(t, err)
	require.Len(t, mine, 3)
	require.Equal(t, "sod_conflict", mine[0].RefusalReason, "newest first")

	named, err := s.ListRefusals(ctx, domain.RefusedEscalationFilter{SelfPrincipalID: principalOther, CallerPrincipalID: caller, Limit: 100})
	require.NoError(t, err)
	require.Len(t, named, 1, "the delegator named in an attempt sees it")

	onA, err := s.ListRefusals(ctx, domain.RefusedEscalationFilter{LegalEntityID: testEntityA, CallerPrincipalID: caller, Limit: 100})
	require.NoError(t, err)
	require.Len(t, onA, 2)
	only, err := s.ListRefusals(ctx, domain.RefusedEscalationFilter{SelfPrincipalID: caller, RefusalReason: "delegator_mismatch", Limit: 100})
	require.NoError(t, err)
	require.Len(t, only, 1)

	var all []string
	f := domain.RefusedEscalationFilter{SelfPrincipalID: caller, Limit: 2}
	for page := 0; page < 5; page++ {
		list, err := s.ListRefusals(ctx, f)
		require.NoError(t, err)
		for _, r := range list {
			all = append(all, r.RefusedID)
		}
		if len(list) < f.Limit {
			break
		}
		last := list[len(list)-1]
		f.AfterRefusedAt, f.AfterID = &last.RefusedAt, last.RefusedID
	}
	require.Len(t, all, 3, "keyset pages return every refusal once")

	cross, err := s.ListRefusals(tenantCtx(testTenantB), domain.RefusedEscalationFilter{CallerPrincipalID: caller, Limit: 100})
	require.NoError(t, err)
	require.Empty(t, cross, "RLS keeps refusals in their tenant")
}

func TestEvidence_SummaryCountsTheRegister(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool)
	ctx := tenantCtx(testTenantB) // its own tenant, so other tests' grants do not count
	now := time.Now().UTC().Truncate(time.Second)
	entity := "ee000000-0000-4000-8000-" + uuid.NewString()[24:]
	mk := func(action, delegate string, from, to time.Time, mutate func(*domain.DelegationGrant)) string {
		id := uuid.NewString()
		g := grant(id, "corr-sum-"+id, entity, principalSelf, delegate, from, to)
		g.ActionType = action
		if mutate != nil {
			mutate(g)
		}
		_, err := s.CreateDelegation(ctx, g)
		require.NoError(t, err)
		return id
	}
	mk("PAYMENT_APPROVE", "d1", now.Add(-time.Hour), now.Add(30*24*time.Hour), nil)                             // in force
	mk("PAYMENT_APPROVE", "d2", now.Add(-time.Hour), now.Add(2*24*time.Hour), func(g *domain.DelegationGrant) { // in force, expiring, capped
		c, cur := int64(50000), "USD"
		g.AuthorityLimitCents, g.AuthorityLimitCurrency = &c, &cur
	})
	mk("PO_ISSUE", "d3", now.Add(24*time.Hour), now.Add(10*24*time.Hour), nil)                           // scheduled
	mk("PO_ISSUE", "d4", now.Add(-time.Hour), now.Add(5*24*time.Hour), func(g *domain.DelegationGrant) { // proposed, on behalf
		g.Status, g.ApprovedByPrincipalID, g.ApprovedAt, g.ApprovalMethod = domain.DelegationStatusProposed, nil, nil, nil
		g.CreatedByPrincipalID = principalOther
	})
	revoked := mk("CONTRACT_SIGN", "d5", now.Add(-time.Hour), now.Add(5*24*time.Hour), nil)
	_, err := s.Transition(ctx, revoked, store.Revoke, domain.TransitionInput{ExpectedVersion: 1, ActorPrincipalID: principalSelf, Reason: "done"})
	require.NoError(t, err)
	require.NoError(t, s.RecordRefusedEscalation(ctx, &domain.RefusedEscalation{LegalEntityID: entity, CallerPrincipalID: "x",
		DelegatorPrincipalID: principalSelf, DelegatePrincipalID: "x", ActionType: "PO_ISSUE", EffectiveFrom: now, EffectiveTo: now.Add(time.Hour),
		RefusalReason: "no_create_grant"}))

	sum, err := s.Summary(ctx, domain.SummaryFilter{LegalEntityID: entity, ExpiringWithin: 7 * 24 * time.Hour})
	require.NoError(t, err)
	require.Equal(t, "entity", sum.Scope)
	require.Equal(t, int64(5), sum.Total)
	require.Equal(t, int64(3), sum.ByStatus["ACTIVE"])
	require.Equal(t, int64(1), sum.ByStatus["PROPOSED"])
	require.Equal(t, int64(1), sum.ByStatus["REVOKED"])
	require.Equal(t, int64(0), sum.ByStatus["EXPIRED"], "every status is present, zero included")
	require.Equal(t, int64(2), sum.InForce)
	require.Equal(t, int64(1), sum.Scheduled)
	require.Equal(t, int64(1), sum.ExpiringSoon)
	require.Equal(t, 7, sum.ExpiringWithinDays)
	require.Equal(t, int64(1), sum.AwaitingApproval)
	require.Equal(t, int64(1), sum.OnBehalfLive)
	require.Equal(t, int64(1), sum.CappedLive)
	require.Equal(t, int64(1), sum.Refusals30d)
	require.Len(t, sum.ByAction, 2, "live grants per action: PAYMENT_APPROVE and PO_ISSUE")
	require.Equal(t, "PAYMENT_APPROVE", sum.ByAction[0].ActionType)
	require.Equal(t, int64(2), sum.ByAction[0].InForce)

	self, err := s.Summary(ctx, domain.SummaryFilter{SelfPrincipalID: "d1"})
	require.NoError(t, err)
	require.Equal(t, "self", self.Scope)
	require.Equal(t, int64(1), self.Total, "self scope counts the caller's own grants")

	cross, err := s.Summary(tenantCtx(testTenantA), domain.SummaryFilter{LegalEntityID: entity})
	require.NoError(t, err)
	require.Equal(t, int64(0), cross.Total, "RLS: another tenant counts none of them")
}
