package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/document-vault-svc/internal/domain"
	"zoiko.io/document-vault-svc/internal/middleware"
	"zoiko.io/document-vault-svc/internal/store"
)

func TestDispositionQueue_PG_DerivedStatesBlockersPagingAndSummary(t *testing.T) {
	pool := requireTestDB(t)
	s := store.New(pool, zap.NewNop(), store.WithEventRegion("local"))
	rule := createActiveRetentionRule(t, s, string(domain.RecordClassTaxReturnSupport), "US-CA", 30)
	past := time.Now().UTC().AddDate(-1, 0, 0)

	mk := func(title string, trigger *time.Time) *domain.RecordRetentionState {
		rec := createTestRecord(t, s, title, string(domain.RecordClassTaxReturnSupport), "US-CA")
		st, err := s.BindRetentionRule(tenantCtx(), domain.BindRetentionRuleParams{RecordID: rec.RecordID,
			RetentionRuleVersionID: rule.RetentionRuleVersionID, TriggerDate: trigger, CreatedByPrincipalID: "operator-dave"})
		require.NoError(t, err)
		return st
	}
	due := func(st *domain.RecordRetentionState) {
		_, err := s.EvaluateDue(tenantCtx(), domain.EvaluateDueParams{RetentionStateID: st.RetentionStateID, AsOf: time.Now().UTC(), EvaluatedByPrincipalID: "sys"})
		require.NoError(t, err)
	}
	waiting := mk("q-waiting", nil)
	eligible := mk("q-eligible", &past)
	due(eligible)
	held := mk("q-held", &past)
	due(held)
	review := mk("q-review", &past)
	due(review)
	_, err := s.CreateDispositionCandidate(tenantCtx(), domain.CreateDispositionCandidateParams{RecordID: review.RecordID, ExpectedState: domain.RetentionDue, ReviewNotes: "n", CreatedByPrincipalID: "reviewer"})
	require.NoError(t, err)

	// A hold applied to one DUE record blocks it.
	hold, err := s.CreateLegalHold(tenantCtx(), domain.CreateLegalHoldParams{MatterRef: "M-q", HoldReasonCode: "LITIGATION", RecordIDs: []string{held.RecordID}, IssuedByPrincipalID: "counsel"})
	require.NoError(t, err)
	_, err = s.ActivateLegalHold(tenantCtx(), domain.ActivateLegalHoldParams{HoldID: hold.HoldID, ActivatedByPrincipalID: "counsel"})
	require.NoError(t, err)

	all, err := s.ListDispositionQueue(tenantCtx(), domain.DispositionQueueFilter{Limit: 200})
	require.NoError(t, err)
	by := map[string]domain.DispositionQueueEntry{}
	for _, e := range all.Data {
		by[e.RetentionStateID] = e
		assert.Equal(t, domain.ExecutionNotAvailable, e.ExecutionState)
	}
	assert.Equal(t, domain.QueueNotDue, by[waiting.RetentionStateID].QueueState)
	assert.Equal(t, domain.QueueEligibleForReview, by[eligible.RetentionStateID].QueueState, "a candidate is never reported as approved")
	assert.Equal(t, domain.QueueBlocked, by[held.RetentionStateID].QueueState)
	require.Len(t, by[held.RetentionStateID].Blockers, 1)
	assert.Equal(t, hold.HoldID, by[held.RetentionStateID].Blockers[0].HoldID)
	assert.Empty(t, by[eligible.RetentionStateID].Blockers)
	assert.Equal(t, domain.QueueReviewRequired, by[review.RetentionStateID].QueueState)

	blocked, err := s.ListDispositionQueue(tenantCtx(), domain.DispositionQueueFilter{QueueState: domain.QueueBlocked})
	require.NoError(t, err)
	require.Len(t, blocked.Data, 1)
	assert.Equal(t, held.RetentionStateID, blocked.Data[0].RetentionStateID)

	// Releasing the hold lifts the block on the next read: nothing is cached.
	_, err = s.ReleaseLegalHold(tenantCtx(), domain.ReleaseLegalHoldParams{HoldID: hold.HoldID, ReleasedByPrincipalID: "counsel", ReleaseApprovedByPrincipalID: "gc", ReleaseReason: "settled"})
	require.NoError(t, err)
	after, _ := s.ListDispositionQueue(tenantCtx(), domain.DispositionQueueFilter{QueueState: domain.QueueBlocked})
	assert.Empty(t, after.Data)

	// Keyset paging covers every row once.
	seen := map[string]bool{}
	f := domain.DispositionQueueFilter{Limit: 1}
	for i := 0; i < 20; i++ {
		p, err := s.ListDispositionQueue(tenantCtx(), f)
		require.NoError(t, err)
		for _, e := range p.Data {
			require.False(t, seen[e.RetentionStateID], "row returned twice")
			seen[e.RetentionStateID] = true
		}
		if p.NextCursor == "" {
			break
		}
		ts, id, err := store.DecodeQueueCursor(p.NextCursor)
		require.NoError(t, err)
		f.AfterCreatedAt, f.AfterStateID = &ts, id
	}
	assert.Len(t, seen, len(all.Data))

	// Another tenant sees none of this tenant's queue. (This suite connects as a superuser, so
	// what is being proved is the explicit tenant predicate, not RLS.)
	other, err := s.ListDispositionQueue(middleware.WithTenant(context.Background(), "22222222-2222-2222-2222-222222222222"), domain.DispositionQueueFilter{})
	require.NoError(t, err)
	assert.Empty(t, other.Data)

	sum, err := s.SummariseDispositionQueue(tenantCtx(), time.Now().UTC())
	require.NoError(t, err)
	assert.Equal(t, len(all.Data), sum.Total)
	assert.Equal(t, domain.ExecutionNotAvailable, sum.ExecutionState)
}
