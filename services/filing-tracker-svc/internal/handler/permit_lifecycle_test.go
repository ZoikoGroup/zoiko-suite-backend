package handler

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/store"
)

type fakeLifecycleStore struct {
	*fakePermitStore
	store.PermitLifecycleStore
	requested   []domain.ChangeRequestInput
	approveErr  error
	verified    string
	linkErr     error
	seenVersion int64
	pending     []domain.PermitChangeRequest
}

func (f *fakeLifecycleStore) RequestPermitChange(ctx context.Context, _ string, r domain.ChangeRequestInput, _ string, _ store.EventMeta) (*domain.PermitChangeRequest, error) {
	f.requested = append(f.requested, r)
	if n, ok := store.ExpectedVersionFrom(ctx); ok {
		f.seenVersion = n
	}
	return &domain.PermitChangeRequest{RequestID: "pcr-1", Kind: r.Kind, Status: "PENDING"}, nil
}
func (f *fakeLifecycleStore) ApprovePermitChange(_ context.Context, _, _ string, _ domain.ChangeDecision, _ string, _ store.EventMeta) (*domain.PermitChangeRequest, *domain.Permit, error) {
	if f.approveErr != nil {
		return nil, nil, f.approveErr
	}
	return &domain.PermitChangeRequest{RequestID: "pcr-1", Status: "APPROVED"}, f.permit, nil
}
func (f *fakeLifecycleStore) VerifyPermitEvidence(_ context.Context, _, ev string, r domain.VerifyEvidenceRequest, _ store.EventMeta) (*domain.EvidenceVerification, error) {
	f.verified = ev + ":" + r.Status
	return &domain.EvidenceVerification{VerificationID: "pev-1", Status: r.Status}, nil
}
func (f *fakeLifecycleStore) LinkPermitFiling(_ context.Context, _ string, r domain.FilingLinkRequest, _ store.EventMeta) (*domain.PermitFilingLink, error) {
	if f.linkErr != nil {
		return nil, f.linkErr
	}
	return &domain.PermitFilingLink{FilingID: r.FilingID, LinkVersion: 1, State: "LINKED"}, nil
}
func (f *fakeLifecycleStore) ResolvePermitConflict(_ context.Context, _, _ string, _ domain.ResolveConflictRequest, _ string, _ store.EventMeta) (*domain.PermitConflict, error) {
	return nil, domain.ErrPermitIndependence
}

func lifecycleRig() (*fakeLifecycleStore, *recordingAuthz, http.Handler) {
	f := &fakeLifecycleStore{fakePermitStore: &fakePermitStore{permit: livePermit()}}
	az := &recordingAuthz{}
	return f, az, permitRigWith(f, az)
}

func TestPermitLifecycle_DirectProtectedStatusRoutesAreRefusedWhenMakerCheckerIsWired(t *testing.T) {
	f, az, h := lifecycleRig()
	for _, p := range []string{"suspend", "revoke", "reinstate"} {
		w := do(t, h, http.MethodPost, "/v1/permits/prm-1/"+p, "p1", `{"reason":"r"}`)
		if w.Code != http.StatusConflict || code(t, w) != "maker_checker_required" {
			t.Errorf("%s: %d %s", p, w.Code, w.Body.String())
		}
	}
	if len(f.called) != 0 || len(az.actions) != 0 {
		t.Errorf("a direct protected command reached the store or authz: %v %v", f.called, az.actions)
	}
	// surrender is the entity's own act and stays direct
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/surrender", "p1", `{"reason":"r"}`); w.Code == http.StatusConflict {
		t.Errorf("surrender must not be maker-checker protected: %d", w.Code)
	}
}

func TestPermitLifecycle_RequestActionByKindAndEvidenceRules(t *testing.T) {
	f, az, h := lifecycleRig()
	post := func(body string) int {
		return do(t, h, http.MethodPost, "/v1/permits/prm-1/change-requests", "p1", body).Code
	}
	cases := []struct{ body, action string }{
		{`{"kind":"REVOKE","reason":"r","authority_action":"ENTITY_INITIATED"}`, ActionPermitTerminate},
		{`{"kind":"SUSPEND","reason":"r","authority_action":"ENTITY_INITIATED"}`, ActionPermitStatusChange},
		{`{"kind":"REINSTATE","reason":"r","authority_action":"ENTITY_INITIATED"}`, ActionPermitStatusChange},
		{`{"kind":"CORRECTION","reason":"r","authority_action":"AUTHORITY_ORDERED","evidence_ref":"e","payload":{"permit_no":"X"}}`, ActionPermitUpdate},
	}
	for _, c := range cases {
		az.actions = nil
		if got := post(c.body); got != http.StatusCreated || len(az.actions) != 1 || az.actions[0] != c.action {
			t.Errorf("%s: %d actions %v, want %s", c.body, got, az.actions, c.action)
		}
	}
	n := len(f.requested)
	for _, bad := range []string{
		`{"kind":"SUSPEND","reason":"r","authority_action":"AUTHORITY_ORDERED"}`,                                   // authority act with no evidence
		`{"kind":"VARIATION","reason":"r","authority_action":"ENTITY_INITIATED","payload":{}}`,                     // variation with no evidence
		`{"kind":"VARIATION","reason":"r","authority_action":"AUTHORITY_ORDERED","evidence_ref":"e","payload":{}}`, // empty variation
		`{"kind":"EXPIRE","reason":"r","authority_action":"ENTITY_INITIATED"}`,
		`{"kind":"SUSPEND","reason":"r"}`,
		`{"kind":"SUSPEND","reason":"r","authority_action":"ENTITY_INITIATED","evidence_digest":"nothex"}`,
	} {
		if got := post(bad); got != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", bad, got)
		}
	}
	if len(f.requested) != n {
		t.Errorf("an invalid request reached the store")
	}
	// expected_version travels to the store
	do(t, h, http.MethodPost, "/v1/permits/prm-1/change-requests", "p1", `{"kind":"SUSPEND","reason":"r","authority_action":"ENTITY_INITIATED","expected_version":4}`)
	if f.seenVersion != 4 {
		t.Errorf("expected_version not passed on: %d", f.seenVersion)
	}
}

