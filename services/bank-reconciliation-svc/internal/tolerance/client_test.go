package tolerance_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/tolerance"
)

const (
	tenant = "11111111-1111-1111-1111-111111111111"
	entity = "22222222-2222-2222-2222-222222222222"
	asOf   = "2026-12-03"
)

func goodPolicy() domain.PinnedTolerance {
	p := domain.PinnedTolerance{
		PolicyID: "33333333-3333-3333-3333-333333333333", TenantID: tenant, LegalEntityID: entity,
		Metric: "BANK_RECON_DATE", PolicyVersion: 2, AbsoluteTolerance: "0", PercentageTolerance: "0",
		PercentageBase: "TRANSACTION_AMOUNT", DateToleranceDays: 3, DateBasis: "CALENDAR", Currency: "USD",
		PermittedContexts: []string{domain.MatchingContext, "OTHER_CONTEXT"}, EffectiveFrom: "2026-11-01",
		ApprovedBy: "44444444-4444-4444-4444-444444444444",
		ApprovedAt: time.Date(2026, 11, 1, 9, 30, 0, 123, time.UTC), Context: domain.MatchingContext, AsOf: asOf,
	}
	p.PolicyDigest = p.ComputeDigest()
	return p
}

func wire(p domain.PinnedTolerance) map[string]any {
	return map[string]any{
		"tolerance_id": p.PolicyID, "tenant_id": p.TenantID, "legal_entity_id": p.LegalEntityID, "metric": p.Metric,
		"tolerance_version": p.PolicyVersion, "absolute_tolerance": p.AbsoluteTolerance,
		"percentage_tolerance": p.PercentageTolerance, "percentage_base": p.PercentageBase,
		"date_tolerance_days": p.DateToleranceDays, "date_basis": p.DateBasis, "currency": p.Currency,
		"permitted_contexts": p.PermittedContexts, "effective_from": p.EffectiveFrom, "approved_by": p.ApprovedBy,
		"approved_at": p.ApprovedAt, "context": p.Context, "as_of": p.AsOf, "policy_digest": p.PolicyDigest,
		"rationale": "x", "created_by": "c", "created_at": p.ApprovedAt,
	}
}

