package handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// TR-18 (treasury A8): ZS-SVC-E-001 §4 "Mutable aggregates use
// expected-version/ETag semantics." Every bank-account command names the
// account version it was decided on (If-Match or expected_version).

// tr18Command is one account command, for an account in a status it applies to.
type tr18Command struct {
	name, path, body, status, principal string
}

var tr18Commands = []tr18Command{
	{"verify", "verify-ownership", `{"verification_method":"M","evidence_ref":"r"}`, domain.BankAccountPendingVerification, "usr-verifier"},
	{"amend", "amend-metadata", `{"account_name":"New"}`, domain.BankAccountActive, "ops-1"},
	{"operational use", "change-operational-use", `{"requested_operational_use":"PAYROLL"}`, domain.BankAccountActive, "ops-1"},
	{"suspend", "suspend", `{"reason":"review"}`, domain.BankAccountActive, "ops-1"},
	{"reactivate", "reactivate", ``, domain.BankAccountSuspended, "ops-1"},
	{"close", "close", `{"reason":"done"}`, domain.BankAccountActive, "ops-1"},
	{"rotate", "rotate-token", `{"new_masked_account_number":"****9999"}`, domain.BankAccountActive, "ops-1"},
}

func tr18Store(status string, version int64) *mockStore {
	s := newMockStore()
	s.bankAccounts["acct-1"] = &domain.BankAccount{
		BankAccountID: "acct-1", TenantID: "tenant-abc", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountName: "Old",
		AccountStatus: status, CreatedByPrincipalID: "usr-creator", RowVersion: version,
	}
	return s
}

func tr18Do(s *mockStore, method, path, body, principal string, headers map[string]string) *httptest.ResponseRecorder {
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), defaultMockCurrency())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", principal)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr
}

func tr18Path(c tr18Command) string { return "/v1/treasury/accounts/acct-1/" + c.path }

// withVersion adds expected_version to a command body.
func withVersion(body string, v int64) string {
	m := map[string]any{}
	if body != "" {
		_ = json.Unmarshal([]byte(body), &m)
	}
	m["expected_version"] = v
	b, _ := json.Marshal(m)
	return string(b)
}

func TestTR18_ACommandWithoutAVersionIs428(t *testing.T) {
	for _, c := range tr18Commands {
		s := tr18Store(c.status, 3)
		rr := tr18Do(s, http.MethodPost, tr18Path(c), c.body, c.principal, nil)
		if rr.Code != http.StatusPreconditionRequired || !strings.Contains(rr.Body.String(), "precondition_required") {
			t.Errorf("%s without a version: %d %s, want 428", c.name, rr.Code, rr.Body.String())
		}
		if a := s.bankAccounts["acct-1"]; a.RowVersion != 3 || a.AccountStatus != c.status || len(s.evidence["acct-1"]) != 0 {
			t.Errorf("%s: a refused command changed the account: %+v", c.name, a)
		}
	}
}

func TestTR18_TheCurrentVersionIsAccepted(t *testing.T) {
	for _, c := range tr18Commands {
		for form, headers := range map[string]map[string]string{
			`If-Match "v3"`:    {"If-Match": `"v3"`},
			`If-Match v3`:      {"If-Match": `v3`},
			`If-Match 3`:       {"If-Match": `3`},
			`If-Match W/"v3"`:  {"If-Match": `W/"v3"`},
			"expected_version": nil,
			"both, agreeing":   {"If-Match": `"v3"`},
		} {
			s := tr18Store(c.status, 3)
			body := c.body
			if headers == nil || form == "both, agreeing" {
				body = withVersion(c.body, 3)
			}
			rr := tr18Do(s, http.MethodPost, tr18Path(c), body, c.principal, headers)
			if rr.Code != http.StatusOK {
				t.Errorf("%s with %s: %d %s", c.name, form, rr.Code, rr.Body.String())
				continue
			}
			// The response names the new version.
			if rr.Header().Get("ETag") != `"v4"` || s.bankAccounts["acct-1"].RowVersion != 4 {
				t.Errorf("%s with %s: ETag %q, version %d; want \"v4\"", c.name, form, rr.Header().Get("ETag"), s.bankAccounts["acct-1"].RowVersion)
			}
		}
	}
}

