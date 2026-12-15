package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// fakeIPStore implements only what these tests reach; anything else panics through the nil embedded interface.
type fakeIPStore struct {
	store.IPStore
	asset    *domain.IPAsset
	created  *domain.IPAsset
	filter   store.IPFilter
	days     int
	disposed bool
	ended    []string
}

func (f *fakeIPStore) GetIPAsset(context.Context, string, string) (*domain.IPAsset, error) {
	if f.asset == nil {
		return nil, domain.ErrIPAssetNotFound
	}
	return f.asset, nil
}
func (f *fakeIPStore) GetIPAssetDetail(context.Context, string, string) (*domain.IPAssetDetail, error) {
	return &domain.IPAssetDetail{IPAsset: *f.asset}, nil
}
func (f *fakeIPStore) CreateIPAsset(_ context.Context, a *domain.IPAsset, _ store.Audit) error {
	a.AssetID = "ipa-1"
	f.created = a
	return nil
}
func (f *fakeIPStore) ListIPAssets(_ context.Context, fl store.IPFilter) ([]domain.IPAsset, error) {
	f.filter = fl
	return []domain.IPAsset{}, nil
}
func (f *fakeIPStore) ListRegisterDeadlines(_ context.Context, _, _ string, d int) ([]domain.IPDeadline, error) {
	f.days = d
	return []domain.IPDeadline{}, nil
}
func (f *fakeIPStore) AssignIPAsset(_ context.Context, id string, _ domain.AssignIPAssetRequest, _ string, _ store.Audit) (*domain.IPAsset, error) {
	f.disposed = true
	return f.asset, nil
}

func ipRig(f *fakeIPStore, az *stubAuthzClient) http.Handler {
	logger, _ := zap.NewDevelopment()
	if az == nil {
		az = &stubAuthzClient{}
	}
	r := chi.NewRouter()
	p := NewIPHandler(New(newStubStore(), az, &stubGovernanceLogClient{}, logger), f)
	p.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterIPRoutes(r, p)
	return r
}

func TestIP_CreateInfersStatusFromWhatIsGiven(t *testing.T) {
	cases := []struct {
		name string
		body domain.CreateIPAssetRequest
		want domain.IPStatus
	}{
		{"nothing filed", domain.CreateIPAssetRequest{LegalEntityID: "le", IPType: "COPYRIGHT", Title: "Manual"}, domain.IPUnregistered},
		{"application only", domain.CreateIPAssetRequest{LegalEntityID: "le", IPType: "PATENT", Title: "P", ApplicationNo: "A1", EvidenceRef: "doc"}, domain.IPPending},
		{"registered", domain.CreateIPAssetRequest{LegalEntityID: "le", IPType: "TRADEMARK", Title: "T", RegistrationNo: "R1", RegisteredOn: "2025-01-01", EvidenceRef: "doc"}, domain.IPRegistered},
	}
	for _, c := range cases {
		f := &fakeIPStore{}
		w := call(ipRig(f, nil), "ip-1", http.MethodPost, "/v1/ip-assets", c.body)
		if w.Code != http.StatusCreated || f.created == nil || f.created.Status != c.want {
			t.Errorf("%s: %d %s", c.name, w.Code, w.Body.String())
		}
	}
	f := &fakeIPStore{}
	if w := call(ipRig(f, nil), "ip-1", http.MethodPost, "/v1/ip-assets", domain.CreateIPAssetRequest{LegalEntityID: "le", IPType: "PATENT", Title: "x", RegistrationNo: "R"}); w.Code != http.StatusBadRequest || f.created != nil {
		t.Errorf("a registration number with no date was accepted: %d", w.Code)
	}
	for name, body := range map[string]domain.CreateIPAssetRequest{
		"registration without the office document": {LegalEntityID: "le", IPType: "TRADEMARK", Title: "T", RegistrationNo: "R1", RegisteredOn: "2025-01-01"},
		"application without the office document":  {LegalEntityID: "le", IPType: "PATENT", Title: "P", ApplicationNo: "A1"},
	} {
		f := &fakeIPStore{}
		w := call(ipRig(f, nil), "ip-1", http.MethodPost, "/v1/ip-assets", body)
		if w.Code != http.StatusBadRequest || f.created != nil || !strings.Contains(w.Body.String(), "evidence") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
}

func TestIP_PermissionsAndPrincipal(t *testing.T) {
	a := &domain.IPAsset{AssetID: "ipa-1", LegalEntityID: "le", Status: domain.IPRegistered}
	f := &fakeIPStore{asset: a}
	deny := ipRig(f, &stubAuthzClient{deny: true})
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/v1/ip-assets/ipa-1"},
		{http.MethodPost, "/v1/ip-assets/ipa-1/assign"},
	} {
		body := interface{}(nil)
		if c.method == http.MethodPost {
			body = domain.AssignIPAssetRequest{Assignee: "x", AssignedOn: "2026-01-01", ContractID: "ctr-1"}
		}
		if w := call(deny, "ip-1", c.method, c.path, body); w.Code != http.StatusForbidden {
			t.Errorf("%s %s denied: %d", c.method, c.path, w.Code)
		}
	}
	if f.disposed {
		t.Error("a denied principal still disposed of the asset")
	}
	if w := call(ipRig(f, nil), "", http.MethodGet, "/v1/ip-assets/ipa-1", nil); w.Code != http.StatusUnauthorized {
		t.Errorf("no principal: %d", w.Code)
	}
	if w := call(ipRig(&fakeIPStore{}, nil), "ip-1", http.MethodGet, "/v1/ip-assets/nope", nil); w.Code != http.StatusNotFound {
		t.Errorf("missing asset: %d", w.Code)
	}
	if w := call(ipRig(f, &stubAuthzClient{err: context.DeadlineExceeded}), "ip-1", http.MethodGet, "/v1/ip-assets/ipa-1", nil); w.Code != http.StatusServiceUnavailable {
		t.Errorf("authorization down must fail closed: %d", w.Code)
	}
	if w := call(ipRig(f, nil), "ip-1", http.MethodPost, "/v1/ip-assets/ipa-1/assign", domain.AssignIPAssetRequest{Assignee: "x"}); w.Code != http.StatusBadRequest || f.disposed {
		t.Errorf("assignment without an executed instrument named: %d", w.Code)
	}
	if w := call(ipRig(f, nil), "ip-1", http.MethodPost, "/v1/ip-assets/ipa-1/assign", domain.AssignIPAssetRequest{Assignee: "x", AssignedOn: "2026-01-01", ContractID: "ctr-1"}); w.Code != http.StatusOK || !f.disposed {
		t.Errorf("valid assignment: %d", w.Code)
	}
}

