package ref01

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

const (
	tenant = "7d9f1b2e-1111-4a4a-9b9b-000000000001"
	entity = "3c2a7e10-2222-4b4b-8c8c-000000000002"
)

func entityJSON(tenantID, entityID, currency, version string) string {
	b := `{"legal_entity_id":"` + entityID + `","tenant_id":"` + tenantID + `","default_currency_code":"` + currency + `","entity_status":"ACTIVE"`
	if version != "" {
		b += `,"record_version":` + version
	}
	return b + `}`
}

type answer struct {
	status int
	body   string
}

func registry(t *testing.T, a answer, seen *http.Request, calls *int32) *Entities {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls != nil {
			atomic.AddInt32(calls, 1)
		}
		if seen != nil {
			*seen = *r.Clone(context.Background())
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL+"/", nil)
}

func TestFunctionalCurrency_ReadsTheEntityDefault(t *testing.T) {
	var seen http.Request
	e := registry(t, answer{200, entityJSON(tenant, entity, "GBP", "4")}, &seen, nil)
	fc, err := e.FunctionalCurrency(context.Background(), tenant, entity)
	if err != nil || fc.Currency != "GBP" || fc.EntityVersion != 4 {
		t.Fatalf("got %+v, %v", fc, err)
	}
	if seen.URL.Path != "/v1/entities/"+entity || seen.Header.Get("X-Tenant-Id") != tenant || seen.Header.Get("X-Workload-Id") != "treasury-svc" ||
		seen.Header.Get("X-Request-Id") == "" || seen.Header.Get("Accept") != "application/json" || seen.Header.Get("X-Principal-Id") != "" {
		t.Fatalf("request %s %v", seen.URL.Path, seen.Header)
	}
}

// The entity id is a path segment: a crafted id cannot reach another route.
func TestFunctionalCurrency_EscapesTheEntityID(t *testing.T) {
	var seen http.Request
	e := registry(t, answer{404, `{"code":"NOT_FOUND"}`}, &seen, nil)
	_, err := e.FunctionalCurrency(context.Background(), tenant, "../tenants/x?y=1")
	if !errors.Is(err, domain.ErrLegalEntityNotInRegistry) || !strings.HasPrefix(seen.URL.EscapedPath(), "/v1/entities/") || seen.URL.RawQuery != "" {
		t.Fatalf("err %v path %q query %q", err, seen.URL.EscapedPath(), seen.URL.RawQuery)
	}
}

// Ids are UUIDs: another spelling of the same id is the same entity.
func TestFunctionalCurrency_IDsCompareAsUUIDs(t *testing.T) {
	e := registry(t, answer{200, entityJSON(tenant, entity, "EUR", "1")}, nil, nil)
	fc, err := e.FunctionalCurrency(context.Background(), strings.ToUpper(tenant), strings.ToUpper(entity))
	if err != nil || fc.Currency != "EUR" {
		t.Fatalf("got %+v, %v", fc, err)
	}
}

func TestFunctionalCurrency_NotFound(t *testing.T) {
	for name, a := range map[string]answer{
		"404 NOT_FOUND":  {404, `{"type":"x","status":404,"code":"NOT_FOUND"}`},
		"other tenant":   {200, entityJSON("7d9f1b2e-1111-4a4a-9b9b-0000000000ff", entity, "GBP", "1")},
		"other entity":   {200, entityJSON(tenant, "3c2a7e10-2222-4b4b-8c8c-0000000000ff", "GBP", "1")},
		"tenant missing": {200, entityJSON("", entity, "GBP", "1")},
	} {
		e := registry(t, a, nil, nil)
		if _, err := e.FunctionalCurrency(context.Background(), tenant, entity); !errors.Is(err, domain.ErrLegalEntityNotInRegistry) {
			t.Errorf("%s: %v, want ErrLegalEntityNotInRegistry", name, err)
		}
	}
	var calls int32
	e := registry(t, answer{200, entityJSON(tenant, entity, "GBP", "1")}, nil, &calls)
	for _, ids := range [][2]string{{"", entity}, {tenant, ""}} {
		if _, err := e.FunctionalCurrency(context.Background(), ids[0], ids[1]); !errors.Is(err, domain.ErrLegalEntityNotInRegistry) {
			t.Errorf("ids %v: %v", ids, err)
		}
	}
	if calls != 0 {
		t.Fatalf("asked the registry %d times with an empty id", calls)
	}
}

