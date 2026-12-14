package handler_test

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"zoiko.io/purchase-request-svc/internal/domain"
)

func TestListRequests_ParsesFiltersAndPaging(t *testing.T) {
	e := newEnv()
	rec := doRequestAs(e.router(), http.MethodGet,
		base+"?status=DRAFT,PENDING_APPROVAL&budget_decision=blocked&requested_by=alice&q=laptop&limit=10&offset=20",
		nil, "reader", tenantA)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	f := e.store.lastFilter
	if len(f.Statuses) != 2 || f.BudgetDecision != "BLOCKED" || f.RequestedBy != "alice" || f.Query != "laptop" || f.Limit != 10 || f.Offset != 20 {
		t.Errorf("filter not parsed: %+v", f)
	}
	if f.TenantID != tenantA {
		t.Errorf("tenant must come from the verified header, got %q", f.TenantID)
	}
}

func TestListRequests_BadFiltersRefused(t *testing.T) {
	for _, q := range []string{"budget_decision=MAYBE", "limit=-1", "limit=x", "offset=-2", "status=DRAFT,nonsense"} {
		rec := doRequestAs(newEnv().router(), http.MethodGet, base+"?"+q, nil, "reader", tenantA)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", q, rec.Code)
		}
	}
}

// The body stays a bare JSON array so existing clients keep working; the match
// count is in X-Total-Count.
func TestListRequests_StaysAnArrayAndReportsTotalInHeader(t *testing.T) {
	e := newEnv()
	e.store.seed(pending("a", "requester"))
	e.store.seed(pending("b", "requester"))
	rec := doRequestAs(e.router(), http.MethodGet, base, nil, "reader", tenantA)
	var list []domain.PurchaseRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("body must be an array: %v", err)
	}
	if n, _ := strconv.Atoi(rec.Header().Get("X-Total-Count")); n != 2 || len(list) != 2 {
		t.Errorf("total header %q, %d rows", rec.Header().Get("X-Total-Count"), len(list))
	}
}

func TestRequestsSummary(t *testing.T) {
	e := newEnv()
	rec := doRequestAs(e.router(), http.MethodGet, base+"summary?expiry_window_days=14", nil, "reader", tenantA)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var s domain.RequestSummary
	_ = json.Unmarshal(rec.Body.Bytes(), &s)
	if s.ExpiryWindowDays != 14 {
		t.Errorf("window not passed: %d", s.ExpiryWindowDays)
	}
}

func TestRequestsSummary_ScopeRules(t *testing.T) {
	r := newEnv().router()
	if rec := doRequestAs(r, http.MethodGet, base+"summary", nil, "", ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("no tenant: expected 401, got %d", rec.Code)
	}
	if rec := doRequestAs(r, http.MethodGet, base+"summary?tenant_id="+tenantB, nil, "reader", tenantA); rec.Code != http.StatusForbidden {
		t.Errorf("foreign tenant: expected 403, got %d", rec.Code)
	}
	if rec := doRequestAs(r, http.MethodGet, base+"summary?legal_entity_id=nope", nil, "reader", tenantA); rec.Code != http.StatusBadRequest {
		t.Errorf("bad entity: expected 400, got %d", rec.Code)
	}
	if rec := doRequestAs(r, http.MethodGet, base+"summary?expiry_window_days=-1", nil, "reader", tenantA); rec.Code != http.StatusBadRequest {
		t.Errorf("bad window: expected 400, got %d", rec.Code)
	}
}
