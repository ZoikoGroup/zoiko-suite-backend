package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

const hashA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const hashB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func mustDraft(t *testing.T, s *store.PgStore, ctx context.Context) *domain.Contract {
	t.Helper()
	c := newContract("le-us", "drafter-1")
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("create: %v", err)
	}
	return c
}

func mustApproved(t *testing.T, s *store.PgStore, ctx context.Context, vault, hash string) *domain.Contract {
	t.Helper()
	c := mustDraft(t, s, ctx)
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	a, err := s.ApproveContractSealed(ctx, c.ContractID, "dec-1", vault, hash, store.Audit{ActorID: "legal-lead-1"})
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	return a
}

func TestLifecycleExt_ApprovalTrailAndExecutedArtifact(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	c := mustApproved(t, s, ctx, "vault-1", hashA)
	if _, err := s.SendForSignature(ctx, c.ContractID, store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatal(err)
	}
	v := "vault-1"
	allowExec(t, ctx, c)
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "cp", DocumentVaultID: &v, DocumentHash: hashA},
		store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("execute with the approved digest: %v", err)
	}
	tr, err := s.ListApprovalTrail(ctx, c.ContractID)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range tr.Trail {
		got = append(got, string(e.Event))
	}
	if strings.Join(got, ",") != "SUBMITTED,APPROVED,SENT_FOR_SIGNATURE,EXECUTED" {
		t.Fatalf("trail = %v", got)
	}
	if tr.Trail[1].GovernanceDecisionID == nil || *tr.Trail[1].GovernanceDecisionID != "dec-1" || tr.Trail[1].DocumentHash == nil {
		t.Fatalf("the approval entry lost its decision or digest: %+v", tr.Trail[1])
	}

	art, err := s.GetExecutedArtifact(ctx, c.ContractID)
	if err != nil {
		t.Fatal(err)
	}
	if art.Integrity != "UNVERIFIED" || art.DigestMatch == nil || !*art.DigestMatch {
		t.Fatalf("artifact = %+v", art)
	}

	// Another tenant sees nothing of it.
	if _, err := s.ListApprovalTrail(tenantCtx("tenant-b"), c.ContractID); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("cross-tenant trail read: %v", err)
	}
	if _, err := s.GetExecutedArtifact(tenantCtx("tenant-b"), c.ContractID); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("cross-tenant artifact read: %v", err)
	}
}

func TestLifecycleExt_ExecutedArtifactRefusedBeforeExecution(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	c := mustDraft(t, s, ctx)
	if _, err := s.GetExecutedArtifact(ctx, c.ContractID); !errors.Is(err, domain.ErrNotExecuted) {
		t.Fatalf("err = %v, want ErrNotExecuted", err)
	}
}

func TestLifecycleExt_DigestChangeInvalidatesApproval(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "legal-lead-1"}

	c := mustApproved(t, s, ctx, "vault-1", hashA)
	if _, err := s.SendForSignature(ctx, c.ContractID, au); err != nil {
		t.Fatal(err)
	}
	v := "vault-1"

	// No digest presented while one is sealed: refused, approval untouched.
	allowExec(t, ctx, c)
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "cp", DocumentVaultID: &v}, au); !errors.Is(err, domain.ErrDocumentDigestRequired) {
		t.Fatalf("no digest: %v", err)
	}
	if g, _ := s.GetContract(ctx, c.ContractID); g.Status != domain.ContractStatusApproved {
		t.Fatalf("a missing digest changed the contract to %s", g.Status)
	}

	// A different digest: the approval is invalidated, durably, and the signature request is voided.
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "cp", DocumentVaultID: &v, DocumentHash: hashB}, au); !errors.Is(err, domain.ErrDocumentDigestChanged) {
		t.Fatalf("changed digest: %v", err)
	}
	g, err := s.GetContract(ctx, c.ContractID)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != domain.ContractStatusDraft || g.SignatureStatus != domain.SignatureStatusVoided || g.ApprovedBy != nil {
		t.Fatalf("after invalidation: %s / %s / approved_by=%v", g.Status, g.SignatureStatus, g.ApprovedBy)
	}
	tr, _ := s.ListApprovalTrail(ctx, c.ContractID)
	last := tr.Trail[len(tr.Trail)-1]
	if last.Event != domain.TrailApprovalInvalidated || !strings.Contains(last.Reason, hashB) {
		t.Fatalf("last trail entry = %+v", last)
	}
	// The contract can be edited again, and needs a fresh approval.
	if err := s.UpdateContract(ctx, g, "fix", au); err != nil {
		t.Fatalf("a draft again, so editable: %v", err)
	}
}

