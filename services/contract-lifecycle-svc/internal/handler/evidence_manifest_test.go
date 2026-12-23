package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/evidencemanifest"
)

type stubManifest struct {
	res  *evidencemanifest.Readiness
	err  error
	last evidencemanifest.Query
	n    int
}

func (s *stubManifest) Readiness(_ context.Context, q evidencemanifest.Query) (*evidencemanifest.Readiness, error) {
	s.n++
	s.last = q
	return s.res, s.err
}

func manifestFixture(t *testing.T, m evidencemanifest.Checker, required bool, docHash *string) http.Handler {
	t.Helper()
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent,
		TotalValue: 250000, Currency: "EUR", DocumentHash: docHash,
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).
		WithSignerAuthority(&stubSigner{}, true).
		WithSignatureEvidence(&stubEsign{st: completed}, false).
		WithEvidenceManifest(m, required, false).
		WithContainmentGuard(allowGuard{})
	return newChiRouter(h)
}

func manifestCheckOf(rd *domain.ExecutionReadiness) *domain.ExecutionCheck {
	for i := range rd.Checks {
		if rd.Checks[i].Code == domain.CheckEvidenceManifest {
			return &rd.Checks[i]
		}
	}
	return nil
}

func TestManifestGate_NotConfigured_BlocksWhateverTheFlagSays(t *testing.T) {
	rd := readiness(t, manifestFixture(t, nil, false, nil), "")
	ck := manifestCheckOf(rd)
	if ck == nil || ck.Status != domain.CheckNotConfigured || ck.Advisory || rd.Ready {
		t.Fatalf("unset EVIDENCE_MANIFEST_URL must report NOT_CONFIGURED and block even with the flag off (Q13): %+v", rd.Checks)
	}
	// Required and not configured fails closed: 503, the gate could not be evaluated.
	r := manifestFixture(t, nil, true, nil)
	if rd := readiness(t, r, ""); rd.Ready {
		t.Fatal("required but not configured must not be ready")
	}
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), ""); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503, got %d %s", w.Code, w.Body)
	}
	// A typed-nil *Client (what NewClient("") returns) is "not configured", not a client that errors.
	var c *evidencemanifest.Client
	if ck := manifestCheckOf(readiness(t, manifestFixture(t, c, false, nil), "")); ck.Status != domain.CheckNotConfigured {
		t.Fatalf("typed nil client: %+v", ck)
	}
}

func TestManifestGate_FlagOffNeverBypasses(t *testing.T) {
	m := &stubManifest{res: &evidencemanifest.Readiness{Ready: false, Reasons: []string{"NO_SEALED_MANIFEST"}}}
	r := manifestFixture(t, m, false, nil)
	rd := readiness(t, r, "")
	ck := manifestCheckOf(rd)
	if ck.Status != domain.CheckBlocked || ck.Advisory || rd.Ready {
		t.Fatalf("with the flag off a BLOCKED manifest must still make the contract not ready: %+v", ck)
	}
	if len(ck.Reasons) != 1 || ck.Reasons[0] != "NO_SEALED_MANIFEST" {
		t.Fatalf("reason codes must be surfaced: %+v", ck)
	}
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), ""); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("flag-off execution without a sealed manifest must be refused: %d %s", w.Code, w.Body)
	}
}

// T49: a contract version without signed-artifact provenance is not certified when the gate is required.
func TestManifestGate_Required_BlocksNotReadyWithReasons(t *testing.T) {
	m := &stubManifest{res: &evidencemanifest.Readiness{Ready: false, Reasons: []string{"NO_SEALED_MANIFEST", "SIGNED_ARTIFACT_DIGEST_NOT_COVERED"}}}
	r := manifestFixture(t, m, true, nil)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d %s", w.Code, w.Body)
	}
	g := decodeGate(t, w)
	ck := manifestCheckOf(g.Readiness)
	if g.Code != "execution_blocked" || ck == nil || ck.Status != domain.CheckBlocked || ck.Advisory ||
		strings.Join(ck.Reasons, ",") != "NO_SEALED_MANIFEST,SIGNED_ARTIFACT_DIGEST_NOT_COVERED" {
		t.Fatalf("reasons from the manifest service must be surfaced: %+v", g)
	}
}

func TestManifestGate_Required_FailsClosedOnErrorTimeoutAndUnreachable(t *testing.T) {
	for name, err := range map[string]error{
		"unreachable": evidencemanifest.ErrUnavailable,
		"timeout":     context.DeadlineExceeded,
		"other":       http.ErrServerClosed,
	} {
		r := manifestFixture(t, &stubManifest{err: err}, true, nil)
		w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
		if w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: want 503, got %d %s", name, w.Code, w.Body)
		}
		if ck := manifestCheckOf(decodeGate(t, w).Readiness); ck == nil || ck.Status != domain.CheckUnavailable {
			t.Errorf("%s: %+v", name, ck)
		}
	}
	// Flag off: the same outage still refuses execution (Q13).
	w := do(manifestFixture(t, &stubManifest{err: evidencemanifest.ErrUnavailable}, false, nil), http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("flag-off outage must still refuse execution: %d %s", w.Code, w.Body)
	}
}

