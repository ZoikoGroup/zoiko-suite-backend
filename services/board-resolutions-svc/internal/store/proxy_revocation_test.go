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

// Round 2 Q6(b): revocation is mandatory and prospective. A revoked proxy cannot cast a later ballot; a ballot cast
// before the revocation is kept and still certifies; the revocation is its own append-only fact, recorded once.
func TestProxyRevocation_IsProspective_AppendOnly_AndBlocksLaterVotes(t *testing.T) {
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
		ent("party-bob", domain.CapacityHolding, "hold-3", "class-A", domain.RightsVoting, "300"))
	eSeat, eAlice, eBob := entID(sn, "party-alice", "seat-1"), entID(sn, "party-alice", "hold-9"), entID(sn, "party-bob", "hold-3")
	approve(t, s, ctx, pol.PolicyID)

	mkProxy := func(entitlement string) *domain.ProxyDelegation {
		d, err := s.RecordProxyDelegation(ctx, r.ResolutionID, "secretary-1", domain.RecordProxyDelegationRequest{
			EntitlementID: entitlement, ProxyPartyID: "party-erin", InstrumentEvidenceRef: "doc-proxy", ValidFrom: time.Now().Add(-time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.VerifyProxyDelegation(ctx, r.ResolutionID, d.DelegationID, "verifier-2"); err != nil {
			t.Fatal(err)
		}
		return d
	}
	dBob, dAlice := mkProxy(eBob), mkProxy(eAlice)

	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); err != nil {
		t.Fatal(err)
	}

	// refusals: a reason is required; an unknown delegation is not found
	if _, err := s.RevokeProxyDelegation(ctx, r.ResolutionID, dBob.DelegationID, "revoker-1", domain.RevokeProxyDelegationRequest{Reason: "  "}); !errors.Is(err, domain.ErrReasonRequired) {
		t.Fatalf("revoked without a reason: %v", err)
	}
	if _, err := s.RevokeProxyDelegation(ctx, r.ResolutionID, "00000000-0000-0000-0000-000000000009", "revoker-1", domain.RevokeProxyDelegationRequest{Reason: "x"}); !errors.Is(err, domain.ErrNotFound) {
		t.Fatalf("unknown delegation: %v", err)
	}

	// revoked before any vote: the proxy can no longer cast, and nothing is counted
	rv, err := s.RevokeProxyDelegation(ctx, r.ResolutionID, dBob.DelegationID, "revoker-1", domain.RevokeProxyDelegationRequest{Reason: "holder withdrew the appointment", EvidenceRef: "notice-7"})
	if err != nil || rv.RevokedAt == nil || rv.RevokedBy == nil || *rv.RevokedBy != "revoker-1" || rv.RevocationReason == nil {
		t.Fatalf("revoke: %v %+v", err, rv)
	}
	_, err = s.CastBallot(ctx, r.ResolutionID, "principal-erin", domain.CastBallotRequest{EntitlementID: eBob, Vote: domain.VoteFor, ProxyDelegationID: dBob.DelegationID}, false)
	wantCode(t, err, domain.ErrProxyNotAuthorized)
	if err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Fatalf("the refusal should say the delegation is revoked: %v", err)
	}
	if n := ballotCount(t, pool, "tenant-a", "board_resolution_ballots", r.ResolutionID); n != 0 {
		t.Fatalf("a revoked proxy's vote was counted: %d ballots", n)
	}
	// a delegation is revoked once
	if _, err := s.RevokeProxyDelegation(ctx, r.ResolutionID, dBob.DelegationID, "revoker-2", domain.RevokeProxyDelegationRequest{Reason: "again"}); !errors.Is(err, domain.ErrInvalidState) {
		t.Fatalf("second revocation: %v", err)
	}
	// the list shows it, with who and why
	list, err := s.ListProxyDelegations(ctx, r.ResolutionID)
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, d := range list {
		if d.DelegationID == dBob.DelegationID && d.RevokedAt != nil && d.RevocationReason != nil && *d.RevocationReason == "holder withdrew the appointment" {
			seen++
		}
		if d.DelegationID == dAlice.DelegationID && d.RevokedAt != nil {
			t.Fatal("an unrelated delegation shows as revoked")
		}
	}
	if seen != 1 {
		t.Fatalf("the revocation is not shown in the list: %+v", list)
	}

	// revoked AFTER the proxy voted: the ballot is kept and certification still goes through
	if _, err := s.CastBallot(ctx, r.ResolutionID, "principal-alice", domain.CastBallotRequest{EntitlementID: eSeat, Vote: domain.VoteFor}, false); err != nil {
		t.Fatal(err)
	}
	pb, err := s.CastBallot(ctx, r.ResolutionID, "principal-erin", domain.CastBallotRequest{EntitlementID: eAlice, Vote: domain.VoteFor, ProxyDelegationID: dAlice.DelegationID}, false)
	if err != nil || pb.CapacityBasis != domain.CapacityProxy {
		t.Fatalf("proxy ballot before revocation: %v %+v", err, pb)
	}
	if _, err := s.RevokeProxyDelegation(ctx, r.ResolutionID, dAlice.DelegationID, "revoker-1", domain.RevokeProxyDelegationRequest{Reason: "revoked after voting"}); err != nil {
		t.Fatal(err)
	}
	if n := ballotCount(t, pool, "tenant-a", "board_resolution_ballots", r.ResolutionID); n != 2 {
		t.Fatalf("a prior ballot was removed by the revocation: %d ballots", n)
	}
	res, cert, err := s.CertifyVoting(ctx, r.ResolutionID, "certifier-1", &domain.CloseVotingRequest{})
	if err != nil || res.Status != domain.ResolutionStatusPassed || cert.Outcome != "PASSED" {
		t.Fatalf("certification after a prospective revocation: %v %+v", err, cert)
	}

	// the revocation is an append-only fact; nothing edits or deletes it
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		if _, err := tx.Exec(context.Background(), `UPDATE board_resolution_proxy_revocations SET reason='edited'`); err == nil {
			t.Fatal("revocations are editable")
		}
		if _, err := tx.Exec(context.Background(), `DELETE FROM board_resolution_proxy_revocations`); err == nil {
			t.Fatal("revocations are deletable")
		}
	})
	// another tenant sees none of it
	if other, err := s.ListProxyDelegations(ctxAs("tenant-b"), r.ResolutionID); err == nil && len(other) != 0 {
		t.Fatalf("another tenant saw the delegations: %+v", other)
	}
	// once the resolution has been decided, proxies can no longer be revoked
	if _, err := s.RevokeProxyDelegation(ctx, r.ResolutionID, dAlice.DelegationID, "revoker-1", domain.RevokeProxyDelegationRequest{Reason: "late"}); !errors.Is(err, domain.ErrInvalidState) {
		t.Fatalf("revoke on a decided resolution: %v", err)
	}
}

func TestProxyDelegation_ValidAtHonoursRevocationProspectively(t *testing.T) {
	now := time.Now()
	by := "v"
	revoked := now.Add(-time.Minute)
	d := domain.ProxyDelegation{VerifiedBy: &by, ValidFrom: now.Add(-time.Hour), RevokedAt: &revoked}
	if ok, why := d.ValidAt(now); ok || why != "revoked" {
		t.Fatalf("after revocation: %v %q", ok, why)
	}
	if ok, why := d.ValidAt(revoked.Add(-time.Second)); !ok || why != "" {
		t.Fatalf("a ballot cast before the revocation must stay valid: %v %q", ok, why)
	}
}