func TestLifecycleExt_InvalidateApprovalCommand(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "legal-lead-1"}

	d := mustDraft(t, s, ctx)
	if _, err := s.InvalidateApproval(ctx, d.ContractID, "x", au); !errors.Is(err, domain.ErrApprovalNotInvalidatable) {
		t.Fatalf("a draft has no approval: %v", err)
	}
	c := mustApproved(t, s, ctx, "", "")
	out, err := s.InvalidateApproval(ctx, c.ContractID, "protected term changed", au)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != domain.ContractStatusDraft || out.SubmittedBy != nil || out.GovernanceDecisionID != nil {
		t.Fatalf("not reset: %+v", out)
	}
}

func TestLifecycleExt_CompareVersions(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "drafter-1"}

	c := mustDraft(t, s, ctx)
	c.Title, c.TotalValue = "Cloud Services Agreement v2", 75000
	if err := s.UpdateContract(ctx, c, "raise value", au); err != nil {
		t.Fatal(err)
	}
	cmp, err := s.CompareVersions(ctx, c.ContractID, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	changed := map[string]domain.FieldChange{}
	for _, f := range cmp.Changes {
		changed[f.Field] = f
	}
	if changed["title"].Status != "CHANGED" || changed["total_value"].Status != "CHANGED" || cmp.Identical {
		t.Fatalf("changes = %+v", cmp.Changes)
	}
	if _, ok := changed["currency"]; ok {
		t.Fatal("an unchanged field was reported")
	}

	// A version written before terms were captured cannot be compared on them, and says so.
	// (A stored version is immutable; the fixture steps round the guard as the table owner to fake a legacy row.)
	for _, q := range []string{`ALTER TABLE contract_versions DISABLE TRIGGER trg_contract_versions_immutability`,
		`UPDATE contract_versions SET content_captured=false WHERE contract_id='` + c.ContractID + `' AND version_number=1`,
		`ALTER TABLE contract_versions ENABLE TRIGGER trg_contract_versions_immutability`} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	cmp, _ = s.CompareVersions(ctx, c.ContractID, 1, 2)
	var notCaptured int
	for _, f := range cmp.Changes {
		if f.Status == "NOT_CAPTURED" {
			notCaptured++
		}
	}
	if notCaptured != 6 {
		t.Fatalf("NOT_CAPTURED fields = %d, want 6: %+v", notCaptured, cmp.Changes)
	}
	if _, err := s.CompareVersions(ctx, c.ContractID, 1, 99); !errors.Is(err, domain.ErrVersionNotFound) {
		t.Fatalf("missing version: %v", err)
	}
}

func TestLifecycleExt_Novation(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "legal-lead-1"}
	req := domain.NovateRequest{Kind: "NOVATION", ToCounterpartyID: "cp-002", ToCounterpartyName: "Beta Cloud", EffectiveOn: "2026-07-01",
		Reason: "counterparty merger", ConsentEvidenceRef: "vault://novation-deed-9"}

	c := mustApproved(t, s, ctx, "", "")
	if _, _, err := s.Novate(ctx, c.ContractID, req, au); !errors.Is(err, domain.ErrNovationStatus) {
		t.Fatalf("an approved contract is not effective: %v", err)
	}
	if _, err := s.SendForSignature(ctx, c.ContractID, au); err != nil {
		t.Fatal(err)
	}
	allowExec(t, ctx, c)
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "cp"}, au); err != nil {
		t.Fatal(err)
	}
	out, n, err := s.Novate(ctx, c.ContractID, req, au)
	if err != nil {
		t.Fatal(err)
	}
	if out.CounterpartyID != "cp-002" || out.Status != domain.ContractStatusEffective || n.FromCounterpartyID != "cp-001" || n.ContractVersion != out.Version {
		t.Fatalf("novated = %+v / %+v", out, n)
	}
	if _, _, err := s.Novate(ctx, c.ContractID, req, au); err == nil {
		t.Fatal("novating to the party already on the contract must be refused")
	}
	ns, _ := s.ListNovations(ctx, c.ContractID)
	if len(ns) != 1 {
		t.Fatalf("novations = %d", len(ns))
	}
	// Append-only.
	if _, err := pool.Exec(ctx, `UPDATE contract_novations SET reason='x'`); err == nil {
		t.Fatal("a novation row was edited")
	}
}

