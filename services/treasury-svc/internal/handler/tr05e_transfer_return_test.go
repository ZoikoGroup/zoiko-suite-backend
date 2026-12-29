package handler_test

// Tracker TR-05e (CTO directive T10): the HTTP side of a COMPLETED transfer's returns. The rules themselves (one
// return per payment, two people, no negative residual, immutable report) are the store's and the database's; see
// internal/store/tr05e_transfer_return_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	"zoiko.io/treasury-svc/internal/handler"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// returnStub records what each return command was asked and answers err, or a return built from the request.
type returnStub struct {
	err      error
	evidence []domain.RecordReturnEvidenceParams
	verify   []domain.VerifyReturnParams
	dispute  []domain.DisputeReturnParams
	listed   []string
}

func (m *mockStore) ListTransferReturns(_ context.Context, tenantID, transferID string) (*domain.TransferReturns, error) {
	m.ret.listed = append(m.ret.listed, tenantID+"|"+transferID)
	if m.ret.err != nil {
		return nil, m.ret.err
	}
	t := m.transfers[transferID]
	settled := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	v := "checker-9"
	return domain.SummarizeTransferReturns(t, []domain.TransferReturn{
		{ReturnID: "ret-1", TransferID: transferID, Status: domain.ReturnVerified, ReturnedAmount: "40", CurrencyCode: t.CurrencyCode, VerifiedBy: &v, ReportedAt: settled},
		{ReturnID: "ret-2", TransferID: transferID, Status: domain.ReturnReported, ReportedAt: settled},
	})
}

func (m *mockStore) RecordReturnEvidence(_ context.Context, p domain.RecordReturnEvidenceParams) (*domain.TransferReturn, error) {
	m.ret.evidence = append(m.ret.evidence, p)
	if m.ret.err != nil {
		return nil, m.ret.err
	}
	return &domain.TransferReturn{ReturnID: p.ReturnID, TransferID: p.TransferID, Status: domain.ReturnReported, ReturnedAmount: p.ReturnedAmount,
		CurrencyCode: p.CurrencyCode, ValueDate: p.ValueDate, EvidenceRef: p.EvidenceRef, Reason: p.Reason, EvidenceVersion: 1, EvidenceRecordedBy: p.ActorPrincipalID}, nil
}

func (m *mockStore) VerifyTransferReturn(_ context.Context, p domain.VerifyReturnParams) (*domain.TransferReturn, error) {
	m.ret.verify = append(m.ret.verify, p)
	if m.ret.err != nil {
		return nil, m.ret.err
	}
	return &domain.TransferReturn{ReturnID: p.ReturnID, TransferID: p.TransferID, Status: domain.ReturnVerified, EvidenceVersion: p.EvidenceVersion, VerifiedBy: &p.ActorPrincipalID}, nil
}

func (m *mockStore) DisputeTransferReturn(_ context.Context, p domain.DisputeReturnParams) (*domain.TransferReturn, error) {
	m.ret.dispute = append(m.ret.dispute, p)
	if m.ret.err != nil {
		return nil, m.ret.err
	}
	return &domain.TransferReturn{ReturnID: p.ReturnID, TransferID: p.TransferID, Status: domain.ReturnDisputed, DisputeReason: p.Reason, DisputedBy: &p.ActorPrincipalID}, nil
}

// tr05eSetup is a COMPLETED 100.00 USD transfer between two accounts of one entity.
func tr05eSetup(t *testing.T, allowed bool) (*mockStore, *mockAuthz, http.Handler) {
	t.Helper()
	s := newMockStore()
	for _, id := range []string{"src", "tgt"} {
		s.bankAccounts[id] = &domain.BankAccount{BankAccountID: id, TenantID: "tenant-abc", LegalEntityID: "ent-1", CurrencyCode: "USD", AccountStatus: domain.BankAccountActive}
	}
	settled := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	s.transfers["tr-1"] = &domain.TreasuryTransfer{TransferID: "tr-1", TenantID: "tenant-abc", SourceBankAccountID: "src", TargetBankAccountID: "tgt",
		Amount: "100", CurrencyCode: "USD", Status: domain.TransferCompleted, SettledAt: &settled, SettlementPaymentID: "pay-1"}
	az := &mockAuthz{allowed: allowed}
	return s, az, tr08RouterWithAuthz(s, az)
}

