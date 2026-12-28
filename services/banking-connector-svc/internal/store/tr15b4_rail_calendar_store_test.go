//go:build integration

package store_test

// TR-15b4a (B19): rail calendar profiles against Postgres, as the real NOSUPERUSER NOBYPASSRLS application role.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

type railFx struct {
	t      *testing.T
	admin  *pgxpool.Pool
	s      *store.PgStore
	tenant string
	ctx    context.Context
	n      int
}

func newRailFx(t *testing.T, tenant string) *railFx {
	admin := openAdminPool(t)
	return &railFx{t: t, admin: admin, s: store.NewPgStore(appRolePool(t, admin)), tenant: tenant, ctx: middleware.WithTenant(context.Background(), tenant)}
}

func railSnap() *domain.HolidayCalendarSnapshot {
	return &domain.HolidayCalendarSnapshot{CalendarCode: "GB-EAW", Version: 3, ContentDigest: "sha256:ref10", EffectiveFrom: "2027-01-01",
		Timezone: "Europe/London", WeekendDays: []int{0, 6},
		Holidays: []domain.SnapshotHoliday{{Date: "2027-05-03", Name: "Early May"}, {Date: "2027-12-25", Name: "Christmas Day", ObservedDate: "2027-12-27"},
			{Date: "2028-12-25", Name: "Christmas Day"}}}
}

func (f *railFx) params(bank, from, to string) domain.ProposeRailCalendarParams {
	f.n++
	return domain.ProposeRailCalendarParams{
		TenantID: f.tenant, BankIdentifier: bank, CurrencyCode: "GBP", RailCode: "FPS_BACS", Availability: domain.RailBusinessDays,
		Timezone: "Europe/London", CutoffTime: "15:30", ValueDateGuaranteed: true, HolidayCalendarCode: "GB-EAW", HolidayCalendarVersion: 3,
		HolidayCalendarDigest: "sha256:ref10", ClosureDates: []string{}, EffectiveFrom: from, EffectiveTo: to,
		EvidenceRef: "bank notice", Reason: "launch", ProposedBy: "ops-1", RequestKey: f.tenant + "-k" + strconv.Itoa(f.n),
	}
}

func (f *railFx) propose(p domain.ProposeRailCalendarParams) *domain.RailCalendarProfile {
	f.t.Helper()
	snap := railSnap()
	if p.Availability == domain.RailAlways {
		snap = nil
	}
	pr, created, err := f.s.ProposeRailCalendarProfile(f.ctx, p, snap)
	if err != nil || !created {
		f.t.Fatalf("propose: %v created=%v", err, created)
	}
	return pr
}

func (f *railFx) approve(id string) *domain.RailCalendarProfile {
	f.t.Helper()
	pr, err := f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, id, "checker-1", "ok")
	if err != nil {
		f.t.Fatalf("approve %s: %v", id, err)
	}
	return pr
}

