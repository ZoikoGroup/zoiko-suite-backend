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

type fakeReviewStore struct {
	store.IPReviewCadenceStore
	policy    *domain.IPReviewPolicy
	approved  int
	retired   int
	backfills int
	req       domain.BackfillIPReviewRequest
}

func (f *fakeReviewStore) GetIPReviewPolicy(context.Context, string) (*domain.IPReviewPolicy, error) {
	return f.policy, nil
}
func (f *fakeReviewStore) ApproveIPReviewPolicy(context.Context, string, string, store.Audit) (*domain.IPReviewPolicy, error) {
	f.approved++
	return f.policy, nil
}
func (f *fakeReviewStore) RetireIPReviewPolicy(context.Context, string, string, store.Audit) (*domain.IPReviewPolicy, error) {
	f.retired++
	return f.policy, nil
}
func (f *fakeReviewStore) BackfillIPReviewPolicy(_ context.Context, _ string, r domain.BackfillIPReviewRequest, _ string, _ store.Audit) (*domain.BackfillIPReviewResult, error) {
	f.backfills++
	f.req = r
	return &domain.BackfillIPReviewResult{Changes: []domain.IPReviewScheduleChange{}}, nil
}

func reviewRig(fs *fakeReviewStore, az AuthZClient) http.Handler {
	if az == nil {
		az = &stubAuthzClient{}
	}
	r := chi.NewRouter()
	ip := NewIPHandler(New(newStubStore(), az, &stubGovernanceLogClient{}, zap.NewNop()),
		&fakeIPStore{asset: &domain.IPAsset{AssetID: "ipa-1", LegalEntityID: "le-1", IPType: "TRADEMARK", Status: domain.IPRegistered}})
	ip.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterIPReviewRoutes(r, NewIPReviewHandler(ip, fs))
	return r
}

func TestIPReviewPolicy_ApproveAndRetireRequireExpectedVersion(t *testing.T) {
	fs := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1"}}
	h := reviewRig(fs, nil)
	for _, path := range []string{"/v1/ip-review-policies/irp-1/approve", "/v1/ip-review-policies/irp-1/retire"} {
		if w := call(h, "approver", http.MethodPost, path, map[string]string{"reason": "x"}); w.Code != http.StatusPreconditionRequired {
			t.Errorf("%s without expected_version: %d %s, want 428", path, w.Code, w.Body)
		}
	}
	if fs.approved != 0 || fs.retired != 0 {
		t.Fatalf("a command ran without its precondition: %d %d", fs.approved, fs.retired)
	}
	if w := call(h, "approver", http.MethodPost, "/v1/ip-review-policies/irp-1/approve", map[string]interface{}{"expected_version": 1}); w.Code != http.StatusOK || fs.approved != 1 {
		t.Errorf("approve with version: %d %s", w.Code, w.Body)
	}
	if w := call(h, "approver", http.MethodPost, "/v1/ip-review-policies/irp-1/retire", map[string]interface{}{"expected_version": "abc", "reason": "x"}); w.Code != http.StatusBadRequest {
		t.Errorf("malformed version: %d", w.Code)
	}
}

func TestIPReviewPolicy_ActionsAndDenial(t *testing.T) {
	rec := &actionRecorder{}
	fs := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1"}}
	h := reviewRig(fs, rec)
	call(h, "p", http.MethodPost, "/v1/ip-review-policies/irp-1/approve", map[string]interface{}{"expected_version": 1})
	call(h, "p", http.MethodPost, "/v1/ip-review-policies/irp-1/retire", map[string]interface{}{"expected_version": 1, "reason": "r"})
	call(h, "p", http.MethodPost, "/v1/ip-review-policies/irp-1/backfill", map[string]interface{}{"reason": "r"})
	want := []string{actionIPReviewPolicyApprove, actionIPReviewPolicyRetire, actionIPReviewPolicyBackfill}
	if len(rec.actions) != 3 || rec.actions[0] != want[0] || rec.actions[1] != want[1] || rec.actions[2] != want[2] {
		t.Errorf("actions %v want %v", rec.actions, want)
	}
	fs2 := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1"}}
	if w := call(reviewRig(fs2, &stubAuthzClient{deny: true}), "p", http.MethodPost, "/v1/ip-review-policies/irp-1/backfill", map[string]interface{}{"reason": "r"}); w.Code != http.StatusForbidden || fs2.backfills != 0 {
		t.Errorf("denied backfill: %d calls %d", w.Code, fs2.backfills)
	}
}

func TestIPReviewPolicy_BackfillValidationAndDefaults(t *testing.T) {
	fs := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1"}}
	h := reviewRig(fs, nil)
	if w := call(h, "p", http.MethodPost, "/v1/ip-review-policies/irp-1/backfill", map[string]interface{}{"reason": " "}); w.Code != http.StatusUnprocessableEntity || fs.backfills != 0 {
		t.Errorf("no reason: %d", w.Code)
	}
	if w := call(h, "p", http.MethodPost, "/v1/ip-review-policies/irp-1/backfill", map[string]interface{}{"reason": "r", "limit": 99999}); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("limit: %d", w.Code)
	}
	if w := call(h, "p", http.MethodPost, "/v1/ip-review-policies/irp-1/backfill", map[string]interface{}{"reason": "r", "dry_run": true}); w.Code != http.StatusOK || fs.req.Limit != 500 || !fs.req.DryRun {
		t.Errorf("defaults: %d %+v", w.Code, fs.req)
	}
}

func TestIPReviewPolicy_TenantWidePolicyNeedsEntityForPermission(t *testing.T) {
	fs := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1"}} // tenant-wide: no entity of its own
	h := reviewRig(fs, nil)
	if w := call(h, "p", http.MethodPost, "/v1/ip-review-policies/irp-1/backfill", map[string]interface{}{"reason": "r"}); w.Code != http.StatusBadRequest {
		t.Errorf("no legal_entity_id: %d", w.Code)
	}
	if w := call(h, "p", http.MethodPost, "/v1/ip-review-policies/irp-1/backfill?legal_entity_id=le-1", map[string]interface{}{"reason": "r"}); w.Code != http.StatusOK {
		t.Errorf("with legal_entity_id: %d %s", w.Code, w.Body)
	}
}
