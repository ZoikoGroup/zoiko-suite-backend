package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"zoiko.io/clause-template-svc/internal/domain"
	"zoiko.io/clause-template-svc/internal/middleware"
	"zoiko.io/clause-template-svc/internal/store"
)

func actorCtx(tenant, actor string) context.Context {
	return store.WithAudit(middleware.WithTenant(context.Background(), tenant), store.Audit{ActorID: actor, CorrelationID: "c"})
}

func mkActive(t *testing.T, s *store.PgStore, tenant string, c *domain.Clause) *domain.Clause {
	t.Helper()
	ctx := actorCtx(tenant, "drafter-1")
	if err := s.CreateClause(ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitClauseForLegalReview(ctx, c.ClauseID, "drafter-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveClause(actorCtx(tenant, "legal-lead-1"), c.ClauseID, "legal-lead-1"); err != nil {
		t.Fatal(err)
	}
	a, err := s.ActivateClause(actorCtx(tenant, "legal-lead-1"), c.ClauseID, "legal-lead-1")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestLibraryExt_BodyHashIsKeptByTheDatabase(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	c := newClause("le-us", "drafter-1")
	if err := s.CreateClause(actorCtx("tenant-a", "drafter-1"), c); err != nil {
		t.Fatal(err)
	}
	ev, err := s.GetClauseEvidence(actorCtx("tenant-a", "x"), c.ClauseID)
	if err != nil {
		t.Fatal(err)
	}
	// sha256("All information shared shall remain confidential.")
	if len(ev.Clause.BodyHash) != 64 || ev.History[0].BodyHash != ev.Clause.BodyHash {
		t.Fatalf("hash = %q / %q", ev.Clause.BodyHash, ev.History[0].BodyHash)
	}
	if ev.History[0].ActorID == nil || *ev.History[0].ActorID != "drafter-1" {
		t.Fatalf("snapshot actor = %v", ev.History[0].ActorID)
	}
	c.Body = "A different text."
	if err := s.UpdateClause(actorCtx("tenant-a", "drafter-1"), c, "edit"); err != nil {
		t.Fatal(err)
	}
	ev2, _ := s.GetClauseEvidence(actorCtx("tenant-a", "x"), c.ClauseID)
	if ev2.Clause.BodyHash == ev.Clause.BodyHash {
		t.Fatal("the hash did not follow the text")
	}
	// Not another tenant's.
	if _, err := s.GetClauseEvidence(actorCtx("tenant-b", "x"), c.ClauseID); !errors.Is(err, domain.ErrClauseNotFound) {
		t.Fatalf("cross-tenant evidence read: %v", err)
	}
}

func TestLibraryExt_NewVersionSupersedesOnActivation(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	v1 := mkActive(t, s, "tenant-a", newClause("le-us", "drafter-1"))

	// A draft clause has nothing to make a version from.
	d := newClause("le-us", "drafter-1")
	_ = s.CreateClause(actorCtx("tenant-a", "drafter-1"), d)
	if _, err := s.NewClauseVersion(actorCtx("tenant-a", "drafter-1"), d.ClauseID); !errors.Is(err, domain.ErrNewVersionStatus) {
		t.Fatalf("version from a draft: %v", err)
	}

	v2, err := s.NewClauseVersion(actorCtx("tenant-a", "drafter-2"), v1.ClauseID)
	if err != nil {
		t.Fatal(err)
	}
	if v2.Status != domain.StatusDraft || v2.ClauseID == v1.ClauseID {
		t.Fatalf("new version = %+v", v2)
	}
	v2.Body = "All information shared shall remain strictly confidential for five years."
	if err := s.UpdateClause(actorCtx("tenant-a", "drafter-2"), v2, "extend term"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitClauseForLegalReview(actorCtx("tenant-a", "drafter-2"), v2.ClauseID, "drafter-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveClause(actorCtx("tenant-a", "legal-lead-1"), v2.ClauseID, "legal-lead-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActivateClause(actorCtx("tenant-a", "legal-lead-1"), v2.ClauseID, "legal-lead-1"); err != nil {
		t.Fatal(err)
	}
	old, _ := s.GetClause(actorCtx("tenant-a", "x"), v1.ClauseID)
	if old.Status != domain.StatusSuperseded || old.SupersededBy == nil || *old.SupersededBy != v2.ClauseID {
		t.Fatalf("the earlier version is %s / %v", old.Status, old.SupersededBy)
	}
	// The earlier version's text is untouched: an executed contract still points at what it executed.
	if old.Body != "All information shared shall remain confidential." {
		t.Fatalf("approved text was edited: %q", old.Body)
	}

	today := time.Now().UTC().Format("2006-01-02")
	asOf, err := s.GetClauseAsOf(actorCtx("tenant-a", "x"), v1.ClauseID, today)
	if err != nil {
		t.Fatal(err)
	}
	if asOf.Standing != domain.StandingSuperseded || asOf.InForce == nil || asOf.InForce.ClauseID != v2.ClauseID {
		t.Fatalf("as-of today: standing %s, in force %+v", asOf.Standing, asOf.InForce)
	}
	// Before it was approved, nothing was in force.
	past, _ := s.GetClauseAsOf(actorCtx("tenant-a", "x"), v1.ClauseID, "2020-01-01")
	if past.Standing != domain.StandingNotYetApproved || past.InForce != nil {
		t.Fatalf("as-of 2020: standing %s, in force %+v", past.Standing, past.InForce)
	}

	cmp, err := s.CompareClauseVersions(actorCtx("tenant-a", "x"), v2.ClauseID, 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if cmp.Identical || len(cmp.LinesAdded) != 1 || len(cmp.LinesRemoved) != 1 || cmp.FromHash == cmp.ToHash {
		t.Fatalf("comparison = %+v", cmp)
	}
	if _, err := s.CompareClauseVersions(actorCtx("tenant-a", "x"), v2.ClauseID, 1, 77); !errors.Is(err, domain.ErrClauseVersionMissing) {
		t.Fatalf("missing version: %v", err)
	}
}

func TestLibraryExt_FindApprovedBlocksOnNoneOrConflict(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	f := store.FindClauseFilter{Category: "CONFIDENTIALITY", JurisdictionID: "us-delaware", AsOf: time.Now().UTC().Format("2006-01-02")}
	got, err := s.FindApprovedClauses(actorCtx("tenant-a", "x"), f)
	if err != nil || len(got) != 0 {
		t.Fatalf("empty library: %v %v", got, err)
	}
	a := mkActive(t, s, "tenant-a", newClause("le-us", "drafter-1"))
	got, _ = s.FindApprovedClauses(actorCtx("tenant-a", "x"), f)
	if len(got) != 1 || got[0].ClauseID != a.ClauseID {
		t.Fatalf("one in force: %+v", got)
	}
	// Two unrelated clauses in force for the same category and jurisdiction is a conflict the caller must see.
	mkActive(t, s, "tenant-a", newClause("le-us", "drafter-1"))
	got, _ = s.FindApprovedClauses(actorCtx("tenant-a", "x"), f)
	if len(got) != 2 {
		t.Fatalf("conflict: %d", len(got))
	}
	// Contract type narrows; another tenant sees nothing.
	if got, _ := s.FindApprovedClauses(actorCtx("tenant-b", "x"), f); len(got) != 0 {
		t.Fatalf("cross-tenant find: %d", len(got))
	}
	// A retired clause is not in force after retirement.
	if _, err := s.RetireClause(actorCtx("tenant-a", "legal-lead-1"), a.ClauseID, "legal-lead-1"); err != nil {
		t.Fatal(err)
	}
	got, _ = s.FindApprovedClauses(actorCtx("tenant-a", "x"), f)
	if len(got) != 1 {
		t.Fatalf("after retiring one: %d", len(got))
	}
	if _, err := s.FindApprovedClauses(actorCtx("tenant-a", "x"), store.FindClauseFilter{Category: "X", JurisdictionID: "Y", AsOf: "soon"}); err == nil {
		t.Fatal("a bad date was accepted")
	}
}

func TestLibraryExt_AIAuthoredClauseNeedsHumanConfirmationToActivate(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := actorCtx("tenant-a", "drafter-1")
	c := newClause("le-us", "drafter-1")
	c.AuthoredByAI = true
	_ = s.CreateClause(ctx, c)
	_, _ = s.SubmitClauseForLegalReview(ctx, c.ClauseID, "drafter-1")
	if _, err := s.ApproveClause(actorCtx("tenant-a", "legal-lead-1"), c.ClauseID, "legal-lead-1"); err != nil {
		t.Fatal(err)
	}
	ev, _ := s.GetClauseEvidence(ctx, c.ClauseID)
	if ev.Clause.HumanReviewConfirmedBy == nil || *ev.Clause.HumanReviewConfirmedBy != "legal-lead-1" {
		t.Fatalf("approval did not record the human reviewer: %+v", ev.Clause.HumanReviewConfirmedBy)
	}
	// Remove the confirmation as if the row had been reached some other way: activation still refuses.
	if _, err := pool.Exec(ctx, `UPDATE clauses SET human_review_confirmed_by = NULL WHERE clause_id = $1`, c.ClauseID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ActivateClause(actorCtx("tenant-a", "legal-lead-1"), c.ClauseID, "legal-lead-1"); !errors.Is(err, domain.ErrHumanReviewRequired) {
		t.Fatalf("activating unconfirmed AI text: %v", err)
	}
}

func TestLibraryExt_MetadataAndPlaybook(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := actorCtx("tenant-a", "drafter-1")
	c := newClause("le-us", "drafter-1")
	_ = s.CreateClause(ctx, c)
	lang, risk, owner := "en-GB", "high", "General Counsel"
	tags, types := []string{"data-protection"}, []string{"msa"}
	m := domain.ClauseMetadata{Language: &lang, Risk: &risk, PolicyTags: &tags, ContractTypes: &types, ApprovalOwner: &owner}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	sum, err := s.UpdateClauseMetadata(ctx, c.ClauseID, m)
	if err != nil || *sum.Risk != "HIGH" || sum.ContractTypes[0] != "MSA" || *sum.Language != "en-GB" {
		t.Fatalf("metadata = %+v, %v", sum, err)
	}
	_, _ = s.SubmitClauseForLegalReview(ctx, c.ClauseID, "drafter-1")
	_, _ = s.ApproveClause(actorCtx("tenant-a", "legal-lead-1"), c.ClauseID, "legal-lead-1")
	if _, err := s.UpdateClauseMetadata(ctx, c.ClauseID, m); !errors.Is(err, domain.ErrWrongStatus) {
		t.Fatalf("metadata on an approved clause: %v", err)
	}
	if _, err := s.ActivateClause(actorCtx("tenant-a", "legal-lead-1"), c.ClauseID, "legal-lead-1"); err != nil {
		t.Fatal(err)
	}

	// An approved deviation rule with a fallback shows up under the clause; a rejected one does not.
	fb, req := "Cap liability at 12 months of fees", "General Counsel"
	r1 := &domain.DeviationRule{LegalEntityID: "le-us", ClauseID: &c.ClauseID, JurisdictionID: "us-delaware",
		RiskClassification: domain.RiskMedium, Description: "cap", ProposedBy: "drafter-1", FallbackText: &fb, ApprovalRequirement: &req}
	r2 := &domain.DeviationRule{LegalEntityID: "le-us", JurisdictionID: "us-delaware", RiskClassification: domain.RiskLow,
		Description: "general", ProposedBy: "drafter-1"}
	for _, r := range []*domain.DeviationRule{r1, r2} {
		if err := s.CreateDeviationRule(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ApproveDeviationRule(actorCtx("tenant-a", "legal-lead-1"), r1.DeviationID, "legal-lead-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RejectDeviationRule(ctx, r2.DeviationID, "no"); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("proposer rejecting their own rule: %v", err)
	}
	if _, err := s.RejectDeviationRule(actorCtx("tenant-a", "legal-lead-1"), r2.DeviationID, "too broad"); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format("2006-01-02")
	pb, err := s.GetPlaybook(ctx, "us-delaware", "", today)
	if err != nil || len(pb.Entries) != 1 || len(pb.Entries[0].DeviationRules) != 1 || pb.Entries[0].DeviationRules[0].FallbackText == nil ||
		len(pb.GeneralDeviationRules) != 0 || len(pb.Conflicts) != 0 {
		t.Fatalf("playbook = %+v, %v", pb, err)
	}
	if _, err := s.RetireDeviationRule(actorCtx("tenant-a", "legal-lead-1"), r1.DeviationID, "superseded policy"); err != nil {
		t.Fatal(err)
	}
	pb, _ = s.GetPlaybook(ctx, "us-delaware", "", today)
	if len(pb.Entries[0].DeviationRules) != 0 {
		t.Fatal("a retired deviation rule is still in the playbook")
	}
	if _, err := s.RetireDeviationRule(actorCtx("tenant-a", "legal-lead-1"), r1.DeviationID, "again"); !errors.Is(err, domain.ErrWrongStatus) {
		t.Fatalf("retiring twice: %v", err)
	}
	// Two clauses in force for one category show as a conflict.
	mkActive(t, s, "tenant-a", newClause("le-us", "drafter-1"))
	pb, _ = s.GetPlaybook(ctx, "us-delaware", "", today)
	if len(pb.Conflicts) != 1 || pb.Conflicts[0] != "CONFIDENTIALITY" {
		t.Fatalf("conflicts = %v", pb.Conflicts)
	}
}

func TestLibraryExt_TemplateClauseGateAndArchive(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := actorCtx("tenant-a", "drafter-1")
	good := mkActive(t, s, "tenant-a", newClause("le-us", "drafter-1"))
	tmpl := &domain.ContractTemplate{LegalEntityID: "le-us", Title: "NDA", ContractType: "NDA",
		ClauseIDs: []string{good.ClauseID, "cls-missing"}, JurisdictionID: "us-delaware", EffectiveFrom: "2026-01-01", CreatedBy: "drafter-1"}
	if err := s.CreateTemplate(ctx, tmpl); err != nil {
		t.Fatal(err)
	}
	today := time.Now().UTC().Format("2006-01-02")
	probs, err := s.TemplateClauseProblems(ctx, tmpl.TemplateID, today)
	if err != nil || len(probs) != 1 || probs[0].ClauseID != "cls-missing" || probs[0].Problem != "NOT_FOUND" {
		t.Fatalf("problems = %+v, %v", probs, err)
	}
	tmpl.ClauseIDs = []string{good.ClauseID}
	if err := s.UpdateTemplate(ctx, tmpl); err != nil {
		t.Fatal(err)
	}
	if probs, _ := s.TemplateClauseProblems(ctx, tmpl.TemplateID, today); len(probs) != 0 {
		t.Fatalf("problems after fixing: %+v", probs)
	}
	if _, err := s.ArchiveTemplate(ctx, tmpl.TemplateID); !errors.Is(err, domain.ErrWrongStatus) {
		t.Fatalf("archiving a draft template: %v", err)
	}
	if _, err := s.ApproveTemplate(actorCtx("tenant-a", "lead"), tmpl.TemplateID, "lead"); err != nil {
		t.Fatal(err)
	}
	if a, err := s.ArchiveTemplate(actorCtx("tenant-a", "lead"), tmpl.TemplateID); err != nil || a.Status != domain.StatusArchived {
		t.Fatalf("archive = %+v, %v", a, err)
	}
	_ = strings.ToUpper
}