func TestTR15b4_ProposeStoresThePinnedSnapshotAndIsIdempotent(t *testing.T) {
	f := newRailFx(t, "tenant-tr15b4-propose")
	p := f.params("BANKGB2L", "2027-01-01", "2027-12-31")
	p.ClosureDates = []string{"2027-06-01", "2027-03-01"}
	pr := f.propose(p)
	if pr.Status != domain.RailProfilePending || pr.HolidayCalendar == nil || pr.HolidayCalendar.ContentDigest != "sha256:ref10" ||
		len(pr.HolidayCalendar.Holidays) != 3 || pr.HolidayCalendar.Holidays[1].ObservedOn() != "2027-12-27" ||
		strings.Join(pr.ClosureDates, ",") != "2027-03-01,2027-06-01" || pr.CutoffTime != "15:30" || !pr.ValueDateGuaranteed ||
		pr.EffectiveFrom != "2027-01-01" || pr.EffectiveTo != "2027-12-31" || pr.DecidedBy != nil || pr.TenantID != f.tenant {
		t.Fatalf("%+v", pr)
	}
	q := p
	q.Normalize()
	if pr.ContentDigest != domain.RailContentDigest(q, railSnap()) {
		t.Fatalf("digest %s", pr.ContentDigest)
	}
	again, created, err := f.s.ProposeRailCalendarProfile(f.ctx, p, railSnap())
	if err != nil || created || again.ProfileID != pr.ProfileID {
		t.Fatalf("retry: %v %v %+v", err, created, again)
	}
	changed := p
	changed.CutoffTime = "16:00"
	if _, _, err := f.s.ProposeRailCalendarProfile(f.ctx, changed, railSnap()); !errors.Is(err, domain.ErrRailProfileRequestReused) {
		t.Fatalf("same key, other terms: %v", err)
	}
	other := p
	other.ProposedBy = "ops-2"
	if _, _, err := f.s.ProposeRailCalendarProfile(f.ctx, other, railSnap()); !errors.Is(err, domain.ErrRailProfileRequestReused) {
		t.Fatalf("same key, other proposer: %v", err)
	}
	// a 24/7 rail has no snapshot
	a := f.params("BANKGB2L", "2027-01-01", "2027-12-31")
	a.Availability, a.RailCode, a.CutoffTime, a.HolidayCalendarCode, a.HolidayCalendarVersion, a.HolidayCalendarDigest = domain.RailAlways, "FPS_INSTANT", "", "", 0, ""
	if pr := f.propose(a); pr.HolidayCalendar != nil || pr.CutoffTime != "" || pr.Availability != domain.RailAlways {
		t.Fatalf("%+v", pr)
	}
	// the store refuses what the handler would: a snapshot that is not the pinned version
	bad := railSnap()
	bad.ContentDigest = "sha256:other"
	if _, _, err := f.s.ProposeRailCalendarProfile(f.ctx, f.params("BANKGB2L", "2027-01-01", "2027-12-31"), bad); !errors.Is(err, domain.ErrHolidayCalendarMismatch) {
		t.Fatalf("%v", err)
	}
}

func TestTR15b4_MakerCheckerAndLifecycle(t *testing.T) {
	f := newRailFx(t, "tenant-tr15b4-life")
	pr := f.propose(f.params("BANKGB2L", "2027-01-01", "2027-06-30"))
	if _, err := f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, pr.ProfileID, "ops-1", ""); !errors.Is(err, domain.ErrRailProfileSelfApproval) {
		t.Fatalf("self approval: %v", err)
	}
	if _, err := f.s.RejectRailCalendarProfile(f.ctx, f.tenant, pr.ProfileID, "ops-1", "no"); !errors.Is(err, domain.ErrRailProfileSelfApproval) {
		t.Fatalf("self rejection: %v", err)
	}
	act := f.approve(pr.ProfileID)
	if act.Status != domain.RailProfileActive || act.DecidedBy == nil || *act.DecidedBy != "checker-1" || act.DecidedAt == nil || act.DecisionNote != "ok" {
		t.Fatalf("%+v", act)
	}
	if _, err := f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, pr.ProfileID, "checker-2", ""); !errors.Is(err, domain.ErrRailProfileNotPending) {
		t.Fatalf("approve twice: %v", err)
	}
	if _, err := f.s.RejectRailCalendarProfile(f.ctx, f.tenant, pr.ProfileID, "checker-2", "late"); !errors.Is(err, domain.ErrRailProfileNotPending) {
		t.Fatalf("reject an active one: %v", err)
	}
	rev, err := f.s.RevokeRailCalendarProfile(f.ctx, f.tenant, pr.ProfileID, "checker-2", "bank changed its cut-off")
	if err != nil || rev.Status != domain.RailProfileRevoked || rev.RevokedBy == nil || rev.RevokeReason != "bank changed its cut-off" || *rev.DecidedBy != "checker-1" {
		t.Fatalf("%v %+v", err, rev)
	}
	if _, err := f.s.RevokeRailCalendarProfile(f.ctx, f.tenant, pr.ProfileID, "checker-2", "again"); !errors.Is(err, domain.ErrRailProfileNotRevocable) {
		t.Fatalf("revoke twice: %v", err)
	}
	rj := f.propose(f.params("BANKGB2L", "2027-01-01", "2027-06-30"))
	got, err := f.s.RejectRailCalendarProfile(f.ctx, f.tenant, rj.ProfileID, "checker-1", "wrong evidence")
	if err != nil || got.Status != domain.RailProfileRejected || got.DecisionNote != "wrong evidence" {
		t.Fatalf("%v %+v", err, got)
	}
	if _, err := f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, "00000000-0000-0000-0000-000000000000", "checker-1", ""); !errors.Is(err, domain.ErrRailProfileNotFound) {
		t.Fatalf("%v", err)
	}
	list, err := f.s.ListRailCalendarProfiles(f.ctx, f.tenant, "BANKGB2L", "GBP", domain.RailProfileRevoked)
	if err != nil || len(list) != 1 || list[0].ProfileID != pr.ProfileID {
		t.Fatalf("%v %+v", err, list)
	}
	all, _ := f.s.ListRailCalendarProfiles(f.ctx, f.tenant, "", "", "")
	if len(all) != 2 {
		t.Fatalf("%d", len(all))
	}
}

