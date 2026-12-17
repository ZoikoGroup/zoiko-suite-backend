package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/store"
)

func passedResolution(t *testing.T, s *store.PgStore, ctx context.Context) *domain.BoardResolution {
	t.Helper()
	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"director-1", "director-2"}, 2, "2026-06-30"); err != nil {
		t.Fatalf("open: %v", err)
	}
	for _, d := range []string{"director-1", "director-2"} {
		if _, err := s.CastVote(ctx, r.ResolutionID, d, domain.VoteFor, d, false); err != nil {
			t.Fatalf("vote: %v", err)
		}
	}
	res, err := s.CloseVoting(ctx, r.ResolutionID, "chair-1", &domain.CloseVotingRequest{})
	if err != nil || res.Status != domain.ResolutionStatusPassed {
		t.Fatalf("close: %v %v", res, err)
	}
	return r
}

func TestPgStore_Draft_ProposeThenOpen(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := newResolution("le-us", "drafter-1")
	r.Status = domain.ResolutionStatusDraft
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"d1"}, 1, ""); err == nil {
		t.Fatal("a draft opened for voting")
	}
	if _, err := s.ProposeResolution(ctx, r.ResolutionID, "drafter-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ProposeResolution(ctx, r.ResolutionID, "drafter-1"); !errors.Is(err, domain.ErrNotDraft) {
		t.Fatalf("second propose returned %v", err)
	}
	got, _ := s.GetResolution(ctx, r.ResolutionID)
	if got.Status != domain.ResolutionStatusProposed || got.Lifecycle.ProposedAt == nil {
		t.Fatalf("not proposed: %+v", got)
	}
}

func TestPgStore_AmendText_WhileOpen_InvalidatesVotes(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := newResolution("le-us", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenVoting(ctx, r.ResolutionID, []string{"d1", "d2"}, 2, ""); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"d1", "d2"} {
		if _, err := s.CastVote(ctx, r.ResolutionID, d, domain.VoteFor, d, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.AmendResolutionText(ctx, r.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: r.Content, Reason: "x"}); !errors.Is(err, domain.ErrTextUnchanged) {
		t.Fatalf("identical text returned %v", err)
	}
	if _, _, err := s.AmendResolutionText(ctx, r.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: "new", Reason: " "}); !errors.Is(err, domain.ErrReasonRequired) {
		t.Fatalf("missing reason returned %v", err)
	}
	res, n, err := s.AmendResolutionText(ctx, r.ResolutionID, "drafter-1", domain.AmendTextRequest{Content: "Resolved: amended text.", Reason: "typo in clause 2"})
	if err != nil || n != 2 {
		t.Fatalf("amend: n=%d err=%v", n, err)
	}
	if res.Lifecycle.TextVersion != 2 || res.Lifecycle.ContentDigest != domain.ContentDigest("Resolved: amended text.") {
		t.Fatalf("version/digest wrong: %+v", res.Lifecycle)
	}
	ledger, _ := s.GetVoteLedger(ctx, r.ResolutionID)
	if len(ledger) != 0 {
		t.Fatalf("votes survived the text change: %v", ledger)
	}
	// Voters may vote again on the new text, and the voided votes are preserved.
	if _, err := s.CastVote(ctx, r.ResolutionID, "d1", domain.VoteFor, "d1", false); err != nil {
		t.Fatalf("re-vote: %v", err)
	}
	ev, err := s.GetResolutionEvidence(ctx, r.ResolutionID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.VoteInvalidations) != 2 || len(ev.TextVersions) != 2 || ev.Verification.TextDigest != "MATCHES" {
		t.Fatalf("evidence wrong: inval=%d versions=%d digest=%s", len(ev.VoteInvalidations), len(ev.TextVersions), ev.Verification.TextDigest)
	}
	if ev.Verification.VoterPopulation != domain.MarkerUnverified || !ev.AuthorizationEvidenceOnly {
		t.Fatalf("markers wrong: %+v", ev.Verification)
	}
}

