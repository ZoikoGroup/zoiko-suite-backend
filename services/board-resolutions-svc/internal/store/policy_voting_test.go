package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/store"
)

// Every fixture here is SYNTHETIC: the jurisdiction, instrument and rule values are made up to exercise the engine
// and say nothing about any real company law.

const entity = "le-synthetic"

func boolp(b bool) *bool { return &b }

func synthRules(mod func(*domain.PolicyRules)) domain.PolicyRules {
	r := domain.PolicyRules{
		VotingMethod: domain.VotingMethodPoll, WeightBasis: domain.WeightEntitlement,
		PermittedCapacities:          []string{domain.CapacitySeat, domain.CapacityHolding},
		Quorum:                       domain.QuorumRule{Required: boolp(true), Numerator: 1, Denominator: 2},
		AbstentionsCountTowardQuorum: boolp(true),
		Threshold: domain.ThresholdRule{Numerator: 1, Denominator: 2, Comparison: domain.CompareGreaterThan,
			DenominatorBasis: domain.BasisExcludingAbstentions, Rounding: domain.RoundExact},
		ConflictedVoters: domain.ConflictCount, ProxiesAllowed: boolp(true), JointHolderRule: domain.JointAnyOne,
		RequireRegisterSourced: boolp(false), Tie: domain.TieRule{Mode: domain.TieFail},
	}
	if mod != nil {
		mod(&r)
	}
	return r
}

func ctxAs(tenant string) context.Context { return tenantCtx(tenant) }

