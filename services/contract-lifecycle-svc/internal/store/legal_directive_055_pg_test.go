package store_test

// ZS-LEG-DEC-055 store tests (need TEST_DATABASE_URL): L8/L9/L10 policy approval and retirement, S10 pack lookup record,
// L17 historical evidence. Pack ids, actors, dates and references are SYNTHETIC test data.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/packregistry"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// q55Verified is what a successful jurisdiction-rules-svc lookup records (the handler makes the real call).
var q55Verified = packregistry.Result{Status: packregistry.Verified, PackID: "TEST-PACK", Version: "0.0.1-test", PackState: "CERTIFIED", CheckedAt: time.Now().UTC()}

func q55Date(days int) string { return time.Now().UTC().AddDate(0, 0, days).Format("2006-01-02") }

func q55Reason(t *testing.T, err error, status int, code string) {
	t.Helper()
	var re *domain.IPReviewError
	if !errors.As(err, &re) || re.Code != code || re.Status != status {
		t.Fatalf("want %d %s, got %v", status, code, err)
	}
}

func TestL8_S10_ApprovalNeedsAPackThatWasLookedUpAndVerified(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())

	mk := func(key string) *domain.IPReviewPackConstraint {
		c, err := (&domain.CreateIPReviewPackConstraintRequest{ConstraintKey: key, Jurisdiction: "GB", Requirement: domain.PackRequireNone, PackID: "TEST-PACK",
			PackVersion: "0.0.1-test", LegalSourceRef: "synthetic", EffectiveFrom: "2000-01-01"}).Build()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CreateIPReviewPackConstraint(ctx, c, q15Author); err != nil {
			t.Fatal(err)
		}
		return c
	}
	// A lookup that did not verify the pack refuses the certification, whatever the reason, and records nothing.
	c := mk("GB-NONE")
	for _, st := range []packregistry.Status{packregistry.NotConfigured, packregistry.Unavailable, packregistry.NotFound, packregistry.NotApproved,
		packregistry.NotApplicable, packregistry.NotEffective, packregistry.VersionMismatch} {
		lk := packregistry.Result{Status: st, Reason: "synthetic"}
		_, err := s.CertifyIPReviewPackConstraint(store.WithPackLookup(store.WithExpectedVersion(ctx, 1), lk), c.ConstraintID, "", q15Approver)
		var re *domain.IPReviewError
		if !errors.As(err, &re) || re.Status != 422 || re.Code != lk.Code() {
			t.Fatalf("%s: %v", st, err)
		}
	}
	cur, _ := s.GetIPReviewPackConstraint(ctx, c.ConstraintID)
	if cur.Status != domain.PackStatusDraft || cur.PackLookupStatus != "NOT_CHECKED" {
		t.Fatalf("a refused certification changed the record: %+v", cur)
	}

	// Certified with NO lookup in the context (never done by the handler): recorded NOT_CHECKED, and a policy is not
	// approved against it (L8: approval only after a validated pack).
	unchecked, err := s.CertifyIPReviewPackConstraint(store.WithExpectedVersion(ctx, 1), c.ConstraintID, "", q15Approver)
	if err != nil || unchecked.PackLookupStatus != "NOT_CHECKED" || unchecked.PackLookupAt != nil {
		t.Fatalf("certify without lookup: %v %+v", err, unchecked)
	}
	req := domain.CreateIPReviewPolicyRequest{PolicyKey: "GB-12", Jurisdiction: "GB", CadenceUnit: "MONTHS", CadenceValue: 12, EffectiveFrom: "2026-01-01", Reason: "synthetic"}
	p, _ := req.Build()
	if err := s.CreateIPReviewPolicy(ctx, p, q15Author); err != nil {
		t.Fatal(err)
	}
	_, err = s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), p.PolicyID, "", q15Approver)
	q55Reason(t, err, 409, domain.CodePackNotValidated)

	// Retire it; a version certified with a VERIFIED lookup records the lookup and unblocks approval.
	if _, err := s.RetireIPReviewPackConstraint(store.WithExpectedVersion(ctx, 2), c.ConstraintID, "re-certify with a lookup", q5Retirer); err != nil {
		t.Fatal(err)
	}
	c2 := mk("GB-NONE") // next version of the same key
	ok, err := s.CertifyIPReviewPackConstraint(store.WithPackLookup(store.WithExpectedVersion(ctx, 1), q55Verified), c2.ConstraintID, "verified", q15Approver)
	if err != nil || ok.PackLookupStatus != "VERIFIED" || ok.PackLookupAt == nil || !strings.Contains(string(ok.PackLookupDetail), "TEST-PACK") {
		t.Fatalf("certify with lookup: %v %+v", err, ok)
	}
	// The recorded lookup is evidence: it is not rewritable after certification (content guard) and the record is kept.
	approved, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), p.PolicyID, "", q15Approver)
	if err != nil {
		t.Fatalf("approve against a verified pack: %v", err)
	}
	// L8: approval is an INTERNAL certification only; regulator verification is a separate, not-done field.
	if approved.CertificationScope != domain.CertificationScopeInternal || approved.RegulatorVerificationStatus != domain.RegulatorVerificationNotDone {
		t.Fatalf("approval scope: %+v", approved)
	}
	list, _ := s.ListIPReviewPackConstraints(ctx, "CERTIFIED", "")
	if len(list) != 1 || list[0].PackLookupStatus != "VERIFIED" {
		t.Fatalf("listed: %+v", list)
	}
}

