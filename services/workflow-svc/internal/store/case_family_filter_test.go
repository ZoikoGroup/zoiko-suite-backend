package store_test

import (
	"testing"

	"go.uber.org/zap"

	"zoiko.io/workflow-svc/internal/domain"
	"zoiko.io/workflow-svc/internal/store"
)

// TestPgStore_ListCases_FiltersByCaseFamily proves the SQL applies the family
// filter. The filter struct always carried CaseFamily, but the query ignored it,
// so a caller asking for one family got all of them.
func TestPgStore_ListCases_FiltersByCaseFamily(t *testing.T) {
	pool := getTestPool(t)
	defer pool.Close()
	setupTestDB(t, pool)

	s := store.New(pool, zap.NewNop())
	ctx := tenantCtx(testTenantID)

	open := func(family domain.CaseFamily, title, corr string) {
		t.Helper()
		_, created, err := s.CreateCase(ctx, domain.CreateCaseParams{
			TenantID:             testTenantID,
			LegalEntityID:        "00000000-0000-0000-0000-0000000000e1",
			CaseFamily:           family,
			CaseType:             "EMPLOYEE_RELATIONS",
			Severity:             domain.CaseSeverity("MEDIUM"),
			Confidentiality:      domain.CaseConfidentiality("INTERNAL"),
			Title:                title,
			CreatedByPrincipalID: "hr-officer-1",
			CorrelationID:        corr,
		})
		if err != nil || !created {
			t.Fatalf("create %s case: created=%v err=%v", family, created, err)
		}
	}
	open(domain.CaseFamilyPayrollHR, "Grievance", "fam-1")
	open(domain.CaseFamilyPayrollHR, "Disciplinary", "fam-2")
	open(domain.CaseFamilyFinancial, "Unmatched receipt", "fam-3")

	hr, err := s.ListCases(ctx, domain.ListCasesFilter{TenantID: testTenantID, CaseFamily: domain.CaseFamilyPayrollHR, Limit: 50})
	if err != nil {
		t.Fatalf("list PAYROLL_HR: %v", err)
	}
	if len(hr) != 2 {
		t.Fatalf("expected 2 PAYROLL_HR cases, got %d", len(hr))
	}
	for _, c := range hr {
		if c.CaseFamily != domain.CaseFamilyPayrollHR {
			t.Errorf("case %s has family %s, want PAYROLL_HR", c.CaseID, c.CaseFamily)
		}
	}

	all, err := s.ListCases(ctx, domain.ListCasesFilter{TenantID: testTenantID, Limit: 50})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("with no family filter expected all 3 cases, got %d", len(all))
	}
}