func TestTR18_AStaleVersionIs412WithTheCurrentETag(t *testing.T) {
	for _, c := range tr18Commands {
		for form, send := range map[string]func(string) (string, map[string]string){
			"If-Match":         func(b string) (string, map[string]string) { return b, map[string]string{"If-Match": `"v2"`} },
			"expected_version": func(b string) (string, map[string]string) { return withVersion(b, 2), nil },
		} {
			s := tr18Store(c.status, 3)
			body, headers := send(c.body)
			rr := tr18Do(s, http.MethodPost, tr18Path(c), body, c.principal, headers)
			if rr.Code != http.StatusPreconditionFailed || rr.Header().Get("ETag") != `"v3"` || !strings.Contains(rr.Body.String(), "stale_version") {
				t.Errorf("%s with a stale %s: %d ETag %q %s, want 412 naming \"v3\"", c.name, form, rr.Code, rr.Header().Get("ETag"), rr.Body.String())
			}
			if a := s.bankAccounts["acct-1"]; a.RowVersion != 3 || a.AccountStatus != c.status || a.AccountName != "Old" || len(s.evidence["acct-1"]) != 0 {
				t.Errorf("%s: a stale command changed the account: %+v", c.name, a)
			}
		}
	}
}

func TestTR18_AnUnusableVersionIs400(t *testing.T) {
	c := tr18Commands[3] // suspend
	for name, tc := range map[string]struct {
		body    string
		headers map[string]string
		code    string
	}{
		"wildcard":                {c.body, map[string]string{"If-Match": "*"}, "invalid_if_match"},
		"a list":                  {c.body, map[string]string{"If-Match": `"v3", "v4"`}, "invalid_if_match"},
		"not a version":           {c.body, map[string]string{"If-Match": `"abc"`}, "invalid_if_match"},
		"version 0":               {c.body, map[string]string{"If-Match": `"v0"`}, "invalid_if_match"},
		"negative":                {c.body, map[string]string{"If-Match": `-3`}, "invalid_if_match"},
		"expected_version 0":      {withVersion(c.body, 0), nil, "invalid_if_match"},
		"header and body differ":  {withVersion(c.body, 2), map[string]string{"If-Match": `"v3"`}, "if_match_mismatch"},
		"malformed body":          {`{"reason":`, map[string]string{"If-Match": `"v3"`}, "invalid_json"},
		"expected_version string": {`{"expected_version":"3"}`, nil, "invalid_json"},
	} {
		s := tr18Store(c.status, 3)
		rr := tr18Do(s, http.MethodPost, tr18Path(c), tc.body, c.principal, tc.headers)
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), `"`+tc.code+`"`) {
			t.Errorf("%s: %d %s, want 400 %s", name, rr.Code, rr.Body.String(), tc.code)
		}
		if s.bankAccounts["acct-1"].AccountStatus != c.status {
			t.Errorf("%s: the account changed", name)
		}
	}
}