func TestL10_RetirementSuccessorMustAlreadyBeInForce_FutureOnlyByGovernedException(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	q55VerifiedNone(t, s, ctx)
	today := q5Today()

	old := q5Policy(t, s, ctx, "OLD", "", "", "MONTHS", 12, "2000-01-01")
	fut := q5Policy(t, s, ctx, "FUT", "", "", "MONTHS", 6, q55Date(30))
	now := q5Policy(t, s, ctx, "NOW", "", "", "MONTHS", 6, "2001-01-01")
	draft := q5Draft(t, s, ctx, "DRAFTSUCC", "", "MONTHS", 6, "2002-01-01")

	// A future-dated successor without the exception route is blocked with its own code, and never retires the policy.
	imp, err := s.PreviewIPReviewPolicyRetirement(ctx, old.PolicyID, fut.PolicyID, "", today)
	if err != nil || !imp.Blocked || imp.BlockedCode != domain.CodeRetirementSuccessorLate || imp.SuccessorInForce || imp.ExceptionRoute {
		t.Fatalf("preview future successor: %v %+v", err, imp)
	}
	cur, _ := s.GetIPReviewPolicy(ctx, old.PolicyID)
	_, err = s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, cur.RowVersion), old.PolicyID,
		domain.RetireIPReviewPolicyRequest{Reason: "r", SuccessorPolicyID: fut.PolicyID, ImpactDigest: imp.Digest}, today, q5Retirer)
	q55Reason(t, err, 422, domain.CodeRetirementSuccessorLate)
	// A DRAFT successor is never in force, with or without an exception.
	for _, exc := range []string{"", "EXC-1"} {
		i, _ := s.PreviewIPReviewPolicyRetirement(ctx, old.PolicyID, draft.PolicyID, exc, today)
		if !i.Blocked || i.BlockedCode != domain.CodeRetirementSuccessorLate {
			t.Fatalf("draft successor exc=%q: %+v", exc, i)
		}
	}
	// An in-force successor needs no exception: naming one is refused.
	i, _ := s.PreviewIPReviewPolicyRetirement(ctx, old.PolicyID, now.PolicyID, "EXC-1", today)
	if !i.Blocked || !strings.Contains(i.BlockedReason, "no exception is needed") {
		t.Fatalf("in-force successor with an exception: %+v", i)
	}

	// The governed exception route: future-dated successor + exception ref.
	imp, _ = s.PreviewIPReviewPolicyRetirement(ctx, old.PolicyID, fut.PolicyID, "EXC-1", today)
	if imp.Blocked || !imp.ExceptionRoute || imp.SuccessorInForce {
		t.Fatalf("exception preview: %+v", imp)
	}
	retire := func(a store.Audit, mutate func(*domain.RetireIPReviewPolicyRequest)) (*store.RetireResult, error) {
		req := domain.RetireIPReviewPolicyRequest{Reason: "replaced", SuccessorPolicyID: fut.PolicyID, ExceptionRef: "EXC-1", ImpactDigest: imp.Digest,
			RiskAcceptanceRef: "RA-2026-9", RiskAcceptedBy: "cro-1", ExceptionExpiresOn: q55Date(60), CompensatingControls: []string{"weekly manual review of OLD scope"}}
		if mutate != nil {
			mutate(&req)
		}
		cur, _ := s.GetIPReviewPolicy(ctx, old.PolicyID)
		return s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, cur.RowVersion), old.PolicyID, req, today, a)
	}
	for name, mutate := range map[string]func(*domain.RetireIPReviewPolicyRequest){
		"no signed risk acceptance": func(r *domain.RetireIPReviewPolicyRequest) { r.RiskAcceptanceRef = "" },
		"no acceptor":               func(r *domain.RetireIPReviewPolicyRequest) { r.RiskAcceptedBy = "" },
		"retirer accepts own risk":  func(r *domain.RetireIPReviewPolicyRequest) { r.RiskAcceptedBy = "Counsel-Retirer" },
		"no compensating controls":  func(r *domain.RetireIPReviewPolicyRequest) { r.CompensatingControls = nil },
		"no expiry":                 func(r *domain.RetireIPReviewPolicyRequest) { r.ExceptionExpiresOn = "" },
		"expired already":           func(r *domain.RetireIPReviewPolicyRequest) { r.ExceptionExpiresOn = q55Date(-1) },
		"waives law":                func(r *domain.RetireIPReviewPolicyRequest) { r.WaivesLaw = true },
	} {
		if _, err := retire(q5Retirer, mutate); err == nil {
			t.Errorf("%s: accepted", name)
		} else {
			q55Reason(t, err, 422, domain.CodeRetirementExceptionBad)
		}
	}
	// Independence (L9): neither the author nor the approver can retire, whatever the case or spacing of their id.
	for _, who := range []string{"counsel-author", " Counsel-Approver "} {
		_, err := retire(store.Audit{ActorID: who}, nil)
		q55Reason(t, err, 403, domain.CodeRetirementNotIndep)
	}
	if cur, _ := s.GetIPReviewPolicy(ctx, old.PolicyID); cur.Status != "APPROVED" {
		t.Fatalf("a refused retirement changed the policy: %+v", cur)
	}
	// An independent retirer with a complete exception retires it; the signed risk acceptance is stored, as stated.
	res, err := retire(q5Retirer, nil)
	if err != nil {
		t.Fatalf("retire by exception: %v", err)
	}
	ra := res.Policy.RetirementRiskAcceptance
	if res.Policy.Status != "RETIRED" || ra == nil || ra.RiskAcceptanceRef != "RA-2026-9" || ra.AcceptedBy != "cro-1" || ra.ExpiresOn != q55Date(60) ||
		len(ra.CompensatingControls) != 1 || ra.SignatureVerification != "NOT_CHECKED" || ra.WaivesLaw ||
		res.Policy.SuccessorPolicyID == nil || *res.Policy.SuccessorPolicyID != fut.PolicyID {
		t.Fatalf("retired policy: %+v %+v", res.Policy, ra)
	}
	back, _ := s.GetIPReviewPolicy(ctx, old.PolicyID)
	if back.RetirementRiskAcceptance == nil || back.RetirementRiskAcceptance.RiskAcceptanceRef != "RA-2026-9" {
		t.Fatalf("not persisted: %+v", back)
	}
	// The history snapshot carries the evidence too.
	hist, _ := s.ListIPReviewPolicyHistory(ctx, old.PolicyID)
	last := hist[len(hist)-1]
	if last.Action != "RETIRED" || last.Snapshot["retirement_risk_acceptance"] == nil {
		t.Fatalf("history: %+v", last)
	}
	// In-force successor with no exception still retires cleanly (the ordinary route is unchanged).
	other := q5Policy(t, s, ctx, "OTHER", "", "", "MONTHS", 12, "2003-01-01")
	if r := q5Retire(t, s, ctx, other, now.PolicyID, "", today); r.Policy.RetirementRiskAcceptance != nil {
		t.Fatalf("ordinary retirement carries a risk acceptance: %+v", r.Policy)
	}
}