func TestPgStore_TextLockedAfterClose_APIAndDatabase(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	r := passedResolution(t, s, ctx)
	if _, _, err := s.AmendResolutionText(ctx, r.ResolutionID, "x", domain.AmendTextRequest{Content: "later", Reason: "r"}); !errors.Is(err, domain.ErrTextLocked) {
		t.Fatalf("amend after close returned %v", err)
	}
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), "SELECT set_config('app.tenant_id','tenant-a',true)"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `UPDATE board_resolutions SET content='tampered' WHERE resolution_id=$1`, r.ResolutionID); err == nil {
		t.Fatal("the database allowed the text of a passed resolution to change")
	}
}

func TestPgStore_QuorumSatisfied_FlaggedOnTheVoteThatReachesIt(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := newResolution("le-us", "drafter-1")
	_ = s.CreateResolution(ctx, r)
	_, _ = s.OpenVoting(ctx, r.ResolutionID, []string{"d1", "d2", "d3"}, 2, "")
	v1, _ := s.CastVote(ctx, r.ResolutionID, "d1", domain.VoteFor, "d1", false)
	v2, _ := s.CastVote(ctx, r.ResolutionID, "d2", domain.VoteAgainst, "d2", false)
	v3, _ := s.CastVote(ctx, r.ResolutionID, "d3", domain.VoteFor, "d3", false)
	if v1.QuorumReachedByThisVote || !v2.QuorumReachedByThisVote || v3.QuorumReachedByThisVote {
		t.Fatalf("quorum flags: %v %v %v", v1.QuorumReachedByThisVote, v2.QuorumReachedByThisVote, v3.QuorumReachedByThisVote)
	}
	q, _ := s.GetQuorumEvidence(ctx, r.ResolutionID)
	if q.RosterBasis != domain.MarkerUnverified || q.RosterAsOf == "" {
		t.Fatalf("roster basis not labelled: %+v", q)
	}
}

func TestPgStore_WrittenConsent_UsesConsentNotVote(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := newResolution("le-us", "drafter-1")
	r.Lifecycle.Mode = domain.ModeWrittenConsent
	_ = s.CreateResolution(ctx, r)
	_, _ = s.OpenVoting(ctx, r.ResolutionID, []string{"d1"}, 1, "")
	if _, err := s.CastVote(ctx, r.ResolutionID, "d1", domain.VoteFor, "d1", false); !errors.Is(err, domain.ErrWrongMode) {
		t.Fatalf("vote on a written-consent resolution returned %v", err)
	}
	if _, err := s.CastVote(ctx, r.ResolutionID, "d1", domain.VoteFor, "d1", true); err != nil {
		t.Fatalf("consent: %v", err)
	}
	m := newResolution("le-us", "drafter-1")
	_ = s.CreateResolution(ctx, m)
	_, _ = s.OpenVoting(ctx, m.ResolutionID, []string{"d1"}, 1, "")
	if _, err := s.CastVote(ctx, m.ResolutionID, "d1", domain.VoteFor, "d1", true); !errors.Is(err, domain.ErrWrongMode) {
		t.Fatalf("consent on a meeting resolution returned %v", err)
	}
}

func TestPgStore_Conflict_RecordedAndFlaggedOnLedger(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := newResolution("le-us", "drafter-1")
	_ = s.CreateResolution(ctx, r)
	_, _ = s.OpenVoting(ctx, r.ResolutionID, []string{"d1"}, 1, "")
	if _, err := s.DeclareConflict(ctx, r.ResolutionID, "outsider", domain.DeclareConflictRequest{Nature: "x"}); !errors.Is(err, domain.ErrNotEligibleVoter) {
		t.Fatalf("outsider conflict returned %v", err)
	}
	if _, err := s.DeclareConflict(ctx, r.ResolutionID, "d1", domain.DeclareConflictRequest{Nature: " "}); !errors.Is(err, domain.ErrReasonRequired) {
		t.Fatalf("empty nature returned %v", err)
	}
	if _, err := s.DeclareConflict(ctx, r.ResolutionID, "d1", domain.DeclareConflictRequest{Nature: "director of the counterparty"}); err != nil {
		t.Fatal(err)
	}
	rec, _ := s.CastVote(ctx, r.ResolutionID, "d1", domain.VoteAbstain, "d1", false)
	if !rec.ConflictDeclared {
		t.Fatal("vote not flagged")
	}
	ledger, _ := s.GetVoteLedger(ctx, r.ResolutionID)
	if len(ledger) != 1 || !ledger[0].ConflictDeclared || ledger[0].Vote != domain.VoteAbstain {
		t.Fatalf("ledger lost the abstention or flag: %+v", ledger)
	}
}

