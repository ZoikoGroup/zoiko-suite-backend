package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/evidencemanifest"

	"zoiko.io/contract-lifecycle-svc/internal/containment"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
)

// allowGuard is the "nothing is contained" guard the legacy tests use; production wires the PostgreSQL store.
type allowGuard struct{}

func (allowGuard) Check(context.Context, string, containment.CommandClass) error { return nil }

type scopedGuard struct {
	entity string
	class  containment.CommandClass
	err    error
	asked  []string
}

func (g *scopedGuard) Check(_ context.Context, entity string, class containment.CommandClass) error {
	g.asked = append(g.asked, entity+"/"+string(class))
	if g.err != nil {
		return g.err
	}
	if entity == g.entity && class == g.class {
		return &containment.ContainedError{SwitchID: "csw-1", Class: class, Purpose: "test"}
	}
	return nil
}

func gateCode(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	c, _ := m["code"].(string)
	return c
}

// containedFixture: a contract that passes every gate (completed envelope, signer authority) so that a refusal can only
// come from containment, or its absence proves the normal gates run.
func containedFixture(t *testing.T, g containment.Guard) (http.Handler, *stubStore) {
	t.Helper()
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent, TotalValue: 250000, Currency: "EUR",
	}
	st.contracts["ctr-002"] = &domain.Contract{
		ContractID: "ctr-002", TenantID: "tenant-test-01", LegalEntityID: "le-002",
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent, TotalValue: 250000, Currency: "EUR",
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).
		WithSignerAuthority(&stubSigner{}, true).
		WithSignatureEvidence(&stubEsign{st: completed}, true).
		WithEvidenceManifest(&stubManifest{res: &evidencemanifest.Readiness{Ready: true}}, true, false)
	if g != nil {
		h.WithContainmentGuard(g)
	}
	return newChiRouter(h), st
}

func TestContainment_NoGuardWired_RefusesDispatchAndExecution_DefaultDeny(t *testing.T) {
	// a containment store with no database behind it (what a service started without one would hold)
	r, st := containedFixture(t, (*containment.Store)(nil))
	for _, p := range []string{"/v1/contracts/ctr-001/send-for-signature", "/v1/contracts/ctr-001/record-execution"} {
		w := do(r, http.MethodPost, p, execBody(), "")
		if w.Code != http.StatusServiceUnavailable || gateCode(t, w) != "containment_unavailable" {
			t.Fatalf("%s with no guard: want 503 containment_unavailable, got %d %s", p, w.Code, w.Body.String())
		}
	}
	if st.contracts["ctr-001"].Status != domain.ContractStatusApproved {
		t.Fatal("a refused command changed the contract")
	}
}

func TestContainment_ConfigurationError_DeniesRatherThanAllows(t *testing.T) {
	r, st := containedFixture(t, &scopedGuard{err: containment.ErrUnavailable})
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusServiceUnavailable || gateCode(t, w) != "containment_unavailable" || st.contracts["ctr-001"].Status != domain.ContractStatusApproved {
		t.Fatalf("guard error must deny: %d %s", w.Code, w.Body.String())
	}
}

func TestContainment_BlocksOnlyItsClassAndEntity_ReadsAndEvidenceCaptureContinue(t *testing.T) {
	g := &scopedGuard{entity: "le-001", class: containment.ClassExecutionCertification}
	r, st := containedFixture(t, g)

	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusLocked || gateCode(t, w) != "containment_active" || st.contracts["ctr-001"].Status != domain.ContractStatusApproved {
		t.Fatalf("contained record-execution: want 423 containment_active and no change, got %d %s", w.Code, w.Body.String())
	}
	// another entity is untouched: the normal gates run and (everything being in order) execution is recorded
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-002/record-execution", execBody(), ""); w.Code != http.StatusOK {
		t.Fatalf("a switch on le-001 blocked le-002: %d %s", w.Code, w.Body.String())
	}
	// another class on the same entity is untouched
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/send-for-signature", nil, ""); w.Code == http.StatusLocked {
		t.Fatalf("an EXECUTION_CERTIFICATION switch blocked dispatch: %d", w.Code)
	}
	// reads and the readiness evaluation are never contained
	for _, p := range []string{"/v1/contracts/ctr-001", "/v1/contracts/ctr-001/execution-readiness?signatory_principal_id=signer-001", "/v1/contracts"} {
		if w := do(r, http.MethodGet, p, nil, ""); w.Code == http.StatusLocked || w.Code == http.StatusServiceUnavailable {
			t.Fatalf("read %s refused while contained: %d %s", p, w.Code, w.Body.String())
		}
	}
}

func TestContainment_DispatchBlocked_AndLiftingAddsNoBypass(t *testing.T) {
	g := &scopedGuard{entity: "le-001", class: containment.ClassSignatureDispatch}
	r, _ := containedFixture(t, g)
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/send-for-signature", nil, ""); w.Code != http.StatusLocked {
		t.Fatalf("contained dispatch: want 423, got %d %s", w.Code, w.Body.String())
	}
	if len(g.asked) == 0 || g.asked[0] != "le-001/SIGNATURE_DISPATCH" {
		t.Fatalf("guard asked %v", g.asked)
	}
}

// Q13: the guard only adds a refusal. With nothing contained, a contract that fails a normal gate still fails it.
func TestContainment_NotContained_NormalGatesStillRefuse(t *testing.T) {
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent, TotalValue: 250000, Currency: "EUR",
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).
		WithSignerAuthority(&stubSigner{}, false).
		WithSignatureEvidence(&stubEsign{st: noEnvelope}, false).
		WithContainmentGuard(allowGuard{})
	w := do(newChiRouter(h), http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusUnprocessableEntity || gateCode(t, w) != "execution_blocked" {
		t.Fatalf("flags off and nothing contained: want the gate to refuse, got %d %s", w.Code, w.Body.String())
	}
}
