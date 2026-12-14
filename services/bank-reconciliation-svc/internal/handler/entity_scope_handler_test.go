package handler_test

// BR-11a: before a line or run is created for a bank account, the account's
// legal entity is confirmed: from the registry when BNK-01 already verified it,
// otherwise by asking BNK-01 (treasury-svc) as the caller. Every failure path
// stops the request before anything is written.

import (
	"context"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/accountregistry"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// ── stub store methods ───────────────────────────────────────────────────────

func (s *stubStore) GetBankAccountScope(_ context.Context, _, _ string) (*domain.BankAccountScope, error) {
	return s.scope, s.scopeErr
}

func (s *stubStore) VerifyBankAccountScope(_ context.Context, _, _, legalEntityID string) error {
	s.scopeVerified = append(s.scopeVerified, legalEntityID)
	return s.verifyErr
}

// stubRegistry is BNK-01: it owns every account for owner ("e1" by default).
type stubRegistry struct {
	owner string
	err   error
	calls int
}

func (r *stubRegistry) GetBankAccount(_ context.Context, _, _, bankAccountID, _ string) (*accountregistry.Account, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	owner := r.owner
	if owner == "" {
		owner = "e1"
	}
	return &accountregistry.Account{BankAccountID: bankAccountID, LegalEntityID: owner, AccountStatus: "ACTIVE"}, nil
}

var _ accountregistry.Registry = (*stubRegistry)(nil)

func scopeRouter(s *stubStore, reg accountregistry.Registry) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).WithBookSource(&stubBook{})
	if reg != nil {
		h = h.WithAccountRegistry(reg)
	}
	handler.RegisterRoutes(r, h)
	return r
}

func ptr(s string) *string { return &s }

func createLine(r chi.Router) int {
	return doRequest(r, http.MethodPost, "/v1/statement-lines/", validCreateReq(), "ingestor-1").Code
}

func startRun(r chi.Router) int {
	return doRequest(r, http.MethodPost, "/v1/reconciliation-runs/", domain.StartRunRequest{
		TenantID: testTenant, LegalEntityID: "e1", BankAccountID: "b1", StatementDate: "2024-08-15", CorrelationID: "c-run",
	}, "creator-1").Code
}

// The two routes that introduce an account both go through the check.
func TestEntityScope_FirstUseIsVerifiedWithBNK01(t *testing.T) {
	for name, call := range map[string]func(chi.Router) int{"statement line": createLine, "run": startRun} {
		t.Run(name, func(t *testing.T) {
			s, reg := newStubStore(), &stubRegistry{}
			if code := call(scopeRouter(s, reg)); code != http.StatusCreated {
				t.Fatalf("got %d", code)
			}
			if reg.calls != 1 || len(s.scopeVerified) != 1 || s.scopeVerified[0] != "e1" {
				t.Fatalf("BNK-01 calls %d, verified %v: an unused account must be confirmed and recorded", reg.calls, s.scopeVerified)
			}
		})
	}
}

// An account BNK-01 already confirmed is checked locally: no treasury call.
func TestEntityScope_VerifiedAccountNeedsNoBNK01Call(t *testing.T) {
	s, reg := newStubStore(), &stubRegistry{}
	s.scope = &domain.BankAccountScope{LegalEntityID: ptr("e1"), Source: "BNK-01"}
	if code := createLine(scopeRouter(s, reg)); code != http.StatusCreated || reg.calls != 0 {
		t.Fatalf("got %d with %d BNK-01 calls", code, reg.calls)
	}
}

// Every way the account can be wrong or unconfirmable stops the request
// before the line or run is written.
func TestEntityScope_FailsClosed(t *testing.T) {
	cases := map[string]struct {
		scope     *domain.BankAccountScope
		reg       accountregistry.Registry
		verifyErr error
		want      int
	}{
		"BNK-01 says another entity owns it":    {nil, &stubRegistry{owner: "e2"}, nil, http.StatusForbidden},
		"verified for another entity":           {&domain.BankAccountScope{LegalEntityID: ptr("e2"), Source: "BNK-01"}, &stubRegistry{}, nil, http.StatusForbidden},
		"account in conflict":                   {&domain.BankAccountScope{Source: "legacy-backfill", Conflict: true}, &stubRegistry{}, nil, http.StatusConflict},
		"unverified binding disagrees with BNK": {&domain.BankAccountScope{LegalEntityID: ptr("e2"), Source: "first-use"}, &stubRegistry{}, domain.ErrBankAccountScopeConflict, http.StatusConflict},
		"unknown to BNK-01":                     {nil, &stubRegistry{err: domain.ErrBankAccountUnknown}, nil, http.StatusUnprocessableEntity},
		"caller refused by BNK-01":              {nil, &stubRegistry{err: domain.ErrAccountRegistryForbidden}, nil, http.StatusForbidden},
		"BNK-01 down":                           {nil, &stubRegistry{err: domain.ErrAccountRegistryUnavailable}, nil, http.StatusServiceUnavailable},
		"no registry configured":                {nil, nil, nil, http.StatusServiceUnavailable},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			for route, call := range map[string]func(chi.Router) int{"line": createLine, "run": startRun} {
				s := newStubStore()
				s.scope, s.verifyErr = c.scope, c.verifyErr
				if code := call(scopeRouter(s, c.reg)); code != c.want {
					t.Errorf("%s: got %d, want %d", route, code, c.want)
				}
				if len(s.lines) != 0 {
					t.Errorf("%s: nothing may be written", route)
				}
			}
		})
	}
}

// The store-level guards surface with precise statuses on every route.
func TestEntityScope_StoreGuardsMapped(t *testing.T) {
	s := newStubStore()
	s.bindPolicyErr = domain.ErrEntityScopeMismatch
	rec := doRequest(scopeRouter(s, &stubRegistry{}), http.MethodPost, "/v1/reconciliation-runs/run-1/bind-policy",
		map[string]string{"policy_id": "p-other"}, "creator-1")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("bind another entity's policy: got %d: %s", rec.Code, rec.Body.String())
	}
	s = newStubStore()
	s.freezeErr = domain.ErrEntityScopeMismatch
	if code := freeze(scopeRouter(s, &stubRegistry{})); code != http.StatusForbidden {
		t.Fatalf("freeze with a mis-scoped line: got %d", code)
	}
}
