package store

import (
	"strings"
	"testing"

	"zoiko.io/purchase-request-svc/internal/domain"
)

func TestRequestWhere_TenantFirst(t *testing.T) {
	where, args := requestWhere(domain.ListRequestsFilter{TenantID: "t1"})
	if where != "p.tenant_id = $1" || len(args) != 1 {
		t.Fatalf("unexpected: %q %v", where, args)
	}
}

func TestRequestWhere_ParametersBoundAndStatusesDeduped(t *testing.T) {
	evil := "x'; DROP TABLE purchase_requests;--"
	where, args := requestWhere(domain.ListRequestsFilter{
		TenantID: "t1", Query: evil, RequestedBy: evil, BudgetDecision: "BLOCKED",
		Status: "DRAFT", Statuses: []string{"DRAFT", "PENDING_APPROVAL"},
	})
	if strings.Contains(where, "DROP") {
		t.Fatalf("user value leaked into SQL: %s", where)
	}
	// tenant, statuses, budget, requested_by, query pattern
	if len(args) != 5 {
		t.Fatalf("want 5 args, got %d: %v", len(args), args)
	}
	statuses, ok := args[1].([]string)
	if !ok || len(statuses) != 2 {
		t.Fatalf("statuses should be deduplicated to 2: %v", args[1])
	}
}

func TestRequestWhere_EscapesLikeWildcards(t *testing.T) {
	_, args := requestWhere(domain.ListRequestsFilter{TenantID: "t1", Query: "50%_off"})
	if args[1] != `%50\%\_off%` {
		t.Fatalf("pattern not escaped: %v", args[1])
	}
}