func TestIP_ListParameters(t *testing.T) {
	f := &fakeIPStore{}
	h := ipRig(f, nil)
	if w := call(h, "ip-1", http.MethodGet, "/v1/ip-assets", nil); w.Code != http.StatusBadRequest {
		t.Errorf("list without an entity: %d", w.Code)
	}
	if w := call(h, "ip-1", http.MethodGet, "/v1/ip-assets?legal_entity_id=le&expiring_within_days=0", nil); w.Code != http.StatusBadRequest {
		t.Errorf("zero window: %d", w.Code)
	}
	if w := call(h, "ip-1", http.MethodGet, "/v1/ip-assets?legal_entity_id=le&status=EXPIRED&ip_type=PATENT&expiring_within_days=90", nil); w.Code != http.StatusOK ||
		f.filter.Status != "EXPIRED" || f.filter.IPType != "PATENT" || f.filter.ExpiringWithinDays != 90 || f.filter.Today != "2026-06-01" {
		t.Errorf("filter not passed: %d %+v", w.Code, f.filter)
	}
	if w := call(h, "ip-1", http.MethodGet, "/v1/ip-deadlines?legal_entity_id=le&within_days=60", nil); w.Code != http.StatusOK || f.days != 60 {
		t.Errorf("register deadlines: %d days=%d", w.Code, f.days)
	}
	if w := call(h, "ip-1", http.MethodGet, "/v1/ip-deadlines", nil); w.Code != http.StatusBadRequest {
		t.Errorf("deadlines without an entity: %d", w.Code)
	}
}

func (f *fakeIPStore) RecordIPExpiry(context.Context, string, domain.RecordIPExpiryRequest, string, store.Audit) (*domain.IPAsset, error) {
	f.ended = append(f.ended, "expiry")
	return f.asset, nil
}
func (f *fakeIPStore) CancelIPRight(context.Context, string, domain.CancelIPRightRequest, string, store.Audit) (*domain.IPAsset, error) {
	f.ended = append(f.ended, "cancel")
	return f.asset, nil
}

func TestIP_ExpiryAndCancellationRoutes(t *testing.T) {
	f := &fakeIPStore{asset: &domain.IPAsset{AssetID: "ipa-1", LegalEntityID: "le", Status: domain.IPRegistered}}
	h := ipRig(f, nil)
	if w := call(h, "ip-1", http.MethodPost, "/v1/ip-assets/ipa-1/expiry", map[string]string{"evidence_ref": "notice"}); w.Code != http.StatusOK {
		t.Fatalf("expiry: %d %s", w.Code, w.Body)
	}
	if w := call(h, "ip-1", http.MethodPost, "/v1/ip-assets/ipa-1/cancel", map[string]string{"evidence_ref": "decision", "reason": "invalidated"}); w.Code != http.StatusOK {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	for name, c := range map[string]struct{ path, body string }{
		"expiry without evidence":     {"/v1/ip-assets/ipa-1/expiry", `{"reason":"x"}`},
		"expiry in the future":        {"/v1/ip-assets/ipa-1/expiry", `{"evidence_ref":"e","expired_on":"2999-01-01"}`},
		"cancellation without reason": {"/v1/ip-assets/ipa-1/cancel", `{"evidence_ref":"e"}`},
	} {
		w := call(h, "ip-1", http.MethodPost, c.path, json.RawMessage(c.body))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400: %s", name, w.Code, w.Body)
		}
	}
	if len(f.ended) != 2 {
		t.Fatalf("refused requests reached the store: %v", f.ended)
	}
	deny := ipRig(f, &stubAuthzClient{deny: true})
	for _, p := range []string{"expiry", "cancel"} {
		if w := call(deny, "ip-1", http.MethodPost, "/v1/ip-assets/ipa-1/"+p, map[string]string{"evidence_ref": "e", "reason": "r"}); w.Code != http.StatusForbidden {
			t.Errorf("%s denied: %d, want 403", p, w.Code)
		}
	}
}
