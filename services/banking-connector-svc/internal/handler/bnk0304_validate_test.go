package handler

// BR-01b: POST /v1/banking/statements/{id}/validate resolves the account
// currency's ISO 4217 minor units on the statement date (currency-registry-svc)
// before validating. A registry that can't answer leaves the statement
// RECEIVED (503), never quarantines it; a statement that can't be validated
// never waits on the registry.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/banking-connector-svc/internal/domain"
	"zoiko.io/banking-connector-svc/internal/middleware"
	"zoiko.io/banking-connector-svc/internal/store"
)

// fakeValidateStore implements the two calls the validate route makes; any
// other BNK-03/04 call panics (the embedded interface is nil).
type fakeValidateStore struct {
	store.BNK0304Store
	ctx         *domain.StatementCurrencyContext
	ctxErr      error
	validateErr error
	rules       []domain.CurrencyRule
}

func (f *fakeValidateStore) StatementCurrencyContext(_ context.Context, _, _ string) (*domain.StatementCurrencyContext, error) {
	return f.ctx, f.ctxErr
}

func (f *fakeValidateStore) ValidateStatement(_ context.Context, _, _, _, _ string, rule domain.CurrencyRule) error {
	f.rules = append(f.rules, rule)
	return f.validateErr
}

type fakeResolver struct {
	rule  domain.CurrencyRule
	err   error
	calls []string
}

func (f *fakeResolver) Rule(_ context.Context, code string, asOf time.Time) (domain.CurrencyRule, error) {
	f.calls = append(f.calls, code+"@"+asOf.UTC().Format("2006-01-02"))
	return f.rule, f.err
}

var stmtDay = time.Date(2026, 8, 15, 0, 0, 0, 0, time.UTC)

func received() *domain.StatementCurrencyContext {
	return &domain.StatementCurrencyContext{Currency: "USD", StatementDate: stmtDay, Status: domain.StatementReceived}
}

func validate(f *fakeValidateStore, res *fakeResolver) *httptest.ResponseRecorder {
	h := New(store.NewMemoryStore(), nil, zap.NewNop())
	if res != nil {
		h = h.WithCurrencyRegistry(res)
	}
	r := chi.NewRouter()
	r.Use(middleware.TenantContext)
	RegisterBNK0304Routes(r, h, f, nil)
	req := httptest.NewRequest(http.MethodPost, "/v1/banking/statements/s-1/validate", nil)
	req.Header.Set("X-Tenant-Id", "t1")
	req.Header.Set("X-Principal-Id", "validator-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestValidate_ResolvesTheAccountCurrencyOnTheStatementDate(t *testing.T) {
	f := &fakeValidateStore{ctx: received()}
	res := &fakeResolver{rule: domain.CurrencyRule{Code: "USD", MinorUnits: 2, Known: true}}
	if w := validate(f, res); w.Code != http.StatusOK {
		t.Fatalf("got %d: %s", w.Code, w.Body.String())
	}
	if len(res.calls) != 1 || res.calls[0] != "USD@2026-08-15" {
		t.Fatalf("registry asked %v: want the account currency on the statement date", res.calls)
	}
	if len(f.rules) != 1 || f.rules[0] != res.rule {
		t.Fatalf("the resolved rule must reach the store: %v", f.rules)
	}
}

// An unknown currency is data: the rule (Known=false) goes to the store, which
// quarantines; the answer has the same shape as a balance quarantine.
func TestValidate_QuarantineAnswer(t *testing.T) {
	for _, storeErr := range []error{domain.ErrStatementCurrencyInvalid, domain.ErrStatementBalanceMismatch} {
		f := &fakeValidateStore{ctx: received(), validateErr: storeErr}
		res := &fakeResolver{rule: domain.CurrencyRule{Code: "USD"}}
		w := validate(f, res)
		var body map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusUnprocessableEntity || body["status"] != domain.StatementQuarantine || body["statement_id"] != "s-1" {
			t.Fatalf("%v: got %d %s", storeErr, w.Code, w.Body.String())
		}
		if len(f.rules) != 1 || f.rules[0].Known {
			t.Fatalf("an unknown currency must still reach the store as Known=false: %v", f.rules)
		}
	}
}

// The registry can't answer (or isn't configured): 503 and the store is never
// asked to validate, so the statement stays RECEIVED for a retry.
func TestValidate_RegistryUnavailable_LeavesTheStatementAlone(t *testing.T) {
	for name, res := range map[string]*fakeResolver{
		"registry down":    {err: domain.ErrCurrencyRegistryUnavailable},
		"not configured":   nil,
		"unexpected error": {err: errors.New("boom")},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakeValidateStore{ctx: received()}
			if w := validate(f, res); w.Code != http.StatusServiceUnavailable {
				t.Fatalf("got %d, want 503", w.Code)
			}
			if len(f.rules) != 0 {
				t.Fatal("nothing may be validated (or quarantined) without the currency's minor units")
			}
		})
	}
}

// A statement that can't be validated is answered without asking the
// registry: unknown 404, not RECEIVED 409.
func TestValidate_StateCheckedBeforeTheRegistry(t *testing.T) {
	for name, c := range map[string]struct {
		f    *fakeValidateStore
		want int
	}{
		"unknown statement": {&fakeValidateStore{ctxErr: domain.ErrStatementNotFound}, http.StatusNotFound},
		"already validating": {&fakeValidateStore{ctx: &domain.StatementCurrencyContext{Currency: "USD", StatementDate: stmtDay,
			Status: domain.StatementValidating}}, http.StatusConflict},
	} {
		t.Run(name, func(t *testing.T) {
			res := &fakeResolver{err: domain.ErrCurrencyRegistryUnavailable}
			if w := validate(c.f, res); w.Code != c.want {
				t.Fatalf("got %d, want %d", w.Code, c.want)
			}
			if len(res.calls) != 0 || len(c.f.rules) != 0 {
				t.Fatal("neither the registry nor the store's validation may be called")
			}
		})
	}
}