// Anything but a usable answer is unavailable, never "no such entity" and never a guessed currency.
func TestFunctionalCurrency_Unavailable(t *testing.T) {
	for name, a := range map[string]answer{
		"500":                 {500, `{"code":"INTERNAL"}`},
		"503":                 {503, `{"code":"DEPENDENCY_UNAVAILABLE"}`},
		"401":                 {401, `{"code":"CONTEXT_INVALID"}`},
		"403":                 {403, `{"code":"AUTHORIZATION_DENIED"}`},
		"404 without code":    {404, `404 page not found`},
		"404 other code":      {404, `{"code":"ROUTE_NOT_FOUND"}`},
		"undecodable":         {200, `{"legal_entity_id":`},
		"no version":          {200, entityJSON(tenant, entity, "GBP", "")},
		"negative version":    {200, entityJSON(tenant, entity, "GBP", "-1")},
		"no currency":         {200, entityJSON(tenant, entity, "", "1")},
		"lower-case currency": {200, entityJSON(tenant, entity, "gbp", "1")},
		"two letters":         {200, entityJSON(tenant, entity, "GB", "1")},
		"four letters":        {200, entityJSON(tenant, entity, "GBPX", "1")},
		"oversized body":      {200, strings.TrimSuffix(entityJSON(tenant, entity, "GBP", "1"), "}") + `,"pad":"` + strings.Repeat("a", 70<<10) + `"}`},
	} {
		e := registry(t, a, nil, nil)
		fc, err := e.FunctionalCurrency(context.Background(), tenant, entity)
		if !errors.Is(err, ErrUnavailable) || fc != nil {
			t.Errorf("%s: %+v %v, want ErrUnavailable", name, fc, err)
		}
	}
	e := New("http://127.0.0.1:1", &http.Client{Timeout: 200 * time.Millisecond})
	if _, err := e.FunctionalCurrency(context.Background(), tenant, entity); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
}

// Five failures in a row open the breaker for the cooldown; "no such entity" is an answer, not a failure.
func TestFunctionalCurrency_Breaker(t *testing.T) {
	var calls int32
	e := registry(t, answer{503, `{}`}, nil, &calls)
	now := time.Now()
	e.now = func() time.Time { return now }
	for i := 0; i < breakerThreshold; i++ {
		_, _ = e.FunctionalCurrency(context.Background(), tenant, entity)
	}
	if _, err := e.FunctionalCurrency(context.Background(), tenant, entity); !errors.Is(err, ErrUnavailable) || calls != breakerThreshold {
		t.Fatalf("open breaker: %v after %d calls", err, calls)
	}
	now = now.Add(breakerCooldown + time.Second)
	_, _ = e.FunctionalCurrency(context.Background(), tenant, entity)
	if calls != breakerThreshold+1 {
		t.Fatalf("after the cooldown the registry is asked again: %d calls", calls)
	}

	var notFoundCalls int32
	nf := registry(t, answer{404, `{"code":"NOT_FOUND"}`}, nil, &notFoundCalls)
	for i := 0; i < breakerThreshold+2; i++ {
		_, _ = nf.FunctionalCurrency(context.Background(), tenant, entity)
	}
	if notFoundCalls != breakerThreshold+2 {
		t.Fatalf("not-found answers opened the breaker: %d calls", notFoundCalls)
	}
}