func TestTR15b4_OneActiveProfilePerDateAndSupersession(t *testing.T) {
	f := newRailFx(t, "tenant-tr15b4-overlap")
	h1 := f.approve(f.propose(f.params("BANKGB2L", "2027-01-01", "2027-06-30")).ProfileID)
	h2 := f.approve(f.propose(f.params("BANKGB2L", "2027-07-01", "2027-12-31")).ProfileID) // adjacent, not overlapping
	if h2.Status != domain.RailProfileActive {
		t.Fatal(h2.Status)
	}
	// another bank's calendar is independent
	f.approve(f.propose(f.params("BANKGB3L", "2027-01-01", "2027-12-31")).ProfileID)

	clash := f.propose(f.params("BANKGB2L", "2027-06-30", "2027-07-31"))
	if _, err := f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, clash.ProfileID, "checker-1", ""); !errors.Is(err, domain.ErrRailProfileOverlap) {
		t.Fatalf("overlap: %v", err)
	}
	// sharing a single boundary day is an overlap (the windows are inclusive)
	edge := f.propose(f.params("BANKGB2L", "2027-12-31", "2028-03-31"))
	if _, err := f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, edge.ProfileID, "checker-1", ""); !errors.Is(err, domain.ErrRailProfileOverlap) || !strings.Contains(err.Error(), h2.ProfileID) {
		t.Fatalf("one shared day: %v", err)
	}
	// naming one of two overlapped profiles is not enough
	sp := f.params("BANKGB2L", "2027-06-30", "2027-07-31")
	sp.SupersedesProfileID = h1.ProfileID
	half := f.propose(sp)
	// refused by the service's own check, which names the profile in the way (the exclusion constraint only backs it)
	if _, err := f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, half.ProfileID, "checker-1", ""); !errors.Is(err, domain.ErrRailProfileOverlap) || !strings.Contains(err.Error(), h2.ProfileID) {
		t.Fatalf("still overlaps h2: %v", err)
	}
	if got, _ := f.s.GetRailCalendarProfile(f.ctx, f.tenant, h1.ProfileID); got.Status != domain.RailProfileActive {
		t.Fatalf("a refused approval supersedes nothing: %s", got.Status)
	}
	// a correction of h1's window, superseding it
	cp := f.params("BANKGB2L", "2027-01-01", "2027-06-30")
	cp.CutoffTime, cp.SupersedesProfileID = "15:00", h1.ProfileID
	corr := f.approve(f.propose(cp).ProfileID)
	old, _ := f.s.GetRailCalendarProfile(f.ctx, f.tenant, h1.ProfileID)
	if corr.Status != domain.RailProfileActive || old.Status != domain.RailProfileSuperseded || old.SupersededBy == nil || *old.SupersededBy != corr.ProfileID || old.SupersededAt == nil {
		t.Fatalf("%+v / %+v", corr, old)
	}
	// supersedes must name an active profile of the same bank and currency, at proposal and at approval
	for name, id := range map[string]string{"superseded": h1.ProfileID, "other bank": "", "pending": clash.ProfileID, "missing": "00000000-0000-0000-0000-000000000000"} {
		p := f.params("BANKGB2L", "2028-01-01", "2028-03-31")
		p.SupersedesProfileID = id
		if name == "other bank" {
			list, _ := f.s.ListRailCalendarProfiles(f.ctx, f.tenant, "BANKGB3L", "", domain.RailProfileActive)
			p.SupersedesProfileID = list[0].ProfileID
		}
		if _, _, err := f.s.ProposeRailCalendarProfile(f.ctx, p, railSnap()); !errors.Is(err, domain.ErrRailProfileSupersede) {
			t.Errorf("%s: %v", name, err)
		}
	}
	np := f.params("BANKGB2L", "2027-07-01", "2027-12-31")
	np.SupersedesProfileID = h2.ProfileID
	pending := f.propose(np)
	if _, err := f.s.RevokeRailCalendarProfile(f.ctx, f.tenant, h2.ProfileID, "checker-2", "withdrawn"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, pending.ProfileID, "checker-1", ""); !errors.Is(err, domain.ErrRailProfileSupersede) {
		t.Fatalf("the superseded profile was revoked meanwhile: %v", err)
	}
}

