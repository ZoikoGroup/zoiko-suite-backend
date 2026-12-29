package handler_test

// BR-02b: the handler's part of the balance proof. A bnk03 freeze reads the
// cash account's balance at the statement date (as the freezer) and freezes it
// with the book side; legacy mode reads none; certification refusals from the
// proof get their own codes; the proof can be read before certifying.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/bank-reconciliation-svc/internal/bankpop"
	"zoiko.io/bank-reconciliation-svc/internal/bookpop"
	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
	"zoiko.io/bank-reconciliation-svc/internal/handler"
	svcmiddleware "zoiko.io/bank-reconciliation-svc/internal/middleware"
)

// stubBalance is a book balance source: it records the query and returns bal or err.
type stubBalance struct {
	bal     *domain.BookBalance
	err     error
	queries []bookpop.BalanceQuery
}

func (b *stubBalance) FetchBalance(_ context.Context, q bookpop.BalanceQuery) (*domain.BookBalance, error) {
	b.queries = append(b.queries, q)
	if b.err != nil {
		return nil, b.err
	}
	if b.bal != nil {
		return b.bal, nil
	}
	return &domain.BookBalance{AccountCode: q.CashAccountCode, AsOf: q.AsOf, Balances: map[string]exact.Decimal{}, Watermark: "gl13:n=0", Source: "stub"}, nil
}

var _ bookpop.BalanceSource = (*stubBalance)(nil)

func (s *stubStore) GetBalanceProof(_ context.Context, _, runID string) (*domain.BalanceProof, error) {
	if s.balanceProofErr != nil {
		return nil, s.balanceProofErr
	}
	if s.balanceProof != nil {
		return s.balanceProof, nil
	}
	return &domain.BalanceProof{RunID: runID, Result: domain.BalanceNotEvaluated, OpenReconcilingItemIDs: []string{}}, nil
}

func (s *stubStore) GetCertificateManifest(_ context.Context, _, runID string) (*domain.CertificateManifest, error) {
	if s.manifestErr != nil {
		return nil, s.manifestErr
	}
	return &domain.CertificateManifest{CertificateID: "c-1", RunID: runID, SchemaVersion: 1, ManifestSHA256: strings.Repeat("a", 64), ManifestText: `{"schema_version":1}`}, nil
}

func (s *stubStore) RecordCommandResult(_ context.Context, _ string, c domain.IdempotencyClaim, status int, result any) error {
	body, _ := json.Marshal(result)
	if s.commands == nil {
		s.commands = map[string]*domain.CommandRecord{}
	}
	s.commands[c.Key] = &domain.CommandRecord{RequestHash: c.RequestHash, Status: status, Body: body}
	s.recorded = append(s.recorded, c)
	return nil
}

func (s *stubStore) LookupCommand(_ context.Context, _ string, c domain.IdempotencyClaim) (*domain.CommandRecord, error) {
	if s.onLookup != nil {
		s.onLookup(c)
	}
	if s.commandErr != nil {
		return nil, s.commandErr
	}
	if rec, ok := s.commands[c.Key]; ok {
		return rec, nil
	}
	return nil, nil
}

func (s *stubStore) GetCertificationAttestation(_ context.Context, _, runID string) (*domain.CertificationAttestation, error) {
	if s.manifestErr != nil {
		return nil, s.manifestErr
	}
	return &domain.CertificationAttestation{CertificateID: "c-1", RunID: runID, AttestedBy: "certifier-1", ReviewBasis: "FINGERPRINT_VERIFIED"}, nil
}

