package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// CTO directive Q15. Runs only with TEST_DATABASE_URL. Policies, cadences and dates below are SYNTHETIC test data.

func q15Tenant() string { return "q15-" + uuid.NewString()[:8] }

var (
	q15Author   = store.Audit{ActorID: "counsel-author"}
	q15Approver = store.Audit{ActorID: "counsel-approver"}
)

func q15Policy(t *testing.T, s *store.PgStore, ctx context.Context, key, ent, typ, tier, unit string, value int, from string) *domain.IPReviewPolicy {
	t.Helper()
	req := domain.CreateIPReviewPolicyRequest{PolicyKey: key, LegalEntityID: ent, IPType: typ, RiskTier: tier, CadenceUnit: unit, CadenceValue: value,
		EffectiveFrom: from, Reason: "synthetic test policy"}
	p, err := req.Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateIPReviewPolicy(ctx, p, q15Author); err != nil {
		t.Fatalf("create policy %s: %v", key, err)
	}
	return p
}

// q15EnsurePackNone makes the legal requirement KNOWN for every jurisdiction in a test tenant: a certified NONE_REQUIRED record
// for '*'. SYNTHETIC: the pack id and version are test values, not a real pack. Without a certified record a policy cannot be approved.
func q15EnsurePackNone(t *testing.T, s *store.PgStore, ctx context.Context) {
	t.Helper()
	if cs, err := s.ListIPReviewPackConstraints(ctx, "CERTIFIED", ""); err != nil {
		t.Fatal(err)
	} else if len(cs) > 0 {
		return
	}
	q15Constraint(t, s, ctx, "NONE-ALL", "*", "", domain.PackRequireNone, "", 0, "", "2000-01-01")
}

// q15Constraint drafts and certifies a pack constraint (SYNTHETIC test values).
func q15Constraint(t *testing.T, s *store.PgStore, ctx context.Context, key, jur, typ, requirement, unit string, value int, anchor, from string) *domain.IPReviewPackConstraint {
	t.Helper()
	req := domain.CreateIPReviewPackConstraintRequest{ConstraintKey: key, Jurisdiction: jur, IPType: typ, Requirement: requirement, MaxUnit: unit, MaxValue: value,
		RequiredAnchor: anchor, PackID: "TEST-PACK", PackVersion: "0.0.1-test", LegalSourceRef: "synthetic test reference", EffectiveFrom: from}
	c, err := req.Build()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateIPReviewPackConstraint(ctx, c, q15Author); err != nil {
		t.Fatalf("create constraint %s: %v", key, err)
	}
	out, err := s.CertifyIPReviewPackConstraint(store.WithPackLookup(store.WithExpectedVersion(ctx, c.RowVersion), q55Verified), c.ConstraintID, "ok", q15Approver)
	if err != nil {
		t.Fatalf("certify constraint %s: %v", key, err)
	}
	return out
}

func q15Approved(t *testing.T, s *store.PgStore, ctx context.Context, key, ent, typ, tier, unit string, value int, from string) *domain.IPReviewPolicy {
	t.Helper()
	q15EnsurePackNone(t, s, ctx)
	p := q15Policy(t, s, ctx, key, ent, typ, tier, unit, value, from)
	out, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, p.RowVersion), p.PolicyID, "ok", q15Approver)
	if err != nil {
		t.Fatalf("approve %s: %v", key, err)
	}
	return out
}

func q15Backfill(t *testing.T, s *store.PgStore, ctx context.Context, p *domain.IPReviewPolicy, today string, dry bool) *domain.BackfillIPReviewResult {
	t.Helper()
	req := domain.BackfillIPReviewRequest{Reason: "apply the new cadence", DryRun: dry}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	res, err := s.BackfillIPReviewPolicy(ctx, p.PolicyID, req, today, store.Audit{ActorID: "ip-ops"})
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	return res
}