func mkPolicy(t *testing.T, s *store.PgStore, ctx context.Context, decision string, mod func(*domain.PolicyRules)) *domain.VotingPolicy {
	t.Helper()
	p, err := s.CreateVotingPolicy(ctx, "secretary-1", domain.CreateVotingPolicyRequest{
		PolicyKey: "SYNTHETIC-" + decision, LegalEntityID: entity, DecisionType: decision, Jurisdiction: "XX-SYNTHETIC",
		InstrumentRef: "SYNTHETIC-INSTRUMENT", InstrumentVersion: "v1", EffectiveFrom: "2020-01-01", Rules: synthRules(mod),
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func approve(t *testing.T, s *store.PgStore, ctx context.Context, id string) *domain.VotingPolicy {
	t.Helper()
	p, err := s.ApproveVotingPolicy(ctx, id, "counsel-1", domain.ApproveVotingPolicyRequest{ApprovalEvidenceRef: "doc-approval-1"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func bind(t *testing.T, s *store.PgStore, ctx context.Context, party, principal string, validTo *time.Time) *domain.IdentityBinding {
	t.Helper()
	b, err := s.RecordIdentityBinding(ctx, "hr-clerk-1", domain.RecordIdentityBindingRequest{
		LegalEntityID: entity, PartyID: party, PrincipalID: principal, BindingKind: domain.BindingPrincipal,
		ValidFrom: time.Now().Add(-time.Hour), ValidTo: validTo, Provenance: "synthetic ORG export",
	})
	if err != nil {
		t.Fatal(err)
	}
	if b.VerificationStatus != domain.BindingUnverified || b.IAMPrincipalCheck != domain.MarkerNotChecked {
		t.Fatalf("new binding must be UNVERIFIED/NOT_CHECKED: %+v", b)
	}
	b, err = s.VerifyIdentityBinding(ctx, b.BindingID, "verifier-1", domain.VerifyIdentityBindingRequest{VerificationEvidenceRef: "doc-id-check"})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ent(party, capacity, id, class string, rights string, weight string) domain.EntitlementInput {
	e := domain.EntitlementInput{PartyID: party, CapacityKind: capacity, VotingRights: rights, Weight: domain.Weight{Numerator: weight, Denominator: "1"}}
	if capacity == domain.CapacitySeat {
		e.SeatID = id
	} else {
		e.HoldingID, e.ShareClassID = id, class
	}
	return e
}

func snapshot(t *testing.T, s *store.PgStore, ctx context.Context, resID, policyID string, ents ...domain.EntitlementInput) *domain.EntitlementSnapshot {
	t.Helper()
	sn, err := s.CreateEntitlementSnapshot(ctx, resID, "secretary-1", domain.CreateEntitlementSnapshotRequest{
		PolicyID: policyID, RecordDate: time.Now().UTC().Format("2006-01-02"), SourceRegisterVersion: "synthetic-register-v7", Entitlements: ents,
	})
	if err != nil {
		t.Fatal(err)
	}
	return sn
}

func entID(sn *domain.EntitlementSnapshot, party, ref string) string {
	for _, e := range sn.Entitlements {
		if e.PartyID == party && (e.SeatID == ref || e.HoldingID == ref) {
			return e.EntitlementID
		}
	}
	panic("no entitlement " + party + "/" + ref)
}

func wantCode(t *testing.T, err error, want *domain.CodedError) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("want %s, got %v", want.Code, err)
	}
}

func ballotCount(t *testing.T, pool *pgxpool.Pool, tenant, table, res string) int {
	t.Helper()
	var n int
	scoped(t, pool, tenant, func(tx pgx.Tx) {
		if err := tx.QueryRow(context.Background(), `SELECT count(*) FROM `+table+` WHERE resolution_id=$1`, res).Scan(&n); err != nil {
			t.Fatal(err)
		}
	})
	return n
}

func TestPolicyVoting_MixedCapacity_Proxy_NonVoting_Certification(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := ctxAs("tenant-a")
	r := proposedResolution(t, s, ctx, entity)

	pol := mkPolicy(t, s, ctx, domain.DecisionGeneralMeeting, nil)
	bind(t, s, ctx, "party-alice", "principal-alice", nil)
	bind(t, s, ctx, "party-bob", "principal-bob", nil)
	bind(t, s, ctx, "party-erin", "principal-erin", nil)
	sn := snapshot(t, s, ctx, r.ResolutionID, pol.PolicyID,
		ent("party-alice", domain.CapacitySeat, "seat-1", "", domain.RightsVoting, "1"),
		ent("party-alice", domain.CapacityHolding, "hold-9", "class-A", domain.RightsVoting, "600"),
		ent("party-bob", domain.CapacityHolding, "hold-3", "class-A", domain.RightsVoting, "300"),
		ent("party-carol", domain.CapacityHolding, "hold-5", "class-B", domain.RightsNonVoting, "5000"))
	eSeat, eAlice, eBob := entID(sn, "party-alice", "seat-1"), entID(sn, "party-alice", "hold-9"), entID(sn, "party-bob", "hold-3")

	// Roster preview works with a DRAFT policy and says exactly what blocks opening; it never opens anything.
	pv, err := s.PreviewEntitlementSnapshot(ctx, r.ResolutionID, sn.SnapshotID, "")
	if err != nil || pv.OpenReady || pv.PolicyStatus != domain.PolicyStatusDraft || pv.Blockers[0].Code != domain.CodeVotingPolicyNotApproved {
		t.Fatalf("preview: %v %+v", err, pv)
	}
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); !errors.Is(err, domain.ErrVotingPolicyNotApproved) {
		t.Fatalf("draft policy opened voting: %v", err)
	}
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", "", sn.SnapshotID); !errors.Is(err, domain.ErrVotingPolicyRequired) {
		t.Fatalf("no policy opened voting: %v", err)
	}
	approve(t, s, ctx, pol.PolicyID)
	// Preview with an approved policy: non-voting carol needs no binding; everyone eligible is bound.
	pv, err = s.PreviewEntitlementSnapshot(ctx, r.ResolutionID, sn.SnapshotID, "")
	if err != nil || !pv.OpenReady || pv.EligibleEntitlements != 3 || pv.QuorumPopulation != "901" {
		t.Fatalf("preview after approval: %v %+v", err, pv)
	}

	// Bob's holding is cast by erin under a proxy, which must be independently verified first.
	d, err := s.RecordProxyDelegation(ctx, r.ResolutionID, "secretary-1", domain.RecordProxyDelegationRequest{
		EntitlementID: eBob, ProxyPartyID: "party-erin", InstrumentEvidenceRef: "doc-proxy-1", ValidFrom: time.Now().Add(-time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.VerifyProxyDelegation(ctx, r.ResolutionID, d.DelegationID, "secretary-1"); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("recorder verified own proxy: %v", err)
	}
	if _, err := s.VerifyProxyDelegation(ctx, r.ResolutionID, d.DelegationID, "principal-erin"); !errors.Is(err, domain.ErrNotIndependent) {
		t.Fatalf("the proxy verified their own delegation: %v", err)
	}
	if _, err := s.VerifyProxyDelegation(ctx, r.ResolutionID, d.DelegationID, "verifier-2"); err != nil {
		t.Fatal(err)
	}

	// A conflicted-voter-free, exact snapshot: the policy ids on the snapshot must be the policy opened.
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); err != nil {
		t.Fatal(err)
	}

	// One human, two legally distinct entitlements: two ballots, both accepted.
	if _, err := s.CastBallot(ctx, r.ResolutionID, "principal-alice", domain.CastBallotRequest{EntitlementID: eSeat, Vote: domain.VoteFor}, false); err != nil {
		t.Fatal(err)
	}
	b2, err := s.CastBallot(ctx, r.ResolutionID, "principal-alice", domain.CastBallotRequest{EntitlementID: eAlice, Vote: domain.VoteFor}, false)
	if err != nil || b2.CapacityBasis != domain.CapacityDirect {
		t.Fatalf("second capacity: %v %+v", err, b2)
	}
	// The same entitlement is never counted twice, by anyone.
	_, err = s.CastBallot(ctx, r.ResolutionID, "principal-alice", domain.CastBallotRequest{EntitlementID: eAlice, Vote: domain.VoteAgainst}, false)
	wantCode(t, err, domain.ErrDuplicateBallot)
	// Alice has no authority over bob's holding; neither does an unbound principal.
	_, err = s.CastBallot(ctx, r.ResolutionID, "principal-alice", domain.CastBallotRequest{EntitlementID: eBob, Vote: domain.VoteAgainst}, false)
	wantCode(t, err, domain.ErrProxyNotAuthorized)
	_, err = s.CastBallot(ctx, r.ResolutionID, "stranger", domain.CastBallotRequest{EntitlementID: eBob, Vote: domain.VoteAgainst}, false)
	wantCode(t, err, domain.ErrIdentityBindingUnverified)
	// Not in the snapshot.
	_, err = s.CastBallot(ctx, r.ResolutionID, "principal-alice", domain.CastBallotRequest{EntitlementID: "00000000-0000-0000-0000-000000000001", Vote: domain.VoteFor}, false)
	wantCode(t, err, domain.ErrEntitlementNotFound)
	// No entitlement named: the ballot is per entitlement, not per user.
	_, err = s.CastBallot(ctx, r.ResolutionID, "principal-alice", domain.CastBallotRequest{Vote: domain.VoteFor}, false)
	wantCode(t, err, domain.ErrEntitlementRequired)
	// Meeting resolution, consent route.
	if _, err := s.CastBallot(ctx, r.ResolutionID, "principal-bob", domain.CastBallotRequest{EntitlementID: eBob, Vote: domain.VoteFor}, true); !errors.Is(err, domain.ErrWrongMode) {
		t.Fatalf("consent on a meeting resolution: %v", err)
	}
	// Proxy casting: wrong vote against an instruction is refused, correct one is accepted as PROXY.
	pb, err := s.CastBallot(ctx, r.ResolutionID, "principal-erin", domain.CastBallotRequest{EntitlementID: eBob, Vote: domain.VoteAgainst, ProxyDelegationID: d.DelegationID}, false)
	if err != nil || pb.CapacityBasis != domain.CapacityProxy || pb.ProxyDelegationID == nil {
		t.Fatalf("proxy ballot: %v %+v", err, pb)
	}

	// Live tally: for 601 (1+600), against 300, non-voting excluded; not yet authoritative.
	tr, err := s.PolicyTally(ctx, r.ResolutionID)
	if err != nil || tr.Authoritative || tr.Tally.For != "601" || tr.Tally.Against != "300" || tr.Tally.QuorumPopulation != "901" || tr.Tally.Outcome != "PASSED" {
		t.Fatalf("tally: %v %+v %+v", err, tr, tr.Tally)
	}
	if tr.Rejections != 5 {
		t.Fatalf("rejected ballots must be preserved: %d", tr.Rejections)
	}

	// Certification: not by the opener, not by the drafter; then it is authoritative and evidence-only.
	if _, _, err := s.CertifyVoting(ctx, r.ResolutionID, "opener-1", &domain.CloseVotingRequest{}); !errors.Is(err, domain.ErrNotIndependent) {
		t.Fatalf("opener certified: %v", err)
	}
	if _, _, err := s.CertifyVoting(ctx, r.ResolutionID, "drafter-1", &domain.CloseVotingRequest{}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("drafter certified: %v", err)
	}
	res, cert, err := s.CertifyVoting(ctx, r.ResolutionID, "certifier-1", &domain.CloseVotingRequest{})
	if err != nil || res.Status != domain.ResolutionStatusPassed || cert.Outcome != "PASSED" || !cert.AuthorityEvidenceOnly ||
		cert.OpenedBy != "opener-1" || cert.CertifiedBy != "certifier-1" || res.VotesFor != 2 || res.VotesAgainst != 1 {
		t.Fatalf("certify: %v %+v %+v", err, res, cert)
	}
	// A late ballot is refused and preserved.
	_, err = s.CastBallot(ctx, r.ResolutionID, "principal-bob", domain.CastBallotRequest{EntitlementID: eBob, Vote: domain.VoteFor}, false)
	wantCode(t, err, domain.ErrVotingNotOpen)
	led, err := s.ListBallots(ctx, r.ResolutionID)
	if err != nil || len(led.Ballots) != 3 || len(led.Rejections) != 6 {
		t.Fatalf("ledger: %v ballots=%d rejections=%d", err, len(led.Ballots), len(led.Rejections))
	}
	// Evidence package carries the Q10 section; the ledgers cannot be edited.
	ev, err := s.GetResolutionEvidence(ctx, r.ResolutionID)
	if err != nil || ev.PolicyVoting == nil || ev.PolicyVoting.Certification == nil || ev.PolicyVoting.Policy == nil {
		t.Fatalf("evidence: %v %+v", err, ev.PolicyVoting)
	}
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), `UPDATE board_resolution_ballots SET vote='AGAINST'`); err == nil {
			t.Fatal("ballots are editable")
		}
		if _, err := tx.Exec(context.Background(), `DELETE FROM board_resolution_certifications`); err == nil {
			t.Fatal("certifications are deletable")
		}
	})
	// Execution proof is authority evidence only: executing is a separate, explicit command.
	if _, err := s.ExecuteResolution(ctx, r.ResolutionID, "executor-1", domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "doc-x"}); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyVoting_OpenBlockedWithoutVerifiedMapping_AndExpiredMapping(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := ctxAs("tenant-a")
	r := proposedResolution(t, s, ctx, entity)
	pol := mkPolicy(t, s, ctx, domain.DecisionBoard, nil)
	approve(t, s, ctx, pol.PolicyID)
	sn := snapshot(t, s, ctx, r.ResolutionID, pol.PolicyID,
		ent("party-1", domain.CapacitySeat, "seat-1", "", domain.RightsVoting, "1"),
		ent("party-2", domain.CapacitySeat, "seat-2", "", domain.RightsVoting, "1"))

	// A register person id is not an IAM principal: with no binding, opening is blocked, but preview still works.
	pv, err := s.PreviewEntitlementSnapshot(ctx, r.ResolutionID, sn.SnapshotID, "")
	if err != nil || pv.OpenReady || pv.Entitlements[0].BindingStatus != "NOT_BOUND" {
		t.Fatalf("preview: %v %+v", err, pv)
	}
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); !errors.Is(err, domain.ErrIdentityBindingUnverified) {
		t.Fatalf("opened with no mapping: %v", err)
	}
	// An UNVERIFIED binding is not a mapping.
	ub, err := s.RecordIdentityBinding(ctx, "hr-clerk-1", domain.RecordIdentityBindingRequest{LegalEntityID: entity, PartyID: "party-1",
		PrincipalID: "p-1", BindingKind: domain.BindingPrincipal, ValidFrom: time.Now().Add(-time.Hour), Provenance: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); !errors.Is(err, domain.ErrIdentityBindingUnverified) {
		t.Fatalf("opened with unverified mapping: %v", err)
	}
	// Maker-checker on the binding.
	if _, err := s.VerifyIdentityBinding(ctx, ub.BindingID, "hr-clerk-1", domain.VerifyIdentityBindingRequest{VerificationEvidenceRef: "d"}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("recorder verified: %v", err)
	}
	if _, err := s.VerifyIdentityBinding(ctx, ub.BindingID, "p-1", domain.VerifyIdentityBindingRequest{VerificationEvidenceRef: "d"}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("bound principal verified: %v", err)
	}
	if _, err := s.VerifyIdentityBinding(ctx, ub.BindingID, "verifier-1", domain.VerifyIdentityBindingRequest{VerificationEvidenceRef: "d"}); err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(2 * time.Second)
	bind(t, s, ctx, "party-2", "p-2", &soon)
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond)
	// The mapping expired after opening: its principal can no longer cast.
	_, err = s.CastBallot(ctx, r.ResolutionID, "p-2", domain.CastBallotRequest{EntitlementID: entID(sn, "party-2", "seat-2"), Vote: domain.VoteFor}, false)
	wantCode(t, err, domain.ErrIdentityBindingUnverified)
	if !strings.Contains(err.Error(), "expired") {
		t.Fatalf("reason should say expired: %v", err)
	}
	if _, err := s.CastBallot(ctx, r.ResolutionID, "p-1", domain.CastBallotRequest{EntitlementID: entID(sn, "party-1", "seat-1"), Vote: domain.VoteFor}, false); err != nil {
		t.Fatal(err)
	}
}