// The lost update §4 prevents: two operators read version 3; the first
// suspends, the second's close (decided on the account as it was) is refused.
func TestTR18_TheSecondOfTwoCommandsOnOneVersionIsRefused(t *testing.T) {
	s := tr18Store(domain.BankAccountActive, 3)
	first := tr18Do(s, http.MethodPost, "/v1/treasury/accounts/acct-1/suspend", `{"reason":"fraud review"}`, "ops-1", map[string]string{"If-Match": `"v3"`})
	if first.Code != http.StatusOK {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	second := tr18Do(s, http.MethodPost, "/v1/treasury/accounts/acct-1/close", `{"reason":"done"}`, "ops-2", map[string]string{"If-Match": `"v3"`})
	if second.Code != http.StatusPreconditionFailed || s.bankAccounts["acct-1"].AccountStatus != domain.BankAccountSuspended {
		t.Fatalf("second on the same version: %d %s, status %s", second.Code, second.Body.String(), s.bankAccounts["acct-1"].AccountStatus)
	}
	// Re-read, decide again, and it applies.
	get := tr18Do(s, http.MethodGet, "/v1/treasury/accounts/acct-1", "", "ops-2", nil)
	var acct domain.BankAccount
	_ = json.Unmarshal(get.Body.Bytes(), &acct)
	if get.Header().Get("ETag") != `"v4"` || acct.RowVersion != 4 {
		t.Fatalf("GET: ETag %q row_version %d, want \"v4\" and 4", get.Header().Get("ETag"), acct.RowVersion)
	}
	if rr := tr18Do(s, http.MethodPost, "/v1/treasury/accounts/acct-1/close", `{"reason":"done"}`, "ops-2", map[string]string{"If-Match": get.Header().Get("ETag")}); rr.Code != http.StatusOK {
		t.Fatalf("close after re-reading: %d %s", rr.Code, rr.Body.String())
	}
}

// A stale version is reported before a status the command cannot apply to.
func TestTR18_StaleBeforeInvalidTransition(t *testing.T) {
	s := tr18Store(domain.BankAccountSuspended, 3)
	rr := tr18Do(s, http.MethodPost, "/v1/treasury/accounts/acct-1/suspend", `{}`, "ops-1", map[string]string{"If-Match": `"v2"`})
	if rr.Code != http.StatusPreconditionFailed {
		t.Fatalf("suspend a SUSPENDED account at a stale version: %d, want 412", rr.Code)
	}
	rr = tr18Do(s, http.MethodPost, "/v1/treasury/accounts/acct-1/suspend", `{}`, "ops-1", map[string]string{"If-Match": `"v3"`})
	if rr.Code != http.StatusConflict {
		t.Fatalf("suspend a SUSPENDED account at its version: %d, want 409", rr.Code)
	}
}

// The account can change between the handler's read and the store's write;
// the store's refusal is a 412 naming the version it found.
func TestTR18_TheStoresRefusalIs412(t *testing.T) {
	s := tr18Store(domain.BankAccountActive, 3)
	s.bnk01Err = &domain.StaleAccountVersionError{Current: 5}
	rr := tr18Do(s, http.MethodPost, "/v1/treasury/accounts/acct-1/suspend", `{}`, "ops-1", map[string]string{"If-Match": `"v3"`})
	if rr.Code != http.StatusPreconditionFailed || rr.Header().Get("ETag") != `"v5"` {
		t.Fatalf("store refusal: %d ETag %q, want 412 \"v5\"", rr.Code, rr.Header().Get("ETag"))
	}
}

// The verify response names the account's new version, so the next command
// needs no extra read.
func TestTR18_VerifyNamesTheNewVersion(t *testing.T) {
	s := tr18Store(domain.BankAccountPendingVerification, 1)
	rr := tr18Do(s, http.MethodPost, "/v1/treasury/accounts/acct-1/verify-ownership", `{"verification_method":"M","evidence_ref":"r"}`, "usr-verifier", map[string]string{"If-Match": `"v1"`})
	var ev domain.OwnershipEvidence
	_ = json.Unmarshal(rr.Body.Bytes(), &ev)
	if rr.Code != http.StatusOK || ev.AccountRowVersion != 2 || rr.Header().Get("ETag") != `"v2"` {
		t.Fatalf("verify: %d account_row_version %d ETag %q", rr.Code, ev.AccountRowVersion, rr.Header().Get("ETag"))
	}
}

// The handler's own check runs on what it read; the store checks again in
// the write, so each command must hand the store the version it was given.
func TestTR18_TheStoreIsGivenTheVersion(t *testing.T) {
	for _, c := range tr18Commands {
		s := tr18Store(c.status, 3)
		rr := tr18Do(s, http.MethodPost, tr18Path(c), c.body, c.principal, map[string]string{"If-Match": `"v3"`})
		if rr.Code != http.StatusOK || len(s.accountVersionsAsked) != 1 || s.accountVersionsAsked[0] != 3 {
			t.Errorf("%s: %d, store asked with versions %v, want [3]", c.name, rr.Code, s.accountVersionsAsked)
		}
	}
}