func q15Count(t *testing.T, raw *pgxpool.Pool, q string, args ...interface{}) int {
	t.Helper()
	var n int
	if err := raw.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func q15Events(t *testing.T, s *store.PgStore, ctx context.Context, assetID, typ string) int {
	t.Helper()
	evs, err := s.ListIPEvents(ctx, assetID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs {
		if e.EventType == typ {
			n++
		}
	}
	return n
}

func TestIPReviewPolicy_MakerCheckerVersionsHistoryAndImmutability(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	q15EnsurePackNone(t, s, ctx)

	p := q15Policy(t, s, ctx, "TM-6M", "le-1", "TRADEMARK", "", "MONTHS", 6, "2026-01-01")
	if p.PolicyVersion != 1 || p.Status != "DRAFT" || p.RowVersion != 1 {
		t.Fatalf("draft: %+v", p)
	}
	// the author cannot approve
	_, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), p.PolicyID, "", store.Audit{ActorID: " COUNSEL-AUTHOR "})
	var re *domain.IPReviewError
	if !errors.As(err, &re) || re.Code != domain.CodeIPReviewPolicySelfApproval || re.Status != 403 {
		t.Fatalf("self approval: %v", err)
	}
	// a stale expected_version is a version conflict, and nothing changed
	_, err = s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 7), p.PolicyID, "", q15Approver)
	var vc *domain.VersionConflict
	if !errors.As(err, &vc) || vc.Current != 1 {
		t.Fatalf("stale version: %v", err)
	}
	got, _ := s.GetIPReviewPolicy(ctx, p.PolicyID)
	if got.Status != "DRAFT" {
		t.Fatalf("status moved on a refused approval: %s", got.Status)
	}
	ap, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), p.PolicyID, "reviewed by counsel", q15Approver)
	if err != nil || ap.Status != "APPROVED" || ap.ApprovedBy == nil || *ap.ApprovedBy != "counsel-approver" || ap.RowVersion != 2 {
		t.Fatalf("approve: %v %+v", err, ap)
	}
	if _, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 2), p.PolicyID, "", q15Approver); err == nil {
		t.Fatal("approved twice")
	}
	// retire: a stale version is refused; the approver is not independent; with no successor the retirement is blocked
	retirer := store.Audit{ActorID: "counsel-retirer"}
	today := time.Now().UTC().Format("2006-01-02")
	rq := domain.RetireIPReviewPolicyRequest{Reason: "superseded by version 2"}
	if _, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, 1), p.PolicyID, rq, today, retirer); !errors.As(err, &vc) || vc.Current != 2 {
		t.Fatalf("retire stale: %v", err)
	}
	if _, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, 2), p.PolicyID, rq, today, q15Approver); !errors.As(err, &re) || re.Code != domain.CodeRetirementNotIndep {
		t.Fatalf("approver retired the policy: %v", err)
	}
	if _, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, 2), p.PolicyID, rq, today, retirer); !errors.As(err, &re) || re.Code != domain.CodeRetirementBlocked {
		t.Fatalf("retired with no successor: %v", err)
	}

	// a next version of the key keeps its scope; a different scope under the same key is refused
	next := q15Policy(t, s, ctx, "TM-6M", "le-1", "TRADEMARK", "", "MONTHS", 9, "2026-07-01")
	if next.PolicyVersion != 2 {
		t.Fatalf("version %d", next.PolicyVersion)
	}
	other := domain.CreateIPReviewPolicyRequest{PolicyKey: "TM-6M", LegalEntityID: "le-1", IPType: "PATENT", CadenceUnit: "MONTHS", CadenceValue: 6, EffectiveFrom: "2026-07-01", Reason: "r"}
	op, _ := other.Build()
	if err := s.CreateIPReviewPolicy(ctx, op, q15Author); err == nil {
		t.Fatal("scope changed under an existing key")
	}
	// two approved policies for one scope cannot share an effective date
	dup := q15Policy(t, s, ctx, "TM-DUP", "le-1", "TRADEMARK", "", "MONTHS", 3, "2026-01-01")
	if _, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), dup.PolicyID, "", q15Approver); !errors.As(err, &re) || re.Code != domain.CodeIPReviewPolicyConflict {
		t.Fatalf("duplicate effective date: %v", err)
	}
	// version 2 is approved and in force, then takes over: the retirement carries the digest of the preview that was read
	if _, err := s.ApproveIPReviewPolicy(store.WithExpectedVersion(ctx, 1), next.PolicyID, "v2", q15Approver); err != nil {
		t.Fatal(err)
	}
	imp, err := s.PreviewIPReviewPolicyRetirement(ctx, p.PolicyID, next.PolicyID, "", today)
	if err != nil || imp.Blocked || !imp.SuccessorInForce || !imp.SuccessorCoversScope || imp.Digest == "" {
		t.Fatalf("preview: %v %+v", err, imp)
	}
	rq.SuccessorPolicyID, rq.ImpactDigest = next.PolicyID, "not-the-digest"
	if _, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, 2), p.PolicyID, rq, today, retirer); !errors.As(err, &re) || re.Code != domain.CodeRetirementImpactStale {
		t.Fatalf("retired on a digest that was never shown: %v", err)
	}
	rq.ImpactDigest = imp.Digest
	if rr, err := s.RetireIPReviewPolicy(store.WithExpectedVersion(ctx, 2), p.PolicyID, rq, today, retirer); err != nil || rr.Policy.SuccessorPolicyID == nil || *rr.Policy.SuccessorPolicyID != next.PolicyID {
		t.Fatalf("retire with successor: %v %+v", err, rr)
	}

	// history is the who/when/why of every action, and is append-only
	hist, err := s.ListIPReviewPolicyHistory(ctx, p.PolicyID)
	if err != nil || len(hist) != 3 || hist[0].Action != "DRAFTED" || hist[1].Action != "APPROVED" || hist[1].ActorID != "counsel-approver" ||
		hist[2].Action != "RETIRED" || hist[2].Reason != "superseded by version 2" {
		t.Fatalf("history: %v %+v", err, hist)
	}
	if hist[0].Snapshot["effective_from"] != "2026-01-01" || hist[0].Snapshot["cadence_value"].(float64) != 6 {
		t.Fatalf("snapshot: %+v", hist[0].Snapshot)
	}
	for _, q := range []string{
		`UPDATE ip_review_policy_history SET reason='x'`,
		`DELETE FROM ip_review_policy_history`,
		`UPDATE ip_review_policies SET cadence_value=99 WHERE policy_id='` + p.PolicyID + `'`,
		`UPDATE ip_review_policies SET reason='x' WHERE policy_id='` + p.PolicyID + `'`,
		`UPDATE ip_review_policies SET approved_by=authored_by WHERE policy_id='` + next.PolicyID + `'`,
		`DELETE FROM ip_review_policies`,
		`UPDATE ip_review_policies SET status='APPROVED' WHERE policy_id='` + p.PolicyID + `'`, // RETIRED is final
	} {
		if _, err := raw.Exec(context.Background(), q); err == nil {
			t.Errorf("statement succeeded: %s", q)
		}
	}
	// outbox carries the events
	if n := q15Count(t, raw, `SELECT count(*) FROM outbox_events WHERE aggregate_type='ip_review_policy' AND aggregate_id=$1`, p.PolicyID); n != 3 {
		t.Errorf("outbox events %d, want 3", n)
	}
}

