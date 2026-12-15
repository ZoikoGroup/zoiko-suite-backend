package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

var pm = store.EventMeta{ActorID: "legal-1", CorrelationID: "corr-1"}

func newPermit(t *testing.T, s *store.PgStore, ctx context.Context, issued bool, expires string) *domain.Permit {
	t.Helper()
	p := &domain.Permit{LegalEntityID: "le-1", PermitType: "OPERATING_PERMIT", Title: "Site permit", Authority: "City Council", JurisdictionID: "GB"}
	if err := s.CreatePermit(ctx, p, pm); err != nil {
		t.Fatalf("create: %v", err)
	}
	if issued {
		got, err := s.RecordPermitIssue(ctx, p.PermitID, domain.RecordIssueRequest{PermitNo: "OP-1", IssuedOn: "2025-01-01", ValidFrom: "2025-01-01", ExpiresOn: expires, EvidenceRef: "doc-1"}, "2026-06-01", pm)
		if err != nil {
			t.Fatalf("issue: %v", err)
		}
		return got
	}
	return p
}

func TestPermit_IssueRenewAndDerivedExpiry(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")

	p := newPermit(t, s, ctx, false, "")
	if p.Status != domain.PermitApplied || p.AuthorityVerified {
		t.Fatalf("new permit: %+v", p)
	}
	if _, err := s.RenewPermit(ctx, p.PermitID, domain.RenewRequest{NewExpiresOn: "2030-01-01", RenewedOn: "2026-06-01", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitNotRenewable) {
		t.Fatalf("renewing an ungranted permit: %v", err)
	}
	issued, err := s.RecordPermitIssue(ctx, p.PermitID, domain.RecordIssueRequest{PermitNo: "OP-9", IssuedOn: "2025-07-01", ValidFrom: "2025-07-01", ExpiresOn: "2026-07-01", EvidenceRef: "doc-9"}, "2026-06-01", pm)
	if err != nil || issued.Status != domain.PermitActive || issued.PermitNo != "OP-9" {
		t.Fatalf("issue: %v %+v", err, issued)
	}
	if _, err := s.RecordPermitIssue(ctx, p.PermitID, domain.RecordIssueRequest{PermitNo: "OP-10", IssuedOn: "2025-07-01", ValidFrom: "2025-07-01", EvidenceRef: "d"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("issuing twice: %v", err)
	}
	if ev, _ := s.ListPermitEvidence(ctx, p.PermitID); len(ev) != 1 || ev[0].DocumentRef != "doc-9" || ev[0].LinkVerified {
		t.Fatalf("permit document not linked as unverified evidence: %+v", ev)
	}
	// the same row read after expiry is EXPIRED, with nothing rewritten
	late, _ := s.GetPermit(ctx, p.PermitID, "2026-07-02")
	if late.EffectiveStatus != "EXPIRED" || late.Status != domain.PermitActive {
		t.Fatalf("after expiry: %+v", late)
	}
	lodged, err := s.RecordRenewalApplication(ctx, p.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "RA-1", AppliedOn: "2026-05-15"}, "2026-06-01", pm)
	if err != nil || lodged.EffectiveStatus != "RENEWAL_PENDING" {
		t.Fatalf("renewal application: %v %+v", err, lodged)
	}
	if _, err := s.RenewPermit(ctx, p.PermitID, domain.RenewRequest{NewExpiresOn: "2026-07-01", RenewedOn: "2026-06-10", EvidenceRef: "e"}, "2026-06-10", pm); !errors.Is(err, domain.ErrPermitRenewalNotExtend) {
		t.Fatalf("renewal that does not extend: %v", err)
	}
	renewed, err := s.RenewPermit(ctx, p.PermitID, domain.RenewRequest{NewExpiresOn: "2027-07-01", RenewedOn: "2026-06-10", EvidenceRef: "notice-3"}, "2026-06-10", pm)
	if err != nil || renewed.ExpiresOn != "2027-07-01" || renewed.RenewalAppliedOn != "" || renewed.EffectiveStatus != "ACTIVE" {
		t.Fatalf("renew: %v %+v", err, renewed)
	}
	evs, _ := s.ListPermitEvents(ctx, p.PermitID)
	var kept bool
	for _, e := range evs {
		if e.EventType == "permit.renewed" && e.Detail["previous_expires_on"] == "2026-07-01" && e.Detail["closed_application_ref"] == "RA-1" {
			kept = true
		}
	}
	if !kept {
		t.Errorf("the replaced expiry and closed application are not kept in the history: %+v", evs)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_type = 'permit' AND aggregate_id = $1`, p.PermitID).Scan(&n); err != nil || n != len(evs) {
		t.Fatalf("outbox events = %d (%v), history = %d", n, err, len(evs))
	}
}

func TestPermit_ListFiltersAndSummary(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	live := newPermit(t, s, ctx, true, "2026-06-20")
	gone := newPermit(t, s, ctx, true, "2026-05-01")
	pend := newPermit(t, s, ctx, true, "2026-08-01")
	if _, err := s.RecordRenewalApplication(ctx, pend.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "RA", AppliedOn: "2026-05-20"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	applied := newPermit(t, s, ctx, false, "")
	ids := func(f store.PermitFilter) map[string]bool {
		f.LegalEntityID, f.Today = "le-1", "2026-06-01"
		l, err := s.ListPermits(ctx, f)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]bool{}
		for _, p := range l {
			m[p.PermitID] = true
		}
		return m
	}
	if g := ids(store.PermitFilter{Status: "EXPIRED"}); len(g) != 1 || !g[gone.PermitID] {
		t.Errorf("EXPIRED: %v", g)
	}
	if g := ids(store.PermitFilter{Status: "ACTIVE"}); len(g) != 1 || !g[live.PermitID] {
		t.Errorf("ACTIVE must leave out expired and renewal-pending: %v", g)
	}
	if g := ids(store.PermitFilter{Status: "RENEWAL_PENDING"}); len(g) != 1 || !g[pend.PermitID] {
		t.Errorf("RENEWAL_PENDING: %v", g)
	}
	if g := ids(store.PermitFilter{Status: "APPLIED"}); len(g) != 1 || !g[applied.PermitID] {
		t.Errorf("APPLIED: %v", g)
	}
	if g := ids(store.PermitFilter{ExpiringWithinDays: 30}); len(g) != 1 || !g[live.PermitID] {
		t.Errorf("expiring in 30 days: %v", g)
	}
	if _, err := s.AddPermitCondition(ctx, live.PermitID, domain.AddConditionRequest{Description: "Annual noise survey", DueDate: "2026-05-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	sum, err := s.PermitSummary(ctx, "le-1", "2026-06-01")
	if err != nil || sum.ByStatus["EXPIRED"] != 1 || sum.ByStatus["ACTIVE"] != 1 || sum.ByStatus["APPLIED"] != 1 || sum.ExpiringWithin90 != 2 || sum.OverdueConditions != 1 {
		t.Fatalf("summary: %v %+v", err, sum)
	}
	if other, _ := s.ListPermits(middleware.WithTenant(context.Background(), "tenant-b"), store.PermitFilter{LegalEntityID: "le-1", Today: "2026-06-01"}); len(other) != 0 {
		t.Errorf("tenant-b sees %d permits", len(other))
	}
}

func TestPermit_ConditionsNeedEvidence(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2027-01-01")
	dated, err := s.AddPermitCondition(ctx, p.PermitID, domain.AddConditionRequest{Description: "Submit emissions report", DueDate: "2026-05-01"}, "2026-06-01", pm)
	if err != nil || dated.EffectiveStatus != "OVERDUE" {
		t.Fatalf("add: %v %+v", err, dated)
	}
	if _, err := s.AddPermitCondition(ctx, p.PermitID, domain.AddConditionRequest{Description: "Keep the site clean"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	reg, _ := s.ListRegisterConditions(ctx, "le-1", "2026-06-01", 0)
	if len(reg) != 2 || reg[0].PermitTitle == "" {
		t.Fatalf("register conditions: %+v", reg)
	}
	if soon, _ := s.ListRegisterConditions(ctx, "le-1", "2026-06-01", 30); len(soon) != 1 {
		t.Fatalf("within 30 days must leave out the undated standing condition: %d", len(soon))
	}
	if err := execTenant(t, pool, `UPDATE permit_conditions SET status = 'MET', met_on = '2026-05-30', met_by = 'x'`); err == nil {
		t.Fatal("database accepted a met condition with no evidence")
	}
	met, err := s.MeetPermitCondition(ctx, p.PermitID, dated.ConditionID, domain.MeetConditionRequest{MetOn: "2026-05-30", EvidenceRef: "rpt-1"}, "2026-06-01", pm)
	if err != nil || met.EffectiveStatus != "MET" || met.MetBy != "legal-1" {
		t.Fatalf("meet: %v %+v", err, met)
	}
	if _, err := s.MeetPermitCondition(ctx, p.PermitID, dated.ConditionID, domain.MeetConditionRequest{MetOn: "2026-05-31", EvidenceRef: "again"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitConditionMet) {
		t.Fatalf("meeting twice: %v", err)
	}
	if _, err := s.MeetPermitCondition(ctx, p.PermitID, "pcn-missing", domain.MeetConditionRequest{MetOn: "2026-05-31", EvidenceRef: "x"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitConditionNotFound) {
		t.Fatalf("missing condition: %v", err)
	}
	evs, _ := s.ListPermitEvents(ctx, p.PermitID)
	var late bool // due 2026-05-01, met 2026-05-30
	for _, e := range evs {
		if e.EventType == "permit.condition_met" && e.Detail["met_late"] == true {
			late = true
		}
	}
	if !late {
		t.Errorf("a condition met after its due date should be recorded as late: %+v", evs)
	}
	if err := execTenant(t, pool, `UPDATE permit_conditions SET due_date = '2030-01-01'`); err == nil {
		t.Error("database accepted an edited condition date")
	}
}

func TestPermit_SuspensionRevocationAndFinality(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2027-01-01")
	sc := func(reason string) domain.StatusChangeRequest {
		return domain.StatusChangeRequest{Reason: reason, EffectiveOn: "2026-06-01", EvidenceRef: "notice"}
	}
	if _, err := s.ReinstatePermit(ctx, p.PermitID, sc("x"), "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("reinstating an active permit: %v", err)
	}
	susp, err := s.SuspendPermit(ctx, p.PermitID, sc("inspection failed"), "2026-06-01", pm)
	if err != nil || susp.Status != domain.PermitSuspended || susp.EffectiveStatus != "SUSPENDED" || susp.StatusReason != "inspection failed" {
		t.Fatalf("suspend: %v %+v", err, susp)
	}
	if _, err := s.RecordRenewalApplication(ctx, p.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "r", AppliedOn: "2026-06-02"}, "2026-06-02", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("renewal application while suspended: %v", err)
	}
	back, err := s.ReinstatePermit(ctx, p.PermitID, sc("re-inspection passed"), "2026-06-05", pm)
	if err != nil || back.Status != domain.PermitActive {
		t.Fatalf("reinstate: %v %+v", err, back)
	}
	rev, err := s.RevokePermit(ctx, p.PermitID, sc("authority revoked"), "2026-06-06", pm)
	if err != nil || rev.Status != domain.PermitRevoked || rev.StatusChangedBy != "legal-1" {
		t.Fatalf("revoke: %v %+v", err, rev)
	}
	for name, err := range map[string]error{
		"surrender": func() error { _, e := s.SurrenderPermit(ctx, p.PermitID, sc("x"), "2026-06-07", pm); return e }(),
		"suspend":   func() error { _, e := s.SuspendPermit(ctx, p.PermitID, sc("x"), "2026-06-07", pm); return e }(),
		"condition": func() error {
			_, e := s.AddPermitCondition(ctx, p.PermitID, domain.AddConditionRequest{Description: "d"}, "2026-06-07", pm)
			return e
		}(),
	} {
		if !errors.Is(err, domain.ErrPermitWrongStatus) {
			t.Errorf("%s after revocation: %v", name, err)
		}
	}
	if err := execTenant(t, pool, `UPDATE permits SET title = 'renamed'`); err == nil {
		t.Error("database accepted an edit to a revoked permit")
	}
	for _, q := range []string{`DELETE FROM permit_events`, `UPDATE permit_events SET actor_id = 'x'`, `DELETE FROM permits`, `UPDATE permit_evidence SET description = 'x'`} {
		if err := execTenant(t, pool, q); err == nil {
			t.Errorf("database accepted: %s", q)
		}
	}
	if _, err := s.GetPermit(middleware.WithTenant(context.Background(), "tenant-b"), p.PermitID, "2026-06-01"); !errors.Is(err, domain.ErrPermitNotFound) {
		t.Fatalf("another tenant read the permit: %v", err)
	}
	if _, err := s.SurrenderPermit(ctx, "prm-missing", sc("x"), "2026-06-07", pm); !errors.Is(err, domain.ErrPermitNotFound) {
		t.Fatalf("missing permit: %v", err)
	}
	p2 := newPermit(t, s, ctx, true, "2027-01-01")
	if _, err := s.SuspendPermit(ctx, p2.PermitID, sc("x"), "2026-06-07", store.EventMeta{}); !errors.Is(err, domain.ErrActorRequired) {
		t.Errorf("a change with no acting principal: %v", err)
	}
	if got, _ := s.GetPermit(ctx, p2.PermitID, "2026-06-07"); got.Status != domain.PermitActive {
		t.Errorf("a refused change was still applied: %s", got.Status)
	}
}

func execTenant(t *testing.T, pool *pgxpool.Pool, sql string) error {
	t.Helper()
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', 'tenant-a', true)"); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, sql)
	return err
}

func TestPermit_WithdrawnIsAnApplicationOnlyAndFinal(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")

	applied := newPermit(t, s, ctx, false, "")
	got, err := s.WithdrawPermit(ctx, applied.PermitID, domain.StatusChangeRequest{Reason: "no longer needed", EffectiveOn: "2026-06-01"}, "2026-06-01", pm)
	if err != nil || got.Status != domain.PermitWithdrawn || got.StatusReason != "no longer needed" || got.StatusChangedBy != "legal-1" {
		t.Fatalf("withdraw: %v %+v", err, got)
	}
	// final: no grant, no further change, no new conditions or scope
	if _, err := s.RecordPermitIssue(ctx, applied.PermitID, domain.RecordIssueRequest{PermitNo: "X", IssuedOn: "2026-06-02", EvidenceRef: "d"}, "2026-06-02", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("granting a withdrawn application: %v", err)
	}
	if _, err := s.AddPermitCondition(ctx, applied.PermitID, domain.AddConditionRequest{Description: "x"}, "2026-06-02", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("condition on a withdrawn application: %v", err)
	}
	if _, err := s.AddPermitScopeItem(ctx, applied.PermitID, domain.AddScopeItemRequest{Kind: "SITE", Value: "Plant 1"}, "2026-06-02", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("scope on a withdrawn application: %v", err)
	}
	if err := execTenant(t, pool, `UPDATE permits SET status = 'APPLIED' WHERE permit_id = '`+applied.PermitID+`'`); err == nil {
		t.Error("database accepted reopening a withdrawn application")
	}
	// a granted permit cannot be withdrawn: it is surrendered
	granted := newPermit(t, s, ctx, true, "2030-01-01")
	if _, err := s.WithdrawPermit(ctx, granted.PermitID, domain.StatusChangeRequest{Reason: "x", EffectiveOn: "2026-06-01"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("withdrawing a granted permit: %v", err)
	}
	// a withdrawn application is not an expiry to watch or an attention item
	sum, _ := s.PermitSummary(ctx, "le-1", "2026-06-01")
	if sum.ByStatus["WITHDRAWN"] != 1 || sum.ExpiringWithin90 != 0 {
		t.Errorf("summary: %+v", sum)
	}
}

func TestPermit_ScopeItemsAreAddedAndEndedNeverEdited(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2030-01-01")

	site, err := s.AddPermitScopeItem(ctx, p.PermitID, domain.AddScopeItemRequest{Kind: "SITE", Value: "Plant 1, Leeds", Detail: "main works"}, "2026-06-01", pm)
	if err != nil || site.EffectiveStatus != "ACTIVE" || site.AddedBy != "legal-1" {
		t.Fatalf("add: %v %+v", err, site)
	}
	if _, err := s.AddPermitScopeItem(ctx, p.PermitID, domain.AddScopeItemRequest{Kind: "ACTIVITY", Value: "Storage of solvents"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	ended, err := s.EndPermitScopeItem(ctx, p.PermitID, site.ScopeID, domain.EndScopeItemRequest{EndedOn: "2026-06-01", Reason: "plant closed"}, "2026-06-01", pm)
	if err != nil || ended.EffectiveStatus != "ENDED" || ended.EndReason != "plant closed" {
		t.Fatalf("end: %v %+v", err, ended)
	}
	if _, err := s.EndPermitScopeItem(ctx, p.PermitID, site.ScopeID, domain.EndScopeItemRequest{EndedOn: "2026-06-02", Reason: "again"}, "2026-06-02", pm); !errors.Is(err, domain.ErrPermitScopeEnded) {
		t.Fatalf("ending twice: %v", err)
	}
	if _, err := s.EndPermitScopeItem(ctx, p.PermitID, "psc-nope", domain.EndScopeItemRequest{EndedOn: "2026-06-02", Reason: "x"}, "2026-06-02", pm); !errors.Is(err, domain.ErrPermitScopeNotFound) {
		t.Fatalf("unknown item: %v", err)
	}
	list, _ := s.ListPermitScope(ctx, p.PermitID)
	if len(list) != 2 || list[0].EffectiveStatus != "ENDED" || list[1].EffectiveStatus != "ACTIVE" {
		t.Fatalf("history is kept, ended item still listed: %+v", list)
	}
	for name, q := range map[string]string{
		"edit a value": `UPDATE permit_scope_items SET value = 'Plant 9'`,
		"delete":       `DELETE FROM permit_scope_items`,
		"unend":        `UPDATE permit_scope_items SET ended_on = NULL, ended_by = NULL, end_reason = NULL WHERE ended_on IS NOT NULL`,
	} {
		if err := execTenant(t, pool, q); err == nil {
			t.Errorf("database accepted: %s", name)
		}
	}
	// scope on another tenant's permit is not reachable
	other := middleware.WithTenant(context.Background(), "tenant-b")
	if _, err := s.AddPermitScopeItem(other, p.PermitID, domain.AddScopeItemRequest{Kind: "SITE", Value: "x"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitNotFound) {
		t.Fatalf("another tenant adding scope: %v", err)
	}
}

func TestPermit_SubmitMovesAnApplicationToPendingAndGrantWorksFromEither(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")

	p := newPermit(t, s, ctx, false, "")
	if p.Status != domain.PermitApplied {
		t.Fatalf("a new permit is an application in preparation: %+v", p)
	}
	pending, err := s.SubmitPermitApplication(ctx, p.PermitID, domain.SubmitApplicationRequest{SubmissionRef: "EA/2026/778", SubmittedOn: "2026-05-20"}, "2026-06-01", pm)
	if err != nil || pending.Status != domain.PermitPending || pending.SubmissionRef != "EA/2026/778" || pending.SubmittedOn != "2026-05-20" {
		t.Fatalf("submit: %v %+v", err, pending)
	}
	if _, err := s.SubmitPermitApplication(ctx, p.PermitID, domain.SubmitApplicationRequest{SubmissionRef: "again", SubmittedOn: "2026-05-21"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("submitting twice: %v", err)
	}
	// a pending application can still take conditions and scope, but is not yet something to renew or suspend
	if _, err := s.AddPermitCondition(ctx, p.PermitID, domain.AddConditionRequest{Description: "Pre-grant survey"}, "2026-06-01", pm); err != nil {
		t.Fatalf("condition on a pending application: %v", err)
	}
	if _, err := s.SuspendPermit(ctx, p.PermitID, domain.StatusChangeRequest{Reason: "x", EffectiveOn: "2026-06-01"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("suspending an application: %v", err)
	}
	granted, err := s.RecordPermitIssue(ctx, p.PermitID, domain.RecordIssueRequest{PermitNo: "EP-1", IssuedOn: "2026-06-01", ValidFrom: "2026-06-01", ExpiresOn: "2031-06-01", EvidenceRef: "doc-1"}, "2026-06-01", pm)
	if err != nil || granted.Status != domain.PermitActive || granted.SubmissionRef != "EA/2026/778" {
		t.Fatalf("grant from pending keeps the submission on record: %v %+v", err, granted)
	}

	// grant straight from APPLIED still works, and either state can be withdrawn
	direct := newPermit(t, s, ctx, false, "")
	if _, err := s.RecordPermitIssue(ctx, direct.PermitID, domain.RecordIssueRequest{PermitNo: "EP-2", IssuedOn: "2026-06-01", ValidFrom: "2026-06-01", EvidenceRef: "doc-2"}, "2026-06-01", pm); err != nil {
		t.Fatalf("grant from APPLIED: %v", err)
	}
	a1 := newPermit(t, s, ctx, false, "")
	if w, err := s.WithdrawPermit(ctx, a1.PermitID, domain.StatusChangeRequest{Reason: "no longer needed", EffectiveOn: "2026-06-01"}, "2026-06-01", pm); err != nil || w.Status != domain.PermitWithdrawn {
		t.Fatalf("withdraw an application in preparation: %v", err)
	}
	a2 := newPermit(t, s, ctx, false, "")
	if _, err := s.SubmitPermitApplication(ctx, a2.PermitID, domain.SubmitApplicationRequest{SubmissionRef: "R2", SubmittedOn: "2026-06-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	if w, err := s.WithdrawPermit(ctx, a2.PermitID, domain.StatusChangeRequest{Reason: "withdrawn from the authority", EffectiveOn: "2026-06-01"}, "2026-06-01", pm); err != nil || w.Status != domain.PermitWithdrawn {
		t.Fatalf("withdraw a pending application: %v", err)
	}
	// the database refuses a PENDING row with no authority reference
	if err := execTenant(t, pool, `UPDATE permits SET status = 'PENDING', submission_ref = NULL WHERE permit_id = '`+newPermit(t, s, ctx, false, "").PermitID+`'`); err == nil {
		t.Error("database accepted a pending application with no authority reference")
	}
}

func TestPermit_ExpiryIsRecordedAgainstTheAuthoritysEvidenceAndIsFinal(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2026-12-31")

	// past its date, the permit is reported as expired, and says that is only the date
	late, _ := s.GetPermit(ctx, p.PermitID, "2027-01-05")
	if late.EffectiveStatus != "EXPIRED" || late.Status != domain.PermitActive || late.ExpiryBasis != "DATE_ONLY" {
		t.Fatalf("date-derived expiry must say it is date only: %+v", late)
	}
	// only a granted permit can expire
	appl := newPermit(t, s, ctx, false, "")
	if _, err := s.RecordPermitExpiry(ctx, appl.PermitID, domain.RecordExpiryRequest{ExpiredOn: "2027-01-05", EvidenceRef: "e", Reason: "r"}, "2027-01-05", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("expiry of an application: %v", err)
	}
	exp, err := s.RecordPermitExpiry(ctx, p.PermitID, domain.RecordExpiryRequest{ExpiredOn: "2027-01-02", EvidenceRef: "authority-notice-9", Reason: "Authority notice of lapse"}, "2027-01-05", pm)
	if err != nil || exp.Status != domain.PermitExpired || exp.EffectiveStatus != "EXPIRED" || exp.ExpiryBasis != "AUTHORITY_EVIDENCE" || exp.StatusChangedBy != "legal-1" {
		t.Fatalf("record expiry: %v %+v", err, exp)
	}
	if ev, _ := s.ListPermitEvidence(ctx, p.PermitID); len(ev) != 2 || ev[1].DocumentRef != "authority-notice-9" || ev[1].LinkVerified {
		t.Fatalf("the authority's evidence is not on the record as unverified: %+v", ev)
	}
	// final: nothing more can be done to it
	if _, err := s.RenewPermit(ctx, p.PermitID, domain.RenewRequest{NewExpiresOn: "2032-01-01", EvidenceRef: "e"}, "2027-01-06", pm); err == nil {
		t.Fatal("renewing an expired permit must be refused")
	}
	if _, err := s.SuspendPermit(ctx, p.PermitID, domain.StatusChangeRequest{Reason: "x", EffectiveOn: "2027-01-06"}, "2027-01-06", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("suspending an expired permit: %v", err)
	}
	if _, err := s.RecordPermitExpiry(ctx, p.PermitID, domain.RecordExpiryRequest{ExpiredOn: "2027-01-06", EvidenceRef: "e", Reason: "again"}, "2027-01-06", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("recording expiry twice: %v", err)
	}
	if _, err := s.AddPermitCondition(ctx, p.PermitID, domain.AddConditionRequest{Description: "x"}, "2027-01-06", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("a condition on an expired permit: %v", err)
	}
	if err := execTenant(t, pool, `UPDATE permits SET status = 'ACTIVE' WHERE permit_id = '`+p.PermitID+`'`); err == nil {
		t.Error("database accepted reopening an expired permit")
	}
	// an authority can end a permit before its stored date; a permit whose stored date has passed but is not recorded is still ACTIVE
	early := newPermit(t, s, ctx, true, "2030-01-01")
	if e, err := s.RecordPermitExpiry(ctx, early.PermitID, domain.RecordExpiryRequest{ExpiredOn: "2027-01-01", EvidenceRef: "n", Reason: "lapsed early"}, "2027-01-05", pm); err != nil || e.Status != domain.PermitExpired {
		t.Fatalf("an authority-recorded expiry before the stored date: %v", err)
	}
	// the EXPIRED filter finds both the authority-recorded and the date-derived ones
	dateOnly := newPermit(t, s, ctx, true, "2026-06-30")
	list, _ := s.ListPermits(ctx, store.PermitFilter{LegalEntityID: "le-1", Status: "EXPIRED", Today: "2027-01-05", Limit: 50})
	ids := map[string]bool{}
	for _, x := range list {
		ids[x.PermitID] = true
	}
	if !ids[p.PermitID] || !ids[early.PermitID] || !ids[dateOnly.PermitID] || ids[appl.PermitID] {
		t.Fatalf("EXPIRED filter: %v", ids)
	}
	// an expired permit is not an expiry still to watch
	sum, _ := s.PermitSummary(ctx, "le-1", "2027-01-05")
	if sum.ExpiringWithin90 != 0 {
		t.Fatalf("summary: %+v", sum)
	}
}

func permitNotices(t *testing.T, s *store.PgStore, ctx context.Context, id string) []string {
	t.Helper()
	evs, err := s.ListPermitEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.EventType == "permit.renewal_due" || e.EventType == "permit.expired" {
			out = append(out, e.EventType)
		}
	}
	return out
}

func TestPermit_DateSweepAnnouncesRenewalDueAndExpiryOnceAndChangesNoStatus(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctxA := middleware.WithTenant(context.Background(), "tenant-a")
	ctxB := middleware.WithTenant(context.Background(), "tenant-b")
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }

	a := newPermit(t, s, ctxA, true, "2026-07-01")
	b := newPermit(t, s, ctxB, true, "2026-07-01")
	far := newPermit(t, s, ctxA, true, "2028-01-01")
	lodged := newPermit(t, s, ctxA, true, "2026-07-01")
	if _, err := s.RecordRenewalApplication(ctxA, lodged.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "RA-1", AppliedOn: "2026-05-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}

	// 52 days before expiry: due for renewal, in both tenants, but not the far one and not the one already renewing.
	n, err := s.SweepPermitDates(context.Background(), day("2026-05-10"), 100)
	if err != nil || n != 2 {
		t.Fatalf("first sweep wrote %d (%v), want 2: one per tenant", n, err)
	}
	if got := permitNotices(t, s, ctxA, a.PermitID); len(got) != 1 || got[0] != "permit.renewal_due" {
		t.Fatalf("tenant-a notices: %v", got)
	}
	if got := permitNotices(t, s, ctxB, b.PermitID); len(got) != 1 {
		t.Fatalf("tenant-b notices: %v", got)
	}
	for _, id := range []string{far.PermitID, lodged.PermitID} {
		if got := permitNotices(t, s, ctxA, id); len(got) != 0 {
			t.Fatalf("permit %s was announced: %v", id, got)
		}
	}
	if n, _ := s.SweepPermitDates(context.Background(), day("2026-05-11"), 100); n != 0 {
		t.Fatalf("a second sweep repeated the notice: %d", n)
	}

	// after the date: expired by date, once; the stored status is untouched
	n, err = s.SweepPermitDates(context.Background(), day("2026-07-05"), 100)
	if err != nil || n < 2 {
		t.Fatalf("expiry sweep wrote %d (%v)", n, err)
	}
	if n, _ := s.SweepPermitDates(context.Background(), day("2026-07-06"), 100); n != 0 {
		t.Fatalf("expiry notice repeated: %d", n)
	}
	got := permitNotices(t, s, ctxA, a.PermitID)
	if len(got) != 2 || got[1] != "permit.expired" {
		t.Fatalf("notices after expiry: %v", got)
	}
	if p, _ := s.GetPermit(ctxA, a.PermitID, "2026-07-05"); p.Status != domain.PermitActive {
		t.Fatalf("the sweep changed the stored status to %s", p.Status)
	}

	// renewed to a later date: announced again for the new date
	if _, err := s.RenewPermit(ctxA, a.PermitID, domain.RenewRequest{NewExpiresOn: "2026-09-01", RenewedOn: "2026-07-06", EvidenceRef: "e"}, "2026-07-06", pm); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.SweepPermitDates(context.Background(), day("2026-07-10"), 100); n == 0 {
		t.Fatalf("a renewed permit was not announced for its new expiry date")
	}
}
