package handler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"testing"
	"time"

	"zoiko.io/privacy-rights-svc/internal/domain"
	"zoiko.io/privacy-rights-svc/internal/middleware"
	"zoiko.io/privacy-rights-svc/internal/store"
)

func (s *stubStore) ListRegister(ctx context.Context, f domain.RegisterFilter) (*domain.RegisterPage, error) {
	tenant := middleware.TenantFromContext(ctx)
	var rows []*domain.RightsRequest
	for _, r := range s.requests {
		if r.TenantID == nil || *r.TenantID != tenant {
			continue
		}
		if f.Status != "" && r.Status != f.Status {
			continue
		}
		if f.RightFamily != "" && r.RightFamily != f.RightFamily {
			continue
		}
		if f.IdentityState != "" && (f.IdentityState == "VERIFIED") != r.IdentityVerified {
			continue
		}
		if f.OpenOnly && r.Status == domain.StatusClosed {
			continue
		}
		if f.AfterCreatedAt != nil && !(r.CreatedAt.Before(*f.AfterCreatedAt) ||
			(r.CreatedAt.Equal(*f.AfterCreatedAt) && r.RequestID < f.AfterRequestID)) {
			continue
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if !rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].CreatedAt.After(rows[j].CreatedAt)
		}
		return rows[i].RequestID > rows[j].RequestID
	})
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	page := &domain.RegisterPage{Data: []domain.RegisterEntry{}}
	for _, r := range rows {
		e := domain.RegisterEntry{RightsRequest: *r.WithCanonicalResponseFields(), DiscoveryManifestCount: len(s.manifests[r.RequestID]), DeadlineState: domain.DeadlineNotConfigured}
		page.Data = append(page.Data, e)
	}
	if len(page.Data) > limit {
		page.Data = page.Data[:limit]
		last := page.Data[limit-1]
		page.NextCursor = store.EncodeRegisterCursor(last.CreatedAt, last.RequestID)
	}
	return page, nil
}

func (s *stubStore) SummariseRegister(ctx context.Context, now time.Time) (*domain.RegisterSummary, error) {
	tenant := middleware.TenantFromContext(ctx)
	sum := &domain.RegisterSummary{AsOf: now, ByRightFamily: map[string]int{}, ClosedByOutcome: map[string]int{}, DeadlineState: domain.DeadlineNotConfigured, DeadlineStateReason: "owned by workflow-svc"}
	for _, r := range s.requests {
		if r.TenantID == nil || *r.TenantID != tenant {
			continue
		}
		sum.Total++
		if r.Status == domain.StatusClosed {
			sum.Closed++
			o := "UNRECORDED"
			if r.Outcome != nil {
				o = string(*r.Outcome)
			}
			sum.ClosedByOutcome[o]++
			continue
		}
		sum.Open++
		sum.ByRightFamily[string(r.RightFamily)]++
		if !r.IdentityVerified {
			sum.OpenUnverified++
		}
		if len(s.manifests[r.RequestID]) == 0 {
			sum.OpenNoManifest++
		}
	}
	return sum, nil
}

func seed(t *testing.T, r http.Handler, family domain.RightFamily, tenant string) *domain.RightsRequest {
	t.Helper()
	w := doRequest(r, http.MethodPost, "/privacy/rights-requests", domain.CreateRightsRequestRequest{SubjectRef: "s-" + string(family), RightFamily: family, Jurisdiction: "EU"}, tenant)
	if w.Code != http.StatusCreated {
		t.Fatalf("seed: %d %s", w.Code, w.Body.String())
	}
	var req domain.RightsRequest
	_ = json.Unmarshal(w.Body.Bytes(), &req)
	return &req
}

