package store_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// CTO round 2 directive Q5 (floor, anchor, retirement, automatic schedules). Runs only with TEST_DATABASE_URL. Pack ids,
// jurisdictions, cadences and dates are SYNTHETIC test data, not legal content.

var q5Retirer = store.Audit{ActorID: "counsel-retirer"}

func q5Today() string { return time.Now().UTC().Format("2006-01-02") }

// q5Policy drafts a policy with a jurisdiction and legal anchor and approves it.
func q5Policy(t *testing.T, s *store.PgStore, ctx context.Context, key, jur, anchor, unit string, value int, from string) *domain.IPReviewPolicy {
	t.Helper()
	req := domain.CreateIPReviewPolicyRequest{PolicyKey: key, Jurisdiction: jur, LegalAnchor: anchor, CadenceUnit: unit, CadenceValue: value, EffectiveFrom: from, Reason: "synthetic test policy"}
	p, err := req.Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateIPReviewPolicy(ctx, p, q15Author); err != nil {
		t.Fatalf("create %s: %v", key, err)
	}
	out, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, p.RowVersion), p.PolicyID, "ok", q15Approver)
	if err != nil {
		t.Fatalf("approve %s: %v", key, err)
	}
	return out
}

func q5Draft(t *testing.T, s *store.PgStore, ctx context.Context, key, jur, unit string, value int, from string) *domain.IPReviewPolicy {
	t.Helper()
	req := domain.CreateIPReviewPolicyRequest{PolicyKey: key, Jurisdiction: jur, CadenceUnit: unit, CadenceValue: value, EffectiveFrom: from, Reason: "synthetic test policy"}
	p, err := req.Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateIPReviewPolicy(ctx, p, q15Author); err != nil {
		t.Fatal(err)
	}
	return p
}

func q5Retire(t *testing.T, s *store.PgStore, ctx context.Context, p *domain.IPReviewPolicy, successor, exception, today string) *store.RetireResult {
	t.Helper()
	imp, err := s.PreviewIPReviewPolicyRetirement(ctx, p.PolicyID, successor, exception, today)
	if err != nil || imp.Blocked {
		t.Fatalf("preview: %v %+v", err, imp)
	}
	cur, _ := s.GetIPReviewPolicy(ctx, p.PolicyID)
	req := domain.RetireIPReviewPolicyRequest{Reason: "replaced", SuccessorPolicyID: successor, ExceptionRef: exception, ImpactDigest: imp.Digest}
	if exception != "" { // directive L10: the governed exception carries signed risk acceptance, expiry and compensating controls
		d, _ := time.Parse("2006-01-02", today)
		req.RiskAcceptanceRef, req.RiskAcceptedBy, req.ExceptionExpiresOn = "RA-TEST-1", "risk-owner-1", d.AddDate(0, 0, 30).Format("2006-01-02")
		req.CompensatingControls = []string{"synthetic manual review"}
	}
	res, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, cur.RowVersion), p.PolicyID, req, today, q5Retirer)
	if err != nil {
		t.Fatalf("retire: %v", err)
	}
	return res
}

