package handler_test

// Tracker TR-09 (treasury A14/B37; CTO directive ZS-FIN-CTO-002 T12):
// restricted cash comes from governed records on the bank account, proposed
// by one principal and approved by another, never from a figure the caller
// sends. These are the HTTP-layer checks; the rules themselves are proven
// against Postgres in internal/store/tr09_restrictions_test.go.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

func tr09Store() *mockStore {
	s := newMockStore()
	s.bankAccounts["acct-1"] = &domain.BankAccount{BankAccountID: "acct-1", TenantID: "tenant-abc", LegalEntityID: "ent-123", CurrencyCode: "USD", AccountStatus: domain.BankAccountActive}
	return s
}

func tr09Do(t *testing.T, s *mockStore, a handler.AuthZClient, cur *mockCurrency, method, path, key string, body string) *httptest.ResponseRecorder {
	t.Helper()
	h := newTestHandler(s, a, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), cur)
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "usr-maker")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
	return rr
}

const tr09Restrict = `{"action":"restrict","restriction_type":"pledge","currency_code":"usd","amount":"250.50","excluded_by_bank":false,
	"effective_from":"2026-12-01","evidence_ref":"  pledge-agreement-7 ","reason":"loan collateral"}`

func TestTR09_AProposalIsNormalisedHashedAndNeedsTheManagePermission(t *testing.T) {
	s := tr09Store()
	a := &grantsAuthz{grants: map[string]bool{"TREASURY_RESTRICTION_MANAGE": true}}
	rr := tr09Do(t, s, a, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests", "key-1", tr09Restrict)
	if rr.Code != http.StatusCreated {
		t.Fatalf("propose: %d %s", rr.Code, rr.Body.String())
	}
	if len(a.asked) != 1 || a.asked[0] != "TREASURY_RESTRICTION_MANAGE" {
		t.Fatalf("asked for %v", a.asked)
	}
	p := s.proposedRestriction[0]
	if p.Action != "RESTRICT" || p.RestrictionType != "PLEDGE" || p.CurrencyCode != "USD" || p.EvidenceRef != "pledge-agreement-7" ||
		p.ProposedBy != "usr-maker" || p.TenantID != "tenant-abc" || p.RequestKey != "key-1" || len(p.RequestHash) != 64 {
		t.Fatalf("store was given %+v", p)
	}

	// The same request hashes the same; a different amount does not.
	again := tr09Do(t, s, a, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests", "key-1", tr09Restrict)
	if again.Code != http.StatusCreated || s.proposedRestriction[1].RequestHash != p.RequestHash {
		t.Fatalf("same request, different hash: %d", again.Code)
	}
	other := bytes.Replace([]byte(tr09Restrict), []byte(`"250.50"`), []byte(`"250.51"`), 1)
	tr09Do(t, s, a, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests", "key-1", string(other))
	if s.proposedRestriction[2].RequestHash == p.RequestHash {
		t.Fatal("a different amount hashed the same")
	}

	// Without the permission: 403 and nothing reaches the store.
	denied := &grantsAuthz{grants: map[string]bool{"TREASURY_RESTRICTION_APPROVE": true, "TREASURY_RESTRICTED_CASH_READ": true}}
	if rr := tr09Do(t, s, denied, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests", "key-2", tr09Restrict); rr.Code != http.StatusForbidden {
		t.Fatalf("without manage: %d", rr.Code)
	}
	if len(s.proposedRestriction) != 3 {
		t.Fatal("a refused proposal reached the store")
	}
}

func TestTR09_AReplayedProposalIs200(t *testing.T) {
	s := tr09Store()
	s.restrictionReplayed = true
	rr := tr09Do(t, s, &mockAuthz{allowed: true}, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests", "key-1", tr09Restrict)
	if rr.Code != http.StatusOK {
		t.Fatalf("replay: %d", rr.Code)
	}
}

func TestTR09_ProposalsTheHandlerRefuses(t *testing.T) {
	cases := []struct {
		name, key, body string
		cur             *mockCurrency
		code            int
		errCode         string
	}{
		{"no idempotency key", "", tr09Restrict, realISOMinorUnits(), http.StatusBadRequest, "idempotency_key_required"},
		{"bad json", "k", `{`, realISOMinorUnits(), http.StatusBadRequest, "invalid_json"},
		{"another currency", "k", `{"action":"RESTRICT","restriction_type":"PLEDGE","currency_code":"EUR","amount":"1","excluded_by_bank":false,"effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"too precise for USD", "k", `{"action":"RESTRICT","restriction_type":"PLEDGE","currency_code":"USD","amount":"1.001","excluded_by_bank":false,"effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_amount"},
		{"zero amount", "k", `{"action":"RESTRICT","restriction_type":"PLEDGE","currency_code":"USD","amount":"0","excluded_by_bank":false,"effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"negative amount", "k", `{"action":"RESTRICT","restriction_type":"PLEDGE","currency_code":"USD","amount":"-5","excluded_by_bank":false,"effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"excluded_by_bank missing", "k", `{"action":"RESTRICT","restriction_type":"PLEDGE","currency_code":"USD","amount":"5","effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"unknown type", "k", `{"action":"RESTRICT","restriction_type":"VIBES","currency_code":"USD","amount":"5","excluded_by_bank":false,"effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"ends before it starts", "k", `{"action":"RESTRICT","restriction_type":"PLEDGE","currency_code":"USD","amount":"5","excluded_by_bank":false,"effective_from":"2026-12-01","effective_to":"2026-11-30","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"bad date", "k", `{"action":"ATTEST","effective_from":"01/12/2026","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"blank evidence", "k", `{"action":"ATTEST","effective_from":"2026-12-01","evidence_ref":"   ","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"attest with an amount", "k", `{"action":"ATTEST","amount":"5","effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"release without target", "k", `{"action":"RELEASE","effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"unknown action", "k", `{"action":"DELETE","effective_from":"2026-12-01","evidence_ref":"e","reason":"r"}`, realISOMinorUnits(), http.StatusBadRequest, "invalid_restriction"},
		{"currency registry down", "k", tr09Restrict, &mockCurrency{err: domain.ErrStoreUnavailable}, http.StatusServiceUnavailable, "currency_registry_unavailable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := tr09Store()
			rr := tr09Do(t, s, &mockAuthz{allowed: true}, c.cur, http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests", c.key, c.body)
			var e struct {
				Error string `json:"error"`
				Code  string `json:"code"`
			}
			_ = json.Unmarshal(rr.Body.Bytes(), &e)
			if rr.Code != c.code || (e.Error != c.errCode && e.Code != c.errCode) {
				t.Fatalf("%d %s, want %d %s", rr.Code, rr.Body.String(), c.code, c.errCode)
			}
			if len(s.proposedRestriction) != 0 {
				t.Fatal("a refused proposal reached the store")
			}
		})
	}
}

func TestTR09_AnUnknownAccountIs404(t *testing.T) {
	s := tr09Store()
	rr := tr09Do(t, s, &mockAuthz{allowed: true}, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-other/restriction-requests", "k", tr09Restrict)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("%d", rr.Code)
	}
	rr = tr09Do(t, s, &mockAuthz{allowed: true}, realISOMinorUnits(), http.MethodGet, "/v1/treasury/accounts/acct-other/restrictions", "", "")
	if rr.Code != http.StatusNotFound {
		t.Fatalf("read: %d", rr.Code)
	}
}

func TestTR09_DecisionsNeedTheApprovePermissionAndCarryTheDecider(t *testing.T) {
	s := tr09Store()
	a := &grantsAuthz{grants: map[string]bool{"TREASURY_RESTRICTION_APPROVE": true}}
	rr := tr09Do(t, s, a, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests/rr-9/approve", "", "")
	if rr.Code != http.StatusOK || len(s.decidedRestriction) != 1 {
		t.Fatalf("approve with no body: %d %s", rr.Code, rr.Body.String())
	}
	d := s.decidedRestriction[0]
	if !d.Approve || d.RequestID != "rr-9" || d.BankAccountID != "acct-1" || d.DeciderID != "usr-maker" || d.TenantID != "tenant-abc" {
		t.Fatalf("store was given %+v", d)
	}
	if a.asked[0] != "TREASURY_RESTRICTION_APPROVE" {
		t.Fatalf("asked for %v", a.asked)
	}
	rr = tr09Do(t, s, a, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests/rr-9/reject", "", `{"reason":"no agreement on file"}`)
	if rr.Code != http.StatusOK || s.decidedRestriction[1].Approve || s.decidedRestriction[1].Reason != "no agreement on file" {
		t.Fatalf("reject: %d %+v", rr.Code, s.decidedRestriction[1])
	}

	// Holding only manage is not enough to decide.
	manageOnly := &grantsAuthz{grants: map[string]bool{"TREASURY_RESTRICTION_MANAGE": true}}
	if rr := tr09Do(t, s, manageOnly, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests/rr-9/approve", "", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("manage only: %d", rr.Code)
	}
	if len(s.decidedRestriction) != 2 {
		t.Fatal("a refused decision reached the store")
	}
}

func TestTR09_StoreRefusalsMapToTheirStatus(t *testing.T) {
	cases := []struct {
		err  error
		code int
	}{
		{domain.ErrRestrictionSelfApproval, http.StatusForbidden},
		{domain.ErrRestrictionRequestNotFound, http.StatusNotFound},
		{domain.ErrRestrictionRequestNotPending, http.StatusConflict},
		{domain.ErrRestrictionTargetInvalid, http.StatusConflict},
		{domain.ErrRestrictionChangePending, http.StatusConflict},
		{domain.ErrRestrictionDuplicate, http.StatusConflict},
		{domain.ErrRestrictionKeyReused, http.StatusUnprocessableEntity},
		{domain.ErrRestrictionReasonRequired, http.StatusBadRequest},
		{domain.ErrBankAccountNotFound, http.StatusNotFound},
		{domain.ErrStoreUnavailable, http.StatusServiceUnavailable},
	}
	for _, c := range cases {
		s := tr09Store()
		s.restrictionErr = c.err
		rr := tr09Do(t, s, &mockAuthz{allowed: true}, realISOMinorUnits(), http.MethodPost, "/v1/treasury/accounts/acct-1/restriction-requests/rr-1/approve", "", "")
		if rr.Code != c.code {
			t.Errorf("%v: %d, want %d", c.err, rr.Code, c.code)
		}
	}
}

func TestTR09_TheRegisterNeedsTheRestrictedCashRead(t *testing.T) {
	s := tr09Store()
	s.restricted = domain.EntityRestrictions{RestrictedAmount: "0", UnknownAccounts: []string{"acct-1"}}
	viewOnly := &grantsAuthz{grants: map[string]bool{"TREASURY_POSITIONS_VIEW": true}}
	if rr := tr09Do(t, s, viewOnly, realISOMinorUnits(), http.MethodGet, "/v1/treasury/accounts/acct-1/restrictions", "", ""); rr.Code != http.StatusForbidden {
		t.Fatalf("positions view only: %d", rr.Code)
	}
	reader := &grantsAuthz{grants: map[string]bool{"TREASURY_RESTRICTED_CASH_READ": true}}
	rr := tr09Do(t, s, reader, realISOMinorUnits(), http.MethodGet, "/v1/treasury/accounts/acct-1/restrictions", "", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("reader: %d", rr.Code)
	}
	var out domain.AccountRestrictions
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil || out.Status != domain.RestrictionStatusUnknown {
		t.Fatalf("register: %s", rr.Body.String())
	}
}

// Effective cash deducts the governed restrictions and labels unknown ones;
// an unreadable register fails closed.
func TestTR09_EffectiveCashDeductsRestrictionsAndFlagsUnknown(t *testing.T) {
	s := tr09Store()
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "1000", AsOfTimestamp: time.Now().UTC()}
	s.restricted = domain.EntityRestrictions{RestrictedAmount: "300", UnknownAccounts: []string{"acct-1"}}
	h := newTestHandler(s, &mockAuthz{allowed: true}, &mockClients{apCommitments: "100", payroll: "0", tax: "0"}, &mockTransferClients{}, nil, zap.NewNop(), realISOMinorUnits())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	get := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/treasury/effective-cash?legal_entity_id=ent-123&currency_code=USD", nil)
		req.Header.Set("X-Principal-Id", "usr-1")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
		return rr
	}
	rr := get()
	if rr.Code != http.StatusOK {
		t.Fatalf("%d %s", rr.Code, rr.Body.String())
	}
	var out domain.EffectiveCashResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.EffectiveAvailableCash != "600" || out.RestrictedAmount != "300" || !out.RestrictionsUnknown || len(out.UnknownRestrictionAccounts) != 1 {
		t.Fatalf("effective cash %+v", out)
	}
	s.restrictedErr = domain.ErrStoreUnavailable
	if rr := get(); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("unreadable register: %d", rr.Code)
	}
}

// A position over an account with unknown restrictions is recorded but
// cannot be published (409 restrictions_unknown).
func TestTR09_APartialPositionCannotBePublished(t *testing.T) {
	s := tr09Store()
	s.cashBalances["acct-1"] = &domain.CashBalance{BankAccountID: "acct-1", AvailableBalance: "1000", AsOfTimestamp: time.Now().UTC()}
	s.restricted = domain.EntityRestrictions{RestrictedAmount: "0", UnknownAccounts: []string{"acct-1"}}
	r := newCashPositionRouter(s, &mockClients{apCommitments: "0", payroll: "0", tax: "0"})
	do := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
		req.Header.Set("X-Principal-Id", "usr-1")
		rr := httptest.NewRecorder()
		r.ServeHTTP(rr, req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc")))
		return rr
	}
	rr := do("/v1/treasury/cash-position/calculate", `{"legal_entity_id":"ent-123","reporting_currency":"USD"}`)
	if rr.Code != http.StatusCreated {
		t.Fatalf("calculate: %d %s", rr.Code, rr.Body.String())
	}
	var snap domain.CashPositionSnapshot
	_ = json.Unmarshal(rr.Body.Bytes(), &snap)
	if !snap.RestrictionsUnknown || snap.DeclaredRestrictedAmount != "" {
		t.Fatalf("snapshot %+v", snap)
	}
	rr = do("/v1/treasury/cash-position/"+snap.SnapshotID+"/publish", ``)
	if rr.Code != http.StatusConflict || !bytes.Contains(rr.Body.Bytes(), []byte("restrictions_unknown")) {
		t.Fatalf("publish: %d %s", rr.Code, rr.Body.String())
	}
}
