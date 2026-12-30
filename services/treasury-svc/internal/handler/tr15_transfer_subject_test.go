package handler_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"zoiko.io/treasury-svc/internal/domain"
)

// TR-15 (A26): a transfer's value date and purpose are required
// (ZS-SVC-E-001 BNK-09), bound into its approval and fingerprint (§2
// invariant 21), and the value date is the date BNK-06 is asked to execute
// on. A transfer's currency must be the currency of both its accounts.

func tr15Body(overrides map[string]any) map[string]any {
	body := map[string]any{
		"source_bank_account_id": "src-dec", "target_bank_account_id": "tgt-dec",
		"amount": "100", "currency_code": "USD", "correlation_id": "tr15-corr",
		"value_date": "2099-12-31", "purpose": "fund the operating account",
	}
	for k, v := range overrides {
		if v == nil {
			delete(body, k)
		} else {
			body[k] = v
		}
	}
	return body
}

func TestTR15_CreateRequiresAValidValueDateAndPurpose(t *testing.T) {
	passed := time.Now().UTC().AddDate(0, 0, -2).Format(time.DateOnly) // TR-15b4c: past in every time zone
	for name, c := range map[string]struct {
		overrides map[string]any
		code      string
	}{
		"no value date":        {map[string]any{"value_date": nil}, "invalid_value_date"},
		"malformed value date": {map[string]any{"value_date": "31/12/2099"}, "invalid_value_date"},
		"impossible date":      {map[string]any{"value_date": "2099-02-30"}, "invalid_value_date"},
		"passed value date":    {map[string]any{"value_date": passed}, "value_date_passed"},
		"no purpose":           {map[string]any{"purpose": nil}, "purpose_required"},
		"blank purpose":        {map[string]any{"purpose": "   "}, "purpose_required"},
		"over-long purpose":    {map[string]any{"purpose": strings.Repeat("x", 501)}, "purpose_required"},
	} {
		s := newMockStore()
		seedTransferAccounts(s)
		r := newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{})
		rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers", tr15Body(c.overrides), "maker-1")
		if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), `"`+c.code+`"`) {
			t.Errorf("%s: %d %s, want 400 %s", name, rr.Code, rr.Body.String(), c.code)
		}
		if len(s.transfers) != 0 {
			t.Errorf("%s: a transfer was created", name)
		}
	}
}

func TestTR15_CreateStoresTheNormalizedValueDateAndPurpose(t *testing.T) {
	s := newMockStore()
	seedTransferAccounts(s)
	r := newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{})
	today := time.Now().UTC().Format(time.DateOnly)
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers",
		tr15Body(map[string]any{"value_date": " " + today + " ", "purpose": "  payroll funding \n"}), "maker-1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	tr := s.transfers["transfer-tr15-corr"]
	if tr == nil || tr.ValueDate != today || tr.Purpose != "payroll funding" {
		t.Fatalf("stored %+v, want value date %s (today is accepted) and the trimmed purpose", tr, today)
	}
	var got domain.TreasuryTransfer
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || got.ValueDate != today || got.Purpose != "payroll funding" {
		t.Fatalf("response %s: want value_date and purpose", rr.Body.String())
	}
}

// BNK-09 lists a requested FX/rate basis among a transfer's inputs; there is
// no FX step for a transfer, so a currency the accounts are not held in is
// refused rather than sent as a same-currency payment.
func TestTR15_CreateAndAmendRefuseACurrencyTheAccountsAreNotIn(t *testing.T) {
	for name, accounts := range map[string][2]string{
		"source in EUR":  {"EUR", "USD"},
		"target in EUR":  {"USD", "EUR"},
		"both in EUR":    {"EUR", "EUR"},
		"lower-case usd": {"usd", "usd"},
	} {
		s := newMockStore()
		seedTransferAccounts(s)
		s.bankAccounts["src-dec"].CurrencyCode = accounts[0]
		s.bankAccounts["tgt-dec"].CurrencyCode = accounts[1]
		r := newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{})
		rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers", tr15Body(nil), "maker-1")
		if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), `"cross_currency_not_supported"`) {
			t.Errorf("create, %s: %d %s, want 422 cross_currency_not_supported", name, rr.Code, rr.Body.String())
		}
		if len(s.transfers) != 0 {
			t.Errorf("create, %s: a transfer was created", name)
		}

		s.transfers["t1"] = &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferDraft,
			SourceBankAccountID: "src-dec", TargetBankAccountID: "tgt-dec", Amount: "100", CurrencyCode: "USD",
			MakerPrincipalID: "maker-1", ValueDate: "2099-12-31", Purpose: "original"}
		rr = doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/amend", tr15Body(map[string]any{"amount": "50"}), "maker-1")
		if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), `"cross_currency_not_supported"`) {
			t.Errorf("amend, %s: %d %s, want 422", name, rr.Code, rr.Body.String())
		}
		if s.transfers["t1"].Amount != "100" {
			t.Errorf("amend, %s: the draft was changed", name)
		}
	}
}

