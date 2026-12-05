package handler_test

// BR-01 / SPEC_DEVIATIONS A16: money must be exact (ZS-DATA-001 D06, "binary
// floating point is prohibited"; BNK-05 "Equal headline balances do not
// certify if underlying transactions differ").
//
// These tests deliberately go through the JSON boundaries: a raw JSON request
// body into this service, and a real ledger/banking HTTP client reading raw
// JSON from a fake general-ledger-svc / banking-connector-svc. They never
// touch the Go amount types. That way they compile the same before and after
// the float64 -> MoneyDecimal change, and only their result changes.
//
// The stub store keeps whatever value the handler hands it, with no
// NUMERIC(18,2) rounding, so these isolate the comparison logic. Storage
// precision is covered by internal/store/exact_money_pg_test.go.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/banking"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	"zoiko.io/bank-reconciliation-svc/internal/ledger"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// fakeGL serves one FINALIZED journal for legal entity e1 that moves amount
// into cash account 1000. amount is written into the JSON verbatim, the same
// way general-ledger-svc's exact Amount type marshals it (a bare JSON number
// carrying every decimal place).
func fakeGL(t *testing.T, amount string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"journal_id":"j1","tenant_id":"t1","legal_entity_id":"e1","status":"FINALIZED",`+
			`"lines":[{"account_code":"1000","debit_amount":%[1]s,"credit_amount":0},`+
			`{"account_code":"4000","debit_amount":0,"credit_amount":%[1]s}]}`, amount)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// fakeBank serves one NORMALIZED canonical transaction (BNK-04) for tenant t1.
func fakeBank(t *testing.T, amount, currency string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"transaction_id":"tx1","tenant_id":"t1","statement_line_id":"","mapping_version":1,`+
			`"amount":%s,"currency":%q,"status":"NORMALIZED"}`, amount, currency)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// exactMoneyRouter wires the real HTTP ledger and banking clients, so amounts
// travel as JSON exactly as they do in production.
func exactMoneyRouter(s *stubStore, glURL, bankURL string) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	var bank banking.Client
	if bankURL != "" {
		bank = banking.NewHTTPClient(bankURL)
	}
	h := handler.New(s, &stubAuthZ{}, ledger.NewHTTPClient(glURL), bank, &stubClose{}, zap.NewNop()).WithAccountRegistry(&stubRegistry{})
	handler.RegisterRoutes(r, h)
	return r
}

// ingestLine creates a statement line through POST /v1/statement-lines with
// amount written verbatim into the JSON body, and returns its id.
func ingestLine(t *testing.T, r chi.Router, amount, currency string) string {
	t.Helper()
	body := fmt.Sprintf(`{"tenant_id":"t1","legal_entity_id":"e1","bank_account_id":"b1",`+
		`"statement_date":"2026-11-30T00:00:00Z","amount":%s,"currency_code":%q,`+
		`"bank_reference":"REF-1","gl_cash_account_code":"1000","correlation_id":"corr-%s-%s"}`,
		amount, currency, currency, amount)
	rec := doRawRequest(r, http.MethodPost, "/v1/statement-lines/", body, "ingestor-1", testTenant)
	if rec.Code != http.StatusCreated {
		t.Fatalf("ingest %s %s: expected 201, got %d: %s", amount, currency, rec.Code, rec.Body.String())
	}
	var out struct {
		StatementLineID string `json:"statement_line_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out.StatementLineID == "" {
		t.Fatalf("ingest: no statement_line_id in %s (%v)", rec.Body.String(), err)
	}
	return out.StatementLineID
}

func matchByJournal(r chi.Router, lineID string) *httptest.ResponseRecorder {
	return doRawRequest(r, http.MethodPost, "/v1/statement-lines/"+lineID+"/match",
		`{"journal_id":"j1"}`, "matcher-1", testTenant)
}

// Example A from the BR-01 analysis. Bahraini dinar has 3 decimal places. The
// bank received 1.234 BHD and the ledger booked 1.231 BHD: a real 3-fils
// discrepancy, the kind of error reconciliation exists to catch. Rounding both
// sides to "cents" (123 == 123) hides it and declares the line reconciled.
func TestExactMoney_JournalMatch_ThreeDecimalDiscrepancyIsRefused(t *testing.T) {
	s := newStubStore()
	r := exactMoneyRouter(s, fakeGL(t, "1.231").URL, "")
	lineID := ingestLine(t, r, "1.234", "BHD")

	rec := matchByJournal(r, lineID)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bank 1.234 BHD vs ledger 1.231 BHD must NOT reconcile (want 400 ledger_verification_failed), got %d: %s",
			rec.Code, rec.Body.String())
	}
}

// Example B. float64 holds about 15-16 significant digits. Near 10^14 it can't
// tell one cent apart, so 98,765,432,109,876.53 and .54 both become
// 9876543210987654 "cents" and are declared equal. Large-unit currencies
// (IDR, VND, KRW) reach this magnitude at group-treasury scale.
func TestExactMoney_JournalMatch_OneCentApartAtLargeMagnitudeIsRefused(t *testing.T) {
	s := newStubStore()
	r := exactMoneyRouter(s, fakeGL(t, "98765432109876.54").URL, "")
	lineID := ingestLine(t, r, "98765432109876.53", "IDR")

	rec := matchByJournal(r, lineID)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bank ...876.53 vs ledger ...876.54 differ by one cent and must NOT reconcile (want 400), got %d: %s",
			rec.Code, rec.Body.String())
	}
}

// Example C: the same defect on the BNK-04 canonical-transaction path.
func TestExactMoney_CanonicalMatch_ThreeDecimalDiscrepancyIsRefused(t *testing.T) {
	s := newStubStore()
	r := exactMoneyRouter(s, fakeGL(t, "0").URL, fakeBank(t, "1.231", "BHD").URL)
	lineID := ingestLine(t, r, "1.234", "BHD")

	rec := doRawRequest(r, http.MethodPost, "/v1/statement-lines/"+lineID+"/match",
		`{"transaction_id":"tx1"}`, "matcher-1", testTenant)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("line 1.234 BHD vs canonical 1.231 BHD must NOT match (want 400 canonical_verification_failed), got %d: %s",
			rec.Code, rec.Body.String())
	}
}

// Guard: the fix must not swing to the other failure and refuse amounts that
// really are equal. These pass today, and they must still pass after the fix.
func TestExactMoney_JournalMatch_IdenticalExactAmountsReconcile(t *testing.T) {
	for _, tc := range []struct{ amount, currency string }{
		{"1.234", "BHD"},
		{"1000.10", "USD"},
		{"98765432109876.53", "IDR"},
	} {
		t.Run(tc.currency+"_"+tc.amount, func(t *testing.T) {
			s := newStubStore()
			r := exactMoneyRouter(s, fakeGL(t, tc.amount).URL, "")
			lineID := ingestLine(t, r, tc.amount, tc.currency)

			rec := matchByJournal(r, lineID)
			if rec.Code != http.StatusOK {
				t.Fatalf("identical amounts %s %s must reconcile (want 200), got %d: %s",
					tc.amount, tc.currency, rec.Code, rec.Body.String())
			}
		})
	}
}