func TestIPReviewPolicy_TenantIsolation(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctxA, ctxB := tenantCtx(q15Tenant()), tenantCtx(q15Tenant())
	p := q15Approved(t, s, ctxA, "ISO", "", "", "", "MONTHS", 6, "2026-01-01")
	if _, err := s.GetIPReviewPolicy(ctxB, p.PolicyID); !errors.Is(err, domain.ErrIPReviewPolicyNotFound) {
		t.Fatalf("tenant B read tenant A's policy: %v", err)
	}
	if ps, _ := s.ListIPReviewPolicies(ctxB, store.IPReviewPolicyFilter{}); len(ps) != 0 {
		t.Fatalf("tenant B lists %d policies", len(ps))
	}
	if _, err := s.BackfillIPReviewPolicy(ctxB, p.PolicyID, domain.BackfillIPReviewRequest{Reason: "x", Limit: 10}, "2026-06-01", q15Author); !errors.Is(err, domain.ErrIPReviewPolicyNotFound) {
		t.Fatalf("tenant B backfilled tenant A's policy: %v", err)
	}
	// the internal default is data-free: a tenant with no policy gets the labelled default and nothing is preloaded
	asset := newIPAsset(t, s, ctxB, domain.IPUnregistered, nil)
	sch, err := s.GetIPReviewSchedule(ctxB, asset.AssetID, "2026-06-01")
	if err != nil || sch.Stored || sch.Basis != domain.CadenceBasisInternalDefault || sch.Unit != "MONTHS" || sch.Value != 12 || sch.Notice == "" || sch.Statutory || sch.Kind != domain.ReviewReminderKind {
		t.Fatalf("default preview: %v %+v", err, sch)
	}
	if ps, _ := s.ListIPReviewPolicies(ctxB, store.IPReviewPolicyFilter{}); len(ps) != 0 {
		t.Fatal("a policy appeared from nowhere")
	}
}