func TestTR15_AmendRequiresAndRebindsValueDateAndPurpose(t *testing.T) {
	s := newMockStore()
	seedTransferAccounts(s)
	s.transfers["t1"] = &domain.TreasuryTransfer{TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferDraft,
		SourceBankAccountID: "src-dec", TargetBankAccountID: "tgt-dec", Amount: "100", CurrencyCode: "USD",
		MakerPrincipalID: "maker-1", ValueDate: "2099-12-31", Purpose: "original"}
	r := newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{})
	for name, overrides := range map[string]map[string]any{
		"no value date": {"value_date": nil},
		"no purpose":    {"purpose": nil},
		"passed date":   {"value_date": "2000-01-01"},
	} {
		rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/amend", tr15Body(overrides), "maker-1")
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rr.Code, rr.Body.String())
		}
	}
	if tr := s.transfers["t1"]; tr.ValueDate != "2099-12-31" || tr.Purpose != "original" {
		t.Fatalf("a refused amend changed the draft: %+v", tr)
	}
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/t1/amend",
		tr15Body(map[string]any{"value_date": "2098-06-30", "purpose": " corrected "}), "maker-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("amend: %d %s", rr.Code, rr.Body.String())
	}
	if tr := s.transfers["t1"]; tr.ValueDate != "2098-06-30" || tr.Purpose != "corrected" {
		t.Fatalf("amended draft %+v", tr)
	}
}

func tr15Approved(s *mockStore, valueDate, purpose string) {
	s.transfers["t1"] = withAccounts(s, &domain.TreasuryTransfer{
		TransferID: "t1", TenantID: "tenant-abc", Status: domain.TransferApproved,
		Amount: "100", CurrencyCode: "USD", MakerPrincipalID: "maker-1", CheckerPrincipalID: "checker-1",
		ValueDate: valueDate, Purpose: purpose,
	})
}

// Sent on its value date (ZS-FIN-CTO-003 Q3: never before it; r3_containment_test.go).
func TestTR15_ExecuteSendsTheValueDateAsTheExecutionDate(t *testing.T) {
	s := newMockStore()
	today := time.Now().UTC().Format(time.DateOnly)
	tr15Approved(s, today, "fund payroll")
	clients := &capturingTransferClients{}
	rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	if want, _ := time.Parse(time.DateOnly, today); !clients.lastExecutionDate.Equal(want) {
		t.Fatalf("execution date sent %v, want the value date %v", clients.lastExecutionDate, want)
	}
}

// A transfer created before TR-15 has no value date: it executes on
// submission, as it always did.
func TestTR15_ExecuteWithoutAValueDateSendsToday(t *testing.T) {
	s := newMockStore()
	tr15Approved(s, "", "")
	clients := &capturingTransferClients{}
	before := time.Now().UTC()
	rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("execute: %d %s", rr.Code, rr.Body.String())
	}
	if d := clients.lastExecutionDate; d.Before(before) || d.After(time.Now().UTC()) || d.Location() != time.UTC {
		t.Fatalf("execution date sent %v, want now in UTC", d)
	}
}

func TestTR15_ExecuteRefusesAPassedValueDate(t *testing.T) {
	s := newMockStore()
	tr15Approved(s, time.Now().UTC().AddDate(0, 0, -2).Format(time.DateOnly), "fund payroll") // past in every time zone (TR-15b4c)
	clients := &capturingTransferClients{}
	rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), `"value_date_passed"`) {
		t.Fatalf("execute: %d %s, want 409 value_date_passed", rr.Code, rr.Body.String())
	}
	if clients.lastFingerprint != "" || s.transfers["t1"].Status != domain.TransferApproved {
		t.Fatal("a payment was sent, or the transfer moved, on a passed value date")
	}
	// Today is still executable.
	tr15Approved(s, time.Now().UTC().Format(time.DateOnly), "fund payroll")
	rr = doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("execute on the value date: %d %s", rr.Code, rr.Body.String())
	}
}

func TestTR15_ExecuteRefusesAChangedSubject(t *testing.T) {
	s := newMockStore()
	tr15Approved(s, "2099-12-31", "fund payroll")
	s.subjectErr = domain.ErrTransferHashMismatch
	clients := &capturingTransferClients{}
	rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), `"protected_fields_changed"`) {
		t.Fatalf("execute: %d %s, want 409 protected_fields_changed", rr.Code, rr.Body.String())
	}
	if clients.lastFingerprint != "" || len(s.liquidityChecks) != 0 {
		t.Fatal("a changed transfer went on to the liquidity check or to BNK-06")
	}
}

func TestTR15_ExecuteRefusesACurrencyTheAccountsAreNotIn(t *testing.T) {
	s := newMockStore()
	tr15Approved(s, time.Now().UTC().Format(time.DateOnly), "fund payroll")
	s.bankAccounts["acct-tgt-t1"].CurrencyCode = "EUR"
	clients := &capturingTransferClients{}
	rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, clients), http.MethodPost, "/v1/treasury/transfers/t1/execute", nil, "executor-1")
	if rr.Code != http.StatusUnprocessableEntity || !strings.Contains(rr.Body.String(), `"cross_currency_not_supported"`) {
		t.Fatalf("execute: %d %s, want 422 cross_currency_not_supported", rr.Code, rr.Body.String())
	}
	if clients.lastFingerprint != "" {
		t.Fatal("a cross-currency payment was sent")
	}
}

// The fingerprint read BNK-06 makes returns the value date and purpose it
// binds the attempt to.
func TestTR15_FingerprintReturnsValueDateAndPurpose(t *testing.T) {
	s := newMockStore()
	tr15Approved(s, "2099-12-31", "fund payroll")
	rr := doTransferJSONRequest(t, newTransferRouter(s, &mockAuthz{allowed: true}, &mockTransferClients{}), http.MethodGet, "/v1/treasury/transfers/t1/fingerprint", nil, "svc")
	if rr.Code != http.StatusOK {
		t.Fatalf("fingerprint: %d %s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["value_date"] != "2099-12-31" || body["purpose"] != "fund payroll" || body["fingerprint"] != domain.TransferFingerprint(s.transfers["t1"]) {
		t.Fatalf("fingerprint response %v", body)
	}
}
