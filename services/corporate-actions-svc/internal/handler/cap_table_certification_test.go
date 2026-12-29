package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"zoiko.io/corporate-actions-svc/internal/containment"
	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/recordchecks"
	"zoiko.io/corporate-actions-svc/internal/vault"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// fakeCerts overrides only what a test needs; any other call panics on the nil embedded interface.
type fakeCerts struct {
	store.CapTableCertificationStore
	cert     *domain.CapTableCertification
	submitE  error
	decideE  error
	revokeE  error
	currentE error
	calls    []string
	approve  *bool
	lastDecide domain.DecideCertificationRequest

	maxAge   time.Duration
}

func (f *fakeCerts) SubmitCertification(_ context.Context, _ string, _ []string, p string) (*domain.CapTableCertification, error) {
	f.calls = append(f.calls, "submit:"+p)
	return f.cert, f.submitE
}
func (f *fakeCerts) DecideCertification(_ context.Context, _, p string, approve bool, req domain.DecideCertificationRequest) (*domain.CapTableCertification, error) {
	f.calls = append(f.calls, "decide:"+p)
	f.approve = &approve
	f.lastDecide = req
	return f.cert, f.decideE
}
func (f *fakeCerts) RequestRevocation(_ context.Context, _, p, _ string) (*domain.CapTableCertification, error) {
	f.calls = append(f.calls, "revoke:"+p)
	return f.cert, f.revokeE
}
func (f *fakeCerts) ApproveRevocation(_ context.Context, _, p, _ string) (*domain.CapTableCertification, error) {
	f.calls = append(f.calls, "revoke-approve:"+p)
	return f.cert, f.revokeE
}
func (f *fakeCerts) SuspendCertification(_ context.Context, _, p string, _ domain.SuspendCertificationRequest) (*domain.CapTableCertification, error) {
	f.calls = append(f.calls, "suspend:"+p)
	return f.cert, f.revokeE
}
func (f *fakeCerts) GetCertification(context.Context, string) (*domain.CapTableCertification, error) {
	if f.cert == nil {
		return nil, domain.ErrCertificationNotFound
	}
	return f.cert, nil
}
func (f *fakeCerts) ListCertifications(context.Context, string) ([]domain.CapTableCertification, error) {
	f.calls = append(f.calls, "list")
	return []domain.CapTableCertification{*f.cert}, nil
}
func (f *fakeCerts) CertificationHistory(context.Context, string) ([]domain.CertificationHistoryEntry, error) {
	return []domain.CertificationHistoryEntry{}, nil
}
func (f *fakeCerts) CurrentCertification(_ context.Context, e, a string, maxAge time.Duration) (*domain.GateUsable, error) {
	f.maxAge = maxAge
	if f.currentE != nil {
		return nil, f.currentE
	}
	return &domain.GateUsable{LegalEntityID: e, AsOf: a, ReasonCodes: []string{domain.GateCodeRequired}}, nil
}