func TestL10_ExceptionWithoutASuccessorStillNeedsTheEvidence(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	q55VerifiedNone(t, s, ctx)
	today := q5Today()
	old := q5Policy(t, s, ctx, "OLD", "", "", "MONTHS", 12, "2000-01-01")
	imp, _ := s.PreviewIPReviewPolicyRetirement(ctx, old.PolicyID, "", "EXC-9", today)
	cur, _ := s.GetIPReviewPolicy(ctx, old.PolicyID)
	_, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, cur.RowVersion), old.PolicyID,
		domain.RetireIPReviewPolicyRequest{Reason: "r", ExceptionRef: "EXC-9", ImpactDigest: imp.Digest}, today, q5Retirer)
	q55Reason(t, err, 422, domain.CodeRetirementExceptionBad)
	res, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, cur.RowVersion), old.PolicyID,
		domain.RetireIPReviewPolicyRequest{Reason: "r", ExceptionRef: "EXC-9", ImpactDigest: imp.Digest, RiskAcceptanceRef: "RA-1", RiskAcceptedBy: "cro",
			ExceptionExpiresOn: q55Date(10), CompensatingControls: []string{"manual review"}}, today, q5Retirer)
	if err != nil || res.Policy.RetirementRiskAcceptance == nil || res.Policy.RetirementExceptionRef == nil {
		t.Fatalf("%v %+v", err, res)
	}
}