func serve(t *testing.T, status int, body any) (*httptest.Server, *http.Request) {
	t.Helper()
	var got http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = *r.Clone(context.Background())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		switch b := body.(type) {
		case string:
			_, _ = w.Write([]byte(b))
		default:
			_ = json.NewEncoder(w).Encode(b)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func query() tolerance.Query {
	return tolerance.Query{TenantID: tenant, PrincipalID: "55555555-5555-5555-5555-555555555555", LegalEntityID: entity,
		Metric: "BANK_RECON_DATE", Context: domain.MatchingContext, AsOf: asOf, CorrelationID: "corr-1"}
}

func TestResolve_Valid(t *testing.T) {
	p := goodPolicy()
	srv, req := serve(t, 200, wire(p))
	got, err := tolerance.NewHTTPClient(srv.URL).Resolve(context.Background(), query())
	if err != nil {
		t.Fatal(err)
	}
	if got.PolicyID != p.PolicyID || got.PolicyVersion != 2 || got.DateToleranceDays != 3 || got.PolicyDigest != p.PolicyDigest {
		t.Fatalf("unexpected: %+v", got)
	}
	if !got.ApprovedAt.Equal(p.ApprovedAt) {
		t.Fatalf("approved_at %v", got.ApprovedAt)
	}
	if req.URL.Path != "/controls/v1/tolerance-policies/resolve" {
		t.Fatalf("path %s", req.URL.Path)
	}
	q := req.URL.Query()
	if q.Get("legal_entity_id") != entity || q.Get("metric") != "BANK_RECON_DATE" || q.Get("context") != domain.MatchingContext || q.Get("as_of") != asOf {
		t.Fatalf("query %v", q)
	}
	for h, want := range map[string]string{"X-Tenant-Id": tenant, "X-Principal-Id": query().PrincipalID, "X-Legal-Entity-Id": entity, "X-Correlation-ID": "corr-1", "X-Source-Channel": "system"} {
		if req.Header.Get(h) != want {
			t.Errorf("header %s = %q, want %q", h, req.Header.Get(h), want)
		}
	}
	if req.Header.Get("X-Request-Id") == "" {
		t.Error("X-Request-Id missing")
	}
}

func TestResolve_Failures(t *testing.T) {
	good := goodPolicy()
	mut := func(f func(m map[string]any)) map[string]any {
		m := wire(good)
		f(m)
		return m
	}
	// A digest recomputed after tampering would still verify, so the echo and
	// consistency checks must catch these on their own.
	redigest := func(f func(p *domain.PinnedTolerance)) map[string]any {
		p := good
		f(&p)
		p.PolicyDigest = p.ComputeDigest()
		return wire(p)
	}
	cases := []struct {
		name   string
		status int
		body   any
		want   error
	}{
		{"server error", 500, "boom", domain.ErrToleranceUnavailable},
		{"bad gateway", 502, "boom", domain.ErrToleranceUnavailable},
		{"forbidden", 403, `{"error":"forbidden"}`, domain.ErrToleranceUnavailable},
		{"garbled", 200, "not json", domain.ErrToleranceUnavailable},
		{"not configured", 404, `{"error":"tolerance_not_configured"}`, domain.ErrToleranceNotConfigured},
		{"context refused", 422, `{"error":"context_not_permitted"}`, domain.ErrToleranceContextNotPermitted},
		{"digest tampered", 200, mut(func(m map[string]any) { m["policy_digest"] = "00" + good.PolicyDigest[2:] }), domain.ErrToleranceIntegrity},
		{"value tampered", 200, mut(func(m map[string]any) { m["date_tolerance_days"] = 30 }), domain.ErrToleranceIntegrity},
		{"approver tampered", 200, mut(func(m map[string]any) { m["approved_by"] = "66666666-6666-6666-6666-666666666666" }), domain.ErrToleranceIntegrity},
		{"digest missing", 200, mut(func(m map[string]any) { delete(m, "policy_digest") }), domain.ErrToleranceIntegrity},
		{"unapproved", 200, redigest(func(p *domain.PinnedTolerance) { p.ApprovedBy = "" }), domain.ErrToleranceIntegrity},
		{"approved_at zero", 200, redigest(func(p *domain.PinnedTolerance) { p.ApprovedAt = time.Time{} }), domain.ErrToleranceIntegrity},
		{"future effective", 200, redigest(func(p *domain.PinnedTolerance) { p.EffectiveFrom = "2026-12-04" }), domain.ErrToleranceIntegrity},
		{"other entity", 200, redigest(func(p *domain.PinnedTolerance) { p.LegalEntityID = "77777777-7777-7777-7777-777777777777" }), domain.ErrToleranceIntegrity},
		{"other tenant", 200, redigest(func(p *domain.PinnedTolerance) { p.TenantID = "77777777-7777-7777-7777-777777777777" }), domain.ErrToleranceIntegrity},
		{"other metric", 200, redigest(func(p *domain.PinnedTolerance) { p.Metric = "OTHER" }), domain.ErrToleranceIntegrity},
		{"other context echoed", 200, redigest(func(p *domain.PinnedTolerance) { p.Context = "OTHER_CONTEXT" }), domain.ErrToleranceIntegrity},
		{"other as_of echoed", 200, redigest(func(p *domain.PinnedTolerance) { p.AsOf = "2026-12-02" }), domain.ErrToleranceIntegrity},
		{"empty permitted", 200, redigest(func(p *domain.PinnedTolerance) { p.PermittedContexts = []string{} }), domain.ErrToleranceContextNotPermitted},
		{"context not in permitted", 200, redigest(func(p *domain.PinnedTolerance) { p.PermittedContexts = []string{"OTHER_CONTEXT"} }), domain.ErrToleranceContextNotPermitted},
		{"business basis", 200, redigest(func(p *domain.PinnedTolerance) { p.DateBasis = "BUSINESS" }), domain.ErrToleranceUnsupportedBasis},
		{"unknown basis", 200, redigest(func(p *domain.PinnedTolerance) { p.DateBasis = "LUNAR" }), domain.ErrToleranceIntegrity},
		{"negative days", 200, redigest(func(p *domain.PinnedTolerance) { p.DateToleranceDays = -1 }), domain.ErrToleranceIntegrity},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, _ := serve(t, c.status, c.body)
			got, err := tolerance.NewHTTPClient(srv.URL).Resolve(context.Background(), query())
			if !errors.Is(err, c.want) || got != nil {
				t.Fatalf("got (%v, %v), want %v", got, err, c.want)
			}
		})
	}
}

func TestResolve_Unreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	if _, err := tolerance.NewHTTPClient(url).Resolve(context.Background(), query()); !errors.Is(err, domain.ErrToleranceUnavailable) {
		t.Fatalf("got %v", err)
	}
}

func TestResolve_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := tolerance.NewHTTPClient(srv.URL).Resolve(ctx, query()); !errors.Is(err, domain.ErrToleranceUnavailable) {
		t.Fatalf("got %v", err)
	}
}
