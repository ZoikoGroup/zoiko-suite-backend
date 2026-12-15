package store

import (
	"strings"
	"testing"
	"time"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

func TestContractWhere_TenantAlwaysFirst(t *testing.T) {
	where, args := contractWhere(domain.ContractFilter{}, "t1")
	if where != "c.tenant_id = $1" || len(args) != 1 || args[0] != "t1" {
		t.Fatalf("unexpected: %q %v", where, args)
	}
}

func TestContractWhere_ParametersAreBound(t *testing.T) {
	evil := "x'; DROP TABLE contracts;--"
	where, args := contractWhere(domain.ContractFilter{
		LegalEntityID: "le",
		Query:         evil,
		Statuses:      []domain.ContractStatus{domain.ContractStatusReview},
	}, "t1")
	if strings.Contains(where, "DROP") || strings.Contains(where, "le'") {
		t.Fatalf("user value leaked into SQL: %s", where)
	}
	// tenant, legal entity, statuses, query pattern
	if len(args) != 4 {
		t.Fatalf("expected 4 args, got %d: %v", len(args), args)
	}
	// every placeholder used must exist
	for i := 1; i <= len(args); i++ {
		if !strings.Contains(where, "$"+string(rune('0'+i))) {
			t.Errorf("placeholder $%d missing from %s", i, where)
		}
	}
}

func TestContractWhere_EscapesLikeWildcards(t *testing.T) {
	_, args := contractWhere(domain.ContractFilter{Query: "50%_off"}, "t1")
	if got := args[1]; got != `%50\%\_off%` {
		t.Fatalf("pattern not escaped: %v", got)
	}
}

func TestContractWhere_RenewalWindowExcludesFinalStatuses(t *testing.T) {
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	where, args := contractWhere(domain.ContractFilter{RenewalWithinDays: 90, Now: now}, "t1")
	if !strings.Contains(where, "NOT IN "+finalStatusSQL) {
		t.Errorf("final statuses not excluded: %s", where)
	}
	if args[1] != "2026-12-08" || args[2] != "2027-03-08" {
		t.Errorf("window wrong: %v", args)
	}
}