func TestGetCertificationAttestation(t *testing.T) {
	s := newStubStore()
	rec := doRequest(routerWithBook(s, &stubBook{}), http.MethodGet, "/v1/reconciliation-runs/run-1/certification-attestation", nil, "viewer-1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "FINGERPRINT_VERIFIED") {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	s.manifestErr = domain.ErrCertificationAttestationNotFound
	if rec := doRequest(routerWithBook(s, &stubBook{}), http.MethodGet, "/v1/reconciliation-runs/run-1/certification-attestation", nil, "viewer-1"); rec.Code != 404 {
		t.Fatalf("a certificate with no attestation is 404, got %d", rec.Code)
	}
}

func TestGetCertificateManifest(t *testing.T) {
	s := newStubStore()
	rec := doRequest(routerWithBook(s, &stubBook{}), http.MethodGet, "/v1/reconciliation-runs/run-1/certificate-manifest", nil, "viewer-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["manifest_text"] != `{"schema_version":1}` || body["run_id"] != "run-1" {
		t.Fatalf("body %s", rec.Body.String())
	}
	for err, want := range map[error]int{domain.ErrCertificateManifestNotFound: 404, domain.ErrCertificateManifestCorrupt: 500, domain.ErrReconciliationBusy: 503} {
		s.manifestErr = err
		if rec := doRequest(routerWithBook(s, &stubBook{}), http.MethodGet, "/v1/reconciliation-runs/run-1/certificate-manifest", nil, "viewer-1"); rec.Code != want {
			t.Fatalf("%v: got %d, want %d: %s", err, rec.Code, want, rec.Body.String())
		}
	}
}

func routerWithBalance(s *stubStore, mode string, bank bankpop.Source, bal bookpop.BalanceSource) chi.Router {
	r := chi.NewRouter()
	r.Use(svcmiddleware.TenantContext())
	h := handler.New(s, &stubAuthZ{}, &stubLedger{}, nil, &stubClose{}, zap.NewNop()).
		WithAccountRegistry(&stubRegistry{}).
		WithBookSource(&stubBook{}).
		WithBankSide(mode, bank)
	if bal != nil {
		h = h.WithBookBalanceSource(bal)
	}
	handler.RegisterRoutes(r, h)
	return r
}

func TestFreezeBNK03_ReadsTheBookBalanceAtTheStatementDate_AsTheFreezer(t *testing.T) {
	s := bnk03Store()
	bal := &stubBalance{bal: &domain.BookBalance{AccountCode: "1000", AsOf: "2024-08-15",
		Balances: map[string]exact.Decimal{"EUR": exact.Must("13775")}, Watermark: "gl13:n=1", Source: "q"}}
	if code := freeze(routerWithBalance(s, domain.BankSourceBNK03, &stubBank{}, bal)); code != http.StatusCreated {
		t.Fatalf("freeze: %d", code)
	}
	if len(bal.queries) != 1 {
		t.Fatalf("balance read %d times, want 1", len(bal.queries))
	}
	q := bal.queries[0]
	if q.TenantID != testTenant || q.PrincipalID != "freezer-1" || q.LegalEntityID != "e1" ||
		q.CashAccountCode != "1000" || q.AsOf != "2024-08-15" {
		t.Fatalf("balance query %+v: the run's cash account at its statement date, read as the freezer", q)
	}
	if s.frozenBook == nil || s.frozenBook.Balance != bal.bal {
		t.Fatal("the balance read must be frozen with the book side")
	}
}

func TestFreezeBNK03_BookBalanceProblems_FailClosed(t *testing.T) {
	cases := map[string]struct {
		bal  bookpop.BalanceSource
		want int
	}{
		"no balance source configured": {nil, http.StatusServiceUnavailable},
		"ledger unavailable":           {&stubBalance{err: domain.ErrBookSourceUnavailable}, http.StatusServiceUnavailable},
		"ledger inconsistent":          {&stubBalance{err: domain.ErrBookSourceInconsistent}, http.StatusBadGateway},
		"freezer not allowed":          {&stubBalance{err: domain.ErrBookSourceForbidden}, http.StatusForbidden},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			s := bnk03Store()
			if code := freeze(routerWithBalance(s, domain.BankSourceBNK03, &stubBank{}, c.bal)); code != c.want {
				t.Fatalf("got %d, want %d", code, c.want)
			}
			if s.freezeCalls != 0 {
				t.Fatal("nothing may be frozen without the book balance")
			}
		})
	}
}

// Legacy mode has no statement balances to compare: the balance is not read
// and the book side is frozen without one.
func TestFreezeLegacy_DoesNotReadTheBookBalance(t *testing.T) {
	s := bnk03Store()
	bal := &stubBalance{}
	if code := freeze(routerWithBalance(s, domain.BankSourceLegacy, &stubBank{}, bal)); code != http.StatusCreated {
		t.Fatalf("freeze: %d", code)
	}
	if len(bal.queries) != 0 || s.frozenBook == nil || s.frozenBook.Balance != nil {
		t.Fatal("legacy mode must not read or freeze a book balance")
	}
}

func TestCertify_BalanceProofRefusals(t *testing.T) {
	for err, code := range map[error]string{
		domain.ErrBalanceUnexplainedDifference: "balance_unexplained_difference",
		domain.ErrBalanceNotProven:             "balance_not_proven",
	} {
		s := newStubStore()
		pop := "pop-1"
		s.runPopulationID = &pop
		s.certifyRunErr = err
		rec := doRequest(routerWithBook(s, &stubBook{}), http.MethodPost, "/v1/reconciliation-runs/run-1/certify", nil, "certifier-1")
		var body struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != http.StatusUnprocessableEntity || body.Error != code {
			t.Fatalf("%v: got %d %s, want 422 %s", err, rec.Code, rec.Body.String(), code)
		}
	}
}

func TestGetBalanceProof(t *testing.T) {
	s := newStubStore()
	diff := exact.Must("-5000")
	s.balanceProof = &domain.BalanceProof{RunID: "run-1", Result: domain.BalanceFail, Reason: domain.BalanceReasonUnexplainedDifference,
		Currency: "EUR", UnexplainedDifference: &diff, OpenReconcilingItemIDs: []string{}}
	rec := doRequest(routerWithBook(s, &stubBook{}), http.MethodGet, "/v1/reconciliation-runs/run-1/balance-proof", nil, "viewer-1")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	var body map[string]json.RawMessage
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	// Money is a JSON number with its exact text, never a float or a string.
	if string(body["result"]) != `"FAIL"` || string(body["unexplained_difference"]) != "-5000" || string(body["currency"]) != `"EUR"` {
		t.Fatalf("body %s", rec.Body.String())
	}

	s.balanceProofErr = domain.ErrRunNotFound
	if rec := doRequest(routerWithBook(s, &stubBook{}), http.MethodGet, "/v1/reconciliation-runs/run-1/balance-proof", nil, "viewer-1"); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown run: got %d", rec.Code)
	}
}