func certRouter(fc *fakeCerts, az *recordingAuthz, g containment.Guard) http.Handler {
	base := New(newStubStore(), az, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	base.guard = g
	r := chi.NewRouter()
	RegisterCapTableCertificationRoutes(r, NewCapTableCertification(NewShareRegister(base, &fakeShares{snaps: nil}), fc).WithMaxAge(36*time.Hour))
	return r
}

func newCert() *domain.CapTableCertification {
	return &domain.CapTableCertification{CertificationID: "ctc-1", LegalEntityID: "le-1", AsOf: "2026-03-01", Status: domain.CertProposed, RowVersion: 1}
}

func versioned(method, path string, body interface{}, v string) *http.Request {
	r := buildRequest(method, path, body)
	if v != "" {
		r.Header.Set("X-Expected-Version", v)
	}
	return r
}

func certServe(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestApproveAndReject_ActionContainmentVersionAndErrors(t *testing.T) {
	fc := &fakeCerts{cert: newCert()}
	az := &recordingAuthz{}
	h := certRouter(fc, az, allowGuard{})
	w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/approve", nil, "1"))
	if w.Code != 200 || fc.approve == nil || !*fc.approve || az.asked[len(az.asked)-1] != "CAP_TABLE_CERTIFICATION_APPROVE" {
		t.Fatalf("approve: %d %s asked=%v", w.Code, w.Body.String(), az.asked)
	}
	// reject uses the same action and carries approve=false
	if w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/reject", map[string]string{"reason": "no"}, "1")); w.Code != 200 || *fc.approve {
		t.Fatalf("reject: %d %s", w.Code, w.Body.String())
	}
	// expected_version is required
	fc.calls = nil
	if w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/approve", nil, "")); w.Code != 400 || len(fc.calls) != 0 {
		t.Fatalf("no expected version: %d %v", w.Code, fc.calls)
	}
	// errors map to their statuses and codes
	for name, c := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"checker not independent": {domain.ErrCertificationChecker, 403, "cap_table_certification_checker_not_independent"},
		"checker is executor":     {domain.ErrCertificationExecutor, 403, "cap_table_certification_checker_is_executor"},
		"stale":                   {domain.ErrCertificationStale, 409, "cap_table_certification_stale"},
		"wrong status":            {domain.ErrCertificationStatus, 409, "cap_table_certification_status"},
		"reason":                  {domain.ErrCertificationReason, 400, ""},
		"not found":               {domain.ErrCertificationNotFound, 404, ""},
	} {
		fc.decideE = c.err
		w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/approve", nil, "1"))
		if w.Code != c.status || (c.code != "" && codeOf(t, w) != c.code) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	fc.decideE = nil
	// 403 when the approve action is denied; the store is never reached
	fc.calls = nil
	deny := certRouter(fc, &recordingAuthz{deny: map[string]bool{"CAP_TABLE_CERTIFICATION_APPROVE": true}}, allowGuard{})
	if w := certServe(deny, versioned("POST", "/v1/cap-table-certifications/ctc-1/approve", nil, "1")); w.Code != 403 || len(fc.calls) != 0 {
		t.Fatalf("denied: %d %v", w.Code, fc.calls)
	}
}

func TestContainment_BlocksNewCertificationsOnly(t *testing.T) {
	fc := &fakeCerts{cert: newCert()}
	g := &scopedGuard{entity: "le-1", class: containment.ClassOwnershipSnapshotCertification}
	h := certRouter(fc, &recordingAuthz{}, g)
	for _, path := range []string{"/v1/cap-table-certifications/ctc-1/approve", "/v1/cap-table-certifications/ctc-1/reject"} {
		fc.calls = nil
		w := certServe(h, versioned("POST", path, map[string]string{"reason": "x"}, "1"))
		if w.Code != 423 || codeOf(t, w) != "containment_active" || len(fc.calls) != 0 {
			t.Errorf("%s: %d %s calls=%v", path, w.Code, w.Body.String(), fc.calls)
		}
	}
	// Not blocked: revoke (mitigation), every read, and the "current" check.
	if w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/revoke", map[string]string{"reason": "reliance withdrawn"}, "1")); w.Code != 202 {
		t.Errorf("revoke must stay available under containment: %d %s", w.Code, w.Body.String())
	}
	for _, p := range []string{"/v1/cap-table-certifications?legal_entity_id=le-1", "/v1/cap-table-certifications/ctc-1", "/v1/cap-table-certifications/ctc-1/history",
		"/v1/cap-table-certifications/current?legal_entity_id=le-1&as_of=2026-03-01"} {
		if w := certServe(h, buildRequest("GET", p, nil)); w.Code != 200 {
			t.Errorf("read %s under containment: %d %s", p, w.Code, w.Body.String())
		}
	}
	// A missing guard is default deny, never "not contained".
	nilGuard := certRouter(fc, &recordingAuthz{}, nil)
	if w := certServe(nilGuard, versioned("POST", "/v1/cap-table-certifications/ctc-1/approve", nil, "1")); w.Code != 503 || codeOf(t, w) != "containment_unavailable" {
		t.Errorf("nil guard: %d %s", w.Code, w.Body.String())
	}
	if w := certServe(nilGuard, versioned("POST", "/v1/cap-table-certifications/ctc-1/revoke", map[string]string{"reason": "r"}, "1")); w.Code != 202 {
		t.Errorf("revoke does not consult containment: %d", w.Code)
	}
}

