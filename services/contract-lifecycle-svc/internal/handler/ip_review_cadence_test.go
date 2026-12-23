package handler

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/packregistry"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

type fakeReviewStore struct {
	store.IPReviewCadenceStore
	store.IPReviewFloorStore
	policy    *domain.IPReviewPolicy
	approved  int
	retired   int
	backfills int
	blocked   int
	packCreated, packCertified int
	certCtx   context.Context
	req       domain.BackfillIPReviewRequest
}

func (f *fakeReviewStore) GetIPReviewPolicy(context.Context, string) (*domain.IPReviewPolicy, error) {
	return f.policy, nil
}
func (f *fakeReviewStore) ApproveIPReviewPolicy(context.Context, string, string, store.Audit) (*domain.IPReviewPolicy, error) {
	f.approved++
	return f.policy, nil
}
func (f *fakeReviewStore) RetireIPReviewPolicy(context.Context, string, domain.RetireIPReviewPolicyRequest, string, store.Audit) (*store.RetireResult, error) {
	f.retired++
	return &store.RetireResult{Policy: f.policy}, nil
}
func (f *fakeReviewStore) CreateIPReviewPackConstraint(_ context.Context, c *domain.IPReviewPackConstraint, _ store.Audit) error {
	f.packCreated++
	c.ConstraintID = "irpc-1"
	return nil
}
func (f *fakeReviewStore) GetIPReviewPackConstraint(context.Context, string) (*domain.IPReviewPackConstraint, error) {
	return &domain.IPReviewPackConstraint{ConstraintID: "irpc-1", Status: "DRAFT", Jurisdiction: "GB", PackID: "P", PackVersion: "1", EffectiveFrom: "2026-01-01"}, nil
}
func (f *fakeReviewStore) CertifyIPReviewPackConstraint(ctx context.Context, _ string, _ string, _ store.Audit) (*domain.IPReviewPackConstraint, error) {
	f.packCertified++
	f.certCtx = ctx
	return &domain.IPReviewPackConstraint{ConstraintID: "irpc-1", Status: "CERTIFIED"}, nil
}
func (f *fakeReviewStore) RecordIPReviewRetirementBlocked(context.Context, string, string, store.Audit) error {
	f.blocked++
	return nil
}
func (f *fakeReviewStore) BackfillIPReviewPolicy(_ context.Context, _ string, r domain.BackfillIPReviewRequest, _ string, _ store.Audit) (*domain.BackfillIPReviewResult, error) {
	f.backfills++
	f.req = r
	return &domain.BackfillIPReviewResult{Changes: []domain.IPReviewScheduleChange{}}, nil
}

// stubPacks is a pack verifier with a fixed answer.
type stubPacks struct {
	res   packregistry.Result
	calls int
	last  packregistry.Request
}

func (s *stubPacks) Verify(_ context.Context, r packregistry.Request) packregistry.Result {
	s.calls++
	s.last = r
	return s.res
}

func reviewRig(fs *fakeReviewStore, az AuthZClient) http.Handler {
	return reviewRigWithPacks(fs, az, &stubPacks{res: packregistry.Result{Status: packregistry.Verified}})
}

func reviewRigWithPacks(fs *fakeReviewStore, az AuthZClient, v packregistry.Verifier) http.Handler {
	if az == nil {
		az = &stubAuthzClient{}
	}
	r := chi.NewRouter()
	ip := NewIPHandler(New(newStubStore(), az, &stubGovernanceLogClient{}, zap.NewNop()),
		&fakeIPStore{asset: &domain.IPAsset{AssetID: "ipa-1", LegalEntityID: "le-1", IPType: "TRADEMARK", Status: domain.IPRegistered}})
	ip.now = func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) }
	RegisterIPReviewRoutes(r, NewIPReviewHandler(ip, fs, fs).WithPackVerifier(v))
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