func TestTR15b4_ResolutionForADate(t *testing.T) {
	f := newRailFx(t, "tenant-tr15b4-resolve")
	pr := f.approve(f.propose(f.params("BANKGB2L", "2027-01-01", "2027-06-30")).ProfileID)
	f.propose(f.params("BANKGB2L", "2027-07-01", "2027-12-31")) // pending: never applied
	for _, c := range []struct {
		bank, date string
		n          int
		any        bool
	}{
		{"BANKGB2L", "2027-03-01", 1, true},
		{"BANKGB2L", "2027-01-01", 1, true},
		{"BANKGB2L", "2027-06-30", 1, true},
		{"BANKGB2L", "2027-07-01", 0, true},
		{"BANKGB9L", "2027-03-01", 0, false},
	} {
		got, any, err := f.s.RailCalendarProfilesFor(f.ctx, f.tenant, c.bank, "GBP", c.date)
		if err != nil || len(got) != c.n || any != c.any || (c.n == 1 && (got[0].ProfileID != pr.ProfileID || got[0].HolidayCalendar == nil)) {
			t.Errorf("%s %s: %v %d %v", c.bank, c.date, err, len(got), any)
		}
	}
	if got, any, _ := f.s.RailCalendarProfilesFor(f.ctx, f.tenant, "BANKGB2L", "EUR", "2027-03-01"); len(got) != 0 || any {
		t.Error("currency is part of the key")
	}
	// end to end through the decision
	got, any, _ := f.s.RailCalendarProfilesFor(f.ctx, f.tenant, "BANKGB2L", "GBP", "2027-05-03")
	d, err := domain.DecideRailDate(got, any, "BANKGB2L", "GBP", "2027-05-03", time.Date(2027, 4, 1, 9, 0, 0, 0, time.UTC))
	if err != nil || d.Reason != domain.RailReasonNonBusinessDay || d.NonBusiness != domain.RailNonBusinessHoliday || d.ProfileID != pr.ProfileID {
		t.Fatalf("%v %+v", err, d)
	}
	// a revoked profile is never applied
	if _, err := f.s.RevokeRailCalendarProfile(f.ctx, f.tenant, pr.ProfileID, "checker-2", "withdrawn"); err != nil {
		t.Fatal(err)
	}
	if got, any, _ := f.s.RailCalendarProfilesFor(f.ctx, f.tenant, "BANKGB2L", "GBP", "2027-03-01"); len(got) != 0 || any {
		t.Errorf("revoked still applied: %d %v", len(got), any)
	}
}

