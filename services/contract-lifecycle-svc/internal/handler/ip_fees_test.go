package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

type fakeFeeStore struct {
	store.IPFeeStore
	added  *domain.AddIPFeeRequest
	paid   *domain.PayIPFeeRequest
	payErr error
	status string
	entity string
}

func (f *fakeFeeStore) AddIPFee(_ context.Context, id string, r domain.AddIPFeeRequest, _ string, _ store.Audit) (*domain.IPFee, error) {
	f.added = &r
	return &domain.IPFee{FeeID: "ipf-1", AssetID: id, Amount: r.Amount}, nil
}
func (f *fakeFeeStore) PayIPFee(_ context.Context, _, _ string, r domain.PayIPFeeRequest, _ string, _ store.Audit) (*domain.IPFee, error) {
	f.paid = &r
	return &domain.IPFee{FeeID: "ipf-1", Status: "PAID"}, f.payErr
}
func (f *fakeFeeStore) ListRegisterFees(_ context.Context, entity, status, _ string) ([]domain.IPFee, error) {
	f.entity, f.status = entity, status
	return []domain.IPFee{{Status: "DUE", Amount: "10.00", Currency: "GBP"}, {Status: "DUE", Amount: "2.50", Currency: "GBP"}}, nil
}

func feeRig(fs *fakeFeeStore, az *stubAuthzClient) http.Handler {
	logger := zap.NewNop()
	if az == nil {
		az = &stubAuthzClient{}
	}
	r := chi.NewRouter()
	ip := NewIPHandler(New(newStubStore(), az, &stubGovernanceLogClient{}, logger), &fakeIPStore{asset: &domain.IPAsset{AssetID: "ipa-1", LegalEntityID: "le-1", Status: domain.IPRegistered}})
	ip.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterIPRoutes(r, ip)
	RegisterIPFeeRoutes(r, NewIPFeeHandler(ip, fs))
	return r
}

func TestIPFees_AddNormalisesAndNeedsTheUpdateAction(t *testing.T) {
	fs := &fakeFeeStore{}
	body := map[string]string{"fee_type": "RENEWAL", "description": "Year 10", "amount": "450", "currency": "gbp", "due_date": "2027-01-31"}
	if w := call(feeRig(fs, nil), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/fees", body); w.Code != http.StatusCreated || fs.added == nil || fs.added.Amount != "450.00" || fs.added.Currency != "GBP" {
		t.Fatalf("status %d added %+v: %s", w.Code, fs.added, w.Body)
	}
	body["amount"] = "-1"
	if w := call(feeRig(&fakeFeeStore{}, nil), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/fees", body); w.Code != http.StatusBadRequest {
		t.Errorf("a negative amount: %d, want 400", w.Code)
	}
	body["amount"] = "10"
	fs2 := &fakeFeeStore{}
	if w := call(feeRig(fs2, &stubAuthzClient{deny: true}), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/fees", body); w.Code != http.StatusForbidden || fs2.added != nil {
		t.Errorf("denied: %d added %v, want 403 and nothing stored", w.Code, fs2.added)
	}
}

func TestIPFees_PayNeedsAReferenceAndMapsASettledFee(t *testing.T) {
	fs := &fakeFeeStore{}
	if w := call(feeRig(fs, nil), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/fees/ipf-1/pay", map[string]string{}); w.Code != http.StatusBadRequest || fs.paid != nil {
		t.Fatalf("no reference: %d paid %v, want 400 and nothing recorded", w.Code, fs.paid)
	}
	if w := call(feeRig(fs, nil), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/fees/ipf-1/pay", map[string]string{"payment_ref": "rcpt-9"}); w.Code != http.StatusOK || fs.paid.PaidOn != "2026-06-01" {
		t.Fatalf("pay: %d %+v", w.Code, fs.paid)
	}
	settled := &fakeFeeStore{payErr: domain.ErrIPFeeSettled}
	if w := call(feeRig(settled, nil), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/fees/ipf-1/pay", map[string]string{"payment_ref": "r"}); w.Code != http.StatusConflict {
		t.Errorf("already settled: %d, want 409", w.Code)
	}
	missing := &fakeFeeStore{payErr: domain.ErrIPFeeNotFound}
	if w := call(feeRig(missing, nil), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/fees/nope/pay", map[string]string{"payment_ref": "r"}); w.Code != http.StatusNotFound {
		t.Errorf("unknown fee: %d, want 404", w.Code)
	}
}

func TestIPFees_RegisterListTotalsPerCurrencyAndValidatesStatus(t *testing.T) {
	fs := &fakeFeeStore{}
	w := call(feeRig(fs, nil), "ip", http.MethodGet, "/v1/ip-fees?legal_entity_id=le-1&status=OVERDUE", nil)
	if w.Code != http.StatusOK || fs.status != "OVERDUE" || fs.entity != "le-1" {
		t.Fatalf("status %d filter %q/%q: %s", w.Code, fs.entity, fs.status, w.Body)
	}
	if got := w.Body.String(); !strings.Contains(got, `"GBP":"12.50"`) {
		t.Errorf("outstanding total missing or wrong: %s", got)
	}
	if w := call(feeRig(fs, nil), "ip", http.MethodGet, "/v1/ip-fees?legal_entity_id=le-1&status=BOGUS", nil); w.Code != http.StatusBadRequest {
		t.Errorf("unknown status: %d, want 400", w.Code)
	}
	if w := call(feeRig(fs, nil), "ip", http.MethodGet, "/v1/ip-fees", nil); w.Code != http.StatusBadRequest {
		t.Errorf("missing entity: %d, want 400", w.Code)
	}
	if w := call(feeRig(fs, &stubAuthzClient{deny: true}), "ip", http.MethodGet, "/v1/ip-fees?legal_entity_id=le-1", nil); w.Code != http.StatusForbidden {
		t.Errorf("denied: %d, want 403", w.Code)
	}
}