func TestTR05e_ReturnsShowOriginalCompletionAndNetPosition(t *testing.T) {
	s, az, r := tr05eSetup(t, true)
	rr := doTransferJSONRequest(t, r, http.MethodGet, "/v1/treasury/transfers/tr-1/returns", nil, "viewer-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rr.Code, rr.Body.String())
	}
	var got domain.TransferReturns
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.OriginalStatus != domain.TransferCompleted || got.OriginalAmount != "100" || got.VerifiedReturnedAmount != "40" ||
		got.NetEconomicAmount != "60" || got.UnverifiedReturns != 1 || len(got.Returns) != 2 || got.SettlementPaymentID != "pay-1" {
		t.Fatalf("returns %+v", got)
	}
	if az.lastAction != "TREASURY_POSITIONS_VIEW" || fmt.Sprint(s.ret.listed) != "[tenant-abc|tr-1]" {
		t.Fatalf("action %q listed %v", az.lastAction, s.ret.listed)
	}
}

func TestTR05e_EvidenceIsRecordedUnderTheResolvePermission(t *testing.T) {
	s, az, r := tr05eSetup(t, true)
	body := map[string]any{"returned_amount": json.Number("40.00"), "currency_code": "usd", "value_date": "2026-12-19", "evidence_ref": "stmt-line-7", "reason": "beneficiary account closed"}
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/evidence", body, "ops-1")
	if rr.Code != http.StatusOK {
		t.Fatalf("evidence: %d %s", rr.Code, rr.Body.String())
	}
	p := s.ret.evidence[0]
	if az.lastAction != "TREASURY_TRANSFER_RESOLVE" || p.TenantID != "tenant-abc" || p.TransferID != "tr-1" || p.ReturnID != "ret-2" ||
		p.ReturnedAmount != "40" || p.CurrencyCode != "usd" || p.ValueDate != "2026-12-19" || p.EvidenceRef != "stmt-line-7" ||
		p.Reason != "beneficiary account closed" || p.ActorPrincipalID != "ops-1" {
		t.Fatalf("action %q params %+v", az.lastAction, p)
	}
}

