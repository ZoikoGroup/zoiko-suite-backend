package close

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
)

// BR-17h, CTO directive D3: the grant client fails closed. Only a 2xx that names a reference authorizes.

func scope() domain.PeriodAuthorizationScope {
	return domain.PeriodAuthorizationScope{TenantID: "t1", LegalEntityID: "e1", BankAccountID: "a1", RunID: "r1",
		RequestID: "req-1", RequestedBy: "u1", ApprovedBy: "u2", GrantID: "g1"}
}

func serve(t *testing.T, status int, body string, calls *int32) *GrantClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		if r.URL.Path != "/v1/close/reperform-grants/g1/consume" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("X-Tenant-Id") != "t1" || r.Header.Get("X-Principal-Id") != "svc-bankrec" {
			t.Errorf("identity headers: tenant %q principal %q", r.Header.Get("X-Tenant-Id"), r.Header.Get("X-Principal-Id"))
		}
		b, _ := io.ReadAll(r.Body)
		for _, want := range []string{`"request_id":"req-1"`, `"run_id":"r1"`, `"action":"BANKREC_RUN_REPERFORM"`, `"requested_by":"u1"`, `"approved_by":"u2"`} {
			if !strings.Contains(string(b), want) {
				t.Errorf("body %s lacks %s", b, want)
			}
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewGrantClient(srv.URL, "svc-bankrec", zap.NewNop())
}

func TestGrantClient_OnlyA2xxWithAReferenceAuthorizes(t *testing.T) {
	var calls int32
	for _, st := range []int{http.StatusOK, http.StatusCreated} {
		got, err := serve(t, st, `{"reference":"grant-1"}`, &calls).Consume(context.Background(), scope())
		if err != nil || got.Reference != "grant-1" {
			t.Errorf("status %d: %v %+v", st, err, got)
		}
	}
	if _, err := serve(t, http.StatusCreated, `{}`, &calls).Consume(context.Background(), scope()); !errors.Is(err, domain.ErrPeriodAuthorizationUnavailable) {
		t.Errorf("no reference: %v", err)
	}
	if _, err := serve(t, http.StatusOK, `not json`, &calls).Consume(context.Background(), scope()); !errors.Is(err, domain.ErrPeriodAuthorizationUnavailable) {
		t.Errorf("unreadable answer: %v", err)
	}
}

func TestGrantClient_RefusalsAreDenied_OutagesAreUnavailable(t *testing.T) {
	var calls int32
	denied := []struct {
		status int
		body   string
	}{
		{http.StatusConflict, `{"error_code":"grant_expired"}`},
		{http.StatusConflict, `{"error_code":"grant_period_changed"}`},
		{http.StatusForbidden, `{"error_code":"grant_issuer_not_independent"}`},
		{http.StatusForbidden, `{"error_code":"forbidden"}`},
		{http.StatusNotFound, `{"error_code":"grant_not_found"}`},
	}
	for _, d := range denied {
		_, err := serve(t, d.status, d.body, &calls).Consume(context.Background(), scope())
		if !errors.Is(err, domain.ErrPeriodAuthorizationDenied) || !strings.Contains(err.Error(), strings.Split(strings.Split(d.body, `":"`)[1], `"`)[0]) {
			t.Errorf("%d %s: %v", d.status, d.body, err)
		}
	}
	unavailable := []struct {
		status int
		body   string
	}{
		{http.StatusNotFound, `{"error_code":"reperform_grants_not_enabled"}`}, // routes off: an outage, not a refusal
		{http.StatusServiceUnavailable, `{}`},
		{http.StatusInternalServerError, `{}`},
		{http.StatusUnauthorized, `{}`},
		{http.StatusBadRequest, `{}`},
	}
	for _, u := range unavailable {
		if _, err := serve(t, u.status, u.body, &calls).Consume(context.Background(), scope()); !errors.Is(err, domain.ErrPeriodAuthorizationUnavailable) {
			t.Errorf("%d %s: %v", u.status, u.body, err)
		}
	}
}

func TestGrantClient_TransportErrorAndMissingGrantFailClosed(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more
	if _, err := NewGrantClient(url, "svc", zap.NewNop()).Consume(context.Background(), scope()); !errors.Is(err, domain.ErrPeriodAuthorizationUnavailable) {
		t.Errorf("connection refused: %v", err)
	}

	var calls int32
	s := scope()
	s.GrantID = ""
	if _, err := serve(t, http.StatusOK, `{"reference":"x"}`, &calls).Consume(context.Background(), s); !errors.Is(err, domain.ErrPeriodAuthorizationUnavailable) || calls != 0 {
		t.Errorf("no grant id: %v, calls %d", err, calls)
	}
	if _, err := NewGrantClient("", "svc", zap.NewNop()).Consume(context.Background(), scope()); !errors.Is(err, domain.ErrPeriodAuthorizationUnavailable) {
		t.Errorf("no base url: %v", err)
	}
}