// q5Backdate makes a test asset look like it entered the register days ago. created_at is immutable in production, so the
// guard trigger is switched off for this one statement, in a transaction, by the test's owner connection.
func q5Backdate(t *testing.T, raw *pgxpool.Pool, assetID string, days int) {
	t.Helper()
	ctx := context.Background()
	tx, err := raw.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{
		`ALTER TABLE ip_assets DISABLE TRIGGER USER`,
		fmt.Sprintf(`UPDATE ip_assets SET created_at = now() - interval '%d days' WHERE asset_id = '%s'`, days, assetID),
		`ALTER TABLE ip_assets ENABLE TRIGGER USER`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestQ5_PolicyApprovalNeedsAKnownRequirementAndRespectsTheFloor(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	var re *domain.IPReviewError

	// no certified record: the legal requirement is UNKNOWN, which blocks approval (it is not read as "none")
	p := q5Draft(t, s, ctx, "GB-12", "GB", "MONTHS", 12, "2026-01-01")
	if _, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), p.PolicyID, "", q15Approver); !errors.As(err, &re) || re.Code != domain.CodePackRequirementNone || re.Status != 409 {
		t.Fatalf("approved with an unknown requirement: %v", err)
	}
	// a certified pack record is maker-checker: the author cannot certify
	req := domain.CreateIPReviewPackConstraintRequest{ConstraintKey: "GB-MAX", Jurisdiction: "GB", Requirement: domain.PackRequireMaxInterval, MaxUnit: "MONTHS", MaxValue: 6,
		PackID: "TEST-PACK", PackVersion: "0.0.1-test", LegalSourceRef: "synthetic", EffectiveFrom: "2020-01-01"}
	c, err := req.Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateIPReviewPackConstraint(ctx, c, q15Author); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CertifyIPReviewPackConstraint(store.WithPackLookup(store.WithExpectedVersion(ctx, 1), q55Verified), c.ConstraintID, "", q15Author); !errors.As(err, &re) || re.Code != domain.CodePackSelfCertify || re.Status != 403 {
		t.Fatalf("author certified: %v", err)
	}
	var vc *domain.VersionConflict
	if _, err := s.CertifyIPReviewPackConstraint(store.WithPackLookup(store.WithExpectedVersion(ctx, 9), q55Verified), c.ConstraintID, "", q15Approver); !errors.As(err, &vc) {
		t.Fatalf("stale certify: %v", err)
	}
	cert, err := s.CertifyIPReviewPackConstraint(store.WithPackLookup(store.WithExpectedVersion(ctx, 1), q55Verified), c.ConstraintID, "pack owner", q15Approver)
	if err != nil || cert.Status != domain.PackStatusCertified || cert.PackID != "TEST-PACK" || cert.PackVersion != "0.0.1-test" {
		t.Fatalf("certify: %v %+v", err, cert)
	}
	// the certified content cannot be edited, and the record is never deleted
	for _, q := range []string{
		`UPDATE ip_review_pack_constraints SET max_value=24 WHERE constraint_id='` + c.ConstraintID + `'`,
		`UPDATE ip_review_pack_constraints SET pack_version='9' WHERE constraint_id='` + c.ConstraintID + `'`,
		`DELETE FROM ip_review_pack_constraints WHERE constraint_id='` + c.ConstraintID + `'`,
	} {
		if _, err := raw.Exec(context.Background(), q); err == nil {
			t.Errorf("statement succeeded: %s", q)
		}
	}
	// a second certified record for the same scope and date is a conflict
	dup, _ := (&domain.CreateIPReviewPackConstraintRequest{ConstraintKey: "GB-MAX-2", Jurisdiction: "GB", Requirement: domain.PackRequireNone, PackID: "TEST-PACK", PackVersion: "0.0.2-test", LegalSourceRef: "s", EffectiveFrom: "2020-01-01"}).Build()
	if err := s.CreateIPReviewPackConstraint(ctx, dup, q15Author); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CertifyIPReviewPackConstraint(store.WithPackLookup(store.WithExpectedVersion(ctx, 1), q55Verified), dup.ConstraintID, "", q15Approver); !errors.As(err, &re) || re.Code != domain.CodePackConflict {
		t.Fatalf("duplicate scope and date: %v", err)
	}

	// 12 months is looser than the certified 6: refused, with the pack named; 6 and 3 are fine
	if _, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), p.PolicyID, "", q15Approver); !errors.As(err, &re) || re.Code != domain.CodePolicyBelowFloor {
		t.Fatalf("looser than the floor: %v", err)
	}
	q5Policy(t, s, ctx, "GB-6", "GB", "", "MONTHS", 6, "2026-01-01")
	q5Policy(t, s, ctx, "GB-3", "GB", "", "MONTHS", 3, "2026-02-01")
	// a policy for a jurisdiction with no record is still blocked
	fr := q5Draft(t, s, ctx, "FR-6", "FR", "MONTHS", 6, "2026-01-01")
	if _, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), fr.PolicyID, "", q15Approver); !errors.As(err, &re) || re.Code != domain.CodePackRequirementNone {
		t.Fatalf("FR approved with no record: %v", err)
	}
	// retiring the certified record puts the requirement back to unknown
	if _, err := s.RetireIPReviewPackConstraint(store.WithExpectedVersion(ctx, 2), c.ConstraintID, "pack superseded", q5Retirer); err != nil {
		t.Fatal(err)
	}
	gb := q5Draft(t, s, ctx, "GB-4", "GB", "MONTHS", 4, "2026-03-01")
	if _, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), gb.PolicyID, "", q15Approver); !errors.As(err, &re) || re.Code != domain.CodePackRequirementNone {
		t.Fatalf("approved after the record was retired: %v", err)
	}
}

