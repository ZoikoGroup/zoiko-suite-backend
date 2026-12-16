package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

type fakeModelStore struct {
	store.IPModelStore
	owner   *domain.RecordIPOwnershipRequest
	class   *domain.AddIPClassRequest
	enc     *domain.AddIPEncumbranceRequest
	err     error
	entity  string
	statusF string
}

func (f *fakeModelStore) RecordIPOwnership(_ context.Context, _ string, r domain.RecordIPOwnershipRequest, _ string, _ store.Audit) (*domain.IPOwnership, error) {
	f.owner = &r
	return &domain.IPOwnership{OwnershipID: "ipo-1", OwnerName: r.OwnerName}, f.err
}
func (f *fakeModelStore) ListIPOwnership(context.Context, string) ([]domain.IPOwnership, error) {
	return []domain.IPOwnership{}, nil
}
func (f *fakeModelStore) AddIPClass(_ context.Context, _ string, r domain.AddIPClassRequest, _ string, _ store.Audit) (*domain.IPClass, error) {
	f.class = &r
	return &domain.IPClass{ClassID: "ipc-1"}, f.err
}
func (f *fakeModelStore) AddIPEncumbrance(_ context.Context, _ string, r domain.AddIPEncumbranceRequest, _ string, _ store.Audit) (*domain.IPEncumbrance, error) {
	f.enc = &r
	return &domain.IPEncumbrance{EncumbranceID: "ipx-1"}, f.err
}
func (f *fakeModelStore) RecordIPPriority(context.Context, string, domain.RecordIPPriorityRequest, string, store.Audit) (*domain.IPAsset, error) {
	return &domain.IPAsset{AssetID: "ipa-1"}, f.err
}
func (f *fakeModelStore) ListRegisterEncumbrances(_ context.Context, entity, status string) ([]domain.IPEncumbrance, error) {
	f.entity, f.statusF = entity, status
	return []domain.IPEncumbrance{}, nil
}

func modelRig(ms *fakeModelStore, az interface {
	CheckAllowed(context.Context, string, string, string) error
}, assetType domain.IPType) http.Handler {
	if az == nil {
		az = &stubAuthzClient{}
	}
	r := chi.NewRouter()
	ip := NewIPHandler(New(newStubStore(), az, &stubGovernanceLogClient{}, zap.NewNop()),
		&fakeIPStore{asset: &domain.IPAsset{AssetID: "ipa-1", LegalEntityID: "le-1", IPType: assetType, Status: domain.IPRegistered}})
	ip.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterIPRoutes(r, ip)
	RegisterIPModelRoutes(r, NewIPModelHandler(ip, ms))
	return r
}

func TestIPModel_ActionsMatchTheRisk(t *testing.T) {
	for _, c := range []struct {
		path, want string
		body       map[string]string
	}{
		{"/v1/ip-assets/ipa-1/ownership", actionIPDispose, map[string]string{"owner_name": "Acme", "basis": "ASSIGNMENT", "effective_from": "2026-01-01", "contract_id": "c-1", "evidence_ref": "deed"}},
		{"/v1/ip-assets/ipa-1/encumbrances", actionIPDispose, map[string]string{"kind": "PLEDGE", "holder_name": "Bank", "granted_on": "2026-01-01", "evidence_ref": "deed"}},
		{"/v1/ip-assets/ipa-1/classes", actionIPUpdate, map[string]string{"scheme": "NICE", "class_code": "9", "description": "software"}},
		{"/v1/ip-assets/ipa-1/priority", actionIPUpdate, map[string]string{"priority_date": "2025-01-01", "priority_country": "GB", "priority_application_no": "A1", "evidence_ref": "d"}},
	} {
		rec := &actionRecorder{}
		if w := call(modelRig(&fakeModelStore{}, rec, "TRADEMARK"), "ip", http.MethodPost, c.path, c.body); w.Code >= 300 {
			t.Fatalf("%s: %d %s", c.path, w.Code, w.Body)
		}
		if len(rec.actions) != 1 || rec.actions[0] != c.want {
			t.Errorf("%s asked for %v, want %s", c.path, rec.actions, c.want)
		}
	}
	rec := &actionRecorder{}
	call(modelRig(&fakeModelStore{}, rec, "TRADEMARK"), "ip", http.MethodGet, "/v1/ip-assets/ipa-1/ownership", nil)
	if len(rec.actions) != 1 || rec.actions[0] != actionIPRead {
		t.Errorf("a read asked for %v", rec.actions)
	}
}