// q55VerifiedNone makes the requirement known for every jurisdiction through a constraint certified with a verified lookup.
func q55VerifiedNone(t *testing.T, s *store.PgStore, ctx context.Context) {
	t.Helper()
	c, err := (&domain.CreateIPReviewPackConstraintRequest{ConstraintKey: "NONE-ALL", Jurisdiction: "*", Requirement: domain.PackRequireNone, PackID: "TEST-PACK",
		PackVersion: "0.0.1-test", LegalSourceRef: "synthetic", EffectiveFrom: "2000-01-01"}).Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateIPReviewPackConstraint(ctx, c, q15Author); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CertifyIPReviewPackConstraint(store.WithPackLookup(store.WithExpectedVersion(ctx, 1), q55Verified), c.ConstraintID, "", q15Approver); err != nil {
		t.Fatal(err)
	}
}

// ---- L17 ----

func TestL17_HistoricalEvidence_UnverifiedQuarantinedIndependentReview(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	c := approvedForExecution(t, s, ctx)
	intaker, reviewer := store.Audit{ActorID: "archivist-1"}, store.Audit{ActorID: "reviewer-1"}

	e, err := s.IntakeHistoricalEvidence(ctx, c.ContractID, domain.IntakeHistoricalEvidenceRequest{SourceReference: "archive box 4", Description: "scanned signature page",
		ExecutedOnStated: "2019-03-01", DocumentRef: "vault://d/11111111-2222-4333-8444-555555555555", DocumentSHA256: strings.Repeat("a", 64)}, "VERIFIED", intaker)
	if err != nil {
		t.Fatal(err)
	}
	if e.VerificationStatus != "UNVERIFIED" || e.QuarantineStatus != "QUARANTINED" || e.Provenance != "HISTORICAL_UNVERIFIED" || e.ClaimsValidExecution ||
		e.DocumentCheck != "VERIFIED" || e.IntakenBy != "archivist-1" || e.RowVersion != 1 {
		t.Fatalf("intake: %+v", e)
	}
	// Recording evidence never moves the contract: no execution date, status unchanged.
	got, _ := s.GetContract(ctx, c.ContractID)
	if got.ExecutedAt != nil || got.Status != c.Status || got.Version != c.Version {
		t.Fatalf("the contract moved: %+v", got)
	}
	// The intaker cannot review their own record (checked before and independent of any role).
	var he *domain.HistoricalError
	_, err = s.ReviewHistoricalEvidence(store.WithExpectedVersion(ctx, 1), c.ContractID, e.EvidenceID, domain.ReviewHistoricalEvidenceRequest{Decision: "RELEASE_UNVERIFIED", Note: "n"}, store.Audit{ActorID: " ARCHIVIST-1 "})
	if !errors.As(err, &he) || he.Code != domain.CodeHistoricalEvidenceSelfReview || he.Status != 403 {
		t.Fatalf("self review: %v", err)
	}
	var vc *domain.VersionConflict
	if _, err = s.ReviewHistoricalEvidence(store.WithExpectedVersion(ctx, 7), c.ContractID, e.EvidenceID, domain.ReviewHistoricalEvidenceRequest{Decision: "REJECT", Note: "n"}, reviewer); !errors.As(err, &vc) {
		t.Fatalf("stale version: %v", err)
	}
	rel, err := s.ReviewHistoricalEvidence(store.WithExpectedVersion(ctx, 1), c.ContractID, e.EvidenceID, domain.ReviewHistoricalEvidenceRequest{Decision: "RELEASE_UNVERIFIED", Note: "legible"}, reviewer)
	if err != nil || rel.QuarantineStatus != "RELEASED_UNVERIFIED" || rel.VerificationStatus != "UNVERIFIED" || rel.ClaimsValidExecution || rel.ReviewedBy == nil || *rel.ReviewedBy != "reviewer-1" || rel.RowVersion != 2 {
		t.Fatalf("release: %v %+v", err, rel)
	}
	// Released is still an unverified reference: the contract is unexecuted, and a reviewed record is final.
	if got, _ := s.GetContract(ctx, c.ContractID); got.ExecutedAt != nil {
		t.Fatal("release executed the contract")
	}
	_, err = s.ReviewHistoricalEvidence(store.WithExpectedVersion(ctx, 2), c.ContractID, e.EvidenceID, domain.ReviewHistoricalEvidenceRequest{Decision: "REJECT", Note: "n"}, reviewer)
	if !errors.As(err, &he) || he.Code != domain.CodeHistoricalEvidenceFinal || he.Status != 409 {
		t.Fatalf("second review: %v", err)
	}
	if _, err := s.ReviewHistoricalEvidence(store.WithExpectedVersion(ctx, 1), c.ContractID, "nope", domain.ReviewHistoricalEvidenceRequest{Decision: "REJECT", Note: "n"}, reviewer); !errors.Is(err, domain.ErrHistoricalEvidenceNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	// A rejected one, and an unchecked document.
	e2, _ := s.IntakeHistoricalEvidence(ctx, c.ContractID, domain.IntakeHistoricalEvidenceRequest{SourceReference: "s", Description: "d"}, "bogus", intaker)
	if e2.DocumentCheck != "NOT_CHECKED" {
		t.Fatalf("document check: %+v", e2)
	}
	if r, err := s.ReviewHistoricalEvidence(store.WithExpectedVersion(ctx, 1), c.ContractID, e2.EvidenceID, domain.ReviewHistoricalEvidenceRequest{Decision: "REJECT", Note: "illegible"}, reviewer); err != nil || r.QuarantineStatus != "REJECTED" {
		t.Fatalf("reject: %v %+v", err, r)
	}
	list, err := s.ListHistoricalEvidence(ctx, c.ContractID)
	if err != nil || len(list) != 2 {
		t.Fatalf("list: %v %d", err, len(list))
	}
	// Tenant isolation.
	if other, _ := s.ListHistoricalEvidence(tenantCtx(q15Tenant()), c.ContractID); len(other) != 0 {
		t.Fatalf("another tenant sees %d", len(other))
	}
	// The database refuses what the service must never write: a valid-execution claim, a verified status, edits, deletes.
	for _, q := range []string{
		`UPDATE contract_historical_evidence SET claims_valid_execution = TRUE WHERE evidence_id='` + e.EvidenceID + `'`,
		`UPDATE contract_historical_evidence SET verification_status = 'VERIFIED' WHERE evidence_id='` + e.EvidenceID + `'`,
		`UPDATE contract_historical_evidence SET description = 'rewritten' WHERE evidence_id='` + e.EvidenceID + `'`,
		`UPDATE contract_historical_evidence SET quarantine_status = 'QUARANTINED', reviewed_by = NULL WHERE evidence_id='` + e.EvidenceID + `'`,
		`DELETE FROM contract_historical_evidence WHERE evidence_id='` + e.EvidenceID + `'`,
	} {
		if _, err := raw.Exec(context.Background(), q); err == nil {
			t.Errorf("statement succeeded: %s", q)
		}
	}
	// Same-actor review is also refused by the table (belt and braces), even bypassing the store.
	e3, _ := s.IntakeHistoricalEvidence(ctx, c.ContractID, domain.IntakeHistoricalEvidenceRequest{SourceReference: "s", Description: "d"}, "", intaker)
	if _, err := raw.Exec(context.Background(), `UPDATE contract_historical_evidence SET quarantine_status='RELEASED_UNVERIFIED', reviewed_by=intaken_by, reviewed_at=now() WHERE evidence_id='`+e3.EvidenceID+`'`); err == nil {
		t.Error("the table allowed the intaker to release their own record")
	}
}

// An import by source reference stores the content hash that was checked; scan_status keeps its meaning.
func TestL23_ImportSourceHashIsStoredWithTheProfile(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	c := newContract("le-us", "importer-1")
	c.JurisdictionProfile = domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", Provenance: domain.ProvenanceImportedUnverified,
		ImportSourceReference: "vault://documents/11111111-2222-4333-8444-555555555555", ImportSourceSHA256: strings.Repeat("ab", 32), ScanStatus: domain.ScanNotConfigured}
	if err := s.CreateContract(ctx, c, store.Audit{ActorID: "importer-1"}); err != nil {
		t.Fatal(err)
	}
	p, err := s.LoadJurisdictionProfile(ctx, c.ContractID)
	if err != nil || p.ImportSourceSHA256 != strings.Repeat("ab", 32) || p.ScanStatus != domain.ScanNotConfigured || p.Provenance != domain.ProvenanceImportedUnverified {
		t.Fatalf("%v %+v", err, p)
	}
}
