package store_test

import (
	"context"
	"testing"
	"time"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

func renewalNotice(t *testing.T, s *store.PgStore, ctx context.Context, id string) map[string]interface{} {
	t.Helper()
	evs, err := s.ListPermitEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.EventType == "permit.renewal_due" {
			return e.Detail
		}
	}
	return nil
}

func TestPermitLead_ProfilesAreVersionedAndAppendOnly(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctxA := middleware.WithTenant(context.Background(), "tenant-a")
	ctxB := middleware.WithTenant(context.Background(), "tenant-b")

	v1, err := s.SetPermitLeadProfile(ctxA, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "GB", RenewalLeadDays: 120, Reason: "licences take long"}, "legal-1")
	if err != nil || v1.Version != 1 || v1.JurisdictionCheck != domain.JurisdictionNotChecked {
		t.Fatalf("v1: %+v %v", v1, err)
	}
	v2, err := s.SetPermitLeadProfile(ctxA, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "GB", RenewalLeadDays: 60, Reason: "shortened"}, "legal-1")
	if err != nil || v2.Version != 2 {
		t.Fatalf("v2: %+v %v", v2, err)
	}
	if _, err := s.SetPermitLeadProfile(ctxA, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 45, Reason: "entity default"}, "legal-1"); err != nil {
		t.Fatal(err)
	}
	cur, _ := s.ListPermitLeadProfiles(ctxA, "le-1", false)
	if len(cur) != 2 {
		t.Fatalf("current profiles: %+v", cur)
	}
	for _, p := range cur {
		if p.JurisdictionID == "GB" && p.RenewalLeadDays != 60 {
			t.Fatalf("current GB lead is %d, want 60", p.RenewalLeadDays)
		}
	}
	if all, _ := s.ListPermitLeadProfiles(ctxA, "le-1", true); len(all) != 3 {
		t.Fatalf("history: %d versions, want 3", len(all))
	}
	if other, _ := s.ListPermitLeadProfiles(ctxB, "le-1", true); len(other) != 0 {
		t.Fatalf("tenant-b sees tenant-a's profiles: %+v", other)
	}
	if _, err := s.SetPermitLeadProfile(ctxA, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "GB", RenewalLeadDays: 60, Reason: "x"}, ""); err == nil {
		t.Fatal("a profile was set with no actor")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE permit_lead_profiles SET renewal_lead_days = 1`); err == nil {
		t.Fatal("a profile was edited in place")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM permit_lead_profiles`); err == nil {
		t.Fatal("a profile was deleted")
	}
}

func TestPermitLead_RequestIsValidated(t *testing.T) {
	ok := domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 30, Reason: "r"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*domain.SetLeadProfileRequest){
		"no entity": func(r *domain.SetLeadProfileRequest) { r.LegalEntityID = " " },
		"no jur":    func(r *domain.SetLeadProfileRequest) { r.JurisdictionID = "" },
		"zero days": func(r *domain.SetLeadProfileRequest) { r.RenewalLeadDays = 0 },
		"too long":  func(r *domain.SetLeadProfileRequest) { r.RenewalLeadDays = 366 },
		"no reason": func(r *domain.SetLeadProfileRequest) { r.Reason = "  " },
	} {
		r := ok
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestPermitLead_SweepUsesTheEntitysLeadAndSaysWhereItCameFrom(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctxA := middleware.WithTenant(context.Background(), "tenant-a")
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }

	p := newPermit(t, s, ctxA, true, "2026-07-01") // jurisdiction GB, entity le-1

	// Entity-wide lead of 30 days: 52 days out is too early; 21 days out is due, and the notice says PROFILE.
	if _, err := s.SetPermitLeadProfile(ctxA, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 30, Reason: "entity"}, "legal-1"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.SweepPermitDates(context.Background(), day("2026-05-10"), 100); n != 0 {
		t.Fatalf("announced %d permits 52 days out with a 30-day lead", n)
	}
	if n, err := s.SweepPermitDates(context.Background(), day("2026-06-10"), 100); err != nil || n != 1 {
		t.Fatalf("21 days out wrote %d (%v), want 1", n, err)
	}
	d := renewalNotice(t, s, ctxA, p.PermitID)
	if d["lead_source"] != domain.LeadSourceProfile || d["lead_days"].(float64) != 30 {
		t.Fatalf("notice detail: %+v", d)
	}
}