func TestTR15b4_TenantIsolation(t *testing.T) {
	a := newRailFx(t, "tenant-tr15b4-a")
	pr := a.approve(a.propose(a.params("BANKGB2L", "2027-01-01", "2027-12-31")).ProfileID)
	b := &railFx{t: t, admin: a.admin, s: a.s, tenant: "tenant-tr15b4-b", ctx: middleware.WithTenant(context.Background(), "tenant-tr15b4-b")}
	if _, err := b.s.GetRailCalendarProfile(b.ctx, b.tenant, pr.ProfileID); !errors.Is(err, domain.ErrRailProfileNotFound) {
		t.Fatalf("%v", err)
	}
	// even naming tenant A while running as tenant B: the explicit filter and RLS disagree, nothing is returned
	if _, err := b.s.GetRailCalendarProfile(b.ctx, a.tenant, pr.ProfileID); !errors.Is(err, domain.ErrRailProfileNotFound) {
		t.Fatalf("%v", err)
	}
	if got, any, _ := b.s.RailCalendarProfilesFor(b.ctx, b.tenant, "BANKGB2L", "GBP", "2027-03-01"); len(got) != 0 || any {
		t.Fatal("tenant B sees tenant A's calendar")
	}
	if _, err := b.s.RevokeRailCalendarProfile(b.ctx, b.tenant, pr.ProfileID, "checker-1", "x"); !errors.Is(err, domain.ErrRailProfileNotFound) {
		t.Fatalf("%v", err)
	}
	if _, err := b.s.ApproveRailCalendarProfile(b.ctx, b.tenant, pr.ProfileID, "checker-9", ""); !errors.Is(err, domain.ErrRailProfileNotFound) {
		t.Fatalf("%v", err)
	}
	if list, _ := b.s.ListRailCalendarProfiles(b.ctx, b.tenant, "", "", ""); len(list) != 0 {
		t.Fatal(len(list))
	}
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code + "/" + pe.ConstraintName
	}
	return ""
}

