package store_test

import (
	"context"
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

func ipRenewalNotice(t *testing.T, s *store.PgStore, ctx context.Context, id string) map[string]interface{} {
	t.Helper()
	evs, err := s.ListIPEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.EventType == "ip.renewal_due" {
			return e.Detail
		}
	}
	return nil
}

func TestIPLead_ProfilesAreVersionedAndAppendOnly(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctxA, ctxB := tenantCtx("tenant-a"), tenantCtx("tenant-b")

	v1, err := s.SetIPLeadProfile(ctxA, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "EU", RenewalLeadDays: 120, Reason: "renewals take long"}, "ip-1")
	if err != nil || v1.Version != 1 || v1.JurisdictionCheck != domain.IPJurisdictionNotChecked {
		t.Fatalf("v1: %+v %v", v1, err)
	}
	v2, err := s.SetIPLeadProfile(ctxA, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "EU", RenewalLeadDays: 60, Reason: "shortened"}, "ip-1")
	if err != nil || v2.Version != 2 {
		t.Fatalf("v2: %+v %v", v2, err)
	}
	if _, err := s.SetIPLeadProfile(ctxA, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 45, Reason: "entity default"}, "ip-1"); err != nil {
		t.Fatal(err)
	}
	cur, _ := s.ListIPLeadProfiles(ctxA, "le-1", false)
	if len(cur) != 2 {
		t.Fatalf("current profiles: %+v", cur)
	}
	for _, p := range cur {
		if p.JurisdictionID == "EU" && p.RenewalLeadDays != 60 {
			t.Fatalf("current EU lead is %d, want 60", p.RenewalLeadDays)
		}
	}
	if all, _ := s.ListIPLeadProfiles(ctxA, "le-1", true); len(all) != 3 {
		t.Fatalf("history: %d versions, want 3", len(all))
	}
	if other, _ := s.ListIPLeadProfiles(ctxB, "le-1", true); len(other) != 0 {
		t.Fatalf("tenant-b sees tenant-a's profiles: %+v", other)
	}
	if _, err := s.SetIPLeadProfile(ctxA, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "EU", RenewalLeadDays: 60, Reason: "x"}, ""); err == nil {
		t.Fatal("a profile was set with no actor")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE ip_lead_profiles SET renewal_lead_days = 1`); err == nil {
		t.Fatal("a profile was edited in place")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM ip_lead_profiles`); err == nil {
		t.Fatal("a profile was deleted")
	}
}

func TestIPLead_RequestIsValidated(t *testing.T) {
	ok := domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 30, Reason: "r"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*domain.SetIPLeadProfileRequest){
		"no entity": func(r *domain.SetIPLeadProfileRequest) { r.LegalEntityID = " " },
		"no jur":    func(r *domain.SetIPLeadProfileRequest) { r.JurisdictionID = "" },
		"zero days": func(r *domain.SetIPLeadProfileRequest) { r.RenewalLeadDays = 0 },
		"too long":  func(r *domain.SetIPLeadProfileRequest) { r.RenewalLeadDays = 366 },
		"no reason": func(r *domain.SetIPLeadProfileRequest) { r.Reason = "  " },
	} {
		r := ok
		mut(&r)
		if r.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestIPLead_SweepUsesTheEntitysLeadAndSaysWhereItCameFrom(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctxA := tenantCtx("tenant-a")
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }
	soon := func(a *domain.IPAsset) { a.ExpiresOn = "2026-07-01" }

	a := newIPAsset(t, s, ctxA, domain.IPRegistered, soon) // jurisdiction EU, entity le-1
	if _, err := s.SetIPLeadProfile(ctxA, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 30, Reason: "entity"}, "ip-1"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.SweepIPDates(context.Background(), day("2026-05-10"), 100); n != 0 {
		t.Fatalf("announced %d assets 52 days out with a 30-day lead", n)
	}
	if n, err := s.SweepIPDates(context.Background(), day("2026-06-10"), 100); err != nil || n != 1 {
		t.Fatalf("21 days out wrote %d (%v), want 1", n, err)
	}
	d := ipRenewalNotice(t, s, ctxA, a.AssetID)
	if d["lead_source"] != domain.IPLeadSourceProfile || d["lead_days"].(float64) != 30 {
		t.Fatalf("notice detail: %+v", d)
	}
}