func TestQ5_FloorBindsEverySchedulePathAndIsRecorded(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	today := q5Today()
	q15Constraint(t, s, ctx, "ALL", "*", "", domain.PackRequireNone, "", 0, "", "2000-01-01")
	gb := q15Constraint(t, s, ctx, "GB-MAX", "GB", "", domain.PackRequireMaxInterval, "MONTHS", 6, "", "2000-01-01")
	// an unscoped 12 month policy is allowed (its requirement is known) but the GB floor still binds GB assets
	pol := q5Policy(t, s, ctx, "OPEN-12", "", "", "MONTHS", 12, "2000-01-01")

	a := newIPAsset(t, s, ctx, domain.IPUnregistered, func(x *domain.IPAsset) { x.Jurisdiction = "GB" })
	eu := newIPAsset(t, s, ctx, domain.IPUnregistered, func(x *domain.IPAsset) { x.Jurisdiction = "EU" })

	// both were scheduled in the same transaction as their creation, because a policy covers them
	sa, err := s.GetIPReviewSchedule(ctx, a.AssetID, today)
	if err != nil || !sa.Stored || sa.NextReviewOn != domain.AddCadence(a.CreatedAt, "MONTHS", 6).Format("2006-01-02") || !sa.FloorBinding ||
		sa.PackRequirement != domain.PackRequirementConstraint || sa.FloorConstraint != gb.ConstraintID || sa.FloorPackID != "TEST-PACK" || sa.FloorPackVersion != "0.0.1-test" {
		t.Fatalf("GB schedule: %v %+v", err, sa)
	}
	if sa.PolicyID != pol.PolicyID {
		t.Fatalf("the policy is still recorded as the cadence source: %+v", sa)
	}
	se, _ := s.GetIPReviewSchedule(ctx, eu.AssetID, today)
	if !se.Stored || se.NextReviewOn != domain.AddCadence(eu.CreatedAt, "MONTHS", 12).Format("2006-01-02") || se.FloorBinding || se.PackRequirement != domain.PackRequirementNoneDeclared {
		t.Fatalf("EU schedule: %+v", se)
	}
	log, _ := s.ListIPReviewScheduleChanges(ctx, a.AssetID)
	if len(log) != 1 || log[0].ChangeKind != domain.ChangeAutoCreate || !log[0].FloorBinding || log[0].FloorConstraintID != gb.ConstraintID || log[0].AnchorKind != domain.AnchorAssetCreated {
		t.Fatalf("change log: %+v", log)
	}
	// a completed review counts from its date, still under the floor
	rv, err := s.RecordIPReview(ctx, a.AssetID, domain.RecordIPReviewRequest{ReviewedOn: today, Note: "checked"}, today, q15Approver)
	if err != nil || rv.NextReviewOn != domain.AddCadence(time.Now().UTC(), "MONTHS", 6).Format("2006-01-02") || !rv.FloorBinding || rv.AnchorKind != domain.AnchorLastReview {
		t.Fatalf("review under the floor: %v %+v", err, rv)
	}
	// the GB record is retired: the '*' record applies again and the schedule says which requirement it now rests on
	if _, err := s.RetireIPReviewPackConstraint(store.WithExpectedVersion(ctx, 2), gb.ConstraintID, "superseded", q5Retirer); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, a.TenantID); err != nil || n < 1 {
		t.Fatalf("sweep after the pack was retired: %d %v", n, err)
	}
	after, _ := s.GetIPReviewSchedule(ctx, a.AssetID, today)
	if after.PackRequirement != "NONE_DECLARED" || after.FloorBinding {
		t.Fatalf("after retiring the GB record the '*' record applies: %+v", after)
	}
}