func TestIPModel_DeniedStoresNothingAndBadInputIs400(t *testing.T) {
	ms := &fakeModelStore{}
	body := map[string]string{"owner_name": "Acme", "basis": "ASSIGNMENT", "effective_from": "2026-01-01", "contract_id": "c-1", "evidence_ref": "deed"}
	if w := call(modelRig(ms, &stubAuthzClient{deny: true}, "TRADEMARK"), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/ownership", body); w.Code != http.StatusForbidden || ms.owner != nil {
		t.Errorf("denied: %d owner %v", w.Code, ms.owner)
	}
	body["evidence_ref"] = ""
	w := call(modelRig(ms, nil, "TRADEMARK"), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/ownership", body)
	if w.Code != http.StatusBadRequest || ms.owner != nil {
		t.Errorf("no evidence: %d owner %v", w.Code, ms.owner)
	}
	// A Nice class on a patent is refused against the asset's own type.
	if w := call(modelRig(ms, nil, "PATENT"), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/classes", map[string]string{"scheme": "NICE", "class_code": "9", "description": "x"}); w.Code != http.StatusBadRequest || ms.class != nil {
		t.Errorf("Nice class on a patent: %d class %v", w.Code, ms.class)
	}
}

func TestIPModel_StoreErrorsKeepTheirMeaning(t *testing.T) {
	for _, c := range []struct {
		err  error
		code int
	}{
		{domain.ErrIPOwnershipOutOfOrder, http.StatusUnprocessableEntity},
		{domain.ErrIPOwnerUnchanged, http.StatusUnprocessableEntity},
		{domain.ErrIPInstrumentNotExecuted, http.StatusUnprocessableEntity},
		{domain.ErrIPAssetWrongStatus, http.StatusConflict},
		{domain.ErrIPEncumbered, http.StatusConflict},
		{domain.InvalidIPFact("priority_date after filing"), http.StatusBadRequest},
	} {
		ms := &fakeModelStore{err: c.err}
		body := map[string]string{"owner_name": "Acme", "basis": "ASSIGNMENT", "effective_from": "2026-01-01", "contract_id": "c-1", "evidence_ref": "deed"}
		if w := call(modelRig(ms, nil, "TRADEMARK"), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/ownership", body); w.Code != c.code {
			t.Errorf("%v -> %d, want %d: %s", c.err, w.Code, c.code, w.Body)
		}
	}
	ms := &fakeModelStore{err: domain.ErrIPClassDuplicate}
	if w := call(modelRig(ms, nil, "TRADEMARK"), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/classes", map[string]string{"scheme": "NICE", "class_code": "9", "description": "x"}); w.Code != http.StatusConflict {
		t.Errorf("duplicate class: %d", w.Code)
	}
}

func TestIPModel_RegisterEncumbrancesNeedsEntityAndValidStatus(t *testing.T) {
	ms := &fakeModelStore{}
	h := modelRig(ms, nil, "TRADEMARK")
	if w := call(h, "ip", http.MethodGet, "/v1/ip-encumbrances", nil); w.Code != http.StatusBadRequest {
		t.Errorf("no entity: %d", w.Code)
	}
	if w := call(h, "ip", http.MethodGet, "/v1/ip-encumbrances?legal_entity_id=le-1&status=NOPE", nil); w.Code != http.StatusBadRequest {
		t.Errorf("bad status: %d", w.Code)
	}
	if w := call(h, "ip", http.MethodGet, "/v1/ip-encumbrances?legal_entity_id=le-1&status=ACTIVE", nil); w.Code != http.StatusOK || ms.entity != "le-1" || ms.statusF != "ACTIVE" {
		t.Errorf("list: %d entity %q status %q", w.Code, ms.entity, ms.statusF)
	}
	if w := call(modelRig(&fakeModelStore{}, &stubAuthzClient{deny: true}, "TRADEMARK"), "ip", http.MethodGet, "/v1/ip-encumbrances?legal_entity_id=le-1", nil); w.Code != http.StatusForbidden {
		t.Errorf("denied: %d", w.Code)
	}
}