func TestPgStore_MinutesExecuteArchive(t *testing.T) {
	s := store.NewPgStore(openTestPool(t))
	ctx := tenantCtx("tenant-a")
	r := passedResolution(t, s, ctx)

	if _, err := s.ApproveMinutes(ctx, r.ResolutionID, "drafter-1", domain.ApproveMinutesRequest{MinutesDocumentVaultID: "doc-1"}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("self-approved minutes returned %v", err)
	}
	if _, err := s.ApproveMinutes(ctx, r.ResolutionID, "sec-1", domain.ApproveMinutesRequest{MinutesDocumentVaultID: "doc-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveMinutes(ctx, r.ResolutionID, "sec-2", domain.ApproveMinutesRequest{MinutesDocumentVaultID: "doc-2"}); !errors.Is(err, domain.ErrMinutesAlreadyApproved) {
		t.Fatalf("second minutes approval returned %v", err)
	}
	if _, err := s.ArchiveResolution(ctx, r.ResolutionID, "sec-1", domain.ArchiveRequest{Reason: "done"}); !errors.Is(err, domain.ErrNotArchivable) {
		t.Fatalf("archive of a merely passed resolution returned %v", err)
	}
	if _, err := s.ExecuteResolution(ctx, r.ResolutionID, "drafter-1", domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "d"}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("self-execution returned %v", err)
	}
	ex, err := s.ExecuteResolution(ctx, r.ResolutionID, "signer-1", domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "doc-signed", ExecutionReference: "sig-9"})
	if err != nil || ex.Status != domain.ResolutionStatusExecuted {
		t.Fatalf("execute: %v %v", ex, err)
	}
	if ex.Lifecycle.EffectiveState != domain.EffectiveEffective { // effective_from 2026-01-01 has passed
		t.Fatalf("effective state %s", ex.Lifecycle.EffectiveState)
	}
	if _, err := s.ExecuteResolution(ctx, r.ResolutionID, "signer-1", domain.ExecuteResolutionRequest{ExecutionDocumentVaultID: "d"}); !errors.Is(err, domain.ErrNotPassedForExecution) {
		t.Fatalf("second execute returned %v", err)
	}
	if _, err := s.ArchiveResolution(ctx, r.ResolutionID, "sec-1", domain.ArchiveRequest{}); !errors.Is(err, domain.ErrReasonRequired) {
		t.Fatalf("archive without reason returned %v", err)
	}
	ar, err := s.ArchiveResolution(ctx, r.ResolutionID, "sec-1", domain.ArchiveRequest{Reason: "retention"})
	if err != nil || ar.Status != domain.ResolutionStatusArchived {
		t.Fatalf("archive: %v %v", ar, err)
	}
	// Other tenants see nothing.
	if _, err := s.GetResolutionEvidence(tenantCtx("tenant-b"), r.ResolutionID); !errors.Is(err, domain.ErrResolutionNotFound) {
		t.Fatalf("cross-tenant evidence returned %v", err)
	}
}

func TestDeriveEffectiveState(t *testing.T) {
	to := "2026-02-01"
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	if got := domain.DeriveEffectiveState(domain.ResolutionStatusExecuted, "2026-01-01", &to, now); got != domain.EffectiveExpired {
		t.Fatal(got)
	}
	if got := domain.DeriveEffectiveState(domain.ResolutionStatusExecuted, "2026-06-01", nil, now); got != domain.EffectivePending {
		t.Fatal(got)
	}
	if got := domain.DeriveEffectiveState(domain.ResolutionStatusPassed, "2026-01-01", nil, now); got != domain.EffectiveNotYetExec {
		t.Fatal(got)
	}
}