func TestQ5_AnchorNeverResetsAndNeverInventsADate(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	today := q5Today()

	// an asset that was in the register long before any policy or pack record, with no legal date (nothing schedules it yet)
	old := newIPAsset(t, s, ctx, domain.IPUnregistered, nil)
	q5Backdate(t, raw, old.AssetID, 400)
	q15EnsurePackNone(t, s, ctx)
	// a registered right (registered 2020-01-01); the known pack record schedules it on creation under the labelled default
	reg := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	if sr, _ := s.GetIPReviewSchedule(ctx, reg.AssetID, today); !sr.Stored || sr.Basis != domain.CadenceBasisInternalDefault {
		t.Fatalf("creation schedule: %+v", sr)
	}

	// a policy that counts from the legal date: the registered right is now overdue, not reset to the policy date
	p1 := q5Policy(t, s, ctx, "REG-12", "", "REGISTERED_ON", "MONTHS", 12, "2026-01-01")
	res := q15Backfill(t, s, ctx, p1, today, false)
	if res.MovedEarlier < 1 || res.ReviewRequired < 1 {
		t.Fatalf("first backfill: %+v", res)
	}
	sch, err := s.GetIPReviewSchedule(ctx, reg.AssetID, today)
	if err != nil || sch.AnchorKind != domain.AnchorLegalRegisteredOn || sch.AnchorOn != "2020-01-01" || sch.NextReviewOn != "2021-01-01" || !sch.Overdue || sch.ReviewRequired || sch.PolicyID != p1.PolicyID {
		t.Fatalf("legal anchor schedule: %v %+v", err, sch)
	}
	// the old asset pre-dates the policy and has no legal date: no date is made up, a review is required
	so, _ := s.GetIPReviewSchedule(ctx, old.AssetID, today)
	if !so.Stored || !so.ReviewRequired || so.NextReviewOn != "" || so.AnchorOn != "" || so.AnchorKind != domain.AnchorUnknown || !so.Overdue || so.ReviewRequiredReason != domain.ReasonPreExistingNoLegalDate {
		t.Fatalf("pre-existing asset: %+v", so)
	}

	// a longer policy approved later must not push the overdue date into the future (approval is not a reset)
	p2 := q5Policy(t, s, ctx, "REG-36", "", "REGISTERED_ON", "MONTHS", 36, "2026-06-01")
	res = q15Backfill(t, s, ctx, p2, today, false)
	if res.PreservedOverdue < 1 || res.MovedLater != 0 {
		t.Fatalf("overdue was moved: %+v", res)
	}
	sch, _ = s.GetIPReviewSchedule(ctx, reg.AssetID, today)
	if sch.NextReviewOn != "2021-01-01" || !sch.Overdue || sch.PolicyID != p2.PolicyID {
		t.Fatalf("overdue date reset by a new policy: %+v", sch)
	}

	// repeating the backfill writes nothing; the work item (a review_required event) is raised once, and no dateless reminder is issued
	count := func() int {
		return q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, old.TenantID)
	}
	before := count()
	if r := q15Backfill(t, s, ctx, p2, today, false); len(r.Changes) != 0 || r.ReviewRequired != 0 || r.Created != 0 {
		t.Fatalf("repeat: %+v", r)
	}
	if after := count(); after != before {
		t.Fatalf("repeat wrote changes: %d -> %d", before, after)
	}
	for i := 0; i < 2; i++ {
		if _, err := s.SweepIPReviews(ctx, time.Now(), 1000); err != nil {
			t.Fatal(err)
		}
	}
	if n := q15Events(t, s, ctx, old.AssetID, "ip.review_required"); n != 1 {
		t.Fatalf("review_required work item raised %d times, want once", n)
	}
	if n := q15Events(t, s, ctx, old.AssetID, "ip.review_due"); n != 0 {
		t.Fatalf("a reminder with no date was issued: %d", n)
	}
	// doing the review clears it: the next date counts from the verified review date under the policy in force
	rv, err := s.RecordIPReview(ctx, old.AssetID, domain.RecordIPReviewRequest{ReviewedOn: today, Note: "verified original filing date and reviewed"}, today, q15Approver)
	if err != nil || rv.ReviewRequired || rv.NextReviewOn != domain.AddCadence(time.Now().UTC(), "MONTHS", 36).Format("2006-01-02") || rv.ReviewCycle != 2 || rv.AnchorKind != domain.AnchorLastReview {
		t.Fatalf("record review: %v %+v", err, rv)
	}

	// a mandatory pack that fixes the anchor is not replaced by the creation date, even for a brand-new asset
	q15Constraint(t, s, ctx, "GB-FILED", "GB", "", domain.PackRequireMaxInterval, "MONTHS", 12, "FILED_ON", "2000-01-01")
	gb := newIPAsset(t, s, ctx, domain.IPUnregistered, func(x *domain.IPAsset) { x.Jurisdiction = "GB" })
	sg, _ := s.GetIPReviewSchedule(ctx, gb.AssetID, today)
	if !sg.Stored || !sg.ReviewRequired || sg.ReviewRequiredReason != domain.ReasonPackAnchorNotOnRecord || sg.NextReviewOn != "" {
		t.Fatalf("pack-fixed anchor missing: %+v", sg)
	}
}