func TestRevoke_ActionReasonAndVersion(t *testing.T) {
	fc := &fakeCerts{cert: newCert()}
	az := &recordingAuthz{}
	h := certRouter(fc, az, allowGuard{})
	if w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/revoke", map[string]string{"reason": " "}, "1")); w.Code != 400 {
		t.Fatalf("blank reason: %d", w.Code)
	}
	if w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/revoke", map[string]string{"reason": "r"}, "")); w.Code != 400 {
		t.Fatalf("no expected version: %d", w.Code)
	}
	if w := certServe(h, versioned("POST", "/v1/cap-table-certifications/ctc-1/revoke", map[string]string{"reason": "r"}, "1")); w.Code != 202 || az.asked[len(az.asked)-1] != "CAP_TABLE_CERTIFICATION_REVOKE" {
		t.Fatalf("revoke: %d asked=%v", w.Code, az.asked)
	}
	deny := certRouter(fc, &recordingAuthz{deny: map[string]bool{"CAP_TABLE_CERTIFICATION_REVOKE": true}}, allowGuard{})
	fc.calls = nil
	if w := certServe(deny, versioned("POST", "/v1/cap-table-certifications/ctc-1/revoke", map[string]string{"reason": "r"}, "1")); w.Code != 403 || len(fc.calls) != 0 {
		t.Fatalf("denied: %d", w.Code)
	}
}

