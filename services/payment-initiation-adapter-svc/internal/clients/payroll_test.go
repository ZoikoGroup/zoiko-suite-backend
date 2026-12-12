package clients

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
)

func payrollServer(t *testing.T, status int, body string) *PayrollHTTPClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/payroll/wfp/payment-instructions/i-1/fingerprint" || r.Header.Get("X-Tenant-Id") != "t-1" {
			t.Errorf("unexpected request %s tenant %q", r.URL.Path, r.Header.Get("X-Tenant-Id"))
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewPayrollHTTPClient(srv.URL)
}

const payrollSubject = `"subject":{"legal_entity_id":"le-1","payer_account_ref":"acct-1","payee_ref":"payee-1","amount":"2400.4","currency":"GBP","value_date":"2026-12-31"}`

func TestAuthorizedInstructionSubject(t *testing.T) {
	ctx := context.Background()
	got, err := payrollServer(t, 200, `{"state":"SUBMITTED_TO_BANKING","fingerprint":"sha256:x",`+payrollSubject+`}`).AuthorizedInstructionSubject(ctx, "t-1", "i-1", "sha256:x")
	if err != nil {
		t.Fatalf("a matching approved fingerprint must verify: %v", err)
	}
	want := domain.AuthorizedSubject{LegalEntityID: "le-1", PayerAccountRef: "acct-1", PayeeRef: "payee-1", Amount: "2400.4", Currency: "GBP", ExecutionDate: "2026-12-31"}
	if *got != want {
		t.Fatalf("subject = %+v, want %+v", *got, want)
	}
	if _, err := payrollServer(t, 200, `{"state":"APPROVED","fingerprint":"sha256:x",`+payrollSubject+`}`).AuthorizedInstructionSubject(ctx, "t-1", "i-1", "sha256:x"); err != nil {
		t.Fatalf("APPROVED must verify: %v", err)
	}
	for name, c := range map[string]struct {
		status int
		body   string
		want   error
	}{
		"different fingerprint": {200, `{"state":"APPROVED","fingerprint":"sha256:y",` + payrollSubject + `}`, domain.ErrPayrollFingerprintMismatch},
		"not approved":          {200, `{"state":"VALIDATED","fingerprint":""}`, domain.ErrPayrollFingerprintMismatch},
		"empty fingerprint":     {200, `{"state":"APPROVED","fingerprint":""}`, domain.ErrPayrollFingerprintMismatch},
		"superseded":            {200, `{"state":"SUPERSEDED","fingerprint":"sha256:x"}`, domain.ErrPayrollFingerprintMismatch},
		"unknown instruction":   {404, ``, domain.ErrPayrollFingerprintMismatch},
		"server error":          {503, ``, ErrPayrollFingerprintUnavailable},
		"garbage":               {200, `nope`, ErrPayrollFingerprintUnavailable},
		// A payroll-run-svc from before PY-01 sends no subject: it cannot be checked, so it is not a pass.
		"no subject":         {200, `{"state":"APPROVED","fingerprint":"sha256:x"}`, ErrPayrollFingerprintUnavailable},
		"incomplete subject": {200, `{"state":"APPROVED","fingerprint":"sha256:x","subject":{"payee_ref":"p"}}`, ErrPayrollFingerprintUnavailable},
	} {
		_, err := payrollServer(t, c.status, c.body).AuthorizedInstructionSubject(ctx, "t-1", "i-1", "sha256:x")
		if !errors.Is(err, c.want) {
			t.Errorf("%s: want %v, got %v", name, c.want, err)
		}
	}
}