func TestIPReviewBackfill_IdempotentRecordsChangesAndNeverHidesOverdue(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	now := time.Now().UTC()
	t0 := now.Format("2006-01-02")
	plus := func(unit string, n int) string { return domain.AddCadence(now, unit, n).Format("2006-01-02") }

	a := newIPAsset(t, s, ctx, domain.IPUnregistered, nil)
	b := newIPAsset(t, s, ctx, domain.IPUnregistered, nil)

	p1 := q15Approved(t, s, ctx, "P1", "", "", "", "MONTHS", 6, "2000-01-01")
	dry := q15Backfill(t, s, ctx, p1, t0, true)
	if dry.Created != 2 || !dry.DryRun {
		t.Fatalf("dry run: %+v", dry)
	}
	if n := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, a.TenantID); n != 0 {
		t.Fatalf("a dry run wrote %d changes", n)
	}
	r1 := q15Backfill(t, s, ctx, p1, t0, false)
	if r1.Governed < 2 || r1.Created < 2 || len(r1.Changes) != r1.Created {
		t.Fatalf("first backfill: %+v", r1)
	}
	sch, _ := s.GetIPReviewSchedule(ctx, b.AssetID, t0)
	if !sch.Stored || sch.NextReviewOn != plus("MONTHS", 6) || sch.PolicyVersion != 1 || sch.PolicyID != p1.PolicyID || sch.Basis != domain.CadenceBasisPolicy || sch.AnchorKind != domain.AnchorAssetCreated || sch.Overdue {
		t.Fatalf("schedule after P1: %+v (want next %s)", sch, plus("MONTHS", 6))
	}
	// idempotent: a repeat changes and writes nothing
	changes := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, b.TenantID)
	evs := q15Events(t, s, ctx, b.AssetID, "ip.review_schedule_changed")
	r2 := q15Backfill(t, s, ctx, p1, t0, false)
	if r2.Created != 0 || r2.MovedEarlier != 0 || r2.MovedLater != 0 || len(r2.Changes) != 0 || r2.Unchanged < 2 {
		t.Fatalf("repeat: %+v", r2)
	}
	if n := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, b.TenantID); n != changes {
		t.Fatalf("repeat wrote changes: %d -> %d", changes, n)
	}
	if n := q15Events(t, s, ctx, b.AssetID, "ip.review_schedule_changed"); n != evs || n != 1 {
		t.Fatalf("events %d -> %d", evs, n)
	}

	// a shorter cadence still ahead moves earlier; a longer one moves later; both are recorded
	p2 := q15Approved(t, s, ctx, "P2", "", "", "", "MONTHS", 3, "2001-01-01")
	if r := q15Backfill(t, s, ctx, p2, t0, false); r.MovedEarlier < 2 {
		t.Fatalf("P2: %+v", r)
	}
	sch, _ = s.GetIPReviewSchedule(ctx, b.AssetID, t0)
	if sch.NextReviewOn != plus("MONTHS", 3) || sch.PolicyID != p2.PolicyID {
		t.Fatalf("after P2: %+v", sch)
	}
	p3 := q15Approved(t, s, ctx, "P3", "", "", "", "MONTHS", 12, "2002-01-01")
	if r := q15Backfill(t, s, ctx, p3, t0, false); r.MovedLater < 2 {
		t.Fatalf("P3: %+v", r)
	}
	if r := q15Backfill(t, s, ctx, p3, t0, false); r.MovedLater != 0 || len(r.Changes) != 0 {
		t.Fatalf("P3 repeat: %+v", r)
	}
	// an older policy no longer governs: backfilling it touches nothing
	if r := q15Backfill(t, s, ctx, p2, t0, false); r.Governed != 0 || r.SkippedOtherPolicy < 2 || len(r.Changes) != 0 {
		t.Fatalf("superseded policy backfill: %+v", r)
	}

	// much later the review is overdue under P3; a longer cadence (P4) must NOT silently push it into the future
	later := now.AddDate(0, 0, 400).Format("2006-01-02")
	overdueDate := plus("MONTHS", 12)
	if sch, _ = s.GetIPReviewSchedule(ctx, b.AssetID, later); !sch.Overdue || sch.NextReviewOn != overdueDate {
		t.Fatalf("expected overdue under P3: %+v", sch)
	}
	p4 := q15Approved(t, s, ctx, "P4", "", "", "", "MONTHS", 36, "2003-01-01")
	r4 := q15Backfill(t, s, ctx, p4, later, false)
	if r4.PreservedOverdue < 2 || r4.MovedLater != 0 || r4.Created != 0 {
		t.Fatalf("P4: %+v", r4)
	}
	for _, c := range r4.Changes {
		if c.Outcome != domain.OutcomePreservedOverdue || c.AppliedNextReview != overdueDate || !c.WasOverdue || c.ComputedNextReview <= overdueDate {
			t.Fatalf("overdue change: %+v", c)
		}
	}
	sch, _ = s.GetIPReviewSchedule(ctx, b.AssetID, later)
	if sch.NextReviewOn != overdueDate || !sch.Overdue || sch.PolicyVersion != 1 || sch.PolicyID != p4.PolicyID {
		t.Fatalf("overdue date moved or provenance not recorded: %+v", sch)
	}
	// the repeat reports the same, writes nothing
	changes = q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, b.TenantID)
	if r := q15Backfill(t, s, ctx, p4, later, false); r.PreservedOverdue < 2 || len(r.Changes) != 0 {
		t.Fatalf("P4 repeat: %+v", r)
	}
	if n := q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1`, b.TenantID); n != changes {
		t.Fatalf("P4 repeat wrote changes")
	}
	// the change log shows every step for the asset, with the previous/computed/applied dates
	log, _ := s.ListIPReviewScheduleChanges(ctx, b.AssetID)
	var outcomes []string
	for _, c := range log {
		outcomes = append(outcomes, c.Outcome)
	}
	if strings.Join(outcomes, ",") != "SET,MOVED_EARLIER,MOVED_LATER,PRESERVED_OVERDUE" {
		t.Fatalf("change log: %v", outcomes)
	}
	if q15Count(t, raw, `SELECT count(*) FROM ip_review_schedule_changes WHERE tenant_id=$1 AND asset_id=$2 AND previous_policy_id IS NOT NULL`, b.TenantID, b.AssetID) != 3 {
		t.Fatal("previous policy not recorded")
	}
	if _, err := raw.Exec(context.Background(), `UPDATE ip_review_schedule_changes SET reason='x'`); err == nil {
		t.Fatal("schedule change log is not append-only")
	}

	// doing the review is what clears an overdue date: the next one is counted from the review under the policy in force
	rv, err := s.RecordIPReview(ctx, b.AssetID, domain.RecordIPReviewRequest{ReviewedOn: t0, Note: "encumbrances checked"}, later, q15Approver)
	if err != nil || rv.NextReviewOn != plus("MONTHS", 36) || rv.Overdue || rv.ReviewCycle != 2 || rv.AnchorKind != domain.AnchorLastReview || rv.LastReviewedOn != t0 {
		t.Fatalf("record review: %v %+v", err, rv)
	}
	if _, err := s.RecordIPReview(ctx, b.AssetID, domain.RecordIPReviewRequest{ReviewedOn: "2000-01-01", Note: "x"}, later, q15Approver); err == nil {
		t.Fatal("a review dated before the last one was accepted")
	}
	if _, err := s.RecordIPReview(store.WithExpectedVersion(ctx, 1), b.AssetID, domain.RecordIPReviewRequest{ReviewedOn: t0, Note: "x"}, later, q15Approver); err == nil {
		t.Fatal("stale schedule version accepted")
	}
}

func TestIPReviewBackfill_ScopeAndRiskTier(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	t0 := time.Now().UTC().Format("2006-01-02")

	tm := newIPAsset(t, s, ctx, domain.IPUnregistered, func(x *domain.IPAsset) { x.IPType = "TRADEMARK" })
	pat := newIPAsset(t, s, ctx, domain.IPUnregistered, func(x *domain.IPAsset) { x.IPType = "PATENT" })
	otherEnt := newIPAsset(t, s, ctx, domain.IPUnregistered, func(x *domain.IPAsset) { x.IPType = "PATENT"; x.LegalEntityID = "le-2" })
	ended := newIPAsset(t, s, ctx, domain.IPUnregistered, func(x *domain.IPAsset) { x.IPType = "PATENT" })
	if _, err := s.AbandonIPAsset(ctx, ended.AssetID, domain.AbandonIPAssetRequest{Reason: "dropped", AbandonedOn: t0}, t0, q15Author); err != nil {
		t.Fatal(err)
	}

	wide := q15Approved(t, s, ctx, "WIDE", "", "", "", "MONTHS", 12, "2000-01-01")
	tmPol := q15Approved(t, s, ctx, "TM", "le-1", "TRADEMARK", "", "MONTHS", 6, "2000-01-01")
	rw := q15Backfill(t, s, ctx, wide, t0, false)
	if rw.SkippedOtherPolicy != 1 /* the trademark */ || rw.SkippedEndedAsset != 1 || rw.Governed != 2 /* patent + other entity */ || rw.Created != 2 {
		t.Fatalf("wide: %+v", rw)
	}
	if sch, _ := s.GetIPReviewSchedule(ctx, tm.AssetID, t0); sch.Stored {
		t.Fatal("the tenant-wide backfill touched the trademark")
	}
	rt := q15Backfill(t, s, ctx, tmPol, t0, false)
	if rt.Examined != 1 || rt.Created != 1 {
		t.Fatalf("tm: %+v", rt) // only trademarks of le-1 are even examined
	}
	if sch, _ := s.GetIPReviewSchedule(ctx, tm.AssetID, t0); sch.Value != 6 || sch.PolicyKey != "TM" {
		t.Fatalf("tm schedule: %+v", sch)
	}

	// a risk tier is tenant data; it takes effect only when a backfill under a policy for that tier runs
	if _, err := s.SetIPRiskTier(ctx, pat.AssetID, domain.SetIPRiskTierRequest{RiskTier: "HIGH", Reason: "pledged to the bank"}, t0, q15Author); err != nil {
		t.Fatal(err)
	}
	if sch, _ := s.GetIPReviewSchedule(ctx, pat.AssetID, t0); sch.PolicyKey != "WIDE" || sch.RiskTier != "HIGH" {
		t.Fatalf("a risk tier moved a date before any backfill: %+v", sch)
	}
	high := q15Approved(t, s, ctx, "HIGH", "", "", "HIGH", "DAYS", 90, "2001-01-01")
	rh := q15Backfill(t, s, ctx, high, t0, false)
	if rh.Governed != 1 || rh.MovedEarlier != 1 {
		t.Fatalf("high: %+v", rh)
	}
	sch, _ := s.GetIPReviewSchedule(ctx, pat.AssetID, t0)
	if sch.Unit != "DAYS" || sch.Value != 90 || sch.PolicyKey != "HIGH" {
		t.Fatalf("high schedule: %+v", sch)
	}
	if o, _ := s.GetIPReviewSchedule(ctx, otherEnt.AssetID, t0); o.PolicyKey != "WIDE" {
		t.Fatalf("an unrated asset was caught by the HIGH policy: %+v", o)
	}
	// a policy that is a draft, retired or not yet effective cannot be backfilled
	draft := q15Policy(t, s, ctx, "DRAFT", "", "", "", "MONTHS", 1, "2000-01-01")
	future := q15Approved(t, s, ctx, "FUT", "", "", "", "MONTHS", 1, "2999-01-01")
	for _, p := range []*domain.IPReviewPolicy{draft, future} {
		_, err := s.BackfillIPReviewPolicy(ctx, p.PolicyID, domain.BackfillIPReviewRequest{Reason: "x", Limit: 10}, t0, q15Author)
		var re *domain.IPReviewError
		if !errors.As(err, &re) || re.Code != domain.CodeIPReviewPolicyNotInForce {
			t.Fatalf("backfill of %s: %v", p.PolicyKey, err)
		}
	}
	// paging: limit 1 walks the candidates and ends with an empty cursor
	seen, cursor := 0, ""
	for i := 0; i < 20; i++ {
		r, err := s.BackfillIPReviewPolicy(ctx, wide.PolicyID, domain.BackfillIPReviewRequest{Reason: "page", Limit: 1, AfterAssetID: cursor}, t0, q15Author)
		if err != nil {
			t.Fatal(err)
		}
		seen += r.Examined
		if cursor = r.NextCursor; cursor == "" {
			break
		}
	}
	if seen != 4 || cursor != "" {
		t.Fatalf("paging saw %d candidates, cursor %q", seen, cursor)
	}
}

func TestIPReviewReminders_OnePerCycleSeparateKindAndMandatoryDeadlinesUntouched(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx(q15Tenant())
	now := time.Now().UTC()
	t0 := now.Format("2006-01-02")
	au := store.Audit{ActorID: "ip-1"}
	sweep := func(d string) {
		if _, err := s.SweepIPReviews(context.Background(), day(d), 500); err != nil {
			t.Fatal(err)
		}
	}

	// a registered asset expiring soon, with a real deadline and an active encumbrance: these are the mandatory paths
	exp := domain.AddCadence(now, "DAYS", 30).Format("2006-01-02")
	a := newIPAsset(t, s, ctx, domain.IPRegistered, func(x *domain.IPAsset) { x.RegisteredOn, x.ExpiresOn = "2020-01-01", exp })
	if _, err := s.AddIPTerritory(ctx, a.AssetID, domain.AddIPTerritoryRequest{Territory: "EU", Status: "GRANTED", ReferenceNo: "R-1", EvidenceRef: "d", StatusOn: "2020-01-01"}, t0, au); err != nil {
		t.Fatal(err)
	}
	dl, err := s.AddIPDeadline(ctx, a.AssetID, domain.AddIPDeadlineRequest{Kind: "RENEWAL", Title: "renew", DueDate: exp, Basis: "office notice"}, au)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := s.AddIPEncumbrance(ctx, a.AssetID, domain.AddIPEncumbranceRequest{Kind: "PLEDGE", HolderName: "Bank", GrantedOn: "2020-03-01", EvidenceRef: "deed"}, t0, au)
	if err != nil {
		t.Fatal(err)
	}
	// before any policy: the fixed annual flag of the encumbrance is what exists today
	sweep(t0)
	if got := flags(t, s, ctx, a.AssetID); !hasFlag(got, "ip.encumbrance_review_flagged", "ENCUMBRANCE_PERIODIC_REVIEW:"+enc.EncumbranceID) || !hasFlag(got, "ip.encumbrance_review_flagged", "ENCUMBRANCE_RENEWAL_WINDOW:"+enc.EncumbranceID) {
		t.Fatalf("baseline flags: %v", got)
	}

	// a very long policy cadence: the review reminders move, the mandatory deadline and expiry do not
	long := q15Approved(t, s, ctx, "LONG", "", "", "", "MONTHS", 120, "2000-01-01")
	q15Backfill(t, s, ctx, long, t0, false)
	after, _ := s.GetIPAsset(ctx, a.AssetID, t0)
	if after.ExpiresOn != exp {
		t.Fatalf("asset expiry changed: %+v", after)
	}
	dls, _ := s.ListIPDeadlines(ctx, a.AssetID, t0)
	if len(dls) != 1 || dls[0].DeadlineID != dl.DeadlineID || dls[0].DueDate != exp || dls[0].Status != "OPEN" {
		t.Fatalf("mandatory deadline changed: %+v", dls)
	}
	if n := q15Count(t, raw, `SELECT count(*) FROM ip_asset_deadlines WHERE tenant_id=$1`, a.TenantID); n != 1 {
		t.Fatalf("deadline rows %d", n)
	}
	// the renewal-window flag (mandatory path) still fires under the 120-month review cadence, and the date sweep still announces renewal
	b2 := newIPAsset(t, s, ctx, domain.IPRegistered, func(x *domain.IPAsset) { x.RegisteredOn, x.ExpiresOn = "2020-01-01", exp })
	if _, err := s.AddIPTerritory(ctx, b2.AssetID, domain.AddIPTerritoryRequest{Territory: "EU", Status: "GRANTED", ReferenceNo: "R-2", EvidenceRef: "d", StatusOn: "2020-01-01"}, t0, au); err != nil {
		t.Fatal(err)
	}
	enc2, _ := s.AddIPEncumbrance(ctx, b2.AssetID, domain.AddIPEncumbranceRequest{Kind: "PLEDGE", HolderName: "Bank", GrantedOn: t0, EvidenceRef: "deed"}, t0, au)
	q15Backfill(t, s, ctx, long, t0, false)
	sweep(t0)
	if got := flags(t, s, ctx, b2.AssetID); !hasFlag(got, "ip.encumbrance_review_flagged", "ENCUMBRANCE_RENEWAL_WINDOW:"+enc2.EncumbranceID) {
		t.Fatalf("a tenant cadence silenced the renewal-window flag: %v", got)
	}
	if _, err := s.SweepIPDates(context.Background(), day(t0), 500); err != nil {
		t.Fatal(err)
	}
	if q15Events(t, s, ctx, b2.AssetID, "ip.renewal_due") != 1 {
		t.Fatal("the renewal notice did not fire")
	}

	// reminders: nothing before the date; one when due; none again in the same cycle even if the date moves earlier
	if q15Events(t, s, ctx, b2.AssetID, "ip.review_due") != 0 {
		t.Fatal("a reminder before the date")
	}
	due := domain.AddCadence(now, "MONTHS", 120).Format("2006-01-02")
	sweep(due)
	sweep(due)
	if n := q15Events(t, s, ctx, b2.AssetID, "ip.review_due"); n != 1 {
		t.Fatalf("reminders at due date: %d, want 1", n)
	}
	evs, _ := s.ListIPEvents(ctx, b2.AssetID)
	for _, e := range evs {
		if e.EventType == "ip.review_due" && (e.Detail["internal_only"] != true || e.Detail["statutory"] != false || e.Detail["kind"] != domain.ReviewReminderKind || e.Detail["cadence_basis"] != "POLICY") {
			t.Fatalf("reminder detail: %+v", e.Detail)
		}
	}
	short := q15Approved(t, s, ctx, "SHORT", "", "", "", "MONTHS", 1, "2001-01-01")
	q15Backfill(t, s, ctx, short, due, false) // overdue date preserved: same cycle, same key
	sweep(domain.AddCadence(now, "MONTHS", 130).Format("2006-01-02"))
	if n := q15Events(t, s, ctx, b2.AssetID, "ip.review_due"); n != 1 {
		t.Fatalf("a backfill or later sweep duplicated the reminder: %d", n)
	}
	// the policy now in force replaced the fixed annual encumbrance flag for this asset
	if got := flags(t, s, ctx, b2.AssetID); hasFlag(got, "ip.encumbrance_review_flagged", "ENCUMBRANCE_PERIODIC_REVIEW:") {
		t.Fatalf("the fixed annual flag still fired for a policy-governed asset: %v", got)
	}
	// doing the review starts a new cycle with its own reminder
	rv, err := s.RecordIPReview(ctx, b2.AssetID, domain.RecordIPReviewRequest{ReviewedOn: t0, Note: "checked"}, due, au)
	if err != nil || rv.ReviewCycle < 2 {
		t.Fatalf("record review: %v %+v", err, rv)
	}
	sweep(domain.AddCadence(now, "MONTHS", 140).Format("2006-01-02"))
	if n := q15Events(t, s, ctx, b2.AssetID, "ip.review_due"); n != 2 {
		t.Fatalf("new cycle reminders: %d, want 2", n)
	}
	// the date sweep's renewal notice and the mandatory deadline are not in the review path
	if n := q15Events(t, s, ctx, b2.AssetID, "ip.renewal_due"); n != 1 {
		t.Fatalf("renewal notices %d", n)
	}
}