func TestCurrent_ReportsVerdictAndFailsClosedWith503(t *testing.T) {
	fc := &fakeCerts{cert: newCert()}
	h := certRouter(fc, &recordingAuthz{}, allowGuard{})
	w := certServe(h, buildRequest("GET", "/v1/cap-table-certifications/current?legal_entity_id=le-1&as_of=2026-03-01", nil))
	var got domain.GateUsable
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != 200 || got.Usable || got.ReasonCodes[0] != domain.GateCodeRequired || fc.maxAge != 36*time.Hour {
		t.Fatalf("current: %d %s maxAge=%v", w.Code, w.Body.String(), fc.maxAge)
	}
	for _, q := range []string{"?as_of=2026-03-01", "?legal_entity_id=le-1", "?legal_entity_id=le-1&as_of=03/01/2026"} {
		if w := certServe(h, buildRequest("GET", "/v1/cap-table-certifications/current"+q, nil)); w.Code != 400 {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
	fc.currentE = context.DeadlineExceeded
	if w := certServe(h, buildRequest("GET", "/v1/cap-table-certifications/current?legal_entity_id=le-1&as_of=2026-03-01", nil)); w.Code != 503 || codeOf(t, w) != "cap_table_gate_unavailable" {
		t.Fatalf("unavailable: %d %s", w.Code, w.Body.String())
	}
}

func TestSubmit_ValidationAndAction(t *testing.T) {
	fc := &fakeCerts{cert: newCert()}
	h := certRouter(fc, &recordingAuthz{}, allowGuard{})
	if w := certServe(h, buildRequest("POST", "/v1/cap-table-certifications", map[string]interface{}{"evidence_ids": []string{"e"}})); w.Code != 400 {
		t.Fatalf("no snapshot: %d", w.Code)
	}
	if w := certServe(h, buildRequest("POST", "/v1/cap-table-certifications", map[string]interface{}{"snapshot_id": "ows-1"})); w.Code != 400 {
		t.Fatalf("no evidence: %d", w.Code)
	}
}

// ---- gate G1 in ExecuteAction ----

type gateStore struct {
	*stubStore
	err  error
	seen *store.CapTableGateRequest
	set  *domain.GateUsable
}

func (g *gateStore) ExecuteAction(ctx context.Context, id string, req *domain.ExecuteCorporateActionRequest) (*domain.CorporateAction, error) {
	g.seen = store.CapTableGateRequestFrom(ctx)
	if g.seen != nil && g.set != nil {
		g.seen.Result = g.set
	}
	if g.err != nil {
		return nil, g.err
	}
	return g.stubStore.ExecuteAction(ctx, id, req)
}

func execGate(t *testing.T, gs *gateStore, cfg *CapTableGateConfig, logger *zap.Logger) *httptest.ResponseRecorder {
	t.Helper()
	gs.stubStore.actions["act-1"] = &domain.CorporateAction{ActionID: "act-1", LegalEntityID: "le-1", ActionType: domain.ActionTypeShareIssuance,
		EffectiveDate: "2026-03-01", CreatedBy: "creator", Status: domain.ActionStatusProposed, RowVersion: 1}
	h := New(gs, &stubAuthzClient{}, &stubEvidenceReq{}, &stubResolutions{}, logger)
	if cfg != nil {
		h.WithCapTableGate(*cfg)
	}
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	req := buildRequest("POST", "/v1/corporate-actions/act-1/execute", domain.ExecuteCorporateActionRequest{ExecutedBy: "exec"})
	req.Header.Set("X-Principal-Id", "exec")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestExecuteAction_GateOffByDefaultMeansNoGateRequest(t *testing.T) {
	gs := &gateStore{stubStore: newStubStore()}
	if w := execGate(t, gs, nil, zap.NewNop()); w.Code != 200 || gs.seen != nil {
		t.Fatalf("without WithCapTableGate nothing changes: %d seen=%v", w.Code, gs.seen)
	}
}

func TestExecuteAction_EnforcingGateRefusals(t *testing.T) {
	cfg := &CapTableGateConfig{Enforce: true, ActionTypes: []string{"SHARE_ISSUANCE"}, MaxAge: time.Hour}
	for name, c := range map[string]struct {
		err    error
		status int
		code   string
	}{
		"required":                  {&store.CapTableGateRefusal{Usable: domain.GateUsable{ReasonCodes: []string{domain.GateCodeRequired}}}, 409, domain.GateCodeRequired},
		"stale":                     {&store.CapTableGateRefusal{Usable: domain.GateUsable{ReasonCodes: []string{domain.GateCodeStale, "ledger_fingerprint_changed"}}}, 409, domain.GateCodeStale},
		"expired":                   {&store.CapTableGateRefusal{Usable: domain.GateUsable{ReasonCodes: []string{domain.GateCodeExpired}}}, 409, domain.GateCodeExpired},
		"revoked":                   {&store.CapTableGateRefusal{Usable: domain.GateUsable{ReasonCodes: []string{"cap_table_certification_revoked"}}}, 409, "cap_table_certification_revoked"},
		"unavailable (fail closed)": {&store.CapTableGateUnavailable{Err: context.DeadlineExceeded}, 503, domain.GateCodeUnavailable},
	} {
		gs := &gateStore{stubStore: newStubStore(), err: c.err}
		w := execGate(t, gs, cfg, zap.NewNop())
		if w.Code != c.status || codeOf(t, w) != c.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
		if gs.seen == nil || !gs.seen.Enforce || gs.seen.MaxAge != time.Hour || !gs.seen.ActionTypes["SHARE_ISSUANCE"] || gs.seen.ActionTypes["MERGER"] {
			t.Errorf("%s: gate request %+v", name, gs.seen)
		}
	}
	// Other failures keep their own mapping (the gate does not swallow them).
	gs := &gateStore{stubStore: newStubStore(), err: domain.ErrActionAlreadyExecuted}
	if w := execGate(t, gs, cfg, zap.NewNop()); w.Code != 409 || codeOf(t, w) != "" {
		t.Errorf("already executed: %d %s", w.Code, w.Body.String())
	}
}

func TestExecuteAction_ShadowGateLogsWouldBlockAndNeverRefuses(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	gs := &gateStore{stubStore: newStubStore(), set: &domain.GateUsable{Usable: false, ReasonCodes: []string{domain.GateCodeRequired}}}
	w := execGate(t, gs, &CapTableGateConfig{Enforce: false, ActionTypes: []string{"SHARE_ISSUANCE"}}, zap.New(core))
	if w.Code != 200 || gs.seen == nil || gs.seen.Enforce {
		t.Fatalf("shadow must execute: %d %+v", w.Code, gs.seen)
	}
	found := false
	for _, e := range logs.All() {
		if strings.Contains(e.Message, "cap_table_gate_shadow: would block") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the would-block must be logged: %v", logs.All())
	}
	// A usable result logs nothing.
	core2, logs2 := observer.New(zap.WarnLevel)
	gs2 := &gateStore{stubStore: newStubStore(), set: &domain.GateUsable{Usable: true}}
	if w := execGate(t, gs2, &CapTableGateConfig{Enforce: false, ActionTypes: []string{"SHARE_ISSUANCE"}}, zap.New(core2)); w.Code != 200 || logs2.Len() != 0 {
		t.Fatalf("usable shadow: %d logs=%d", w.Code, logs2.Len())
	}
}

type snapShares struct{ fakeShares }

func (snapShares) GetSnapshot(context.Context, string) (*domain.OwnershipSnapshot, error) {
	return &domain.OwnershipSnapshot{SnapshotID: "ows-1", LegalEntityID: "le-1", AsOf: "2026-03-01"}, nil
}

func TestSubmit_MakerActionAndContainment(t *testing.T) {
	fc := &fakeCerts{cert: newCert()}
	az := &recordingAuthz{}
	mk := func(g containment.Guard, a *recordingAuthz) http.Handler {
		base := New(newStubStore(), a, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
		base.guard = g
		r := chi.NewRouter()
		RegisterCapTableCertificationRoutes(r, NewCapTableCertification(NewShareRegister(base, &snapShares{}), fc))
		return r
	}
	body := map[string]interface{}{"snapshot_id": "ows-1", "evidence_ids": []string{"evd-1"}}
	if w := certServe(mk(allowGuard{}, az), buildRequest("POST", "/v1/cap-table-certifications", body)); w.Code != 201 || az.asked[len(az.asked)-1] != "OWNERSHIP_SNAPSHOT_CERTIFY" {
		t.Fatalf("submit: %d %s asked=%v", w.Code, w.Body.String(), az.asked)
	}
	fc.calls = nil
	g := &scopedGuard{entity: "le-1", class: containment.ClassOwnershipSnapshotCertification}
	if w := certServe(mk(g, &recordingAuthz{}), buildRequest("POST", "/v1/cap-table-certifications", body)); w.Code != 423 || len(fc.calls) != 0 {
		t.Fatalf("contained submit: %d calls=%v", w.Code, fc.calls)
	}
	if w := certServe(mk(allowGuard{}, &recordingAuthz{deny: map[string]bool{"OWNERSHIP_SNAPSHOT_CERTIFY": true}}), buildRequest("POST", "/v1/cap-table-certifications", body)); w.Code != 403 || len(fc.calls) != 0 {
		t.Fatalf("denied submit: %d", w.Code)
	}
	fc.submitE = domain.ErrCertificationOpen
	if w := certServe(mk(allowGuard{}, &recordingAuthz{}), buildRequest("POST", "/v1/cap-table-certifications", body)); w.Code != 409 {
		t.Fatalf("open: %d", w.Code)
	}
}

// fakeManifestVault answers the document-vault lookup behind the Q11 manifest check.
type fakeManifestVault struct {
	v   *vault.Version
	err error
}

func (f fakeManifestVault) GetVersion(context.Context, vault.Caller, string) (*vault.Version, error) {
	return f.v, f.err
}

const manifestVersionID = "6f1c1c58-6a64-4b0e-9d5c-2f9a3f9c1a11"

func approveManifest(t *testing.T, vf recordchecks.Vault, ref, digest string) (*fakeCerts, *httptest.ResponseRecorder) {
	t.Helper()
	fc := &fakeCerts{cert: newCert()}
	base := New(newStubStore(), &recordingAuthz{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop())
	base.guard = allowGuard{}
	r := chi.NewRouter()
	h := NewCapTableCertification(NewShareRegister(base, &fakeShares{snaps: nil}), fc)
	if vf != nil {
		h = h.WithChecks(recordchecks.New(vf, nil))
	}
	RegisterCapTableCertificationRoutes(r, h)
	body := map[string]string{"population_manifest_ref": ref, "population_manifest_digest_sha256": digest, "attestation_statement": "I attest"}
	return fc, certServe(r, versioned("POST", "/v1/cap-table-certifications/ctc-1/approve", body, "1"))
}

// Q11 (decided 29 Dec 2026): the document vault resolves and verifies the population manifest. VERIFIED only when the vault
// holds the committed version and its hash equals the digest; a vault that says "not there" or "different" refuses the
// approval; a vault that cannot answer is recorded with its reason and never read as a pass.
func TestApprove_ManifestIsResolvedByTheVault(t *testing.T) {
	ref := "vault://document-versions/" + manifestVersionID
	good := &vault.Version{VersionID: manifestVersionID, ContentHash: "ABCD", CommitStatus: "COMMITTED"}

	fc, w := approveManifest(t, fakeManifestVault{v: good}, ref, "abcd")
	if w.Code != 200 || fc.lastDecide.ManifestLookup == nil || fc.lastDecide.ManifestLookup.Check != domain.CheckVerified {
		t.Fatalf("verified: %d %s %+v", w.Code, w.Body.String(), fc.lastDecide.ManifestLookup)
	}
	for name, tc := range map[string]struct {
		vf     recordchecks.Vault
		ref    string
		digest string
		reason string
	}{
		"no digest supplied":    {fakeManifestVault{v: good}, ref, "", domain.ReasonNoDigest},
		"vault unavailable":     {fakeManifestVault{err: vault.ErrUnavailable}, ref, "abcd", domain.ReasonUnavailable},
		"vault refused caller":  {fakeManifestVault{err: vault.ErrAccessDenied}, ref, "abcd", domain.ReasonAccessDenied},
		"not a vault reference": {fakeManifestVault{v: good}, "manifest-ref-1", "abcd", domain.ReasonNotVaultRef},
		"vault not configured":  {nil, ref, "abcd", domain.ReasonNotConfigured},
	} {
		fc, w := approveManifest(t, tc.vf, tc.ref, tc.digest)
		l := fc.lastDecide.ManifestLookup
		if w.Code != 200 || l == nil || l.Check == domain.CheckVerified || l.Reason != tc.reason {
			t.Errorf("%s: %d %s lookup=%+v want reason %s", name, w.Code, w.Body.String(), l, tc.reason)
		}
	}
	for name, vf := range map[string]recordchecks.Vault{
		"hash differs":  fakeManifestVault{v: &vault.Version{VersionID: manifestVersionID, ContentHash: "ffff", CommitStatus: "COMMITTED"}},
		"not in vault": fakeManifestVault{err: vault.ErrNotFound},
	} {
		fc, w := approveManifest(t, vf, ref, "abcd")
		if w.Code != 422 || codeOf(t, w) != "population_manifest_not_verified" || len(fc.calls) != 0 {
			t.Errorf("%s: %d %s calls=%v", name, w.Code, w.Body.String(), fc.calls)
		}
	}
}
