package store

import (
	"strings"
	"testing"
	"time"

	"zoiko.io/obligation-tracking-svc/internal/domain"
)

func TestObligationWhere_TenantFirstAndParametersBound(t *testing.T) {
	where, args := obligationWhere(domain.ObligationFilter{}, "t1")
	if where != "o.tenant_id = $1" || len(args) != 1 {
		t.Fatalf("unexpected: %q %v", where, args)
	}
	evil := "x'; DROP TABLE obligations;--"
	where, args = obligationWhere(domain.ObligationFilter{SourceID: evil, LegalEntityID: "le",
		Statuses: []domain.ObligationStatus{domain.ObligationStatusDue}, RiskLevel: domain.RiskLevelHigh,
		DueBefore: "2026-12-31", DueAfter: "2026-01-01"}, "t1")
	if strings.Contains(where, "DROP") {
		t.Fatalf("user value leaked into SQL: %s", where)
	}
	if len(args) != 7 {
		t.Fatalf("want 7 args, got %d: %v", len(args), args)
	}
}

func TestObligationWhere_OverdueExcludesFinalAndUsesToday(t *testing.T) {
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	where, args := obligationWhere(domain.ObligationFilter{Overdue: true, Now: now}, "t1")
	if !strings.Contains(where, "NOT IN "+finalStatusSQL) || !strings.Contains(where, "o.due_date < $2::date") {
		t.Fatalf("overdue clause wrong: %s", where)
	}
	if args[1] != "2026-12-08" {
		t.Fatalf("today wrong: %v", args)
	}
}

// The SQL status list must stay in step with the domain's IsFinal.
func TestFinalStatusSQLMatchesDomain(t *testing.T) {
	all := []domain.ObligationStatus{
		domain.ObligationStatusCandidate, domain.ObligationStatusPlanned, domain.ObligationStatusActive,
		domain.ObligationStatusDue, domain.ObligationStatusInProgress, domain.ObligationStatusSatisfied,
		domain.ObligationStatusWaived, domain.ObligationStatusBreached, domain.ObligationStatusDisputed,
		domain.ObligationStatusSuperseded,
	}
	for _, s := range all {
		inSQL := strings.Contains(finalStatusSQL, "'"+string(s)+"'")
		if inSQL != s.IsFinal() {
			t.Errorf("%s: SQL final=%v, domain IsFinal=%v", s, inSQL, s.IsFinal())
		}
	}
}