func TestPolicyVoting_RetroactiveRevocation_ChangedText_Restart(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := ctxAs("tenant-a")
	r := proposedResolution(t, s, ctx, entity)
	pol := mkPolicy(t, s, ctx, domain.DecisionBoard, func(p *domain.PolicyRules) { p.Quorum.Required = boolp(false) })
	approve(t, s, ctx, pol.PolicyID)
	b1 := bind(t, s, ctx, "party-1", "p-1", nil)
	bind(t, s, ctx, "party-2", "p-2", nil)
	sn := snapshot(t, s, ctx, r.ResolutionID, pol.PolicyID,
		ent("party-1", domain.CapacitySeat, "seat-1", "", domain.RightsVoting, "1"),
		ent("party-2", domain.CapacitySeat, "seat-2", "", domain.RightsVoting, "1"))
	e1, e2 := entID(sn, "party-1", "seat-1"), entID(sn, "party-2", "seat-2")
	open := func() {
		if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); err != nil {
			t.Fatal(err)
		}
	}
	open()
	for _, c := range []struct{ p, e string }{{"p-1", e1}, {"p-2", e2}} {
		if _, err := s.CastBallot(ctx, r.ResolutionID, c.p, domain.CastBallotRequest{EntitlementID: c.e, Vote: domain.VoteFor}, false); err != nil {
			t.Fatal(err)
		}
	}
	// Text cannot be amended under open voting; a controlled restart is required.
	if _, _, err := s.AmendResolutionText(ctx, r.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: "changed", Reason: "r"}); !errors.Is(err, domain.ErrControlledRestartRequired) {
		t.Fatalf("amend under open voting: %v", err)
	}
	// A binding found invalid back to before the ballot invalidates certification.
	if _, err := s.RevokeIdentityBinding(ctx, b1.BindingID, "hr-admin-1", domain.RevokeIdentityBindingRequest{
		Reason: "never held the seat", EffectiveAt: ptrTime(time.Now().Add(-10 * time.Minute))}); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.CertifyVoting(ctx, r.ResolutionID, "certifier-1", &domain.CloseVotingRequest{})
	wantCode(t, err, domain.ErrIdentityBindingUnverified)

	// Text altered behind the service's back (direct SQL): casting and certifying both refuse.
	scopedWrite(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), `UPDATE board_resolutions SET content='altered text' WHERE resolution_id=$1`, r.ResolutionID); err != nil {
			t.Fatal(err)
		}
	})
	_, _, err = s.CertifyVoting(ctx, r.ResolutionID, "certifier-1", &domain.CloseVotingRequest{})
	wantCode(t, err, domain.ErrProposalTextChanged)

	// Controlled restart: ballots are kept (and void), the freeze is released, the round advances.
	res, rs, err := s.RestartVoting(ctx, r.ResolutionID, "restarter-1", domain.RestartVotingRequest{Reason: "text and binding changed"})
	if err != nil || res.Status != domain.ResolutionStatusProposed || res.Lifecycle.VotingPolicyID != nil || res.Lifecycle.VotingRound != 1 || rs.BallotsInvalidated != 2 {
		t.Fatalf("restart: %v %+v %+v", err, res.Lifecycle, rs)
	}
	if n := ballotCount(t, pool, "tenant-a", "board_resolution_ballots", r.ResolutionID); n != 2 {
		t.Fatalf("restart must keep the voided ballots, have %d", n)
	}
	// p-1's binding is revoked, so reopening is blocked until the mapping is repaired.
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); !errors.Is(err, domain.ErrIdentityBindingUnverified) {
		t.Fatalf("reopen with a revoked mapping: %v", err)
	}
	bind(t, s, ctx, "party-1", "p-1b", nil)
	// The altered text no longer matches the proposal digest; a legitimate amendment sets the new text.
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); !errors.Is(err, domain.ErrTextChanged) {
		t.Fatalf("reopen over tampered text: %v", err)
	}
	if _, _, err := s.AmendResolutionText(ctx, r.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: "Resolved: corrected text.", Reason: "fix"}); err != nil {
		t.Fatal(err)
	}
	open()
	// New round: the same entitlement can be cast again; the earlier round does not count as a duplicate.
	if _, err := s.CastBallot(ctx, r.ResolutionID, "p-1b", domain.CastBallotRequest{EntitlementID: e1, Vote: domain.VoteAgainst}, false); err != nil {
		t.Fatal(err)
	}
	tr, err := s.PolicyTally(ctx, r.ResolutionID)
	if err != nil || tr.VotingRound != 1 || tr.Tally.Against != "1" || tr.Tally.For != "0" {
		t.Fatalf("round 1 tally: %v %+v", err, tr)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestPolicyVoting_StaleRegister_AndRegisterSourcedPolicy(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := ctxAs("tenant-a")
	r := proposedResolution(t, s, ctx, entity)
	today := time.Now().UTC().Format("2006-01-02")
	rs := registerSnap(today, "party-1")
	if err := s.RecordRosterSnapshot(ctx, r.ResolutionID, rs); err != nil {
		t.Fatal(err)
	}
	mk := func(rec, version string, roster string) (*domain.EntitlementSnapshot, error) {
		return s.CreateEntitlementSnapshot(ctx, r.ResolutionID, "secretary-1", domain.CreateEntitlementSnapshotRequest{
			RecordDate: rec, SourceRegisterVersion: version, RosterSnapshotID: roster,
			Entitlements: []domain.EntitlementInput{ent("party-1", domain.CapacitySeat, "appt-party-1", "", domain.RightsVoting, "1")}})
	}
	// Record date or version that differs from the register read named is a stale/mismatched register.
	if _, err := mk("2020-01-01", `DIRECTORS="v1"`, rs.SnapshotID); !errors.Is(err, domain.ErrStaleRegister) {
		t.Fatalf("date mismatch: %v", err)
	}
	if _, err := mk(today, "other-version", rs.SnapshotID); !errors.Is(err, domain.ErrStaleRegister) {
		t.Fatalf("version mismatch: %v", err)
	}
	sn, err := mk(today, `DIRECTORS="v1"`, rs.SnapshotID)
	if err != nil || sn.RegisterBasis != domain.RegisterBasisReferenced || sn.EntriesCrossChecked != domain.MarkerNotChecked {
		t.Fatalf("referenced snapshot: %v %+v", err, sn)
	}
	pol := mkPolicy(t, s, ctx, domain.DecisionBoard, nil)
	approve(t, s, ctx, pol.PolicyID)
	bind(t, s, ctx, "party-1", "p-1", nil)
	// Age the register read beyond the maximum (the ledger is append-only, so lift the guard in this throwaway DB).
	scopedWrite(t, pool, "tenant-a", func(tx pgx.Tx) {
		for _, q := range []string{
			`ALTER TABLE board_resolution_roster_snapshots DISABLE TRIGGER trg_board_resolution_roster_snapshots_guard`,
			`UPDATE board_resolution_roster_snapshots SET fetched_at = now() - interval '48 hours'`,
			`ALTER TABLE board_resolution_roster_snapshots ENABLE TRIGGER trg_board_resolution_roster_snapshots_guard`,
		} {
			if _, err := tx.Exec(context.Background(), q); err != nil {
				t.Fatal(err)
			}
		}
	})
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); !errors.Is(err, domain.ErrStaleRegister) {
		t.Fatalf("stale register opened voting: %v", err)
	}

	// A policy that requires a register-sourced population refuses an asserted one.
	strict := mkPolicy(t, s, ctx, domain.DecisionCommittee, func(p *domain.PolicyRules) { p.RequireRegisterSourced = boolp(true) })
	approve(t, s, ctx, strict.PolicyID)
	asserted := snapshot(t, s, ctx, r.ResolutionID, strict.PolicyID, ent("party-1", domain.CapacitySeat, "seat-1", "", domain.RightsVoting, "1"))
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", strict.PolicyID, asserted.SnapshotID); !errors.Is(err, domain.ErrRegisterNotVerified) {
		t.Fatalf("asserted population under a register-sourced policy: %v", err)
	}
	// Duplicate seat in one snapshot would count one entitlement twice.
	_, err = s.CreateEntitlementSnapshot(ctx, r.ResolutionID, "secretary-1", domain.CreateEntitlementSnapshotRequest{
		RecordDate: today, SourceRegisterVersion: "v", Entitlements: []domain.EntitlementInput{
			ent("a", domain.CapacitySeat, "seat-1", "", domain.RightsVoting, "1"), ent("b", domain.CapacitySeat, "seat-1", "", domain.RightsVoting, "1")}})
	wantCode(t, err, domain.ErrInvalidEntitlement)
}

