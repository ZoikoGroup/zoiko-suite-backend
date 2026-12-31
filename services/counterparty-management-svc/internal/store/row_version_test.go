package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"zoiko.io/counterparty-management-svc/internal/domain"
)

func withExpected(v int64) context.Context { return domain.WithExpectedVersion(ctx(), v) }

func requireConflict(t *testing.T, err error, expected, current int64) {
	t.Helper()
	var vc *domain.VersionConflictError
	require.True(t, errors.As(err, &vc), "want version conflict, got %v", err)
	require.Equal(t, expected, vc.Expected)
	require.Equal(t, current, vc.Current)
}

func newCounterpartyForTest(t *testing.T, s interface {
	CreateCounterparty(context.Context, *domain.Counterparty) error
}) *domain.Counterparty {
	t.Helper()
	c := &domain.Counterparty{LegalEntityID: "le-1", Name: "Acme", CounterpartyType: domain.TypeVendor, JurisdictionID: "us",
		EffectiveFrom: "2026-01-01", CreatedBy: "creator-1", Status: domain.StatusActive}
	require.NoError(t, s.CreateCounterparty(ctx(), c))
	return c
}

func TestRowVersion_Counterparty(t *testing.T) {
	s := newStore(requireTestDB(t))
	c := newCounterpartyForTest(t, s)
	require.EqualValues(t, 1, c.RowVersion)
	got, err := s.GetCounterparty(ctx(), c.CounterpartyID)
	require.NoError(t, err)
	require.EqualValues(t, 1, got.RowVersion)

	// absent: unchanged behaviour, trigger bumps, new version returned on the struct
	got.Name = "Acme 2"
	require.NoError(t, s.UpdateCounterparty(ctx(), got))
	require.EqualValues(t, 2, got.RowVersion)

	// mismatch on both commands: refused, nothing changed
	got.Name = "Nope"
	requireConflict(t, s.UpdateCounterparty(withExpected(9), got), 9, 2)
	_, err = s.UpdateComplianceStatus(withExpected(9), c.CounterpartyID, "VERIFIED")
	requireConflict(t, err, 9, 2)
	cur, _ := s.GetCounterparty(ctx(), c.CounterpartyID)
	require.Equal(t, "Acme 2", cur.Name)
	require.Equal(t, "PENDING", cur.ComplianceStatus)
	require.EqualValues(t, 2, cur.RowVersion)

	// match
	cur.Name = "Acme 3"
	require.NoError(t, s.UpdateCounterparty(withExpected(2), cur))
	require.EqualValues(t, 3, cur.RowVersion)
	cs, err := s.UpdateComplianceStatus(withExpected(3), c.CounterpartyID, "VERIFIED")
	require.NoError(t, err)
	require.EqualValues(t, 4, cs.RowVersion)

	// absent compliance update still works
	cs, err = s.UpdateComplianceStatus(ctx(), c.CounterpartyID, "REJECTED")
	require.NoError(t, err)
	require.EqualValues(t, 5, cs.RowVersion)

	// expected version on a missing row is not found, not a conflict
	_, err = s.UpdateComplianceStatus(withExpected(1), "cpty-missing", "VERIFIED")
	require.ErrorIs(t, err, domain.ErrCounterpartyNotFound)

	list, err := s.ListCounterparties(ctx(), "le-1", "", "")
	require.NoError(t, err)
	require.NotEmpty(t, list)
	require.EqualValues(t, 5, list[0].RowVersion)
}

func TestRowVersion_Relationship_Commands(t *testing.T) {
	s := newStore(requireTestDB(t))
	rel := newRelationshipForTest(t, s)
	require.EqualValues(t, 1, rel.RowVersion)
	id := rel.RelationshipID
	act := domain.ActivateRelationshipParams{RelationshipID: id, TenantID: "default", ActorPrincipalID: "a"}

	// mismatch: refused, nothing changed
	_, err := s.ActivateRelationship(withExpected(4), act)
	requireConflict(t, err, 4, 1)
	got, _ := s.GetRelationship(ctx(), id)
	require.Equal(t, domain.RelationshipProspect, got.Status)
	require.EqualValues(t, 1, got.RowVersion)

	// mismatch is reported before the state check
	_, err = s.MarkDormant(withExpected(7), domain.MarkDormantParams{RelationshipID: id, TenantID: "default", ActorPrincipalID: "a"})
	requireConflict(t, err, 7, 1)

	// match bumps; absent bumps
	r, err := s.ActivateRelationship(withExpected(1), act)
	require.NoError(t, err)
	require.EqualValues(t, 2, r.RowVersion)
	r, err = s.MarkDormant(ctx(), domain.MarkDormantParams{RelationshipID: id, TenantID: "default", ActorPrincipalID: "a"})
	require.NoError(t, err)
	require.EqualValues(t, 3, r.RowVersion)
	r, err = s.CloseRelationship(withExpected(3), domain.CloseRelationshipParams{RelationshipID: id, TenantID: "default", ActorPrincipalID: "a", ClosureReason: "x"})
	require.NoError(t, err)
	require.EqualValues(t, 4, r.RowVersion)
}

