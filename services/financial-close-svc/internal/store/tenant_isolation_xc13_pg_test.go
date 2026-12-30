package store_test

// Tracker XC-13: every financial-close query carries an explicit tenant_id predicate, not RLS alone. These tests run
// through the same superuser connection the service uses (RLS never applies to it), so only the explicit predicate
// stops tenant B from reading or changing tenant A's rows. Each test creates a record as tenant A, probes it as
// tenant B, and then confirms tenant A's record is unchanged.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
)

func tenantPair(t *testing.T) (a, b context.Context, tenantA string) {
	t.Helper()
	tenantA, tenantB := uuid.NewString(), uuid.NewString()
	return svcmiddleware.WithTenant(context.Background(), tenantA), svcmiddleware.WithTenant(context.Background(), tenantB), tenantA
}

func TestXC13_AccrualSchedule_OtherTenantCannotReadOrChange(t *testing.T) {
	_, s, _, _ := newHardeningStore(t)
	ctxA, ctxB, tenantA := tenantPair(t)
	sch := &domain.AccrualSchedule{
		CurrencyCode: storeTestCurrency, ScheduleID: uuid.NewString(), TenantID: tenantA, LegalEntityID: "le-1",
		Description: "xc13 accrual", PolicyVersion: "v1", TotalAmount: 900, StartFiscalPeriod: "2026-01", PeriodCount: 3,
		DebitAccountCode: "6100-AuditFee", CreditAccountCode: "2100-AccruedLiabilities",
		Status: domain.AccrualStatusDraft, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
	}
	if _, err := s.CreateAccrualSchedule(ctxA, sch, uuid.NewString(), testRequestHash); err != nil {
		t.Fatalf("create as A: %v", err)
	}

	if got, err := s.GetAccrualSchedule(ctxB, sch.ScheduleID); !errors.Is(err, domain.ErrAccrualNotFound) {
		t.Fatalf("B read A's accrual schedule: got %+v err %v", got, err)
	}
	if list, err := s.ListRecognitionInstances(ctxB, sch.ScheduleID); err != nil || len(list) != 0 {
		t.Fatalf("B listed A's recognitions: %d rows, err %v", len(list), err)
	}
	probe := *sch
	if _, err := s.SubmitAccrualSchedule(ctxB, &probe, "intruder", uuid.NewString(), testRequestHash, time.Now().UTC()); err == nil {
		t.Fatalf("B submitted A's accrual schedule")
	}
	probe = *sch
	if _, err := s.CancelAccrualSchedule(ctxB, &probe, "intruder", uuid.NewString(), testRequestHash, time.Now().UTC()); err == nil {
		t.Fatalf("B cancelled A's accrual schedule")
	}

	after, err := s.GetAccrualSchedule(ctxA, sch.ScheduleID)
	if err != nil || after.Status != domain.AccrualStatusDraft {
		t.Fatalf("A's accrual schedule changed under B: %+v err %v", after, err)
	}
}

func TestXC13_PrepaymentSchedule_OtherTenantCannotReadOrChange(t *testing.T) {
	_, s, _, _ := newHardeningStore(t)
	ctxA, ctxB, tenantA := tenantPair(t)
	ppy := &domain.PrepaymentSchedule{
		CurrencyCode: storeTestCurrency, ScheduleID: uuid.NewString(), TenantID: tenantA, LegalEntityID: "le-1",
		Description: "xc13 prepayment", TotalAmount: 1200, StartFiscalPeriod: "2026-01", PeriodCount: 12,
		DebitAccountCode: "6200-Insurance", CreditAccountCode: "1400-Prepaid",
		Status: domain.PrepaymentStatusDraft, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
	}
	if _, err := s.CreatePrepaymentSchedule(ctxA, ppy, uuid.NewString(), testRequestHash); err != nil {
		t.Fatalf("create as A: %v", err)
	}

	if got, err := s.GetPrepaymentSchedule(ctxB, ppy.ScheduleID); !errors.Is(err, domain.ErrPrepaymentNotFound) {
		t.Fatalf("B read A's prepayment schedule: got %+v err %v", got, err)
	}
	if list, err := s.ListPrepaymentRecognitions(ctxB, ppy.ScheduleID); err != nil || len(list) != 0 {
		t.Fatalf("B listed A's prepayment recognitions: %d rows, err %v", len(list), err)
	}
	probe := *ppy
	if _, err := s.ApprovePrepaymentSchedule(ctxB, &probe, "intruder", uuid.NewString(), testRequestHash, time.Now().UTC()); err == nil {
		t.Fatalf("B approved A's prepayment schedule")
	}

	after, err := s.GetPrepaymentSchedule(ctxA, ppy.ScheduleID)
	if err != nil || after.Status != domain.PrepaymentStatusDraft {
		t.Fatalf("A's prepayment schedule changed under B: %+v err %v", after, err)
	}
}