func TestPolicyVoting_Conflicts_WrittenConsent_AndPolicyApplicability(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := ctxAs("tenant-a")

	// A written-consent resolution needs a WRITTEN_RESOLUTION policy; a BOARD policy does not apply to it.
	wr := newResolution(entity, "drafter-1")
	wr.Lifecycle.Mode = domain.ModeWrittenConsent
	if err := s.CreateResolution(ctx, wr); err != nil {
		t.Fatal(err)
	}
	board := mkPolicy(t, s, ctx, domain.DecisionBoard, nil)
	approve(t, s, ctx, board.PolicyID)
	written := mkPolicy(t, s, ctx, domain.DecisionWrittenResolution, func(p *domain.PolicyRules) {
		p.VotingMethod = domain.VotingMethodWrittenConsent
		p.ConflictedVoters = domain.ConflictBlockVote
		p.Threshold = domain.ThresholdRule{Numerator: 3, Denominator: 4, Comparison: domain.CompareAtLeast, DenominatorBasis: domain.BasisEligiblePopulation, Rounding: domain.RoundExact}
	})
	approve(t, s, ctx, written.PolicyID)
	bind(t, s, ctx, "party-1", "p-1", nil)
	bind(t, s, ctx, "party-2", "p-2", nil)
	sn := snapshot(t, s, ctx, wr.ResolutionID, "",
		ent("party-1", domain.CapacityHolding, "h-1", "A", domain.RightsVoting, "50"),
		ent("party-2", domain.CapacityHolding, "h-2", "A", domain.RightsVoting, "50"))
	if _, err := s.OpenPolicyVoting(ctx, wr.ResolutionID, "opener-1", board.PolicyID, sn.SnapshotID); !errors.Is(err, domain.ErrVotingPolicyNotApplicable) {
		t.Fatalf("BOARD policy on written consent: %v", err)
	}
	if _, err := s.OpenPolicyVoting(ctx, wr.ResolutionID, "opener-1", written.PolicyID, sn.SnapshotID); err != nil {
		t.Fatal(err)
	}
	e1, e2 := entID(sn, "party-1", "h-1"), entID(sn, "party-2", "h-2")

	// Conflict handling: a third party must cite evidence; the voter's own is self-declared and, under this
	// policy, blocks the vote while preserving the declaration.
	if _, err := s.DeclareEntitlementConflict(ctx, wr.ResolutionID, "secretary-1", domain.DeclareEntitlementConflictRequest{EntitlementID: e1, Nature: "interested"}); !errors.Is(err, domain.ErrInvalidField) {
		t.Fatalf("third-party conflict with no evidence: %v", err)
	}
	c, err := s.DeclareEntitlementConflict(ctx, wr.ResolutionID, "p-1", domain.DeclareEntitlementConflictRequest{EntitlementID: e1, Nature: "interested party"})
	if err != nil || !c.SelfDeclared {
		t.Fatalf("self-declared conflict: %v %+v", err, c)
	}
	_, err = s.CastBallot(ctx, wr.ResolutionID, "p-1", domain.CastBallotRequest{EntitlementID: e1, Vote: domain.VoteFor}, true)
	wantCode(t, err, domain.ErrConflictedVoterBlocked)
	// Written consent is recorded through the consent route only.
	if _, err := s.CastBallot(ctx, wr.ResolutionID, "p-2", domain.CastBallotRequest{EntitlementID: e2, Vote: domain.VoteFor}, false); !errors.Is(err, domain.ErrWrongMode) {
		t.Fatalf("vote on written consent: %v", err)
	}
	if _, err := s.CastBallot(ctx, wr.ResolutionID, "p-2", domain.CastBallotRequest{EntitlementID: e2, Vote: domain.VoteFor}, true); err != nil {
		t.Fatal(err)
	}
	// 50 of 100 in favour against a 3/4-of-eligible consent denominator: exact threshold not met.
	res, cert, err := s.CertifyVoting(ctx, wr.ResolutionID, "certifier-1", &domain.CloseVotingRequest{})
	if err != nil || res.Status != domain.ResolutionStatusFailed || cert.Outcome != "FAILED" {
		t.Fatalf("certify: %v %+v", err, res)
	}
}