func TestPermitLead_JurisdictionProfileBeatsEntityProfileAndDefaultIsLabelled(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctxA := middleware.WithTenant(context.Background(), "tenant-a")
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }

	// no profile at all: the service default, named as such
	p := newPermit(t, s, ctxA, true, "2026-07-01")
	if n, _ := s.SweepPermitDates(context.Background(), day("2026-05-10"), 100); n != 1 {
		t.Fatalf("default lead did not announce a permit 52 days out: %d", n)
	}
	d := renewalNotice(t, s, ctxA, p.PermitID)
	if d["lead_source"] != domain.LeadSourceServiceDefault || d["lead_days"].(float64) != domain.DefaultRenewalLeadDays {
		t.Fatalf("default notice detail: %+v", d)
	}

	// a GB profile of 10 days overrides an entity-wide 200: a second GB permit 52 days out is not announced
	for _, r := range []domain.SetLeadProfileRequest{
		{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 200, Reason: "entity"},
		{LegalEntityID: "le-1", JurisdictionID: "GB", RenewalLeadDays: 10, Reason: "gb"},
	} {
		if _, err := s.SetPermitLeadProfile(ctxA, r, "legal-1"); err != nil {
			t.Fatal(err)
		}
	}
	q := newPermit(t, s, ctxA, true, "2026-07-01")
	if n, _ := s.SweepPermitDates(context.Background(), day("2026-05-11"), 100); n != 0 {
		t.Fatalf("the entity-wide lead overrode the jurisdiction's: %d", n)
	}
	if renewalNotice(t, s, ctxA, q.PermitID) != nil {
		t.Fatal("second permit was announced")
	}
}

func TestPermitLead_JurisdictionCheckIsStoredAndHistoryIsNotRewritten(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")

	old, err := s.SetPermitLeadProfile(ctx, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "GB", RenewalLeadDays: 100, Reason: "before checks"}, "legal-1")
	if err != nil || old.JurisdictionCheck != "NOT_CHECKED" {
		t.Fatalf("unchecked: %+v %v", old, err)
	}
	for i, c := range []string{"VERIFIED", "UNKNOWN_TO_RULES_SERVICE", "RETIRED", "AMBIGUOUS"} {
		got, err := s.SetPermitLeadProfile(ctx, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "J" + string(rune('A'+i)), RenewalLeadDays: 30, Reason: "r", JurisdictionCheck: c}, "legal-1")
		if err != nil || got.JurisdictionCheck != c {
			t.Fatalf("%s: %+v %v", c, got, err)
		}
	}
	wild, err := s.SetPermitLeadProfile(ctx, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 30, Reason: "r", JurisdictionCheck: "NOT_APPLICABLE"}, "legal-1")
	if err != nil || wild.JurisdictionCheck != "NOT_APPLICABLE" {
		t.Fatalf("wildcard: %+v %v", wild, err)
	}
	if _, err := s.SetPermitLeadProfile(ctx, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "JZ", RenewalLeadDays: 30, Reason: "r", JurisdictionCheck: "MAYBE"}, "legal-1"); err == nil {
		t.Error("a made-up check value was stored")
	}
	hist, _ := s.ListPermitLeadProfiles(ctx, "le-1", true)
	if len(hist) != 6 {
		t.Fatalf("history has %d rows", len(hist))
	}
	for _, h := range hist {
		if h.ProfileID == old.ProfileID && h.JurisdictionCheck != "NOT_CHECKED" {
			t.Errorf("a row written before the check existed was rewritten: %+v", h)
		}
	}
}

func TestPermit_JurisdictionCheckIsStoredWithThePermit(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	for in, want := range map[string]string{"": "NOT_CHECKED", "VERIFIED": "VERIFIED", "UNKNOWN_TO_RULES_SERVICE": "UNKNOWN_TO_RULES_SERVICE"} {
		p := &domain.Permit{LegalEntityID: "le-1", PermitType: "OPERATING_PERMIT", Title: "Site", Authority: "Council", JurisdictionID: "GB", JurisdictionCheck: in}
		if err := s.CreatePermit(ctx, p, pm); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetPermit(ctx, p.PermitID, "2026-06-01")
		if err != nil || got.JurisdictionCheck != want {
			t.Errorf("%q: stored %q, want %q (%v)", in, got.JurisdictionCheck, want, err)
		}
	}
	bad := &domain.Permit{LegalEntityID: "le-1", PermitType: "OPERATING_PERMIT", Title: "Site", Authority: "Council", JurisdictionID: "GB", JurisdictionCheck: "MAYBE"}
	if err := s.CreatePermit(ctx, bad, pm); err == nil {
		t.Error("a made-up check value was stored")
	}
}