func TestXC13_AllocationRuleAndRun_OtherTenantCannotReadOrChange(t *testing.T) {
	_, s, _, _ := newHardeningStore(t)
	ctxA, ctxB, tenantA := tenantPair(t)
	ruleID := uuid.NewString()
	rule := &domain.AllocationRule{
		CurrencyCode: storeTestCurrency, RuleVersionID: ruleID, RuleID: ruleID, Version: 1, TenantID: tenantA, LegalEntityID: "le-1",
		Name: "xc13 allocation", SourceAccountCode: "5000-ITSharedCost",
		Drivers: []domain.AllocationDriver{
			{RecipientAccountCode: "6100-Sales", WeightPercentage: 60},
			{RecipientAccountCode: "6200-Ops", WeightPercentage: 40},
		},
		Status: domain.AllocationRuleStatusDraft, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
	}
	if _, err := s.CreateAllocationRule(ctxA, rule, uuid.NewString(), testRequestHash); err != nil {
		t.Fatalf("create rule as A: %v", err)
	}
	run := &domain.AllocationRun{
		RunID: uuid.NewString(), LegalEntityID: "le-1", RuleID: ruleID, RuleVersionID: ruleID, FiscalPeriod: "2026-01",
		SourceAccountCode: "5000-ITSharedCost", SourceAmount: 1000,
		Status: domain.AllocationRunStatusCalculated, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
	}
	if err := s.CreateAllocationRun(ctxA, run); err != nil {
		t.Fatalf("create run as A: %v", err)
	}

	if got, err := s.GetAllocationRuleVersion(ctxB, ruleID); !errors.Is(err, domain.ErrAllocationRuleNotFound) {
		t.Fatalf("B read A's rule version: got %+v err %v", got, err)
	}
	if got, err := s.GetCurrentAllocationRule(ctxB, ruleID); !errors.Is(err, domain.ErrAllocationRuleNotFound) {
		t.Fatalf("B read A's current rule: got %+v err %v", got, err)
	}
	if got, err := s.GetAllocationRun(ctxB, run.RunID); !errors.Is(err, domain.ErrAllocationRunNotFound) {
		t.Fatalf("B read A's allocation run: got %+v err %v", got, err)
	}
	probe := *rule
	_, _ = s.ApproveAllocationRule(ctxB, &probe, "intruder", uuid.NewString(), testRequestHash, time.Now().UTC())
	_ = s.ActivateAllocationRule(ctxB, ruleID, "c", "intruder")
	_ = s.MarkAllocationRunFailed(ctxB, run.RunID, "intruder", "c", "intruder")

	gotRule, err := s.GetAllocationRuleVersion(ctxA, ruleID)
	if err != nil || gotRule.Status != domain.AllocationRuleStatusDraft || len(gotRule.Drivers) != 2 {
		t.Fatalf("A's rule changed under B (or lost its drivers): %+v err %v", gotRule, err)
	}
	gotRun, err := s.GetAllocationRun(ctxA, run.RunID)
	if err != nil || gotRun.Status != domain.AllocationRunStatusCalculated {
		t.Fatalf("A's allocation run changed under B: %+v err %v", gotRun, err)
	}
}

func TestXC13_FXRevaluationRun_OtherTenantCannotReadOrChange(t *testing.T) {
	_, s, _, _ := newHardeningStore(t)
	ctxA, ctxB, tenantA := tenantPair(t)
	fx := &domain.FXRevaluationRun{
		CurrencyCode: storeTestCurrency, RunID: uuid.NewString(), TenantID: tenantA, LegalEntityID: "le-1",
		FiscalPeriod: "2026-01", FXGainLossAccountCode: "7900-FX",
		Status: domain.FXRevaluationStatusReview, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
	}
	if _, err := s.CreateFXRevaluationRun(ctxA, fx, uuid.NewString(), testRequestHash); err != nil {
		t.Fatalf("create as A: %v", err)
	}

	if got, err := s.GetFXRevaluationRun(ctxB, fx.RunID); !errors.Is(err, domain.ErrFXRevaluationRunNotFound) {
		t.Fatalf("B read A's FX run: got %+v err %v", got, err)
	}
	probe := *fx
	if _, err := s.ApproveFXRevaluationRun(ctxB, &probe, "intruder", uuid.NewString(), testRequestHash, time.Now().UTC()); err == nil {
		t.Fatalf("B approved A's FX run")
	}

	after, err := s.GetFXRevaluationRun(ctxA, fx.RunID)
	if err != nil || after.Status != domain.FXRevaluationStatusReview {
		t.Fatalf("A's FX run changed under B: %+v err %v", after, err)
	}
}

func TestXC13_FinancialSnapshot_OtherTenantCannotSealOrCertify(t *testing.T) {
	_, s, _, _ := newHardeningStore(t)
	ctxA, ctxB, tenantA := tenantPair(t)
	snap := &domain.FinancialSnapshot{
		SnapshotID: uuid.NewString(), TenantID: tenantA, LegalEntityID: "le-1", Purpose: "board_pack",
		Content: `{"x":1}`, Status: domain.SnapshotStatusDraft, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
	}
	if err := s.CreateFinancialSnapshot(ctxA, snap); err != nil {
		t.Fatalf("create as A: %v", err)
	}

	_ = s.SealFinancialSnapshot(ctxB, snap.SnapshotID, "forged-hash", "forged-signature", "", "intruder", time.Now().UTC())
	_ = s.CertifyFinancialSnapshot(ctxB, snap.SnapshotID, "intruder", "forged", time.Now().UTC())

	after, err := s.GetFinancialSnapshot(ctxA, snap.SnapshotID)
	if err != nil || after.Status != domain.SnapshotStatusDraft || after.ContentHash != nil {
		t.Fatalf("A's snapshot changed under B: %+v err %v", after, err)
	}
}