func TestQ5_RetirementNeedsSuccessorImpactAndIndependenceThenRecomputesWithoutReset(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	now := time.Now().UTC()
	today := q5Today()
	var re *domain.IPReviewError
	q15EnsurePackNone(t, s, ctx)
	q15Constraint(t, s, ctx, "GB-NONE", "GB", "", domain.PackRequireNone, "", 0, "", "2000-01-01")

	a := q5Policy(t, s, ctx, "R-A", "", "", "MONTHS", 1, "2000-01-01")
	x := newIPAsset(t, s, ctx, domain.IPUnregistered, nil) // scheduled on creation under A
	y := newIPAsset(t, s, ctx, domain.IPUnregistered, nil)
	// x has a completed review, which must survive the retirement
	if _, err := s.RecordIPReview(ctx, x.AssetID, domain.RecordIPReviewRequest{ReviewedOn: today, Note: "done"}, today, q15Approver); err != nil {
		t.Fatal(err)
	}

	// blocked: no successor, a DRAFT successor, a successor that does not cover the scope, itself, an unknown policy
	draft := q5Draft(t, s, ctx, "R-D", "", "MONTHS", 3, "2000-01-01")
	narrow := q5Policy(t, s, ctx, "R-N", "GB", "", "MONTHS", 2, "2000-01-01")
	succ := q5Policy(t, s, ctx, "R-S", "", "", "MONTHS", 12, "2000-01-02") // later effective_from: outranks A once the schedules are re-evaluated
	for name, id := range map[string]string{"none": "", "draft": draft.PolicyID, "self": a.PolicyID, "unknown": "irp-missing", "narrower": narrow.PolicyID} {
		imp, err := s.PreviewIPReviewPolicyRetirement(ctx, a.PolicyID, id, "", today)
		if err != nil || !imp.Blocked || imp.BlockedReason == "" {
			t.Fatalf("%s: preview should be blocked: %v %+v", name, err, imp)
		}
		cur, _ := s.GetIPReviewPolicy(ctx, a.PolicyID)
		if _, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, cur.RowVersion), a.PolicyID, domain.RetireIPReviewPolicyRequest{Reason: "r", SuccessorPolicyID: id, ImpactDigest: imp.Digest}, today, q5Retirer); !errors.As(err, &re) || !domain.IsRetirementBlock(re.Code) {
			t.Fatalf("%s: retired anyway: %v", name, err)
		}
	}
	if st, _ := s.GetIPReviewPolicy(ctx, a.PolicyID); st.Status != "APPROVED" {
		t.Fatalf("a blocked retirement changed the policy: %s", st.Status)
	}
	// the author and the approver are not independent
	imp, _ := s.PreviewIPReviewPolicyRetirement(ctx, a.PolicyID, succ.PolicyID, "", today)
	cur, _ := s.GetIPReviewPolicy(ctx, a.PolicyID)
	for _, who := range []store.Audit{q15Author, q15Approver} {
		if _, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, cur.RowVersion), a.PolicyID, domain.RetireIPReviewPolicyRequest{Reason: "r", SuccessorPolicyID: succ.PolicyID, ImpactDigest: imp.Digest}, today, who); !errors.As(err, &re) || re.Code != domain.CodeRetirementNotIndep {
			t.Fatalf("%s retired: %v", who.ActorID, err)
		}
	}
	// the database refuses it too, whatever the application does
	if _, err := raw.Exec(context.Background(), `UPDATE ip_review_policies SET status='RETIRED', retired_by='someone-else', retired_at=now(), retirement_reason='x' WHERE policy_id=$1`, a.PolicyID); err == nil {
		t.Fatal("the database let an approved policy be retired with no successor or exception")
	}

	// 60 days on, both schedules are overdue under A's one month cadence; the preview counts them
	later := now.AddDate(0, 0, 60).Format("2006-01-02")
	imp, err := s.PreviewIPReviewPolicyRetirement(ctx, a.PolicyID, succ.PolicyID, "", later)
	if err != nil || imp.Blocked || !imp.SuccessorInForce || !imp.SuccessorCoversScope || imp.GovernedSchedules != 2 || imp.OverdueSchedules != 2 || imp.Preserves == "" {
		t.Fatalf("preview: %v %+v", err, imp)
	}
	rr := q5Retire(t, s, ctx, a, succ.PolicyID, "", later)
	if rr.Policy.Status != "RETIRED" || rr.Policy.SuccessorPolicyID == nil || *rr.Policy.SuccessorPolicyID != succ.PolicyID || rr.Recomputed != 2 || rr.StillPending != 0 {
		t.Fatalf("retired: %+v", rr)
	}
	for _, id := range []string{x.AssetID, y.AssetID} {
		sc, _ := s.GetIPReviewSchedule(ctx, id, later)
		if sc.PolicyID != succ.PolicyID {
			t.Fatalf("asset %s is not under the successor: %+v", id, sc)
		}
	}
	// the completed review is kept; the overdue date was not pushed out by the longer successor cadence
	sx, _ := s.GetIPReviewSchedule(ctx, x.AssetID, later)
	if sx.LastReviewedOn != today || sx.AnchorKind != domain.AnchorLastReview || sx.ReviewCycle != 2 || !sx.Overdue {
		t.Fatalf("completed review lost or overdue reset: %+v", sx)
	}
	sy, _ := s.GetIPReviewSchedule(ctx, y.AssetID, later)
	if !sy.Overdue || sy.NextReviewOn >= later {
		t.Fatalf("overdue review reset by the retirement: %+v", sy)
	}
	ly, _ := s.ListIPReviewScheduleChanges(ctx, y.AssetID)
	last := ly[len(ly)-1]
	if last.ChangeKind != domain.ChangeRetirementRecompute || last.PreviousPolicyID != a.PolicyID || last.NewPolicyID != succ.PolicyID || !last.WasOverdue || last.Outcome != domain.OutcomePreservedOverdue {
		t.Fatalf("recompute record: %+v", last)
	}
	// idempotent: evaluating again changes and writes nothing, and the log only ever grows
	before := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, x.TenantID)
	for i := 0; i < 2; i++ {
		if _, err := s.SweepIPReviewSchedulesFor(ctx, now.AddDate(0, 0, 60), 100, x.TenantID); err != nil {
			t.Fatal(err)
		}
	}
	if after := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, x.TenantID); after != before {
		t.Fatalf("evaluating a settled schedule wrote changes: %d -> %d", before, after)
	}

	// a governed exception instead of a successor: recorded, and the assets fall back to the next policy in force
	ex := q5Policy(t, s, ctx, "R-E", "", "", "MONTHS", 4, "2000-01-03")
	rr = q5Retire(t, s, ctx, ex, "", "GOV-EXC-1", later)
	if rr.Policy.RetirementExceptionRef == nil || *rr.Policy.RetirementExceptionRef != "GOV-EXC-1" || rr.Policy.SuccessorPolicyID != nil {
		t.Fatalf("exception not recorded: %+v", rr.Policy)
	}
	// a blocked retirement raises the blocked-action event
	if err := s.RecordIPReviewRetirementBlocked(ctx, narrow.PolicyID, "no successor", q5Retirer); err != nil {
		t.Fatal(err)
	}
	if n := q15Count(t, raw, `SELECT count(*) FROM outbox_events WHERE aggregate_id=$1 AND event_type='ip.review_policy.retirement_blocked'`, narrow.PolicyID); n != 1 {
		t.Fatalf("blocked events: %d", n)
	}
}

