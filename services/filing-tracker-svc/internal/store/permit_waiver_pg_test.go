package store_test

import (
	"context"
	"errors"
	"testing"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

func TestPermit_ConditionWaiverNeedsEvidenceAndIsFinal(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	p := newPermit(t, s, ctx, true, "2027-01-01")
	c, err := s.AddPermitCondition(ctx, p.PermitID, domain.AddConditionRequest{Description: "Quarterly report", DueDate: "2026-09-01"}, "2026-06-01", pm)
	if err != nil {
		t.Fatal(err)
	}
	if err := execTenant(t, pool, `UPDATE permit_conditions SET status = 'WAIVED', waived_on = '2026-06-01', waived_by = 'x', waive_reason = 'r'`); err == nil {
		t.Fatal("database accepted a waived condition with no evidence")
	}
	w, err := s.WaivePermitCondition(ctx, p.PermitID, c.ConditionID, domain.WaiveConditionRequest{Reason: "authority removed it", WaivedOn: "2026-06-01", EvidenceRef: "letter-7"}, "2026-06-01", pm)
	if err != nil || w.Status != "WAIVED" || w.EffectiveStatus != "WAIVED" || w.WaivedBy != "legal-1" || w.WaiveEvidenceRef != "letter-7" {
		t.Fatalf("waive: %v %+v", err, w)
	}
	if _, err := s.WaivePermitCondition(ctx, p.PermitID, c.ConditionID, domain.WaiveConditionRequest{Reason: "r", WaivedOn: "2026-06-01", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitConditionWaived) {
		t.Fatalf("waiving twice: %v", err)
	}
	if _, err := s.MeetPermitCondition(ctx, p.PermitID, c.ConditionID, domain.MeetConditionRequest{MetOn: "2026-06-01", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitConditionWaived) {
		t.Fatalf("meeting a waived condition: %v", err)
	}
	if _, err := s.WaivePermitCondition(ctx, p.PermitID, "pcn-missing", domain.WaiveConditionRequest{Reason: "r", WaivedOn: "2026-06-01", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitConditionNotFound) {
		t.Fatalf("missing condition: %v", err)
	}
	if err := execTenant(t, pool, `UPDATE permit_conditions SET waive_reason = 'changed'`); err == nil {
		t.Fatal("database let a waived condition be edited")
	}
	// a waived condition leaves the open lists and the permit's open count; evidence and history keep it
	if reg, _ := s.ListRegisterConditions(ctx, "le-1", "2026-06-01", 0); len(reg) != 0 {
		t.Errorf("waived condition still on the open register: %+v", reg)
	}
	if d, _ := s.GetPermitDetail(ctx, p.PermitID, "2026-06-01"); d.OpenConditions != 0 {
		t.Errorf("open conditions: %d", d.OpenConditions)
	}
	ev, _ := s.ListPermitEvidence(ctx, p.PermitID)
	linked := false
	for _, e := range ev {
		linked = linked || e.DocumentRef == "letter-7"
	}
	if !linked {
		t.Errorf("waiver evidence not linked to the permit: %+v", ev)
	}
	evs, _ := s.ListPermitEvents(ctx, p.PermitID)
	found := false
	for _, e := range evs {
		found = found || (e.EventType == "permit.condition_waived" && e.Detail["evidence_ref"] == "letter-7")
	}
	if !found {
		t.Errorf("no permit.condition_waived history row")
	}
	// a final permit refuses a waiver
	c2, _ := s.AddPermitCondition(ctx, p.PermitID, domain.AddConditionRequest{Description: "Another"}, "2026-06-01", pm)
	if _, err := s.RevokePermit(ctx, p.PermitID, domain.StatusChangeRequest{Reason: "authority notice", EffectiveOn: "2026-06-01", EvidenceRef: "rev-1"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WaivePermitCondition(ctx, p.PermitID, c2.ConditionID, domain.WaiveConditionRequest{Reason: "r", WaivedOn: "2026-06-01", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitWrongStatus) {
		t.Fatalf("waiving on a revoked permit: %v", err)
	}
	// evidence given with a status change is linked to the permit
	ev, _ = s.ListPermitEvidence(ctx, p.PermitID)
	revLinked := false
	for _, e := range ev {
		revLinked = revLinked || e.DocumentRef == "rev-1"
	}
	if !revLinked {
		t.Errorf("revocation evidence not linked: %+v", ev)
	}
	// tenant isolation
	other := middleware.WithTenant(context.Background(), "tenant-b")
	if _, err := s.WaivePermitCondition(other, p.PermitID, c2.ConditionID, domain.WaiveConditionRequest{Reason: "r", WaivedOn: "2026-06-01", EvidenceRef: "e"}, "2026-06-01", pm); !errors.Is(err, domain.ErrPermitNotFound) {
		t.Fatalf("cross-tenant waive: %v", err)
	}
}

func TestPermit_RenewalScheduleUsesLeadProfiles(t *testing.T) {
	pool := freshTestDB(t)
	s := store.NewPgStore(pool)
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	gb := newPermit(t, s, ctx, true, "2026-09-01") // GB
	other := &domain.Permit{LegalEntityID: "le-1", PermitType: "OPERATING_PERMIT", Title: "Other", Authority: "Agency", JurisdictionID: "XX"}
	if err := s.CreatePermit(ctx, other, pm); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordPermitIssue(ctx, other.PermitID, domain.RecordIssueRequest{PermitNo: "X-1", IssuedOn: "2025-01-01", ValidFrom: "2025-01-01", ExpiresOn: "2026-12-01", EvidenceRef: "d"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	nodate := newPermit(t, s, ctx, true, "") // no expiry: not on the schedule
	_ = nodate
	sch, err := s.ListRenewalSchedule(ctx, "le-1", "2026-06-01", 0)
	if err != nil || len(sch) != 2 {
		t.Fatalf("schedule: %v %+v", err, sch)
	}
	if sch[0].PermitID != gb.PermitID || sch[0].LeadSource != "DEFAULT" || sch[0].LeadDays != domain.DefaultRenewalLeadDays || sch[0].NoticeFrom != "2026-06-03" || sch[0].DateBasis != "DATE_ONLY" {
		t.Errorf("default lead: %+v", sch[0])
	}
	if _, err := s.SetPermitLeadProfile(ctx, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "GB", RenewalLeadDays: 30, Reason: "gb"}, "legal-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetPermitLeadProfile(ctx, domain.SetLeadProfileRequest{LegalEntityID: "le-1", JurisdictionID: "*", RenewalLeadDays: 45, Reason: "entity"}, "legal-1"); err != nil {
		t.Fatal(err)
	}
	sch, _ = s.ListRenewalSchedule(ctx, "le-1", "2026-06-01", 0)
	if sch[0].LeadSource != "JURISDICTION_PROFILE" || sch[0].LeadDays != 30 || sch[0].NoticeFrom != "2026-08-02" ||
		sch[1].LeadSource != "ENTITY_PROFILE" || sch[1].LeadDays != 45 || sch[1].NoticeFrom != "2026-10-17" {
		t.Errorf("profiles: %+v", sch)
	}
	if soon, _ := s.ListRenewalSchedule(ctx, "le-1", "2026-06-01", 120); len(soon) != 1 {
		t.Errorf("within 120 days: %d", len(soon))
	}
	if _, err := s.RecordRenewalApplication(ctx, gb.PermitID, domain.RenewalApplicationRequest{ApplicationRef: "R-1", AppliedOn: "2026-06-01"}, "2026-06-01", pm); err != nil {
		t.Fatal(err)
	}
	sch, _ = s.ListRenewalSchedule(ctx, "le-1", "2026-06-01", 0)
	if !sch[0].RenewalApplied || sch[0].RenewalApplicationRef != "R-1" {
		t.Errorf("renewal application not shown: %+v", sch[0])
	}
	if b, _ := s.ListRenewalSchedule(middleware.WithTenant(context.Background(), "tenant-b"), "le-1", "2026-06-01", 0); len(b) != 0 {
		t.Errorf("tenant-b sees the schedule: %d", len(b))
	}
}
