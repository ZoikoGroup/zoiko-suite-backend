package store_test

import (
	"context"
	"testing"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

func activeObligation(t *testing.T, s *store.PgStore, ctx context.Context, tenantID, le, due, risk string, basis domain.ScheduleBasis) *domain.Obligation {
	t.Helper()
	o := newObligation(le, "drafter-1")
	o.DueDate = due
	o.RiskLevel = domain.RiskLevel(risk)
	if err := s.CreateObligation(ctx, o); err != nil {
		t.Fatalf("create: %v", err)
	}
	a, err := s.Schedule(ctx, o.ObligationID, &domain.ScheduleObligationRequest{
		TriggerDescription: "signature + 30d", CalculationMethod: "fixed offset", ScheduledBy: "legal-ops-1", ScheduleBasis: basis,
	})
	if err != nil {
		t.Fatalf("schedule: %v", err)
	}
	return a
}

func TestLeg07Ext_ScheduleRecordsSourceEvidence_AndEvidenceIsAppendOnly(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	v := 3
	o := activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "MEDIUM",
		domain.ScheduleBasis{SourceSpan: "Clause 7.2: supplier shall deliver within 30 days", SourceContractVersion: &v, SourceCheck: "EXECUTED"})

	sum, err := s.GetEvidence(ctx, o.ObligationID)
	if err != nil {
		t.Fatalf("get evidence: %v", err)
	}
	if sum.ByKind["SOURCE_SPAN"] != 1 || sum.ByKind["SOURCE_CONTRACT_CHECK"] != 1 {
		t.Fatalf("by_kind = %v, want one SOURCE_SPAN and one SOURCE_CONTRACT_CHECK", sum.ByKind)
	}
	if sum.CompletionEvidence != "NOT_PROVIDED" {
		t.Fatalf("completion evidence = %s, want NOT_PROVIDED", sum.CompletionEvidence)
	}
	if _, err := s.RecordEvidence(ctx, o.ObligationID, domain.RecordEvidenceRequest{Kind: "COMPLETION", Reference: "vault://doc-1"}); err != nil {
		t.Fatalf("record: %v", err)
	}
	if n, _ := s.CountEvidence(ctx, o.ObligationID, domain.EvidenceCompletion); n != 1 {
		t.Fatalf("completion count = %d, want 1", n)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE obligation_evidence SET reference='x' WHERE obligation_id=$1`, o.ObligationID); err == nil {
		t.Fatal("evidence was updatable; it must be append-only")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM obligation_evidence WHERE obligation_id=$1`, o.ObligationID); err == nil {
		t.Fatal("evidence was deletable; it must be append-only")
	}
	// another tenant sees nothing
	if _, err := s.GetEvidence(tenantCtx("tenant-b"), o.ObligationID); err == nil {
		t.Fatal("tenant-b read tenant-a evidence")
	}
}

func TestLeg07Ext_DueScheduleOverdueCriticalAndMap(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)

	late := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-12-01", "CRITICAL", domain.ScheduleBasis{})
	lateLow := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-12-02", "LOW", domain.ScheduleBasis{})
	soon := activeObligation(t, s, ctx, "tenant-a", "le-us", "2026-12-30", "HIGH", domain.ScheduleBasis{})
	_ = activeObligation(t, s, ctx, "tenant-a", "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	_ = activeObligation(t, s, tenantCtx("tenant-b"), "tenant-b", "le-us", "2026-12-01", "CRITICAL", domain.ScheduleBasis{})

	ds, err := s.GetDueSchedule(ctx, "", 30, now)
	if err != nil {
		t.Fatalf("due schedule: %v", err)
	}
	if len(ds.Overdue) != 2 || len(ds.DueSoon) != 1 || ds.Later != 1 || ds.DueSoon[0].ObligationID != soon.ObligationID {
		t.Fatalf("schedule = overdue %d, soon %d, later %d", len(ds.Overdue), len(ds.DueSoon), ds.Later)
	}
	crit, err := s.GetOverdueCritical(ctx, "", now)
	if err != nil {
		t.Fatalf("overdue critical: %v", err)
	}
	if len(crit) != 1 || crit[0].ObligationID != late.ObligationID {
		t.Fatalf("overdue critical = %d rows, want only the CRITICAL overdue one", len(crit))
	}
	_ = lateLow
	m, err := s.GetContractObligationMap(ctx, "ctr-123")
	if err != nil {
		t.Fatalf("map: %v", err)
	}
	if m.Total != 4 || m.ByStatus[domain.ObligationStatusActive] != 4 {
		t.Fatalf("map total=%d by_status=%v, want 4 ACTIVE (tenant-b excluded)", m.Total, m.ByStatus)
	}
}

func TestLeg07Ext_DueSweepAnnouncesOnceAcrossTenants(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	a := activeObligation(t, s, tenantCtx("tenant-a"), "tenant-a", "le-us", "2026-12-17", "LOW", domain.ScheduleBasis{})
	b := activeObligation(t, s, tenantCtx("tenant-b"), "tenant-b", "le-us", "2026-12-10", "LOW", domain.ScheduleBasis{})
	future := activeObligation(t, s, tenantCtx("tenant-a"), "tenant-a", "le-us", "2027-01-05", "LOW", domain.ScheduleBasis{})

	n, err := s.MarkDueSweep(context.Background(), now, 100)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 2 {
		t.Fatalf("swept %d, want 2", n)
	}
	got, _ := s.GetObligation(tenantCtx("tenant-a"), a.ObligationID)
	if got.Status != domain.ObligationStatusDue || got.DueMarkedBy == nil || *got.DueMarkedBy != store.DueSweepActor {
		t.Fatalf("tenant-a obligation = %+v, want DUE by the sweep actor", got)
	}
	if got, _ := s.GetObligation(tenantCtx("tenant-b"), b.ObligationID); got.Status != domain.ObligationStatusDue {
		t.Fatalf("tenant-b status = %s, want DUE", got.Status)
	}
	if got, _ := s.GetObligation(tenantCtx("tenant-a"), future.ObligationID); got.Status != domain.ObligationStatusActive {
		t.Fatalf("future status = %s, want ACTIVE", got.Status)
	}
	var events int
	_ = pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE event_type='obligation.due'`).Scan(&events)
	if events != 2 {
		t.Fatalf("obligation.due events = %d, want 2", events)
	}
	if n, _ := s.MarkDueSweep(context.Background(), now, 100); n != 0 {
		t.Fatalf("second sweep announced %d, want 0", n)
	}
}
