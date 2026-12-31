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
		WithSignatureEvidence(es, required).
		WithContainmentGuard(allowGuard{})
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

// Round 2 Q13: "required=false" (the old CONTRACT_REQUIRE_COMPLETED_SIGNATURE=false) no longer makes the check advisory.
// With no completed envelope the contract is not ready and execution is refused, whatever the flag said.
func TestSignatureCheck_FlagOffNeverBypasses_NoCompletedEnvelopeBlocks(t *testing.T) {
	r := esignFixture(t, &stubEsign{st: noEnvelope}, false)
	rd := readiness(t, r, "")
	if checkStatus(rd, domain.CheckSignatureCompleted) != domain.CheckBlocked || rd.Ready {
		t.Fatalf("want BLOCKED and not ready with the flag off, got %+v", rd.Checks)
	}
	for _, c := range rd.Checks {
		if c.Code == domain.CheckSignatureCompleted && c.Advisory {
			t.Error("check must never be advisory")
		}
	}
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), ""); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("flag-off execution without a completed envelope: want 422, got %d %s", w.Code, w.Body.String())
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
	// Flag off: the same outage still refuses execution (Q13).
	w = do(esignFixture(t, &stubEsign{err: errors.New("down")}, false), http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("flag-off outage must still refuse execution: %d %s", w.Code, w.Body.String())
	}
}

func TestSignatureCheck_NoClientConfigured(t *testing.T) {
	rd := readiness(t, esignFixture(t, nil, false), "")
	if checkStatus(rd, domain.CheckSignatureCompleted) != domain.CheckUnavailable || rd.Ready {
		t.Fatalf("an unconfigured signature check must block, never pass: %+v", rd.Checks)
	}
}
