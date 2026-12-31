package handler

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"net/http/httptest"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// Directive ZS-LEG-DEC-083 C10 / E4 / C7 at the handler.

func TestApprove_C10ErrorsMapToStableCodes(t *testing.T) {
	fc := &fakeCerts{cert: newCert()}
	h := certRouter(fc, &recordingAuthz{}, allowGuard{})
	body := map[string]string{"population_manifest_ref": "pm-1", "attestation_statement": "independent"}
	w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/approve", body, "1"))
	if w.Code != 200 || fc.lastDecide.PopulationManifestRef != "pm-1" || fc.lastDecide.AttestationStatement != "independent" {
		t.Fatalf("manifest and attestation must reach the store: %d %+v", w.Code, fc.lastDecide)
	}
	for name, c := range map[string]struct {
		err  error
		code string
	}{
		"evidence_unverified":              {domain.ErrCertificationEvidenceUnverified, "evidence_unverified"},
		"population_manifest_required":     {domain.ErrCertificationManifestRequired, "population_manifest_required"},
		"independent_attestation_required": {domain.ErrCertificationAttestation, "independent_attestation_required"},
	} {
		fc.decideE = c.err
		w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/approve", body, "1"))
		if w.Code != 422 || codeOf(t, w) != c.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
}

func TestSuspendAndRevokeApprove_ActionsReasonsVersionAndErrors(t *testing.T) {
	fc := &fakeCerts{cert: newCert()}
	az := &recordingAuthz{}
	h := certRouter(fc, az, &scopedGuard{entity: "le-1", class: containment.ClassOwnershipSnapshotCertification})
	susp := "/v1/cap-table-certifications/ctc-1/suspend"
	// reason and evidence are both mandatory
	for _, b := range []map[string]string{{"reason": "r"}, {"evidence_ref": "e"}, {"reason": " ", "evidence_ref": "e"}} {
		if w := certServe(h, versioned("POST", susp, b, "1")); w.Code != 400 {
			t.Errorf("suspend %v: %d", b, w.Code)
		}
	}
	ok := map[string]string{"reason": "register query raised", "evidence_ref": "doc-1"}
	if w := certServe(h, versioned("POST", susp, ok, "")); w.Code != 400 {
		t.Errorf("expected_version required: %d", w.Code)
	}
	// not behind containment (it only reduces reliance); its own action
	if w := certServe(h, versioned("POST", susp, ok, "1")); w.Code != 200 || az.asked[len(az.asked)-1] != "CAP_TABLE_CERTIFICATION_SUSPEND" {
		t.Fatalf("suspend: %d asked=%v", w.Code, az.asked)
	}
	ra := "/v1/cap-table-certifications/ctc-1/revoke-approve"
	if w := certServe(h, versioned("POST", ra, nil, "")); w.Code != 400 {
		t.Errorf("revoke-approve needs expected_version: %d", w.Code)
	}
	if w := certServe(h, versioned("POST", ra, nil, "1")); w.Code != 200 || az.asked[len(az.asked)-1] != "CAP_TABLE_CERTIFICATION_REVOKE_APPROVE" {
		t.Fatalf("revoke-approve: %d asked=%v", w.Code, az.asked)
	}
	for name, c := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"checker not independent": {domain.ErrRevocationChecker, 403, "cap_table_revocation_checker_not_independent"},
		"not requested":           {domain.ErrRevocationNotRequested, 409, "cap_table_certification_revocation_not_requested"},
		"already requested":       {domain.ErrRevocationAlreadyRequested, 409, "cap_table_certification_revocation_already_requested"},
	} {
		fc.revokeE = c.err
		w := certServe(h, versioned("POST", ra, nil, "1"))
		if w.Code != c.status || codeOf(t, w) != c.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	// a denied action never reaches the store
	fc.revokeE, fc.calls = nil, nil
	deny := certRouter(fc, &recordingAuthz{deny: map[string]bool{"CAP_TABLE_CERTIFICATION_REVOKE_APPROVE": true, "CAP_TABLE_CERTIFICATION_SUSPEND": true}}, allowGuard{})
	if w := certServe(deny, versioned("POST", ra, nil, "1")); w.Code != 403 || len(fc.calls) != 0 {
		t.Fatalf("revoke-approve denied: %d %v", w.Code, fc.calls)
	}
	if w := certServe(deny, versioned("POST", susp, ok, "1")); w.Code != 403 || len(fc.calls) != 0 {
		t.Fatalf("suspend denied: %d %v", w.Code, fc.calls)
	}
}

// C7: the "current" answer used by other services reports an existing CERTIFIED certification as unusable while containment
// applies (entity or tenant-wide), still answers 200 (inspect), and fails closed when the switch state is unknown.
func TestCurrent_C7ContainmentMakesCertificationUnusable(t *testing.T) {
	cert := newCert()
	cert.Status = domain.CertCertified
	for name, c := range map[string]struct {
		guard containment.Guard
		scope string
	}{
		"entity switch": {&scopedGuard{entity: "le-1", class: containment.ClassOwnershipSnapshotCertification}, containment.ScopeEntity},
		"tenant-wide":   {&tenantGuard{}, containment.ScopeTenantWide},
	} {
		fc := &fakeCerts{cert: cert}
		h := certRouter(fc, &recordingAuthz{}, c.guard)
		w := certServe(h, buildRequest("GET", "/v1/cap-table-certifications/current?legal_entity_id=le-1&as_of=2026-03-01", nil))
		var got domain.GateUsable
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != 200 || got.Usable || len(got.ReasonCodes) == 0 || got.ReasonCodes[0] != domain.GateCodeContained || got.ContainmentScope != c.scope {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	// after restore (no switch applies) the normal answer comes back
	fc := &fakeCerts{cert: cert}
	w := certServe(certRouter(fc, &recordingAuthz{}, allowGuard{}), buildRequest("GET", "/v1/cap-table-certifications/current?legal_entity_id=le-1&as_of=2026-03-01", nil))
	var got domain.GateUsable
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || (len(got.ReasonCodes) > 0 && got.ReasonCodes[0] == domain.GateCodeContained) || got.ContainmentScope != "" {
		t.Errorf("after restore: %d %s", w.Code, w.Body.String())
	}
	// unknown containment state: fail closed
	w = certServe(certRouter(fc, &recordingAuthz{}, nil), buildRequest("GET", "/v1/cap-table-certifications/current?legal_entity_id=le-1&as_of=2026-03-01", nil))
	if w.Code != 503 || codeOf(t, w) != "containment_unavailable" {
		t.Errorf("unknown state: %d %s", w.Code, w.Body.String())
	}
}

// C7 in ExecuteAction: the gate request carries a containment check; its refusals map to 423 (engaged) and 503 (unknown).
func TestExecuteAction_C7GateContainmentRefusals(t *testing.T) {
	cfg := &CapTableGateConfig{Enforce: true, ActionTypes: []string{"SHARE_ISSUANCE"}, MaxAge: 0}
	for name, c := range map[string]struct {
		err    error
		status int
		code   string
		scope  string
	}{
		"entity switch":    {&store.CapTableGateContained{Err: &containment.ContainedError{SwitchID: "csw-1", Class: containment.ClassOwnershipSnapshotCertification}}, 423, "containment_active", "ENTITY"},
		"tenant-wide":      {&store.CapTableGateContained{Err: &containment.ContainedError{SwitchID: "tcsw-1", Class: containment.ClassOwnershipSnapshotCertification, Scope: containment.ScopeTenantWide}}, 423, "containment_active", "TENANT_WIDE"},
		"unknown (closed)": {&store.CapTableGateContained{Err: containment.ErrUnavailable}, 503, "containment_unavailable", ""},
	} {
		gs := &gateStore{stubStore: newStubStore(), err: c.err}
		w := execGate(t, gs, cfg, zap.NewNop())
		if w.Code != c.status || codeOf(t, w) != c.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
		var m map[string]string
		_ = json.Unmarshal(w.Body.Bytes(), &m)
		if m["scope"] != c.scope {
			t.Errorf("%s: scope %q in %s", name, m["scope"], w.Body.String())
		}
	}
	// The request handed to the store carries a live containment check against the handler's guard, class and entity.
	g := &scopedGuard{entity: "le-1", class: containment.ClassOwnershipSnapshotCertification}
	gs := &gateStore{stubStore: newStubStore()}
	execGateWithGuard(t, gs, cfg, g)
	if gs.seen == nil || gs.seen.Contain == nil {
		t.Fatal("the gate request must carry the containment check")
	}
	var ce *containment.ContainedError
	if err := gs.seen.Contain(context.Background(), "le-1"); !errors.As(err, &ce) {
		t.Fatalf("an engaged switch must refuse: %v", err)
	}
	if len(g.asked) == 0 || g.asked[len(g.asked)-1] != "le-1/"+string(containment.ClassOwnershipSnapshotCertification) {
		t.Fatalf("asked %v", g.asked)
	}
	// no guard wired: the check refuses (default deny), it never reads as "not contained"
	gs2 := &gateStore{stubStore: newStubStore()}
	execGateWithGuard(t, gs2, cfg, nil)
	if err := gs2.seen.Contain(context.Background(), "le-1"); !errors.Is(err, containment.ErrUnavailable) {
		t.Fatalf("no guard: %v", err)
	}
}

func execGateWithGuard(t *testing.T, gs *gateStore, cfg *CapTableGateConfig, g containment.Guard) {
	t.Helper()
	gs.stubStore.actions["act-1"] = &domain.CorporateAction{ActionID: "act-1", LegalEntityID: "le-1", ActionType: domain.ActionTypeShareIssuance,
		EffectiveDate: "2026-03-01", CreatedBy: "creator", Status: domain.ActionStatusProposed, RowVersion: 1}
	h := New(gs, &stubAuthzClient{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	h.guard = g
	h.WithCapTableGate(*cfg)
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	req := buildRequest("POST", "/v1/corporate-actions/act-1/execute", domain.ExecuteCorporateActionRequest{ExecutedBy: "exec"})
	req.Header.Set("X-Principal-Id", "exec")
	r.ServeHTTP(httptest.NewRecorder(), req)
}