func TestTR05e_EvidenceRequestsAreChecked(t *testing.T) {
	for name, tc := range map[string]struct {
		body any
		code int
		err  string
	}{
		"not json":            {"{", http.StatusBadRequest, "invalid_json"},
		"no amount":           {map[string]any{"currency_code": "USD"}, http.StatusBadRequest, "invalid_amount"},
		"zero":                {map[string]any{"returned_amount": 0, "currency_code": "USD"}, http.StatusBadRequest, "invalid_amount"},
		"negative":            {map[string]any{"returned_amount": -5, "currency_code": "USD"}, http.StatusBadRequest, "invalid_amount"},
		"beyond the currency": {map[string]any{"returned_amount": json.Number("1.005"), "currency_code": "USD"}, http.StatusBadRequest, "invalid_amount"},
		"beyond the column":   {map[string]any{"returned_amount": json.Number("1.00001"), "currency_code": "USD"}, http.StatusBadRequest, "invalid_amount"},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, r := tr05eSetup(t, true)
			var rr *httptest.ResponseRecorder
			if raw, ok := tc.body.(string); ok {
				rr = doRawJSON(t, r, "/v1/treasury/transfers/tr-1/returns/ret-2/evidence", raw)
			} else {
				rr = doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/evidence", tc.body, "ops-1")
			}
			resp := rr.Result()
			var e struct {
				Error string `json:"error"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&e)
			if resp.StatusCode != tc.code || e.Error != tc.err || len(s.ret.evidence) != 0 {
				t.Fatalf("got %d %s (store asked %d times), want %d %s", resp.StatusCode, e.Error, len(s.ret.evidence), tc.code, tc.err)
			}
		})
	}
}

func TestTR05e_VerifyNamesTheEvidenceReviewed(t *testing.T) {
	s, az, r := tr05eSetup(t, true)
	if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/verify", map[string]any{}, "checker-9"); rr.Code != http.StatusBadRequest || len(s.ret.verify) != 0 {
		t.Fatalf("verify without a version: %d %s", rr.Code, rr.Body.String())
	}
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/verify", map[string]any{"evidence_version": 3}, "checker-9")
	if rr.Code != http.StatusOK || az.lastAction != "TREASURY_TRANSFER_RESOLVE" {
		t.Fatalf("verify: %d %s action %q", rr.Code, rr.Body.String(), az.lastAction)
	}
	if p := s.ret.verify[0]; p.EvidenceVersion != 3 || p.ActorPrincipalID != "checker-9" || p.ReturnID != "ret-2" || p.TransferID != "tr-1" || p.TenantID != "tenant-abc" {
		t.Fatalf("verify params %+v", p)
	}
}

func TestTR05e_DisputeNeedsAReason(t *testing.T) {
	s, _, r := tr05eSetup(t, true)
	for _, body := range []any{map[string]any{}, map[string]any{"reason": "   "}, map[string]any{"reason": strings.Repeat("x", 1001)}} {
		if rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/dispute", body, "ops-1"); rr.Code != http.StatusBadRequest {
			t.Fatalf("dispute %v: %d", body, rr.Code)
		}
	}
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/dispute", map[string]any{"reason": "  statement shows no return  "}, "ops-1")
	if rr.Code != http.StatusOK || len(s.ret.dispute) != 1 || s.ret.dispute[0].Reason != "statement shows no return" {
		t.Fatalf("dispute: %d %+v", rr.Code, s.ret.dispute)
	}
}

// Without the permission, nothing is read or recorded.
func TestTR05e_PermissionIsRequired(t *testing.T) {
	s, _, r := tr05eSetup(t, false)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/treasury/transfers/tr-1/returns"},
		{http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/evidence"},
		{http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/verify"},
		{http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/dispute"},
	} {
		body := map[string]any{"returned_amount": 1, "currency_code": "USD", "evidence_version": 1, "reason": "r"}
		if rr := doTransferJSONRequest(t, r, c.method, c.path, body, "ops-1"); rr.Code != http.StatusForbidden {
			t.Fatalf("%s %s: %d, want 403", c.method, c.path, rr.Code)
		}
	}
	if len(s.ret.listed)+len(s.ret.evidence)+len(s.ret.verify)+len(s.ret.dispute) != 0 {
		t.Fatalf("the store was asked: %+v", s.ret)
	}
}

// Each refusal from the store is its own answer.
func TestTR05e_StoreRefusalsAreMapped(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		want string
	}{
		{domain.ErrTransferReturnNotFound, http.StatusNotFound, "transfer_return_not_found"},
		{domain.ErrTransferNotFound, http.StatusNotFound, "transfer_not_found"},
		{fmt.Errorf("%w: x", domain.ErrInvalidReturnTransition), http.StatusConflict, "invalid_transition"},
		{domain.ErrReturnSelfVerification, http.StatusForbidden, "self_verification_forbidden"},
		{domain.ErrReturnEvidenceChanged, http.StatusConflict, "evidence_changed"},
		{domain.ErrReturnExceedsTransfer, http.StatusUnprocessableEntity, "return_exceeds_transfer"},
		{domain.ErrReturnCurrencyMismatch, http.StatusUnprocessableEntity, "return_currency_mismatch"},
		{domain.ErrInvalidReturnEvidence, http.StatusBadRequest, "invalid_return_evidence"},
		{errors.New("db down"), http.StatusServiceUnavailable, "store_error"},
	} {
		s, _, r := tr05eSetup(t, true)
		s.ret.err = tc.err
		rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/tr-1/returns/ret-2/verify", map[string]any{"evidence_version": 1}, "checker-9")
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &e)
		if rr.Code != tc.code || e.Error != tc.want {
			t.Errorf("%v: %d %s, want %d %s", tc.err, rr.Code, e.Error, tc.code, tc.want)
		}
	}
}

// A transfer of another tenant, or none, is not found before any return is touched.
func TestTR05e_UnknownTransfer(t *testing.T) {
	s, _, r := tr05eSetup(t, true)
	rr := doTransferJSONRequest(t, r, http.MethodPost, "/v1/treasury/transfers/nope/returns/ret-2/verify", map[string]any{"evidence_version": 1}, "checker-9")
	if rr.Code != http.StatusNotFound || len(s.ret.verify) != 0 {
		t.Fatalf("unknown transfer: %d", rr.Code)
	}
}

func tr08RouterWithAuthz(s *mockStore, az *mockAuthz) http.Handler {
	h := newTestHandler(s, az, &mockClients{}, &mockTransferClients{}, nil, zap.NewNop(), realISOMinorUnits())
	r := chi.NewRouter()
	handler.RegisterRoutes(r, h)
	return r
}

func doRawJSON(t *testing.T, r http.Handler, path, raw string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(raw))
	req.Header.Set("X-Tenant-Id", "tenant-abc")
	req.Header.Set("X-Principal-Id", "ops-1")
	req = req.WithContext(svcmiddleware.WithTenant(req.Context(), "tenant-abc"))
	rr := httptest.NewRecorder()
	r.ServeHTTP(rr, req)
	return rr
}
