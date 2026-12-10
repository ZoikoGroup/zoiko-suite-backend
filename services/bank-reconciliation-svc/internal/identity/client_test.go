package identity_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/identity"
)

var hd = identity.Headers{TenantID: "t1", PrincipalID: "freezer-1", LegalEntityID: "le-1", CorrelationID: "c1"}

func good(ref string) identity.Alias {
	return identity.Alias{PaymentID: "pay-1", LegalEntityID: "le-1", SourceReference: "PI-1", BankReference: ref, EvidenceID: "ev-1", EvidenceHash: "h", MappingVersion: "m1"}
}

func serve(t *testing.T, status int, body any) (*httptest.Server, *[]*http.Request, *[]map[string]string) {
	t.Helper()
	var reqs []*http.Request
	var bodies []map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		reqs, bodies = append(reqs, r), append(bodies, b)
		w.WriteHeader(status)
		if body != nil {
			_ = json.NewEncoder(w).Encode(body)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &reqs, &bodies
}

func TestLookup_SendsTheRequestAsThePrincipalAndReturnsTheAliases(t *testing.T) {
	srv, reqs, bodies := serve(t, 200, map[string]any{"data": []identity.Alias{good("BANK-1")}, "count": 1})
	got, err := identity.NewHTTPSource(srv.URL+"/").Lookup(context.Background(), hd, "BANK-1")
	if err != nil || len(got) != 1 || got[0].PaymentID != "pay-1" || got[0].SourceReference != "PI-1" {
		t.Fatalf("%+v %v", got, err)
	}
	r := (*reqs)[0]
	if r.Method != http.MethodPost || r.URL.Path != "/bnk07/settlement-aliases/lookup" || r.Header.Get("X-Principal-Id") != "freezer-1" ||
		r.Header.Get("X-Tenant-Id") != "t1" || r.Header.Get("X-Correlation-ID") != "c1" {
		t.Fatalf("%s %s %v", r.Method, r.URL.Path, r.Header)
	}
	if b := (*bodies)[0]; b["legal_entity_id"] != "le-1" || b["reference"] != "BANK-1" {
		t.Fatalf("%v", b)
	}
}

func TestLookup_EmptyIsAValidAnswer(t *testing.T) {
	srv, _, _ := serve(t, 200, map[string]any{"data": []identity.Alias{}, "count": 0})
	got, err := identity.NewHTTPSource(srv.URL).Lookup(context.Background(), hd, "NOPE")
	if err != nil || len(got) != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestLookup_FailsClosed(t *testing.T) {
	a := good("BANK-1")
	other := func(m func(*identity.Alias)) []identity.Alias { x := a; m(&x); return []identity.Alias{x} }
	cases := map[string]struct {
		status int
		body   any
		want   error
	}{
		"forbidden":               {403, nil, domain.ErrIdentityForbidden},
		"server error":            {500, nil, domain.ErrIdentityUnavailable},
		"unreadable":              {200, "not an object", domain.ErrIdentityInconsistent},
		"count disagrees":         {200, map[string]any{"data": []identity.Alias{a}, "count": 2}, domain.ErrIdentityInconsistent},
		"another legal entity":    {200, map[string]any{"data": other(func(x *identity.Alias) { x.LegalEntityID = "le-2" }), "count": 1}, domain.ErrIdentityInconsistent},
		"reference not carried":   {200, map[string]any{"data": other(func(x *identity.Alias) { x.BankReference = "OTHER" }), "count": 1}, domain.ErrIdentityInconsistent},
		"no payment":              {200, map[string]any{"data": other(func(x *identity.Alias) { x.PaymentID = "" }), "count": 1}, domain.ErrIdentityInconsistent},
		"no evidence":             {200, map[string]any{"data": other(func(x *identity.Alias) { x.EvidenceID = "" }), "count": 1}, domain.ErrIdentityInconsistent},
		"no instruction":          {200, map[string]any{"data": other(func(x *identity.Alias) { x.SourceReference = " " }), "count": 1}, domain.ErrIdentityInconsistent},
		"the same evidence twice": {200, map[string]any{"data": []identity.Alias{a, a}, "count": 2}, domain.ErrIdentityInconsistent},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _, _ := serve(t, c.status, c.body)
			if _, err := identity.NewHTTPSource(srv.URL).Lookup(context.Background(), hd, "BANK-1"); !errors.Is(err, c.want) {
				t.Fatalf("got %v, want %v", err, c.want)
			}
		})
	}
	if _, err := identity.NewHTTPSource("http://127.0.0.1:1").Lookup(context.Background(), hd, "BANK-1"); !errors.Is(err, domain.ErrIdentityUnavailable) {
		t.Fatalf("unreachable: %v", err)
	}
	bad := hd
	bad.PrincipalID = ""
	if _, err := identity.NewHTTPSource("http://unused").Lookup(context.Background(), bad, "BANK-1"); !errors.Is(err, domain.ErrIdentityUnavailable) {
		t.Fatalf("incomplete: %v", err)
	}
	if _, err := identity.NewHTTPSource("http://unused").Lookup(context.Background(), hd, "  "); !errors.Is(err, domain.ErrIdentityUnavailable) {
		t.Fatalf("blank reference: %v", err)
	}
}
