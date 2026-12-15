package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/esign"
)

type stubEsign struct {
	st  *esign.Status
	err error
}

func (s *stubEsign) ContractSignatureStatus(_ context.Context, _, _, _, _ string) (*esign.Status, error) {
	return s.st, s.err
}

func esignFixture(t *testing.T, es SignatureEvidenceClient, required bool) http.Handler {
	t.Helper()
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent,
		TotalValue: 250000, Currency: "EUR",
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).
		WithSignerAuthority(&stubSigner{}, true).
		WithSignatureEvidence(es, required)
	return newChiRouter(h)
}

func readiness(t *testing.T, r http.Handler, query string) *domain.ExecutionReadiness {
	t.Helper()
	w := do(r, http.MethodGet, "/v1/contracts/ctr-001/execution-readiness?signatory_principal_id=signer-001"+query, nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("readiness: %d %s", w.Code, w.Body.String())
	}
	var out domain.ExecutionReadiness
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

var noEnvelope = &esign.Status{ContractID: "ctr-001"}
var completed = &esign.Status{ContractID: "ctr-001", Completed: true, Envelopes: []esign.Envelope{
	{EnvelopeID: "e1", Status: "SIGNED", EvidenceSealed: true, CompletedArtifactHash: strings.Repeat("aa", 32)},
}}

// Until a provider exists the check is advisory: it reports BLOCKED but the
// contract is still ready, so execution is not refused for something that cannot
// yet be satisfied.
func TestSignatureCheck_AdvisoryByDefault_DoesNotBlock(t *testing.T) {
	rd := readiness(t, esignFixture(t, &stubEsign{st: noEnvelope}, false), "")
	if checkStatus(rd, domain.CheckSignatureCompleted) != domain.CheckBlocked {
		t.Fatalf("want BLOCKED reported, got %+v", rd.Checks)
	}
	if !rd.Ready {
		t.Error("an advisory check must not make the contract not ready")
	}
	for _, c := range rd.Checks {
		if c.Code == domain.CheckSignatureCompleted && !c.Advisory {
			t.Error("check must be marked advisory")
		}
	}
}

func TestSignatureCheck_Required_BlocksWithoutCompletedEnvelope(t *testing.T) {
	r := esignFixture(t, &stubEsign{st: noEnvelope}, true)
	if rd := readiness(t, r, ""); rd.Ready {
		t.Fatal("required check with no envelope must block")
	}
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d: %s", w.Code, w.Body.String())
	}
}

func TestSignatureCheck_Required_PassesWhenSignedAndSealed(t *testing.T) {
	r := esignFixture(t, &stubEsign{st: completed}, true)
	if rd := readiness(t, r, ""); !rd.Ready {
		t.Fatalf("want ready, got %+v", rd.Checks)
	}
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
}

func TestSignatureCheck_HashMustMatchSealedEvidence(t *testing.T) {
	r := esignFixture(t, &stubEsign{st: completed}, true)
	rd := readiness(t, r, "&document_hash="+strings.Repeat("ff", 32))
	if rd.Ready || checkStatus(rd, domain.CheckSignatureCompleted) != domain.CheckBlocked {
		t.Fatalf("mismatched hash must block: %+v", rd.Checks)
	}
	// Case-insensitive match passes.
	rd = readiness(t, esignFixture(t, &stubEsign{st: &esign.Status{ContractID: "ctr-001", Envelopes: []esign.Envelope{
		{Status: "SIGNED", EvidenceSealed: true, CompletedArtifactHash: strings.Repeat("ab", 32)},
	}}}, true), "&document_hash=SHA256:"+strings.Repeat("AB", 32))
	if !rd.Ready {
		t.Fatalf("matching hash should pass: %+v", rd.Checks)
	}
}

func TestSignatureCheck_Required_FailsClosedWhenServiceDown(t *testing.T) {
	r := esignFixture(t, &stubEsign{err: esign.ErrUnavailable}, true)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("want 503 fail-closed, got %d: %s", w.Code, w.Body.String())
	}
	// Not required: the same outage is reported but does not refuse execution.
	w = do(esignFixture(t, &stubEsign{err: errors.New("down")}, false), http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusOK {
		t.Fatalf("advisory outage must not block: %d %s", w.Code, w.Body.String())
	}
}

func TestSignatureCheck_NoClientConfigured(t *testing.T) {
	rd := readiness(t, esignFixture(t, nil, false), "")
	if checkStatus(rd, domain.CheckSignatureCompleted) != domain.CheckUnavailable || !rd.Ready {
		t.Fatalf("unconfigured advisory check: %+v", rd.Checks)
	}
}