func TestRegister_FiltersPagesAndScopesToTenant(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{})
	a := seed(t, r, domain.RightAccess, testTenant)
	seed(t, r, domain.RightErasure, testTenant)
	seed(t, r, domain.RightAccess, "other-tenant")
	if w := doRequest(r, http.MethodPost, "/privacy/rights-requests/"+a.RequestID+"/identity-verification",
		map[string]any{"verified": true, "method": "DOC"}, testTenant); w.Code != http.StatusOK && w.Code != http.StatusCreated {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}

	get := func(q string) domain.RegisterPage {
		w := doRequest(r, http.MethodGet, "/privacy/rights-requests/register"+q, nil, testTenant)
		if w.Code != http.StatusOK {
			t.Fatalf("register%s: %d %s", q, w.Code, w.Body.String())
		}
		var p domain.RegisterPage
		_ = json.Unmarshal(w.Body.Bytes(), &p)
		return p
	}
	if p := get(""); len(p.Data) != 2 {
		t.Fatalf("tenant scoping: expected 2 rows, got %d", len(p.Data))
	}
	if p := get("?right_family=ERASURE"); len(p.Data) != 1 || p.Data[0].RightFamily != domain.RightErasure {
		t.Fatalf("right_family filter: %+v", p.Data)
	}
	if p := get("?identity_state=VERIFIED"); len(p.Data) != 1 || p.Data[0].RequestID != a.RequestID {
		t.Fatalf("identity_state filter: %+v", p.Data)
	}
	p := get("?limit=1")
	if len(p.Data) != 1 || p.NextCursor == "" {
		t.Fatalf("expected a page of 1 with a cursor: %+v", p)
	}
	next := get("?limit=1&cursor=" + p.NextCursor)
	if len(next.Data) != 1 || next.Data[0].RequestID == p.Data[0].RequestID {
		t.Fatalf("the cursor must advance: %+v", next.Data)
	}
	if p.Data[0].DeadlineState != domain.DeadlineNotConfigured {
		t.Errorf("deadline must be reported as not configured, got %q", p.Data[0].DeadlineState)
	}
}

func TestRegister_ValidationAuthzAndRouting(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{})
	for _, q := range []string{"?status=NOPE", "?right_family=NOPE", "?identity_state=MAYBE", "?limit=0", "?limit=999", "?cursor=not-a-cursor"} {
		if w := doRequest(r, http.MethodGet, "/privacy/rights-requests/register"+q, nil, testTenant); w.Code != http.StatusBadRequest {
			t.Errorf("%s: expected 400, got %d", q, w.Code)
		}
	}
	if w := doRequest(r, http.MethodGet, "/privacy/rights-requests/register", nil, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("no tenant: expected 401, got %d", w.Code)
	}
	deny := newTestRouter(newStubStore(), &stubAuthz{deny: true})
	for _, p := range []string{"/privacy/rights-requests/register", "/privacy/rights-requests/summary"} {
		if w := doRequest(deny, http.MethodGet, p, nil, testTenant); w.Code != http.StatusForbidden {
			t.Errorf("%s denied: expected 403, got %d", p, w.Code)
		}
	}
	// "register" and "summary" must not be read as case ids.
	if w := doRequest(r, http.MethodGet, "/privacy/rights-requests/summary", nil, testTenant); w.Code != http.StatusOK {
		t.Errorf("summary shadowed by /{requestID}: %d", w.Code)
	}
}

func TestSummary_CountsAreSeparateAndDeadlineIsNotInvented(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{})
	seed(t, r, domain.RightAccess, testTenant)
	seed(t, r, domain.RightAccess, testTenant)
	seed(t, r, domain.RightErasure, "other-tenant")
	w := doRequest(r, http.MethodGet, "/privacy/rights-requests/summary", nil, testTenant)
	var s domain.RegisterSummary
	_ = json.Unmarshal(w.Body.Bytes(), &s)
	if s.Total != 2 || s.Open != 2 || s.OpenUnverified != 2 || s.OpenNoManifest != 2 || s.ByRightFamily["ACCESS"] != 2 {
		t.Fatalf("summary: %+v", s)
	}
	if s.DeadlineState != domain.DeadlineNotConfigured || s.DeadlineStateReason == "" {
		t.Errorf("no overdue/due-soon count may be offered: %+v", s)
	}
}
