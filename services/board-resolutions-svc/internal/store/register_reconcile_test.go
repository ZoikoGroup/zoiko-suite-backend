package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/store"
)

// Round 2 Q6(a): a snapshot that says it is sourced from a register read must agree with that read. Any unexplained
// difference stops opening and certification; vote weights are not compared and say so.
func TestRegisterReconciliation_BlocksOpeningAndCertificationOnADiscrepancy(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := ctxAs("tenant-a")
	r := proposedResolution(t, s, ctx, entity)
	today := time.Now().UTC().Format("2006-01-02")
	rs := registerSnap(today, "party-a", "party-b")
	if err := s.RecordRosterSnapshot(ctx, r.ResolutionID, rs); err != nil {
		t.Fatal(err)
	}
	pol := mkPolicy(t, s, ctx, domain.DecisionBoard, nil)
	approve(t, s, ctx, pol.PolicyID)
	bind(t, s, ctx, "party-a", "principal-a", nil)
	bind(t, s, ctx, "party-b", "principal-b", nil)
	bind(t, s, ctx, "party-x", "principal-x", nil)

	mk := func(ents ...domain.EntitlementInput) *domain.EntitlementSnapshot {
		sn, err := s.CreateEntitlementSnapshot(ctx, r.ResolutionID, "secretary-1", domain.CreateEntitlementSnapshotRequest{
			PolicyID: pol.PolicyID, RecordDate: today, SourceRegisterVersion: `DIRECTORS="v1"`, RosterSnapshotID: rs.SnapshotID, Entitlements: ents})
		if err != nil {
			t.Fatal(err)
		}
		return sn
	}
	seatOf := func(party string) domain.EntitlementInput {
		return ent(party, domain.CapacitySeat, "appt-"+party, "", domain.RightsVoting, "1")
	}
	blocked := func(sn *domain.EntitlementSnapshot, why string) {
		t.Helper()
		pv, err := s.PreviewEntitlementSnapshot(ctx, r.ResolutionID, sn.SnapshotID, "")
		if err != nil || pv.OpenReady || pv.EntriesCrossChecked != domain.ReconciliationDiscrepant {
			t.Fatalf("%s: preview %v %+v", why, err, pv)
		}
		found := false
		for _, b := range pv.Blockers {
			if b.Code == domain.CodeRegisterDiscrepancy && strings.Contains(b.Detail, "independent") {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s: no register_discrepancy blocker: %+v", why, pv.Blockers)
		}
		_, err = s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID)
		var ce *domain.CodedError
		if !errors.As(err, &ce) || ce.Code != domain.CodeRegisterDiscrepancy {
			t.Fatalf("%s: open was not refused with register_discrepancy: %v", why, err)
		}
	}

	// the register read has two directors; the snapshot names only one of them
	blocked(mk(seatOf("party-a")), "register row left out")
	// an entitlement the register read does not back
	blocked(mk(seatOf("party-a"), seatOf("party-b"), seatOf("party-x")), "entitlement not in the register")

	// the snapshot that agrees: MATCHED, weights still reported as not compared, and voting can open
	good := mk(seatOf("party-a"), seatOf("party-b"))
	pv, err := s.PreviewEntitlementSnapshot(ctx, r.ResolutionID, good.SnapshotID, "")
	if err != nil || !pv.OpenReady || pv.EntriesCrossChecked != domain.ReconciliationMatched {
		t.Fatalf("matching snapshot: %v %+v", err, pv)
	}
	if domain.WeightsCheckedAgainstRegister != domain.MarkerNotChecked {
		t.Fatal("weights must be reported as not checked")
	}
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, good.SnapshotID); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a", "b"} {
		ents := good.Entitlements
		var id string
		for _, e := range ents {
			if e.PartyID == "party-"+p {
				id = e.EntitlementID
			}
		}
		if _, err := s.CastBallot(ctx, r.ResolutionID, "principal-"+p, domain.CastBallotRequest{EntitlementID: id, Vote: domain.VoteFor}, false); err != nil {
			t.Fatal(err)
		}
	}

	// the register read the population names is altered after opening (the ledger is append-only, so lift the guard in
	// this throwaway DB): certification stops
	scopedWrite(t, pool, "tenant-a", func(tx pgx.Tx) {
		for _, q := range []string{
			`ALTER TABLE board_resolution_roster_snapshots DISABLE TRIGGER trg_board_resolution_roster_snapshots_guard`,
			`UPDATE board_resolution_roster_snapshots SET entries = '[]'::jsonb WHERE snapshot_id::text = '` + rs.SnapshotID + `'`,
			`ALTER TABLE board_resolution_roster_snapshots ENABLE TRIGGER trg_board_resolution_roster_snapshots_guard`,
		} {
			if _, err := tx.Exec(context.Background(), q); err != nil {
				t.Fatal(err)
			}
		}
	})
	_, _, err = s.CertifyVoting(ctx, r.ResolutionID, "certifier-1", &domain.CloseVotingRequest{})
	var ce *domain.CodedError
	if !errors.As(err, &ce) || ce.Code != domain.CodeRegisterDiscrepancy {
		t.Fatalf("certification was not blocked by the discrepancy: %v", err)
	}
}