func TestLifecycleExt_Parties(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "drafter-1"}
	c := mustDraft(t, s, ctx)

	ps, err := s.ListParties(ctx, c.ContractID)
	if err != nil || len(ps) != 2 || ps[0].Source != "CONTRACT_RECORD" || ps[1].IdentityCheck != "NOT_CHECKED" {
		t.Fatalf("record parties = %+v, %v", ps, err)
	}
	p, err := s.AddParty(ctx, c.ContractID, domain.AddPartyRequest{Role: "GUARANTOR", Name: "Parent Co"}, au)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE contract_parties SET name='Other'`); err == nil {
		t.Fatal("a party was edited")
	}
	if _, err := s.EndParty(ctx, c.ContractID, p.PartyID, domain.EndPartyRequest{EndedOn: "2026-06-30", Reason: "released"}, au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.EndParty(ctx, c.ContractID, p.PartyID, domain.EndPartyRequest{EndedOn: "2026-06-30", Reason: "again"}, au); !errors.Is(err, domain.ErrPartyEnded) {
		t.Fatalf("ending twice: %v", err)
	}
	if _, err := s.EndParty(ctx, c.ContractID, "cpt-missing", domain.EndPartyRequest{EndedOn: "2026-06-30", Reason: "x"}, au); !errors.Is(err, domain.ErrPartyNotFound) {
		t.Fatalf("missing party: %v", err)
	}
	if _, err := s.ListParties(tenantCtx("tenant-b"), c.ContractID); !errors.Is(err, domain.ErrContractNotFound) {
		t.Fatalf("cross-tenant parties: %v", err)
	}
}

func TestLifecycleExt_PolicyDrivenReviewsGateApproval(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	min := 10000.0
	if _, err := s.CreateReviewPolicy(ctx, domain.CreateReviewPolicyRequest{ContractType: "VENDOR", MinValue: &min, ReviewKind: "FINANCE"}, store.Audit{ActorID: "admin-1"}); err != nil {
		t.Fatal(err)
	}
	// A policy for another type does not apply.
	if _, err := s.CreateReviewPolicy(ctx, domain.CreateReviewPolicyRequest{ContractType: "NDA", ReviewKind: "PRIVACY"}, store.Audit{ActorID: "admin-1"}); err != nil {
		t.Fatal(err)
	}

	c := mustDraft(t, s, ctx) // VENDOR, 50000
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	req, err := s.ReviewRequirements(ctx, c.ContractID)
	if err != nil || len(req.Required) != 1 || req.Required[0] != "FINANCE" || len(req.Outstanding) != 1 {
		t.Fatalf("requirements = %+v, %v", req, err)
	}
	_, err = s.ApproveContractSealed(ctx, c.ContractID, "dec-1", "", "", store.Audit{ActorID: "legal-lead-1"})
	if !errors.Is(err, domain.ErrReviewsOutstanding) || !strings.Contains(err.Error(), "FINANCE") {
		t.Fatalf("approve without the review: %v", err)
	}

	rv, err := s.RequestReview(ctx, c.ContractID, domain.RequestReviewRequest{ReviewKind: "FINANCE"}, store.Audit{ActorID: "drafter-1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestReview(ctx, c.ContractID, domain.RequestReviewRequest{ReviewKind: "FINANCE"}, store.Audit{ActorID: "drafter-1"}); !errors.Is(err, domain.ErrReviewDuplicate) {
		t.Fatalf("duplicate request: %v", err)
	}
	dec := domain.DecideReviewRequest{Decision: "APPROVED", Note: "within budget"}
	if _, err := s.DecideReview(ctx, c.ContractID, rv.ReviewID, dec, store.Audit{ActorID: "drafter-1"}); !errors.Is(err, domain.ErrReviewSelfDecision) {
		t.Fatalf("requester deciding: %v", err)
	}
	if _, err := s.DecideReview(ctx, c.ContractID, rv.ReviewID, dec, store.Audit{ActorID: "finance-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DecideReview(ctx, c.ContractID, rv.ReviewID, dec, store.Audit{ActorID: "finance-2"}); !errors.Is(err, domain.ErrReviewNotDecidable) {
		t.Fatalf("deciding twice: %v", err)
	}
	if _, err := s.ApproveContractSealed(ctx, c.ContractID, "dec-1", "", "", store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("approve with the review: %v", err)
	}
}

func TestLifecycleExt_ReviewGoesStaleWhenContractChanges(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	if _, err := s.CreateReviewPolicy(ctx, domain.CreateReviewPolicyRequest{ReviewKind: "SECURITY"}, store.Audit{ActorID: "admin-1"}); err != nil {
		t.Fatal(err)
	}
	c := mustDraft(t, s, ctx)
	rv, _ := s.RequestReview(ctx, c.ContractID, domain.RequestReviewRequest{ReviewKind: "SECURITY"}, store.Audit{ActorID: "drafter-1"})
	if _, err := s.DecideReview(ctx, c.ContractID, rv.ReviewID, domain.DecideReviewRequest{Decision: "APPROVED", Note: "ok"}, store.Audit{ActorID: "sec-1"}); err != nil {
		t.Fatal(err)
	}
	// The contract changes: the review belonged to the version before.
	c.Title = "changed after review"
	if err := s.UpdateContract(ctx, c, "edit", store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitReview(ctx, c.ContractID, store.Audit{ActorID: "drafter-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveContractSealed(ctx, c.ContractID, "dec-1", "", "", store.Audit{ActorID: "legal-lead-1"}); !errors.Is(err, domain.ErrReviewsOutstanding) {
		t.Fatalf("a review of the earlier version satisfied approval: %v", err)
	}
	// A retired policy stops being asked for.
	ps, _ := s.ListReviewPolicies(ctx, false)
	if _, err := s.RetireReviewPolicy(ctx, ps[0].PolicyID, store.Audit{ActorID: "admin-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RetireReviewPolicy(ctx, ps[0].PolicyID, store.Audit{ActorID: "admin-1"}); !errors.Is(err, domain.ErrPolicyRetired) {
		t.Fatalf("retiring twice: %v", err)
	}
	if _, err := s.ApproveContractSealed(ctx, c.ContractID, "dec-1", "", "", store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("no policy left, approval should pass: %v", err)
	}
}

func TestLifecycleExt_ClauseLinks(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "drafter-1"}
	ver, st, h := 3, "ACTIVE", hashA
	active := domain.ClauseSnapshot{Check: "ACTIVE", Version: &ver, Status: &st, TextHash: &h}

	c := mustDraft(t, s, ctx)
	l1, err := s.LinkClause(ctx, c.ContractID, domain.LinkClauseRequest{ClauseID: "cl-1"}, active, au)
	if err != nil || l1.ClauseCheck != "ACTIVE" || *l1.ClauseVersion != 3 {
		t.Fatalf("link = %+v, %v", l1, err)
	}
	if _, err := s.LinkClause(ctx, c.ContractID, domain.LinkClauseRequest{ClauseID: "cl-1"}, active, au); !errors.Is(err, domain.ErrClauseLinkDuplicate) {
		t.Fatalf("duplicate link: %v", err)
	}
	// Not configured: stored as NOT_CHECKED, never as usable.
	l2, err := s.LinkClause(ctx, c.ContractID, domain.LinkClauseRequest{ClauseID: "cl-2"}, domain.ClauseSnapshot{}, au)
	if err != nil || l2.ClauseCheck != "NOT_CHECKED" {
		t.Fatalf("unchecked link = %+v, %v", l2, err)
	}
	// A clause that is not active blocks approval until removed.
	bad, _ := s.LinkClause(ctx, c.ContractID, domain.LinkClauseRequest{ClauseID: "cl-old"}, domain.ClauseSnapshot{Check: "NOT_ACTIVE"}, au)
	if _, err := s.SubmitReview(ctx, c.ContractID, au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveContractSealed(ctx, c.ContractID, "dec-1", "", "", store.Audit{ActorID: "legal-lead-1"}); !errors.Is(err, domain.ErrClauseNotUsable) {
		t.Fatalf("approve with a retired clause: %v", err)
	}
	if _, err := s.RemoveClauseLink(ctx, c.ContractID, bad.LinkID, "replaced", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveClauseLink(ctx, c.ContractID, bad.LinkID, "again", au); !errors.Is(err, domain.ErrClauseLinkNotFound) {
		t.Fatalf("removing twice: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE contract_clauses SET clause_check='ACTIVE' WHERE clause_id='cl-2'`); err == nil {
		t.Fatal("a stored clause check was rewritten")
	}
	if _, err := s.ApproveContractSealed(ctx, c.ContractID, "dec-1", "", "", store.Audit{ActorID: "legal-lead-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	// After approval the clause set is part of the approved version.
	if _, err := s.LinkClause(ctx, c.ContractID, domain.LinkClauseRequest{ClauseID: "cl-3"}, active, au); !errors.Is(err, domain.ErrClauseLinkContractState) {
		t.Fatalf("link after approval: %v", err)
	}
	live, _ := s.ListClauseLinks(ctx, c.ContractID, false)
	all, _ := s.ListClauseLinks(ctx, c.ContractID, true)
	if len(live) != 2 || len(all) != 3 {
		t.Fatalf("live=%d all=%d", len(live), len(all))
	}
	use, err := s.ListClauseUsage(ctx, "cl-1")
	if err != nil || len(use) != 1 || use[0].ContractStatus != "APPROVED" {
		t.Fatalf("usage = %+v, %v", use, err)
	}
	if use, _ := s.ListClauseUsage(tenantCtx("tenant-b"), "cl-1"); len(use) != 0 {
		t.Fatalf("cross-tenant usage leaked %d rows", len(use))
	}
}

func TestLifecycleExt_Archive(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "legal-lead-1"}

	c := mustApproved(t, s, ctx, "", "")
	if _, err := s.ArchiveContract(ctx, c.ContractID, "tidy", au); !errors.Is(err, domain.ErrArchiveStatus) {
		t.Fatalf("archiving a live contract: %v", err)
	}
	if _, err := s.SendForSignature(ctx, c.ContractID, au); err != nil {
		t.Fatal(err)
	}
	allowExec(t, ctx, c)
	if _, err := s.RecordExecution(ctx, c.ContractID, &domain.RecordExecutionRequest{SignedBy: "cp"}, au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TerminateContract(ctx, c.ContractID, &domain.TerminateContractRequest{TerminationNote: "done"}, au); err != nil {
		t.Fatal(err)
	}
	out, err := s.ArchiveContract(ctx, c.ContractID, "retention period started", au)
	if err != nil || out.Status != domain.ContractStatusArchived {
		t.Fatalf("archive = %+v, %v", out, err)
	}
	tr, _ := s.ListApprovalTrail(ctx, c.ContractID)
	if tr.Trail[len(tr.Trail)-1].Event != domain.TrailArchived {
		t.Fatalf("trail does not end with ARCHIVED: %+v", tr.Trail)
	}
	if _, err := s.TerminateContract(ctx, c.ContractID, &domain.TerminateContractRequest{TerminationNote: "x"}, au); err == nil {
		t.Fatal("an archived contract accepted a command")
	}
}