func TestQ5_AutomaticSchedulesAreCreatedOnceAndOnActivation(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	today := q5Today()

	// no policy and no pack record covers these: they are not scheduled on creation, the sweep gives them the labelled default
	var ids []string
	var tenant string
	for i := 0; i < 12; i++ {
		a := newIPAsset(t, s, ctx, domain.IPUnregistered, nil)
		ids, tenant = append(ids, a.AssetID), a.TenantID
	}
	if n := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedules WHERE tenant_id=$1`, tenant); n != 0 {
		t.Fatalf("%d schedules before any sweep", n)
	}
	// concurrent sweeps race on the same assets: exactly one schedule and one change per asset
	var wg sync.WaitGroup
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, tenant); err != nil {
				t.Errorf("sweep: %v", err)
			}
		}()
	}
	wg.Wait()
	if n := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedules WHERE tenant_id=$1`, tenant); n != len(ids) {
		t.Fatalf("schedules %d, want %d", n, len(ids))
	}
	if n := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1 AND change_kind='AUTO_CREATE'`, tenant); n != len(ids) {
		t.Fatalf("AUTO_CREATE records %d, want %d (a race made a duplicate or lost one)", n, len(ids))
	}
	sch, _ := s.GetIPReviewSchedule(ctx, ids[0], today)
	if !sch.Stored || sch.Basis != domain.CadenceBasisInternalDefault || sch.Notice == "" || sch.Statutory || sch.PackRequirement != domain.PackRequirementUnknown {
		t.Fatalf("default schedule: %+v", sch)
	}
	if n, _ := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, tenant); n != 0 {
		t.Fatalf("a settled tenant still has work: %d", n)
	}

	// activating a policy brings the schedules under it, once; a repeat finds nothing
	q15EnsurePackNone(t, s, ctx)
	pol := q5Policy(t, s, ctx, "AUTO-6", "", "", "MONTHS", 6, "2000-01-01")
	n, err := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, tenant)
	if err != nil || n != len(ids) {
		t.Fatalf("activation sweep evaluated %d, want %d: %v", n, len(ids), err)
	}
	sch, _ = s.GetIPReviewSchedule(ctx, ids[0], today)
	if sch.PolicyID != pol.PolicyID || sch.Basis != domain.CadenceBasisPolicy || sch.PackRequirement != domain.PackRequirementNoneDeclared {
		t.Fatalf("after activation: %+v", sch)
	}
	if n, _ := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, tenant); n != 0 {
		t.Fatalf("second activation sweep: %d", n)
	}
	changes := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, tenant)
	if n, _ := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, tenant); n != 0 || q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, tenant) != changes {
		t.Fatal("a repeat wrote changes")
	}
	// a policy that takes effect later is picked up when its date arrives
	future := time.Now().UTC().AddDate(0, 0, 40)
	q5Policy(t, s, ctx, "AUTO-3-FUTURE", "", "", "MONTHS", 3, future.Format("2006-01-02"))
	if n, _ := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, tenant); n != len(ids) {
		t.Fatalf("the approval itself is activity to evaluate: %d", n)
	}
	if n, _ := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, tenant); n != 0 {
		t.Fatalf("before the effective date: %d", n)
	}
	if n, _ := s.SweepIPReviewSchedulesFor(ctx, future.AddDate(0, 0, 1), 100, tenant); n != len(ids) {
		t.Fatalf("on the effective date the schedules are re-evaluated: %d", n)
	}
	// the tenant boundary holds: another tenant's assets are untouched by this tenant's sweep
	other := tenantCtx(q15Tenant())
	o := newIPAsset(t, s, other, domain.IPUnregistered, nil)
	if _, err := s.SweepIPReviewSchedulesFor(ctx, time.Now(), 100, tenant); err != nil {
		t.Fatal(err)
	}
	if n := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedules WHERE tenant_id=$1`, o.TenantID); n != 0 {
		t.Fatal("a sweep of one tenant scheduled another tenant's asset")
	}
}