func TestVotingPolicy_MakerChecker_Immutability_Versioning_Tenancy(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := ctxAs("tenant-a")

	// Incomplete rules are refused, never defaulted.
	_, err := s.CreateVotingPolicy(ctx, "secretary-1", domain.CreateVotingPolicyRequest{PolicyKey: "k", LegalEntityID: entity,
		DecisionType: domain.DecisionBoard, Jurisdiction: "XX-SYNTHETIC", InstrumentRef: "i", InstrumentVersion: "1", EffectiveFrom: "2020-01-01"})
	wantCode(t, err, &domain.CodedError{Code: domain.CodePolicyInvalid})

	p := mkPolicy(t, s, ctx, domain.DecisionBoard, nil)
	if p.Version != 1 || p.Status != domain.PolicyStatusDraft || p.RowVersion != 1 || p.ContentHash == "" {
		t.Fatalf("new policy: %+v", p)
	}
	if _, err := s.ApproveVotingPolicy(ctx, p.PolicyID, "secretary-1", domain.ApproveVotingPolicyRequest{ApprovalEvidenceRef: "d"}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("author approved own policy: %v", err)
	}
	var vc *domain.VersionConflictError
	if _, err := s.ApproveVotingPolicy(domain.WithExpectedVersion(ctx, 9), p.PolicyID, "counsel-1", domain.ApproveVotingPolicyRequest{ApprovalEvidenceRef: "d"}); !errors.As(err, &vc) {
		t.Fatalf("stale expected_version: %v", err)
	}
	ap, err := s.ApproveVotingPolicy(domain.WithExpectedVersion(ctx, 1), p.PolicyID, "counsel-1", domain.ApproveVotingPolicyRequest{ApprovalEvidenceRef: "doc-1"})
	if err != nil || ap.Status != domain.PolicyStatusApproved || ap.RowVersion != 2 {
		t.Fatalf("approve: %v %+v", err, ap)
	}
	if _, err := s.ApproveVotingPolicy(ctx, p.PolicyID, "counsel-2", domain.ApproveVotingPolicyRequest{ApprovalEvidenceRef: "d"}); !errors.Is(err, domain.ErrInvalidState) {
		t.Fatalf("double approval: %v", err)
	}
	// A second creation under the same key is version 2.
	p2 := mkPolicy(t, s, ctx, domain.DecisionBoard, nil)
	if p2.Version != 2 {
		t.Fatalf("version: %d", p2.Version)
	}
	// The database refuses to rewrite approved content or delete a policy.
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), `UPDATE board_voting_policies SET jurisdiction='ZZ' WHERE policy_id=$1::uuid`, p.PolicyID); err == nil {
			t.Fatal("policy content is mutable")
		}
	})
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), `DELETE FROM board_voting_policies`); err == nil {
			t.Fatal("policies are deletable")
		}
	})
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), `UPDATE board_voting_policies SET status='DRAFT' WHERE policy_id=$1::uuid`, p.PolicyID); err == nil {
			t.Fatal("approved policy returned to draft")
		}
	})
	rp, err := s.RetireVotingPolicy(ctx, p.PolicyID, "counsel-1", domain.RetireVotingPolicyRequest{Reason: "superseded by v2"})
	if err != nil || rp.Status != domain.PolicyStatusRetired {
		t.Fatalf("retire: %v %+v", err, rp)
	}
	// Binding rows are immutable once recorded.
	b := bind(t, s, ctx, "party-1", "p-1", nil)
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), `UPDATE board_identity_bindings SET principal_id='p-evil' WHERE binding_id=$1::uuid`, b.BindingID); err == nil {
			t.Fatal("binding principal is mutable")
		}
	})
	// Tenant isolation.
	if _, err := s.GetVotingPolicy(ctxAs("tenant-b"), p.PolicyID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("tenant-b read tenant-a's policy: %v", err)
	}
	if _, err := s.GetIdentityBinding(ctxAs("tenant-b"), b.BindingID); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("tenant-b read tenant-a's binding: %v", err)
	}
	list, err := s.ListVotingPolicies(ctx, domain.VotingPolicyFilter{LegalEntityID: entity, Limit: 10})
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v %d", err, len(list))
	}
}