func TestIPReviewPolicy_RetiringAnApprovedPolicyNeedsASuccessorOrExceptionAndADigest(t *testing.T) {
	fs := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1", Status: "APPROVED"}}
	h := reviewRig(fs, nil)
	path := "/v1/ip-review-policies/irp-1/retire"
	// nothing named: blocked, and the blocked action is raised as an event
	if w := call(h, "p", http.MethodPost, path, map[string]interface{}{"expected_version": 1, "reason": "r", "impact_digest": "d"}); w.Code != http.StatusUnprocessableEntity || fs.retired != 0 || fs.blocked != 1 {
		t.Fatalf("no successor: %d %s retired=%d blocked=%d", w.Code, w.Body, fs.retired, fs.blocked)
	}
	// no digest: refused before any change (a successor and an exception together are decided by the store: a future-dated
	// successor under the governed exception route, which the pg tests cover)
	if w := call(h, "p", http.MethodPost, path, map[string]interface{}{"expected_version": 1, "reason": "r", "successor_policy_id": "s"}); w.Code != http.StatusUnprocessableEntity || fs.retired != 0 {
		t.Fatalf("no digest: %d", w.Code)
	}
	if w := call(h, "p", http.MethodPost, path, map[string]interface{}{"expected_version": 1, "reason": "r", "successor_policy_id": "s", "impact_digest": "d"}); w.Code != http.StatusOK || fs.retired != 1 {
		t.Fatalf("complete request: %d %s", w.Code, w.Body)
	}
	if w := call(h, "p", http.MethodPost, path, map[string]interface{}{"expected_version": 1, "reason": "r", "exception_ref": "GOV-1", "impact_digest": "d"}); w.Code != http.StatusOK || fs.retired != 2 {
		t.Fatalf("exception request: %d %s", w.Code, w.Body)
	}
	// a DRAFT governs nothing: it is discarded with just a reason
	d := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1", Status: "DRAFT"}}
	if w := call(reviewRig(d, nil), "p", http.MethodPost, path, map[string]interface{}{"expected_version": 1, "reason": " "}); w.Code != http.StatusUnprocessableEntity || d.retired != 0 {
		t.Fatalf("draft without reason: %d", w.Code)
	}
	if w := call(reviewRig(d, nil), "p", http.MethodPost, path, map[string]interface{}{"expected_version": 1, "reason": "discard"}); w.Code != http.StatusOK || d.retired != 1 {
		t.Fatalf("draft discard: %d %s", w.Code, w.Body)
	}
}

func TestIPReviewPackConstraint_PermissionsAndPreconditions(t *testing.T) {
	rec := &actionRecorder{}
	fs := &fakeReviewStore{policy: &domain.IPReviewPolicy{PolicyID: "irp-1", LegalEntityID: "le-1"}}
	h := reviewRig(fs, rec)
	body := map[string]interface{}{"constraint_key": "k1", "jurisdiction": "GB", "requirement": "MAX_INTERVAL", "max_unit": "MONTHS", "max_value": 6,
		"pack_id": "P", "pack_version": "1", "legal_source_ref": "s", "effective_from": "2026-01-01"}
	if w := call(h, "author", http.MethodPost, "/v1/ip-review-pack-constraints?legal_entity_id=le-1", body); w.Code != http.StatusCreated || fs.packCreated != 1 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	// certification is its own duty and needs the constraint's version
	if w := call(h, "certifier", http.MethodPost, "/v1/ip-review-pack-constraints/irpc-1/certify?legal_entity_id=le-1", map[string]interface{}{}); w.Code != http.StatusPreconditionRequired || fs.packCertified != 0 {
		t.Fatalf("certify without a version: %d", w.Code)
	}
	if w := call(h, "certifier", http.MethodPost, "/v1/ip-review-pack-constraints/irpc-1/certify?legal_entity_id=le-1", map[string]interface{}{"expected_version": 1}); w.Code != http.StatusOK || fs.packCertified != 1 {
		t.Fatalf("certify: %d %s", w.Code, w.Body)
	}
	if len(rec.actions) != 2 || rec.actions[0] != actionIPReviewPackAuthor || rec.actions[1] != actionIPReviewPackCertify {
		t.Fatalf("actions %v", rec.actions)
	}
	// a draft with no pack identity is refused before anything is stored
	bad := map[string]interface{}{"constraint_key": "k1", "jurisdiction": "GB", "requirement": "MAX_INTERVAL", "max_unit": "MONTHS", "max_value": 6, "legal_source_ref": "s", "effective_from": "2026-01-01"}
	if w := call(h, "author", http.MethodPost, "/v1/ip-review-pack-constraints?legal_entity_id=le-1", bad); w.Code != http.StatusUnprocessableEntity || fs.packCreated != 1 {
		t.Fatalf("no pack id: %d", w.Code)
	}
	// denial stops it
	d := &fakeReviewStore{}
	if w := call(reviewRig(d, &stubAuthzClient{deny: true}), "author", http.MethodPost, "/v1/ip-review-pack-constraints?legal_entity_id=le-1", body); w.Code != http.StatusForbidden || d.packCreated != 0 {
		t.Fatalf("denied: %d", w.Code)
	}
}