func TestIPLead_JurisdictionProfileBeatsEntityProfileAndDefaultIsLabelled(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctxA := tenantCtx("tenant-a")
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }
	soon := func(a *domain.IPAsset) { a.ExpiresOn = "2026-07-01" }

	a := newIPAsset(t, s, ctxA, domain.IPRegistered, soon)
	if n, _ := s.SweepIPDates(context.Background(), day("2026-05-10"), 100); n != 1 {
		t.Fatalf("default lead did not announce an asset 52 days out: %d", n)
	}
	d := ipRenewalNotice(t, s, ctxA, a.AssetID)
	if d["lead_source"] != domain.IPLeadSourceServiceDefault || d["lead_days"].(float64) != domain.DefaultIPRenewalLeadDays {
		t.Fatalf("default notice detail: %+v", d)
	}

	for _, r := range []domain.SetIPLeadProfileRequest{
		{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 200, Reason: "entity"},
		{LegalEntityID: "le-1", JurisdictionID: "EU", RenewalLeadDays: 10, Reason: "eu"},
	} {
		if _, err := s.SetIPLeadProfile(ctxA, r, "ip-1"); err != nil {
			t.Fatal(err)
		}
	}
	q := newIPAsset(t, s, ctxA, domain.IPRegistered, soon)
	if n, _ := s.SweepIPDates(context.Background(), day("2026-05-11"), 100); n != 0 {
		t.Fatalf("the entity-wide lead overrode the jurisdiction's: %d", n)
	}
	if ipRenewalNotice(t, s, ctxA, q.AssetID) != nil {
		t.Fatal("second asset was announced")
	}
}

func TestIPLead_JurisdictionCheckIsStoredAndHistoryIsNotRewritten(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")

	old, err := s.SetIPLeadProfile(ctx, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "GB", RenewalLeadDays: 100, Reason: "before checks"}, "ip-1")
	if err != nil || old.JurisdictionCheck != "NOT_CHECKED" {
		t.Fatalf("unchecked: %+v %v", old, err)
	}
	for i, c := range []string{"VERIFIED", "UNKNOWN_TO_RULES_SERVICE", "RETIRED", "AMBIGUOUS"} {
		got, err := s.SetIPLeadProfile(ctx, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "J" + string(rune('A'+i)), RenewalLeadDays: 30, Reason: "r", JurisdictionCheck: c}, "ip-1")
		if err != nil || got.JurisdictionCheck != c {
			t.Fatalf("%s: %+v %v", c, got, err)
		}
	}
	wild, err := s.SetIPLeadProfile(ctx, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 30, Reason: "r", JurisdictionCheck: "NOT_APPLICABLE"}, "ip-1")
	if err != nil || wild.JurisdictionCheck != "NOT_APPLICABLE" {
		t.Fatalf("wildcard: %+v %v", wild, err)
	}
	if _, err := s.SetIPLeadProfile(ctx, domain.SetIPLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "JZ", RenewalLeadDays: 30, Reason: "r", JurisdictionCheck: "MAYBE"}, "ip-1"); err == nil {
		t.Error("a made-up check value was stored")
	}
	hist, _ := s.ListIPLeadProfiles(ctx, "le-1", true)
	if len(hist) != 6 {
		t.Fatalf("history has %d rows", len(hist))
	}
	for _, h := range hist {
		if h.ProfileID == old.ProfileID && h.JurisdictionCheck != "NOT_CHECKED" {
			t.Errorf("a row written before the check existed was rewritten: %+v", h)
		}
	}
}