func TestManifestGate_Required_PassesAndAsksTheRightQuestion(t *testing.T) {
	digest := strings.Repeat("ab", 32)
	m := &stubManifest{res: &evidencemanifest.Readiness{Ready: true}}
	r := manifestFixture(t, m, true, &digest)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "signer-boss")
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %s", w.Code, w.Body)
	}
	q := m.last
	if q.SubjectType != "CONTRACT_VERSION" || q.SubjectID != "ctr-001" || q.Purpose != "ACTION" || q.LegalEntityID != "le-001" ||
		q.SignedArtifactDigest != digest || q.PrincipalID != "signer-boss" {
		t.Fatalf("query: %+v", q)
	}
	// A hash the caller presents wins over the stored one.
	other := strings.Repeat("cd", 32)
	rd := readiness(t, manifestFixture(t, m, true, &digest), "&document_hash="+other)
	// (the sealed e-signature hash differs from the presented one, so the contract as a whole is not ready; the manifest check is what is asked here)
	if ck := manifestCheckOf(rd); ck == nil || ck.Status != domain.CheckPass || m.last.SignedArtifactDigest != other {
		t.Fatalf("presented digest: %+v / %q", rd.Checks, m.last.SignedArtifactDigest)
	}
}

// ---- matter archive (T50) ----

func archiveRig(m evidencemanifest.Checker, required bool, status domain.MatterStatus) (http.Handler, *fakeStateStore) {
	mt := &domain.Matter{MatterID: "mtr-1", LegalEntityID: "le-1", OpenedBy: "gc", Status: status, PrivilegeClass: domain.PrivilegeStandard}
	fs, st := &fakeMatterStore{matter: mt}, &fakeStateStore{}
	h := New(newStubStore(), &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).WithEvidenceManifest(m, false, required)
	r := chi.NewRouter()
	base := NewMatterHandler(h, fs, nil)
	RegisterMatterRoutes(r, base)
	RegisterMatterStateRoutes(r, NewMatterStateHandler(base, st))
	return r, st
}

func TestMatterArchive_ManifestRequiredBlocksWithReasons(t *testing.T) {
	m := &stubManifest{res: &evidencemanifest.Readiness{Ready: false, Reasons: []string{"NO_SOURCE_DIGEST", "ACCESS_EXPIRY_MISSING"}}}
	h, st := archiveRig(m, true, domain.MatterClosed)
	w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/archive", map[string]string{"reason": "done"})
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d %s", w.Code, w.Body)
	}
	var body struct {
		Code      string                  `json:"code"`
		Readiness domain.ArchiveReadiness `json:"readiness"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Code != "evidence_manifest_blocked" || body.Readiness.Checks[0].Reasons[0] != "NO_SOURCE_DIGEST" {
		t.Fatalf("reasons must be surfaced: %+v", body)
	}
	if len(st.called) != 0 {
		t.Fatalf("a blocked archive must not reach the store: %v", st.called)
	}
	if q := m.last; q.SubjectType != "LEGAL_MATTER" || q.SubjectID != "mtr-1" || q.Purpose != "EXPORT" || q.LegalEntityID != "le-1" {
		t.Fatalf("query: %+v", q)
	}
}

func TestMatterArchive_FailsClosedWhenRequiredAndServiceDownOrUnconfigured(t *testing.T) {
	for name, m := range map[string]evidencemanifest.Checker{
		"down":           &stubManifest{err: evidencemanifest.ErrUnavailable},
		"not configured": nil,
	} {
		h, st := archiveRig(m, true, domain.MatterClosed)
		w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/archive", map[string]string{"reason": "done"})
		if w.Code != http.StatusServiceUnavailable || len(st.called) != 0 {
			t.Errorf("%s: %d %s %v", name, w.Code, w.Body, st.called)
		}
	}
}

func TestMatterArchive_AdvisoryByDefaultAndPassesWhenReady(t *testing.T) {
	// Default: not required, nothing configured: archiving works as before.
	h, st := archiveRig(nil, false, domain.MatterClosed)
	if w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/archive", map[string]string{"reason": "done"}); w.Code != http.StatusOK || len(st.called) != 1 {
		t.Fatalf("advisory: %d %s", w.Code, w.Body)
	}
	// Required and ready.
	h, st = archiveRig(&stubManifest{res: &evidencemanifest.Readiness{Ready: true}}, true, domain.MatterClosed)
	if w := call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/archive", map[string]string{"reason": "done"}); w.Code != http.StatusOK || len(st.called) != 1 {
		t.Fatalf("ready: %d %s", w.Code, w.Body)
	}
	// A matter that is not CLOSED is left to the store's own refusal, not the manifest gate.
	m := &stubManifest{res: &evidencemanifest.Readiness{Ready: false}}
	h, _ = archiveRig(m, true, domain.MatterActive)
	call(h, "gc", http.MethodPost, "/v1/legal-matters/mtr-1/archive", map[string]string{"reason": "done"})
	if m.n != 0 {
		t.Fatal("the manifest service must not be asked about a matter that is not closed")
	}
}

func TestMatterArchiveReadiness_ReportsWithoutChangingAnything(t *testing.T) {
	m := &stubManifest{res: &evidencemanifest.Readiness{Ready: false, Reasons: []string{"ACCESS_EXPIRED"}}}
	h, st := archiveRig(m, false, domain.MatterClosed)
	w := call(h, "gc", http.MethodGet, "/v1/legal-matters/mtr-1/archive-readiness", nil)
	if w.Code != http.StatusOK || len(st.called) != 0 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var out domain.ArchiveReadiness
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	ck := out.Checks[0]
	if !out.Ready || ck.Status != domain.CheckBlocked || !ck.Advisory || ck.Reasons[0] != "ACCESS_EXPIRED" {
		t.Fatalf("%+v", out)
	}
}