func TestRowVersion_Relationship_ConfirmAndMerge(t *testing.T) {
	s := newStore(requireTestDB(t))
	rel, err := s.CreateRelationship(ctx(), domain.CreateRelationshipParams{
		TenantID: "default", LegalEntityID: "le-1", CandidateCounterpartyID: "cpty-c", CreatedByPrincipalID: "c"})
	require.NoError(t, err)
	cp := domain.ConfirmPartyLinkParams{RelationshipID: rel.RelationshipID, TenantID: "default", ActorPrincipalID: "a", CounterpartyID: "cpty-c"}
	_, err = s.ConfirmPartyLink(withExpected(2), cp)
	requireConflict(t, err, 2, 1)
	r, err := s.ConfirmPartyLink(withExpected(1), cp)
	require.NoError(t, err)
	require.EqualValues(t, 2, r.RowVersion)

	target := newRelationshipForTest(t, s)
	mp := domain.MergeCRMProfileParams{SourceRelationshipID: rel.RelationshipID, TargetRelationshipID: target.RelationshipID, TenantID: "default", ActorPrincipalID: "a"}
	_, err = s.MergeCRMProfile(withExpected(1), mp)
	requireConflict(t, err, 1, 2)
	m, err := s.MergeCRMProfile(withExpected(2), mp)
	require.NoError(t, err)
	require.Equal(t, domain.RelationshipMerged, m.Status)
	require.EqualValues(t, 3, m.RowVersion)
}

func TestRowVersion_Opportunity(t *testing.T) {
	s := newStore(requireTestDB(t))
	rel := newRelationshipForTest(t, s)
	opp, err := s.CreateOpportunity(ctx(), domain.CreateOpportunityParams{RelationshipID: rel.RelationshipID, TenantID: "default",
		LegalEntityID: "le-1", Name: "Deal", Value: 10, CreatedByPrincipalID: "c"})
	require.NoError(t, err)
	require.EqualValues(t, 1, opp.RowVersion)
	st := domain.UpdateStageParams{OpportunityID: opp.OpportunityID, TenantID: "default", ActorPrincipalID: "a", Stage: domain.StageQualified}

	_, err = s.UpdateStage(withExpected(3), st)
	requireConflict(t, err, 3, 1)
	got, _ := s.GetOpportunity(ctx(), opp.OpportunityID)
	require.Equal(t, domain.StageLead, got.Stage)
	require.EqualValues(t, 1, got.RowVersion)

	o, err := s.UpdateStage(withExpected(1), st)
	require.NoError(t, err)
	require.EqualValues(t, 2, o.RowVersion)
	st.Stage = domain.StageProposal
	o, err = s.UpdateStage(ctx(), st)
	require.NoError(t, err)
	require.EqualValues(t, 3, o.RowVersion)

	cl := domain.CloseOpportunityParams{OpportunityID: opp.OpportunityID, TenantID: "default", ActorPrincipalID: "a", Won: true}
	_, err = s.CloseOpportunity(withExpected(2), cl)
	requireConflict(t, err, 2, 3)
	o, err = s.CloseOpportunity(withExpected(3), cl)
	require.NoError(t, err)
	require.Equal(t, domain.OpportunityClosed, o.Status)
	require.EqualValues(t, 4, o.RowVersion)
}

// Two callers that both read version 1 race the same command: the comparison happens under the row lock, so exactly one
// wins and the other gets a conflict carrying the new version.
func TestRowVersion_ConcurrentSameExpectedVersion_OneWins(t *testing.T) {
	s := newStore(requireTestDB(t))
	rel := newRelationshipForTest(t, s)
	_, err := s.ActivateRelationship(ctx(), domain.ActivateRelationshipParams{RelationshipID: rel.RelationshipID, TenantID: "default", ActorPrincipalID: "a"})
	require.NoError(t, err)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = s.MarkDormant(withExpected(2), domain.MarkDormantParams{RelationshipID: rel.RelationshipID, TenantID: "default", ActorPrincipalID: "a"})
		}(i)
	}
	wg.Wait()
	wins := 0
	for _, e := range errs {
		if e == nil {
			wins++
		}
	}
	require.Equal(t, 1, wins, "errs=%v", errs)
	got, _ := s.GetRelationship(ctx(), rel.RelationshipID)
	require.EqualValues(t, 3, got.RowVersion)
}

// The bump is a database trigger, so a write path that does not know about row_version still bumps it; ledger tables
// carry no row_version at all.
func TestRowVersion_TriggerBumpsAnyUpdate_LedgersUntouched(t *testing.T) {
	pool := requireTestDB(t)
	s := newStore(pool)
	rel := newRelationshipForTest(t, s)
	_, err := pool.Exec(context.Background(), `UPDATE relationships SET source='X' WHERE relationship_id=$1`, rel.RelationshipID)
	require.NoError(t, err)
	got, _ := s.GetRelationship(ctx(), rel.RelationshipID)
	require.EqualValues(t, 2, got.RowVersion)

	var n int
	require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.columns
		WHERE column_name='row_version' AND table_name IN ('interactions','opportunity_stage_transitions','consent_records','commercial_object_links','idempotency_keys','eventing_outbox')`).Scan(&n))
	require.Zero(t, n)
}

func TestRowVersion_MigrationDownThenUp(t *testing.T) {
	pool := requireTestDB(t)
	_, file, _, _ := runtime.Caller(0)
	dir := filepath.Join(filepath.Dir(file), "..", "..", "deployments", "migrations")
	run := func(name string) {
		sql, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		_, err = pool.Exec(context.Background(), string(sql))
		require.NoError(t, err, name)
	}
	colCount := func() int {
		var n int
		require.NoError(t, pool.QueryRow(context.Background(), `SELECT count(*) FROM information_schema.columns
			WHERE column_name='row_version' AND table_name IN ('counterparties','relationships','opportunities')`).Scan(&n))
		return n
	}
	require.Equal(t, 3, colCount())
	run("000005_row_version.down.sql")
	require.Equal(t, 0, colCount())
	run("000005_row_version.down.sql") // idempotent
	run("000005_row_version.up.sql")
	run("000005_row_version.up.sql") // idempotent
	require.Equal(t, 3, colCount())
}
