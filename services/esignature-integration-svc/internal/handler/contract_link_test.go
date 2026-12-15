package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/esignature-integration-svc/internal/authz"
	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/events"
	"zoiko.io/esignature-integration-svc/internal/middleware"
	"zoiko.io/esignature-integration-svc/internal/provider"
	"zoiko.io/esignature-integration-svc/internal/store"
)

func linkedReq(contractID string) domain.CreateEnvelopeRequest {
	r := envelopeReq
	r.ContractID, r.DocumentVaultID = contractID, "vault-1"
	r.DocumentHash = "SHA256:" + strings.Repeat("AB", 32)
	return r
}

func TestCreateEnvelope_StoresContractLinkAndNormalisesHash(t *testing.T) {
	r, _, _ := newRouterWith(t, provider.NewRegistry(&testProvider{name: domain.ProviderDocuSign}))
	w := doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", linkedReq("ctr-1"))
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	var env domain.SignatureEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.ContractID != "ctr-1" || env.DocumentVaultID != "vault-1" || env.DocumentHash != strings.Repeat("ab", 32) {
		t.Fatalf("link not stored or hash not normalised: %+v", env)
	}
}

func TestCreateEnvelope_RejectsBadHashAndHashWithoutVault(t *testing.T) {
	r, _, _ := newRouterWith(t, provider.NewRegistry(&testProvider{name: domain.ProviderDocuSign}))
	bad := linkedReq("ctr-1")
	bad.DocumentHash = "nothex"
	if w := doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", bad); w.Code != http.StatusBadRequest {
		t.Errorf("malformed hash: want 400, got %d", w.Code)
	}
	novault := linkedReq("ctr-1")
	novault.DocumentVaultID = ""
	if w := doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", novault); w.Code != http.StatusBadRequest {
		t.Errorf("hash without vault id: want 400, got %d", w.Code)
	}
}

func TestListEnvelopes_ByContract_IsTenantScoped(t *testing.T) {
	r, st, _ := newRouterWith(t, provider.NewRegistry(&testProvider{name: domain.ProviderDocuSign}))
	doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", linkedReq("ctr-1"))
	doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", linkedReq("ctr-2"))
	doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-b", linkedReq("ctr-1"))
	_ = st

	count := func(tenant, query string) int {
		w := doJSON(r, "GET", "/v1/esignature/envelopes?"+query, tenant, nil)
		var body struct{ Total int }
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return body.Total
	}
	if n := count("tenant-a", "contract_id=ctr-1"); n != 1 {
		t.Errorf("tenant-a ctr-1: want 1, got %d", n)
	}
	if n := count("tenant-a", "contract_id=ctr-1&legal_entity_id=le-other"); n != 0 {
		t.Errorf("entity filter should exclude: got %d", n)
	}
	if n := count("tenant-b", "contract_id=ctr-2"); n != 0 {
		t.Errorf("tenant-b must not see tenant-a's ctr-2: got %d", n)
	}
}

// statusOrch answers only ContractSignatureStatus; every other method would
// nil-panic, which proves the route touches nothing else.
type statusOrch struct {
	store.SignatureOrchestrationStore
	got    [2]string
	result *domain.ContractSignatureStatus
}

func (s *statusOrch) ContractSignatureStatus(_ context.Context, le, contract string) (*domain.ContractSignatureStatus, error) {
	s.got = [2]string{le, contract}
	return s.result, nil
}

func TestContractSignatureStatus_Route(t *testing.T) {
	orch := &statusOrch{result: &domain.ContractSignatureStatus{
		ContractID: "ctr-1", Completed: true,
		Envelopes: []domain.ContractEnvelopeStatus{{EnvelopeID: "e1", Status: "SIGNED", EvidenceSealed: true}},
	}}
	az := authz.NewClient(newGrantingAuthzServer(t).URL)
	oh := NewOrchestrationHandler(orch, store.NewMemoryStore(), events.NewMockPublisher(), az, zap.NewNop())
	r := chi.NewRouter()
	r.Use(middleware.TenantContext)
	RegisterOrchestrationRoutes(r, oh)

	w := doJSON(r, "GET", "/v1/esignature/contracts/ctr-1/signature-status?legal_entity_id=le-1", "tenant-a", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	var got domain.ContractSignatureStatus
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if !got.Completed || orch.got != [2]string{"le-1", "ctr-1"} {
		t.Errorf("unexpected: %+v, store saw %v", got, orch.got)
	}
	if w := doJSON(r, "GET", "/v1/esignature/contracts/ctr-1/signature-status", "tenant-a", nil); w.Code != http.StatusBadRequest {
		t.Errorf("missing legal_entity_id: want 400, got %d", w.Code)
	}
}
