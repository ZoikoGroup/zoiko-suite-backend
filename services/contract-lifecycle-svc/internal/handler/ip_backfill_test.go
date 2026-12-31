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

type fakeBackfillStore struct {
	store.IPBackfillStore
	created bool
	mark    *domain.IPBackfillMark
	batch   *domain.BackfillIPAssetsRequest
	reason  string
	calls   int
}

func (f *fakeBackfillStore) BackfillIPAsset(_ context.Context, _, reason, _ string, _ store.Audit) (*domain.IPBackfillMark, bool, error) {
	f.calls++
	f.reason = reason
	return &domain.IPBackfillMark{MarkID: "ipb-1", AssetID: "ipa-1", OwnershipStatus: "UNVERIFIED"}, f.created, nil
}
func (f *fakeBackfillStore) BackfillIPAssets(_ context.Context, r domain.BackfillIPAssetsRequest, _ string, _ store.Audit) (*domain.IPBackfillResult, error) {
	f.batch = &r
	return &domain.IPBackfillResult{BackfillVersion: 1, Assets: []domain.IPBackfillMark{}}, nil
}
func (f *fakeBackfillStore) GetIPBackfillMark(context.Context, string) (*domain.IPBackfillMark, error) {
	return f.mark, nil
}
func (f *fakeBackfillStore) IPBackfillStatus(context.Context, string) (*domain.IPBackfillStatus, error) {
	return &domain.IPBackfillStatus{BackfillVersion: 1}, nil
}

func backfillRig(bs *fakeBackfillStore, az interface {
	CheckAllowed(context.Context, string, string, string) error
}) http.Handler {
	if az == nil {
		az = &stubAuthzClient{}
	}
	r := chi.NewRouter()
	ip := NewIPHandler(New(newStubStore(), az, &stubGovernanceLogClient{}, zap.NewNop()),
		&fakeIPStore{asset: &domain.IPAsset{AssetID: "ipa-1", LegalEntityID: "le-1", IPType: "TRADEMARK", Status: domain.IPRegistered}})
	ip.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterIPBackfillRoutes(r, NewIPBackfillHandler(ip, bs))
	return r
}

func TestIPBackfill_StatusCodesAndActions(t *testing.T) {
	rec := &actionRecorder{}
	bs := &fakeBackfillStore{created: true}
	if w := call(backfillRig(bs, rec), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/backfill", map[string]string{"reason": "migrate"}); w.Code != http.StatusCreated {
		t.Fatalf("first: %d %s", w.Code, w.Body)
	}
	bs.created = false
	if w := call(backfillRig(bs, rec), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/backfill", map[string]string{"reason": "migrate"}); w.Code != http.StatusOK {
		t.Fatalf("repeat: %d %s", w.Code, w.Body)
	}
	if len(rec.actions) != 2 || rec.actions[0] != actionIPUpdate {
		t.Errorf("actions %v", rec.actions)
	}
}

func TestIPBackfill_ReasonRequiredAndDeniedWritesNothing(t *testing.T) {
	bs := &fakeBackfillStore{created: true}
	if w := call(backfillRig(bs, nil), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/backfill", map[string]string{"reason": " "}); w.Code != http.StatusBadRequest || bs.calls != 0 {
		t.Errorf("no reason: %d calls %d", w.Code, bs.calls)
	}
	if w := call(backfillRig(bs, &stubAuthzClient{deny: true}), "ip", http.MethodPost, "/v1/ip-assets/ipa-1/backfill", map[string]string{"reason": "x"}); w.Code != http.StatusForbidden || bs.calls != 0 {
		t.Errorf("denied: %d calls %d", w.Code, bs.calls)
	}
	if w := call(backfillRig(bs, nil), "ip", http.MethodPost, "/v1/ip-backfill", map[string]interface{}{"legal_entity_id": "le-1", "reason": "x", "limit": 5000}); w.Code != http.StatusBadRequest || bs.batch != nil {
		t.Errorf("limit: %d", w.Code)
	}
	if w := call(backfillRig(bs, &stubAuthzClient{deny: true}), "ip", http.MethodPost, "/v1/ip-backfill", map[string]interface{}{"legal_entity_id": "le-1", "reason": "x"}); w.Code != http.StatusForbidden || bs.batch != nil {
		t.Errorf("denied batch: %d", w.Code)
	}
}

func TestIPBackfill_BatchDefaultsAndReads(t *testing.T) {
	bs := &fakeBackfillStore{}
	h := backfillRig(bs, nil)
	if w := call(h, "ip", http.MethodPost, "/v1/ip-backfill", map[string]interface{}{"legal_entity_id": "le-1", "reason": "x", "dry_run": true}); w.Code != http.StatusOK || bs.batch == nil || bs.batch.Limit != 200 || !bs.batch.DryRun {
		t.Errorf("batch: %d %+v", w.Code, bs.batch)
	}
	if w := call(h, "ip", http.MethodGet, "/v1/ip-backfill", nil); w.Code != http.StatusBadRequest {
		t.Errorf("status without entity: %d", w.Code)
	}
	if w := call(h, "ip", http.MethodGet, "/v1/ip-backfill?legal_entity_id=le-1", nil); w.Code != http.StatusOK {
		t.Errorf("status: %d", w.Code)
	}
	if w := call(h, "ip", http.MethodGet, "/v1/ip-assets/ipa-1/backfill", nil); w.Code != http.StatusNotFound {
		t.Errorf("no mark: %d", w.Code)
	}
	bs.mark = &domain.IPBackfillMark{MarkID: "ipb-1"}
	if w := call(h, "ip", http.MethodGet, "/v1/ip-assets/ipa-1/backfill", nil); w.Code != http.StatusOK {
		t.Errorf("mark: %d", w.Code)
	}
}