func TestPermitLifecycle_ApprovalUsesItsOwnActionAndMapsErrors(t *testing.T) {
	f, az, h := lifecycleRig()
	path := "/v1/permits/prm-1/change-requests/pcr-1/approve"
	if w := do(t, h, http.MethodPost, path, "p1", `{}`); w.Code != http.StatusOK || az.actions[len(az.actions)-1] != ActionPermitChangeApprove {
		t.Fatalf("approve: %d %v", w.Code, az.actions)
	}
	for err, want := range map[error]int{
		domain.ErrPermitIndependence:                          http.StatusForbidden,
		domain.ErrPermitChangeNotPending:                      http.StatusConflict,
		domain.ErrPermitChangeNotFound:                        http.StatusNotFound,
		domain.ErrPermitAuthorityConflict:                     http.StatusConflict,
		&domain.VersionConflictError{Expected: 1, Current: 3}: http.StatusConflict,
	} {
		f.approveErr = err
		w := do(t, h, http.MethodPost, path, "p1", `{}`)
		if w.Code != want {
			t.Errorf("%v: %d, want %d", err, w.Code, want)
		}
		if _, ok := err.(*domain.VersionConflictError); ok && !strings.Contains(w.Body.String(), "version_conflict") {
			t.Errorf("stale revision must answer version_conflict: %s", w.Body.String())
		}
	}
	f.approveErr = domain.ErrPermitIndependence
	if w := do(t, h, http.MethodPost, path, "p1", `{}`); code(t, w) != "independent_actor_required" {
		t.Errorf("independence code: %s", w.Body.String())
	}
}

func TestPermitLifecycle_VerifyResolveAndLinkRoutes(t *testing.T) {
	f, az, h := lifecycleRig()
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/evidence/pre-9/verify", "p1", `{"status":"VERIFIED"}`); w.Code != http.StatusCreated || f.verified != "pre-9:VERIFIED" ||
		az.actions[len(az.actions)-1] != ActionPermitEvidenceVerify {
		t.Fatalf("verify: %d %v %s", w.Code, az.actions, f.verified)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/evidence/pre-9/verify", "p1", `{"status":"REJECTED"}`); w.Code != http.StatusBadRequest {
		t.Errorf("rejecting evidence with no note: %d", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/conflicts/pcf-1/resolve", "p1", `{"resolution":"x","evidence_ref":"e"}`); w.Code != http.StatusForbidden ||
		az.actions[len(az.actions)-1] != ActionPermitConflictResolve {
		t.Errorf("resolve by a non-independent actor: %d %v", w.Code, az.actions)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/conflicts/pcf-1/resolve", "p1", `{"resolution":"x"}`); w.Code != http.StatusBadRequest {
		t.Errorf("resolution with no authority evidence: %d", w.Code)
	}
	f.linkErr = domain.ErrPermitLinkScope
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/filing-links", "p1", `{"filing_id":"flg-1","relation":"RENEWAL"}`); w.Code != http.StatusUnprocessableEntity || code(t, w) != "link_scope_mismatch" {
		t.Errorf("wrong-entity link: %d %s", w.Code, w.Body.String())
	}
	f.linkErr = nil
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/filing-links", "p1", `{"filing_id":"flg-1","relation":"RENEWAL"}`); w.Code != http.StatusCreated {
		t.Errorf("link: %d", w.Code)
	}
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/filing-links", "p1", `{"filing_id":"flg-1","relation":"BOGUS"}`); w.Code != http.StatusBadRequest {
		t.Errorf("bad relation: %d", w.Code)
	}
}

func TestPermitLifecycle_NotAvailableWithoutTheStore(t *testing.T) {
	h := permitRig(&fakePermitStore{permit: livePermit()}, &recordingAuthz{})
	if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/change-requests", "p1", `{"kind":"SUSPEND","reason":"r","authority_action":"ENTITY_INITIATED"}`); w.Code != http.StatusNotImplemented {
		t.Errorf("no lifecycle store: %d, want 501", w.Code)
	}
	// there is no legacy direct path: without the store the protected routes still refuse (L13)
	for _, p := range []string{"suspend", "revoke", "reinstate"} {
		if w := do(t, h, http.MethodPost, "/v1/permits/prm-1/"+p, "p1", `{"reason":"r"}`); w.Code != http.StatusConflict || code(t, w) != "maker_checker_required" {
			t.Errorf("%s without the lifecycle store: %d %s", p, w.Code, w.Body.String())
		}
	}
}

func (f *fakeLifecycleStore) SurrenderPermit(_ context.Context, _ string, _ domain.StatusChangeRequest, _ string, _ store.EventMeta) (*domain.Permit, error) {
	f.called = append(f.called, "surrender")
	return f.permit, nil
}

func (f *fakeLifecycleStore) ListPermitChangeRequests(context.Context, string) ([]domain.PermitChangeRequest, error) {
	return f.pending, nil
}
