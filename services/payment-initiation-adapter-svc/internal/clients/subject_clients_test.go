package clients

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
)

// ── AP-10 + AP-09 ───────────────────────────────────────────────────────────

type apFixture struct {
	authStatus, authFP, authLE, proposalID string
	proposalStatus, proposalLE, liveFP     string
	items                                  string
	authCode, proposalCode, fpCode         int
}

func goodAP() apFixture {
	return apFixture{
		authStatus: "CONSUMED", authFP: "sha256:p", authLE: "le-1", proposalID: "prop-1",
		proposalStatus: "FROZEN", proposalLE: "le-1", liveFP: "sha256:p",
		items: `[{"PayeeRef":"payee-1","NetAmount":1000.10,"Currency":"GBP","IsActive":true},
		         {"PayeeRef":"payee-1","NetAmount":250.30,"Currency":"GBP","IsActive":true},
		         {"PayeeRef":"payee-1","NetAmount":999,"Currency":"GBP","IsActive":false},
		         {"PayeeRef":"payee-2","NetAmount":5,"Currency":"GBP","IsActive":true}]`,
		authCode: 200, proposalCode: 200, fpCode: 200,
	}
}

func apClient(t *testing.T, f apFixture) *AuthorizationHTTPClient {
	t.Helper()
	ap10 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ap10/authorizations/auth-1" || r.Header.Get("X-Tenant-Id") != "t-1" {
			t.Errorf("unexpected AP-10 request %s tenant %q", r.URL.Path, r.Header.Get("X-Tenant-Id"))
		}
		w.WriteHeader(f.authCode)
		_, _ = w.Write([]byte(`{"authorization":{"AuthorizationID":"auth-1","LegalEntityID":"` + f.authLE + `","ProposalID":"` + f.proposalID +
			`","Status":"` + f.authStatus + `","ProposalFingerprint":"` + f.authFP + `","Currency":"GBP"}}`))
	}))
	t.Cleanup(ap10.Close)
	ap09 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Tenant-Id") != "t-1" || r.Header.Get("X-Principal-Id") != "p-1" {
			t.Errorf("AP-09 call without tenant/principal")
		}
		switch r.URL.Path {
		case "/ap09/proposals/prop-1":
			w.WriteHeader(f.proposalCode)
			_, _ = w.Write([]byte(`{"proposal":{"ProposalID":"prop-1","LegalEntityID":"` + f.proposalLE + `","PayingBankAccountRef":"acct-1",
				"Currency":"GBP","PaymentDate":"2026-12-31T00:00:00Z","Status":"` + f.proposalStatus + `"},"items":` + f.items + `}`))
		case "/ap09/proposals/prop-1/fingerprint":
			w.WriteHeader(f.fpCode)
			_, _ = w.Write([]byte(`{"status":"FROZEN","fingerprint":"` + f.liveFP + `"}`))
		default:
			t.Errorf("unexpected AP-09 path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(ap09.Close)
	return NewAuthorizationHTTPClient(ap10.URL, ap09.URL)
}

func TestAuthorizedSubject_AP(t *testing.T) {
	ctx := context.Background()
	got, err := apClient(t, goodAP()).AuthorizedSubject(ctx, "t-1", "p-1", "auth-1", "sha256:p", "payee-1")
	if err != nil {
		t.Fatalf("a live authorization of a frozen proposal must verify: %v", err)
	}
	// The payee's ACTIVE items only, summed exactly (1000.10 + 250.30, never via float64).
	want := domain.AuthorizedSubject{LegalEntityID: "le-1", PayerAccountRef: "acct-1", PayeeRef: "payee-1", Amount: "1250.4", Currency: "GBP", ExecutionDate: "2026-12-31"}
	if *got != want {
		t.Fatalf("subject = %+v, want %+v", *got, want)
	}
	approved := goodAP()
	approved.authStatus = "APPROVED"
	if _, err := apClient(t, approved).AuthorizedSubject(ctx, "t-1", "p-1", "auth-1", "sha256:p", "payee-1"); err != nil {
		t.Fatalf("APPROVED must verify too: %v", err)
	}

	for name, c := range map[string]struct {
		mutate func(*apFixture)
		fp     string
		payee  string
		want   error
	}{
		"caller fingerprint differs":      {nil, "sha256:other", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
		"authorization revoked":           {func(f *apFixture) { f.authStatus = "REVOKED" }, "sha256:p", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
		"authorization invalidated":       {func(f *apFixture) { f.authStatus = "INVALIDATED" }, "sha256:p", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
		"authorization unknown":           {func(f *apFixture) { f.authCode = 404 }, "sha256:p", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
		"no proposal id":                  {func(f *apFixture) { f.proposalID = "" }, "sha256:p", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
		"proposal changed since approval": {func(f *apFixture) { f.liveFP = "sha256:changed" }, "sha256:p", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
		"proposal not frozen":             {func(f *apFixture) { f.proposalStatus = "CANCELLED" }, "sha256:p", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
		"proposal of another entity":      {func(f *apFixture) { f.proposalLE = "le-2" }, "sha256:p", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
		"payee not in the proposal":       {nil, "sha256:p", "payee-9", domain.ErrAuthorizedSubjectMismatch},
		"payee only on inactive items": {func(f *apFixture) {
			f.items = `[{"PayeeRef":"payee-1","NetAmount":5,"Currency":"GBP","IsActive":false}]`
		}, "sha256:p", "payee-1", domain.ErrAuthorizedSubjectMismatch},
		"payee item in another currency": {func(f *apFixture) {
			f.items = `[{"PayeeRef":"payee-1","NetAmount":5,"Currency":"EUR","IsActive":true}]`
		}, "sha256:p", "payee-1", domain.ErrAuthorizedSubjectMismatch},
		"payee item not positive": {func(f *apFixture) {
			f.items = `[{"PayeeRef":"payee-1","NetAmount":0,"Currency":"GBP","IsActive":true}]`
		}, "sha256:p", "payee-1", domain.ErrAuthorizedSubjectMismatch},
		"payment-authorization-svc down":     {func(f *apFixture) { f.authCode = 503 }, "sha256:p", "payee-1", domain.ErrAuthorizationServiceUnavailable},
		"payment-proposal-svc down":          {func(f *apFixture) { f.proposalCode = 500 }, "sha256:p", "payee-1", ErrProposalServiceUnavailable},
		"proposal fingerprint endpoint down": {func(f *apFixture) { f.fpCode = 502 }, "sha256:p", "payee-1", ErrProposalServiceUnavailable},
		"proposal vanished":                  {func(f *apFixture) { f.proposalCode = 404 }, "sha256:p", "payee-1", domain.ErrAuthorizationFingerprintMismatch},
	} {
		f := goodAP()
		if c.mutate != nil {
			c.mutate(&f)
		}
		_, err := apClient(t, f).AuthorizedSubject(ctx, "t-1", "p-1", "auth-1", c.fp, c.payee)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: want %v, got %v", name, c.want, err)
		}
	}
}

// ── treasury ────────────────────────────────────────────────────────────────

func treasuryServer(t *testing.T, status int, body string) *TreasuryHTTPClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewTreasuryHTTPClient(srv.URL)
}

func TestAuthorizedTransferSubject(t *testing.T) {
	ctx := context.Background()
	full := `{"transfer_id":"tr-1","status":"APPROVED","fingerprint":"sha256:x","source_bank_account_id":"src","target_bank_account_id":"tgt","amount":"250.5","currency_code":"USD","is_cross_entity":false}`
	got, err := treasuryServer(t, 200, full).AuthorizedTransferSubject(ctx, "t-1", "tr-1", "sha256:x")
	if err != nil {
		t.Fatal(err)
	}
	if want := (domain.AuthorizedSubject{PayerAccountRef: "src", PayeeRef: "tgt", Amount: "250.5", Currency: "USD"}); *got != want {
		t.Fatalf("subject = %+v, want %+v", *got, want)
	}
	for name, c := range map[string]struct {
		status int
		body   string
		want   error
	}{
		"different fingerprint": {200, strings.Replace(full, "sha256:x", "sha256:y", 1), domain.ErrTreasuryFingerprintMismatch},
		"already submitted":     {200, strings.Replace(full, "APPROVED", "SUBMITTED", 1), domain.ErrTreasuryFingerprintMismatch},
		"pre-PY-01 treasury":    {200, `{"transfer_id":"tr-1","status":"APPROVED","fingerprint":"sha256:x"}`, ErrTransferFingerprintUnavailable},
		"server error":          {500, ``, ErrTransferFingerprintUnavailable},
		"garbage":               {200, `nope`, ErrTransferFingerprintUnavailable},
	} {
		if _, err := treasuryServer(t, c.status, c.body).AuthorizedTransferSubject(ctx, "t-1", "tr-1", "sha256:x"); !errors.Is(err, c.want) {
			t.Errorf("%s: want %v, got %v", name, c.want, err)
		}
	}
}

// Treasury TR-15: the transfer's approved value date binds the execution
// date; a transfer from before TR-15 has none and is not date-bound; an
// unreadable date is an unavailable answer, not "no date".
func TestAuthorizedTransferSubject_ValueDate(t *testing.T) {
	ctx := context.Background()
	base := `{"transfer_id":"tr-1","status":"APPROVED","fingerprint":"sha256:x","source_bank_account_id":"src","target_bank_account_id":"tgt","amount":"250.5","currency_code":"USD","is_cross_entity":false`
	got, err := treasuryServer(t, 200, base+`,"value_date":"2099-12-31","purpose":"payroll funding"}`).AuthorizedTransferSubject(ctx, "t-1", "tr-1", "sha256:x")
	if err != nil {
		t.Fatal(err)
	}
	if got.ExecutionDate != "2099-12-31" {
		t.Fatalf("execution date = %q, want the approved value date 2099-12-31", got.ExecutionDate)
	}
	got, err = treasuryServer(t, 200, base+`,"value_date":"","purpose":""}`).AuthorizedTransferSubject(ctx, "t-1", "tr-1", "sha256:x")
	if err != nil || got.ExecutionDate != "" {
		t.Fatalf("a transfer without a value date: %+v, %v; want no date bound", got, err)
	}
	for _, bad := range []string{"31/12/2099", "2099-13-01", "2099-12-31T00:00:00Z", " 2099-12-31"} {
		if _, err := treasuryServer(t, 200, base+`,"value_date":"`+bad+`"}`).AuthorizedTransferSubject(ctx, "t-1", "tr-1", "sha256:x"); !errors.Is(err, ErrTransferFingerprintUnavailable) {
			t.Errorf("value_date %q: want unavailable, got %v", bad, err)
		}
	}
}

func TestVerifyPayerAccount_LegalEntity(t *testing.T) {
	ctx := context.Background()
	body := `{"bank_account_id":"acct-1","tenant_id":"t-1","legal_entity_id":"le-1","account_status":"ACTIVE","is_ownership_verified":true}`
	if err := treasuryServer(t, 200, body).VerifyPayerAccount(ctx, "t-1", "le-1", "acct-1", "p", "c"); err != nil {
		t.Fatalf("the entity's own active verified account must pass: %v", err)
	}
	if err := treasuryServer(t, 200, body).VerifyPayerAccount(ctx, "t-1", "le-2", "acct-1", "p", "c"); !errors.Is(err, ErrPayerAccountNotEligible) {
		t.Fatalf("another legal entity's account must be refused, got %v", err)
	}
	noLE := strings.Replace(body, `"legal_entity_id":"le-1",`, "", 1)
	if err := treasuryServer(t, 200, noLE).VerifyPayerAccount(ctx, "t-1", "le-1", "acct-1", "p", "c"); !errors.Is(err, ErrPayerAccountNotEligible) {
		t.Fatalf("an account with no legal entity cannot be shown to be this entity's, got %v", err)
	}
}

// ── AR-10 refunds ───────────────────────────────────────────────────────────

func receivablesServer(t *testing.T, status int, body string) *ReceivablesHTTPClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/ar10/getRefundPaymentSubject" || r.URL.Query().Get("refund_id") != "rf-1" ||
			r.Header.Get("X-Tenant-Id") != "t-1" || r.Header.Get("X-Principal-Id") != "p-1" {
			t.Errorf("unexpected AR request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewReceivablesHTTPClient(srv.URL)
}

func TestAuthorizedRefundSubject(t *testing.T) {
	ctx := context.Background()
	full := `{"refund_id":"rf-1","state":"SUBMITTED","approved_hash":"h-1","subject":{"legal_entity_id":"le-1","payer_account_ref":"acct-1","payee_ref":"dest-1","amount":"42.5","currency":"GBP"}}`
	got, err := receivablesServer(t, 200, full).AuthorizedRefundSubject(ctx, "t-1", "p-1", "rf-1", "h-1")
	if err != nil {
		t.Fatal(err)
	}
	if want := (domain.AuthorizedSubject{LegalEntityID: "le-1", PayerAccountRef: "acct-1", PayeeRef: "dest-1", Amount: "42.5", Currency: "GBP"}); *got != want {
		t.Fatalf("subject = %+v, want %+v", *got, want)
	}
	if _, err := receivablesServer(t, 200, strings.Replace(full, "SUBMITTED", "UNKNOWN", 1)).AuthorizedRefundSubject(ctx, "t-1", "p-1", "rf-1", "h-1"); err != nil {
		t.Fatalf("reconciliation re-prepares from UNKNOWN: %v", err)
	}
	for name, c := range map[string]struct {
		status int
		body   string
		want   error
	}{
		"different hash":        {200, strings.Replace(full, `"approved_hash":"h-1"`, `"approved_hash":"h-2"`, 1), domain.ErrRefundFingerprintMismatch},
		"no longer approved":    {200, strings.Replace(full, `"approved_hash":"h-1"`, `"approved_hash":""`, 1), domain.ErrRefundFingerprintMismatch},
		"only approved":         {200, strings.Replace(full, "SUBMITTED", "APPROVED", 1), domain.ErrRefundFingerprintMismatch},
		"settled":               {200, strings.Replace(full, "SUBMITTED", "SETTLED", 1), domain.ErrRefundFingerprintMismatch},
		"other refund answered": {200, strings.Replace(full, `"refund_id":"rf-1"`, `"refund_id":"rf-2"`, 1), domain.ErrRefundFingerprintMismatch},
		"no subject":            {200, `{"refund_id":"rf-1","state":"SUBMITTED","approved_hash":"h-1"}`, domain.ErrRefundFingerprintMismatch},
		"incomplete subject":    {200, `{"refund_id":"rf-1","state":"SUBMITTED","approved_hash":"h-1","subject":{"payee_ref":"d"}}`, ErrRefundSubjectUnavailable},
		"unknown refund":        {404, ``, domain.ErrRefundFingerprintMismatch},
		"bad refund id":         {400, ``, domain.ErrRefundFingerprintMismatch},
		"server error":          {503, ``, ErrRefundSubjectUnavailable},
		"garbage":               {200, `nope`, ErrRefundSubjectUnavailable},
	} {
		if _, err := receivablesServer(t, c.status, c.body).AuthorizedRefundSubject(ctx, "t-1", "p-1", "rf-1", "h-1"); !errors.Is(err, c.want) {
			t.Errorf("%s: want %v, got %v", name, c.want, err)
		}
	}
}