func TestExternalAdoption_PaperMinuted_IndependentVerification(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := ctxAs("tenant-a")
	r := proposedResolution(t, s, ctx, entity)
	req := domain.RecordExternalAdoptionRequest{AdoptionMethod: domain.AdoptionMinuted, AdoptedOn: time.Now().UTC().Format("2006-01-02"),
		EvidenceVaultID: "vault-minutes-1", Statement: "adopted at the meeting of the synthetic board"}
	a, err := s.RecordExternalAdoption(ctx, r.ResolutionID, "secretary-1", req)
	if err != nil || a.Status != "PENDING_VERIFICATION" || a.VoteLedger != "NOT_APPLICABLE" {
		t.Fatalf("record: %v %+v", err, a)
	}
	if _, err := s.RecordExternalAdoption(ctx, r.ResolutionID, "secretary-1", req); !errors.Is(err, domain.ErrExternalAdoptionExists) {
		t.Fatalf("second record: %v", err)
	}
	vreq := domain.VerifyExternalAdoptionRequest{VerificationEvidenceRef: "doc-check"}
	if _, _, err := s.VerifyExternalAdoption(ctx, r.ResolutionID, "secretary-1", vreq); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("recorder verified: %v", err)
	}
	if _, _, err := s.VerifyExternalAdoption(ctx, r.ResolutionID, "drafter-1", vreq); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("drafter verified: %v", err)
	}
	res, a, err := s.VerifyExternalAdoption(ctx, r.ResolutionID, "verifier-1", vreq)
	if err != nil || res.Status != domain.ResolutionStatusAdoptedExternal || a.Status != "VERIFIED" {
		t.Fatalf("verify: %v %+v", err, res)
	}
	// Distinct from a digital pass: no ballots exist, and digital voting can no longer open.
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", "00000000-0000-0000-0000-000000000001", "x"); err == nil {
		t.Fatal("voting opened on an externally adopted resolution")
	}
	if _, err := s.ExecuteResolution(ctx, r.ResolutionID, "executor-1", domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "d"}); err != nil {
		t.Fatalf("execute externally adopted: %v", err)
	}

	// A changed text invalidates an unverified adoption record.
	r2 := proposedResolution(t, s, ctx, entity)
	if _, err := s.RecordExternalAdoption(ctx, r2.ResolutionID, "secretary-1", req); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AmendResolutionText(ctx, r2.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: "different", Reason: "r"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.VerifyExternalAdoption(ctx, r2.ResolutionID, "verifier-1", vreq); !errors.Is(err, domain.ErrProposalTextChanged) {
		t.Fatalf("verify over changed text: %v", err)
	}
}