// The database refuses what the service never does, as the application role.
func TestTR15b4_DatabaseGuards(t *testing.T) {
	f := newRailFx(t, "tenant-tr15b4-guards")
	pr := f.approve(f.propose(f.params("BANKGB2L", "2027-01-01", "2027-06-30")).ProfileID)
	app := appRolePool(t, f.admin)
	exec := func(sql string, args ...any) error {
		tx, err := app.Begin(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(context.Background()) }()
		if _, err := tx.Exec(f.ctx, `SELECT set_config('app.tenant_id', $1, true)`, f.tenant); err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(f.ctx, sql, args...)
		return err
	}
	for name, sql := range map[string]string{
		"rewrite the cut-off":     `UPDATE bank_rail_calendar_profiles SET cutoff_time = '17:00' WHERE profile_id = $1`,
		"rewrite the snapshot":    `UPDATE bank_rail_calendar_profiles SET holiday_snapshot = '{"holidays":[]}' WHERE profile_id = $1`,
		"widen the window":        `UPDATE bank_rail_calendar_profiles SET effective_to = '2030-12-31' WHERE profile_id = $1`,
		"add a closure":           `UPDATE bank_rail_calendar_profiles SET closure_dates = ARRAY['2027-02-01']::date[] WHERE profile_id = $1`,
		"repoint the calendar":    `UPDATE bank_rail_calendar_profiles SET holiday_calendar_version = 4 WHERE profile_id = $1`,
		"flip value date":         `UPDATE bank_rail_calendar_profiles SET value_date_guaranteed = false WHERE profile_id = $1`,
		"reactivate a decision":   `UPDATE bank_rail_calendar_profiles SET status = 'PENDING_APPROVAL', decided_by = NULL, decided_at = NULL WHERE profile_id = $1`,
		"rewrite the decision":    `UPDATE bank_rail_calendar_profiles SET decided_by = 'someone-else' WHERE profile_id = $1`,
		"delete":                  `DELETE FROM bank_rail_calendar_profiles WHERE profile_id = $1`,
		"revoke without a reason": `UPDATE bank_rail_calendar_profiles SET status = 'REVOKED', revoked_at = now(), revoked_by = 'x' WHERE profile_id = $1`,
		"revoke with no revoker":  `UPDATE bank_rail_calendar_profiles SET status = 'REVOKED', revoked_at = now(), revoke_reason = 'x' WHERE profile_id = $1`,
	} {
		if err := exec(sql, pr.ProfileID); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Each trigger rule on its own: every statement below breaks exactly one of them, and the refusal is that rule's.
	rejected := f.propose(f.params("BANKGB2L", "2028-04-01", "2028-06-30"))
	if _, err := f.s.RejectRailCalendarProfile(f.ctx, f.tenant, rejected.ProfileID, "checker-1", "no"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct{ sql, id, msg string }{
		"a legal revocation that also moves the cut-off": {`UPDATE bank_rail_calendar_profiles SET status = 'REVOKED', revoked_at = now(), revoked_by = 'x',
			revoke_reason = 'y', cutoff_time = '17:00' WHERE profile_id = $1`, pr.ProfileID, "terms never change"},
		"a rejected profile made active": {`UPDATE bank_rail_calendar_profiles SET status = 'ACTIVE' WHERE profile_id = $1`, rejected.ProfileID, "cannot go from REJECTED to ACTIVE"},
		"a legal revocation that rewrites who approved": {`UPDATE bank_rail_calendar_profiles SET status = 'REVOKED', revoked_at = now(), revoked_by = 'x',
			revoke_reason = 'y', decided_by = 'someone-else' WHERE profile_id = $1`, pr.ProfileID, "decision never changes"},
		"a delete": {`DELETE FROM bank_rail_calendar_profiles WHERE profile_id = $1`, pr.ProfileID, "never deleted"},
	} {
		if err := exec(c.sql, c.id); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := exec(`INSERT INTO bank_rail_calendar_profiles (tenant_id, bank_identifier, currency_code, rail_code, availability, timezone,
		value_date_guaranteed, effective_from, effective_to, evidence_ref, reason, content_digest, request_key, proposed_by, status, decided_by, decided_at)
		VALUES ($1, 'B', 'GBP', 'FPS', 'ALWAYS', 'UTC', true, '2027-01-01', '2027-12-31', 'e', 'r', 'd', 'k-direct', 'p', 'ACTIVE', 'c', now())`, f.tenant); err == nil || !strings.Contains(err.Error(), "starts PENDING_APPROVAL") {
		t.Error("a profile inserted ACTIVE")
	}
	if err := exec(`INSERT INTO bank_rail_calendar_profiles (tenant_id, bank_identifier, currency_code, rail_code, availability, timezone,
		value_date_guaranteed, effective_from, effective_to, evidence_ref, reason, content_digest, request_key, proposed_by)
		VALUES ($1, 'B', 'GBP', 'FPS', 'BUSINESS_DAYS', 'UTC', true, '2027-01-01', '2027-12-31', 'e', 'r', 'd', 'k-direct2', 'p')`, f.tenant); pgCode(err) != "23514/rail_profile_shape" {
		t.Errorf("a business-day rail without cut-off or calendar: %v", err)
	}
	if err := exec(`INSERT INTO bank_rail_calendar_profiles (tenant_id, bank_identifier, currency_code, rail_code, availability, timezone,
		value_date_guaranteed, effective_from, effective_to, evidence_ref, reason, content_digest, request_key, proposed_by)
		VALUES ('tenant-someone-else', 'B', 'GBP', 'FPS', 'ALWAYS', 'UTC', true, '2027-01-01', '2027-12-31', 'e', 'r', 'd', 'k-direct3', 'p')`); err == nil {
		t.Error("RLS let a row in for another tenant")
	}
	// The exclusion constraint backs the service's overlap check: two ACTIVE profiles on one date, written directly.
	other := f.propose(f.params("BANKGB2L", "2027-03-01", "2027-03-31"))
	if err := exec(`UPDATE bank_rail_calendar_profiles SET status = 'ACTIVE', decided_by = 'checker-1', decided_at = now() WHERE profile_id = $1`, other.ProfileID); pgCode(err) != "23P01/rail_profile_no_active_overlap" {
		t.Errorf("overlapping ACTIVE written directly: %v", err)
	}
	if err := exec(`UPDATE bank_rail_calendar_profiles SET status = 'ACTIVE', decided_by = proposed_by, decided_at = now() WHERE profile_id = $1`, other.ProfileID); pgCode(err) != "23514/rail_profile_independent" {
		t.Errorf("self-approval written directly: %v", err)
	}
	if err := exec(`UPDATE bank_rail_calendar_profiles SET status = 'REJECTED', decided_at = now() WHERE profile_id = $1`, other.ProfileID); pgCode(err) != "23514/rail_profile_decided" {
		t.Errorf("a decision with no decider written directly: %v", err)
	}
}

// Two checkers approving overlapping profiles at once: exactly one wins.
func TestTR15b4_ConcurrentApprovalsOfOverlappingProfiles(t *testing.T) {
	f := newRailFx(t, "tenant-tr15b4-race")
	for round := 0; round < 5; round++ {
		bank := "BANKRACE" + strconv.Itoa(round)
		a := f.propose(f.params(bank, "2027-01-01", "2027-06-30"))
		b := f.propose(f.params(bank, "2027-04-01", "2027-09-30"))
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, id := range []string{a.ProfileID, b.ProfileID} {
			wg.Add(1)
			go func(i int, id string) {
				defer wg.Done()
				_, errs[i] = f.s.ApproveRailCalendarProfile(f.ctx, f.tenant, id, "checker-1", "")
			}(i, id)
		}
		wg.Wait()
		ok, overlap := 0, 0
		for _, err := range errs {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, domain.ErrRailProfileOverlap):
				overlap++
			default:
				t.Fatalf("round %d: %v", round, err)
			}
		}
		if ok != 1 || overlap != 1 {
			t.Fatalf("round %d: %d approved, %d refused", round, ok, overlap)
		}
	}
}

// 016 down is refused once a profile was approved; with only pending or rejected ones it drops the table, and up again
// restores it. Run inside a rolled-back transaction as the owner.
func TestTR15b4_MigrationDownAndUp(t *testing.T) {
	f := newRailFx(t, "tenant-tr15b4-mig")
	f.approve(f.propose(f.params("BANKGB2L", "2027-01-01", "2027-12-31")).ProfileID)
	down, up := migrationSQL(t, "016_rail_calendar_profiles.down.sql"), migrationSQL(t, "016_rail_calendar_profiles.up.sql")
	exists := func(tx pgx.Tx) bool {
		var ok bool
		if err := tx.QueryRow(f.ctx, `SELECT to_regclass('bank_rail_calendar_profiles') IS NOT NULL`).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	tx, err := f.admin.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(f.ctx, down); err == nil || !strings.Contains(err.Error(), "016 down refused") {
		t.Fatalf("down with an approved profile: %v", err)
	}
	_ = tx.Rollback(context.Background())

	tx, err = f.admin.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Only pending and rejected rows left (the guard trigger is lifted inside this rolled-back transaction only).
	for _, s := range []string{
		`ALTER TABLE bank_rail_calendar_profiles DISABLE TRIGGER trg_guard_bank_rail_calendar_profile`,
		`ALTER TABLE bank_rail_calendar_profiles NO FORCE ROW LEVEL SECURITY`,
		`UPDATE bank_rail_calendar_profiles SET supersedes_profile_id = NULL, superseded_by_profile_id = NULL`,
		`DELETE FROM bank_rail_calendar_profiles WHERE status IN ('ACTIVE', 'REVOKED', 'SUPERSEDED')`,
		`ALTER TABLE bank_rail_calendar_profiles FORCE ROW LEVEL SECURITY`,
		`ALTER TABLE bank_rail_calendar_profiles ENABLE TRIGGER trg_guard_bank_rail_calendar_profile`,
	} {
		if _, err := tx.Exec(f.ctx, s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	if _, err := tx.Exec(f.ctx, down); err != nil {
		t.Fatalf("down with nothing approved: %v", err)
	}
	if exists(tx) {
		t.Fatal("table still there after down")
	}
	if _, err := tx.Exec(f.ctx, up); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if _, err := tx.Exec(f.ctx, up); err != nil {
		t.Fatalf("up is re-runnable: %v", err)
	}
	var forced bool
	if err := tx.QueryRow(f.ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'bank_rail_calendar_profiles'`).Scan(&forced); err != nil || !forced {
		t.Fatalf("FORCE RLS after up: %v %v", forced, err)
	}
}
