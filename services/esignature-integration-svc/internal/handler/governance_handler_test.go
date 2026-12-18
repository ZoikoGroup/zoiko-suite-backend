package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/esignature-integration-svc/internal/approval"
	"zoiko.io/esignature-integration-svc/internal/authz"
	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/events"
	"zoiko.io/esignature-integration-svc/internal/middleware"
	"zoiko.io/esignature-integration-svc/internal/provider"
	"zoiko.io/esignature-integration-svc/internal/store"
)

// fakeGov records what the handler asked of the governance store. Methods the
// test does not exercise nil-panic through the embedded interface.
type fakeGov struct {
	store.GovernanceStore
	env      *domain.SignatureEnvelope
	approval *domain.ApprovalCheck
	results  []domain.AttemptResult
	audits   int
}

func (f *fakeGov) BeginAttempt(_ context.Context, _ string, action domain.ProviderAttemptAction, _ string, ap *domain.ApprovalCheck) (*domain.SendPlan, error) {
	f.approval = ap
	return &domain.SendPlan{Envelope: f.env, AttemptID: "att-1", Action: action, SignerSetDigest: "digest"}, nil
}

func (f *fakeGov) FinishAttempt(_ context.Context, _ *domain.SendPlan, res domain.AttemptResult, _ string) (*domain.SignatureEnvelope, error) {
	f.results = append(f.results, res)
	out := *f.env
	switch res.Outcome {
	case domain.AttemptSucceeded:
		out.Status, out.ExternalRef = domain.EnvelopeSent, res.ExternalRef
	case domain.AttemptUnknown:
		out.Status = domain.EnvelopePendingUnknown
	}
	return &out, nil
}

func (f *fakeGov) Audit(context.Context, string, string, string, map[string]interface{}) error {
	f.audits++
	return nil
}

type timeoutProvider struct{ err error }

func (p timeoutProvider) Name() string { return domain.ProviderDocuSign }
func (p timeoutProvider) Send(context.Context, provider.SendRequest) (provider.SendResult, error) {
	return provider.SendResult{}, p.err
}

func govRouter(t *testing.T, gov store.GovernanceStore, st store.Store, reg *provider.Registry, ap *approval.Client) (chi.Router, *events.MockPublisher) {
	pub := events.NewMockPublisher()
	az := authz.NewClient(newGrantingAuthzServer(t).URL)
	h := New(st, pub, az, zap.NewNop()).WithProviders(reg).WithGovernance(gov, ap)
	gh := NewGovernanceHandler(gov, st, pub, az, zap.NewNop()).WithProviders(reg).WithApproval(ap)
	r := chi.NewRouter()
	r.Use(middleware.TenantContext)
	RegisterRoutes(r, h)
	RegisterGovernanceRoutes(r, gh)
	return r, pub
}

func seedEnvelope(t *testing.T, st store.Store, mutate func(*domain.SignatureEnvelope)) *domain.SignatureEnvelope {
	t.Helper()
	env := &domain.SignatureEnvelope{
		LegalEntityID: "le-1", Provider: domain.ProviderDocuSign, DocumentTitle: "MSA", SignerEmail: "s@example.com",
		SignerName: "S", Status: domain.EnvelopePending,
		DocumentHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}
	if mutate != nil {
		mutate(env)
	}
	ctx := middleware.WithTenant(context.Background(), "tenant-a")
	if err := st.CreateEnvelope(ctx, env); err != nil {
		t.Fatal(err)
	}
	return env
}

func eventTypes(pub *events.MockPublisher) []string {
	var out []string
	for _, e := range pub.Events {
		out = append(out, e.EventType)
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestSend_ProviderTimeout_IsPendingUnknown_NotAFailure(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, nil)
	gov := &fakeGov{env: env}
	reg := provider.NewRegistry(timeoutProvider{err: context.DeadlineExceeded})
	r, pub := govRouter(t, gov, st, reg, nil)

	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/send", "tenant-a", nil)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("want 502, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["error"] != "provider_outcome_unknown" || body["status"] != domain.EnvelopePendingUnknown {
		t.Fatalf("unexpected body: %v", body)
	}
	if len(gov.results) != 1 || gov.results[0].Outcome != domain.AttemptUnknown {
		t.Fatalf("attempt must be recorded UNKNOWN, got %+v", gov.results)
	}
	if !contains(eventTypes(pub), eventOutcomeUnknown) || contains(eventTypes(pub), "esignature.envelope.sent") {
		t.Fatalf("events: %v", eventTypes(pub))
	}
}

func TestSend_DefiniteProviderError_IsFailed(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, nil)
	gov := &fakeGov{env: env}
	r, _ := govRouter(t, gov, st, provider.NewRegistry(timeoutProvider{err: context.Canceled}), nil)
	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/send", "tenant-a", nil)
	if w.Code != http.StatusBadGateway || gov.results[0].Outcome != domain.AttemptFailed {
		t.Fatalf("want 502 FAILED, got %d %+v", w.Code, gov.results)
	}
}

func TestSend_RequiresDocumentDigest(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, func(e *domain.SignatureEnvelope) { e.DocumentHash = "" })
	gov := &fakeGov{env: env}
	r, _ := govRouter(t, gov, st, provider.NewRegistry(okProviderForGov{}), nil)
	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/send", "tenant-a", nil)
	if w.Code != http.StatusConflict || len(gov.results) != 0 {
		t.Fatalf("want 409 and nothing recorded, got %d %s", w.Code, w.Body.String())
	}
}

type okProviderForGov struct{}

func (okProviderForGov) Name() string { return domain.ProviderDocuSign }
func (okProviderForGov) Send(_ context.Context, r provider.SendRequest) (provider.SendResult, error) {
	return provider.SendResult{ExternalRef: "ref-" + r.EnvelopeID}, nil
}

func TestSend_NoProvider_FailsClosed_AndRecordsNothing(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, nil)
	gov := &fakeGov{env: env}
	reg, _ := provider.Build("")
	r, _ := govRouter(t, gov, st, reg, nil)
	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/send", "tenant-a", nil)
	if w.Code != http.StatusServiceUnavailable || len(gov.results) != 0 {
		t.Fatalf("want 503 and no attempt, got %d", w.Code)
	}
}

func contractServer(t *testing.T, status string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"contract_id": "ctr-1", "legal_entity_id": "le-1", "status": status, "version": 4})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestSend_ContractApproval_VerifiedRejectedNotConfigured(t *testing.T) {
	cases := []struct {
		name     string
		client   *approval.Client
		wantCode int
		want     string
	}{
		{"approved", approval.NewClient(contractServer(t, "APPROVED").URL), http.StatusOK, domain.ApprovalVerified},
		{"draft", approval.NewClient(contractServer(t, "DRAFT").URL), http.StatusConflict, ""},
		{"unconfigured", nil, http.StatusOK, domain.ApprovalNotConfigured},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := store.NewMemoryStore()
			env := seedEnvelope(t, st, func(e *domain.SignatureEnvelope) { e.ContractID = "ctr-1" })
			gov := &fakeGov{env: env}
			r, _ := govRouter(t, gov, st, provider.NewRegistry(okProviderForGov{}), c.client)
			w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/send", "tenant-a", nil)
			if w.Code != c.wantCode {
				t.Fatalf("want %d, got %d: %s", c.wantCode, w.Code, w.Body.String())
			}
			if c.want == "" {
				if gov.approval != nil || len(gov.results) != 0 {
					t.Fatalf("an unapproved contract must never reach the store/provider")
				}
				return
			}
			if gov.approval == nil || gov.approval.Status != c.want {
				t.Fatalf("approval recorded %+v, want %s", gov.approval, c.want)
			}
		})
	}
}

func TestApproval_UnreachableIsNotChecked_NeverVerified(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	got := approval.NewClient(url).CheckContract(context.Background(), "t", "p", "le-1", "ctr-1")
	if got.Status != domain.ApprovalNotChecked {
		t.Fatalf("unreachable service must be NOT_CHECKED, got %s", got.Status)
	}
}

func TestCreateDraft_DoesNotContactProvider(t *testing.T) {
	st := store.NewMemoryStore()
	gov := &fakeGov{}
	reg, _ := provider.Build("") // no provider at all
	r, pub := govRouter(t, gov, st, reg, nil)
	req := envelopeReq
	req.Draft = true
	w := doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", req)
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d: %s", w.Code, w.Body.String())
	}
	var env domain.SignatureEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Status != domain.EnvelopePending || gov.audits != 1 || !contains(eventTypes(pub), eventEnvelopeCreated) {
		t.Fatalf("draft must be PENDING with audit+created event: %+v audits=%d events=%v", env, gov.audits, eventTypes(pub))
	}
}

// The immediate create-and-send route is refused with governance on: it would skip the signer authority
// check that POST .../send enforces. Nothing is stored, no provider is contacted, no event is published.
func TestCreate_Immediate_Refused_ImmediateSendNotPermitted(t *testing.T) {
	st := store.NewMemoryStore()
	gov := &fakeGov{}
	tp := &testProvider{name: domain.ProviderDocuSign}
	r, pub := govRouter(t, gov, st, provider.NewRegistry(tp), nil)
	w := doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", envelopeReq)
	if w.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d: %s", w.Code, w.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["error"] != "immediate_send_not_permitted" || !strings.Contains(body["message"], "draft") {
		t.Fatalf("unexpected body: %v", body)
	}
	list, _ := st.ListEnvelopes(middleware.WithTenant(context.Background(), "tenant-a"), "")
	if len(list) != 0 || tp.calls != 0 || len(gov.results) != 0 || len(pub.Events) != 0 {
		t.Fatalf("refusal must have no side effects: envelopes=%d provider calls=%d attempts=%d events=%d", len(list), tp.calls, len(gov.results), len(pub.Events))
	}
}

// A PENDING envelope cannot be pushed to SENT/DELIVERED/SIGNED by a status update either.
func TestUpdateStatus_PendingToProviderAsserted_Refused(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, nil)
	r, _ := govRouter(t, &fakeGov{env: env}, st, provider.NewRegistry(okProviderForGov{}), nil)
	for _, status := range []string{domain.EnvelopeSent, domain.EnvelopeDelivered, domain.EnvelopeSigned} {
		w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/status", "tenant-a", domain.UpdateStatusRequest{Status: status, ExternalRef: "x"})
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "status_send_not_permitted") {
			t.Fatalf("%s: want 409 status_send_not_permitted, got %d: %s", status, w.Code, w.Body.String())
		}
	}
	got, _ := st.GetEnvelopeByID(middleware.WithTenant(context.Background(), "tenant-a"), env.EnvelopeID)
	if got.Status != domain.EnvelopePending {
		t.Fatalf("status must stay PENDING, got %s", got.Status)
	}
	if w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/status", "tenant-a", domain.UpdateStatusRequest{Status: domain.EnvelopeVoided}); w.Code != http.StatusOK {
		t.Fatalf("VOIDED stays allowed, got %d: %s", w.Code, w.Body.String())
	}
}

// The supported path: create a draft, then send it through the governed send route.
func TestCreateDraft_ThenSend_Works(t *testing.T) {
	st := store.NewMemoryStore()
	gov := &fakeGov{}
	reg := provider.NewRegistry(&testProvider{name: domain.ProviderDocuSign})
	r, pub := govRouter(t, gov, st, reg, nil)
	req := envelopeReq
	req.Draft = true
	req.DocumentVaultID, req.DocumentHash = "vault-1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	w := doJSON(r, "POST", "/v1/esignature/envelopes", "tenant-a", req)
	if w.Code != http.StatusCreated {
		t.Fatalf("draft: want 201, got %d: %s", w.Code, w.Body.String())
	}
	var env domain.SignatureEnvelope
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	gov.env = &env
	w = doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/send", "tenant-a", nil)
	if w.Code != http.StatusOK || !contains(eventTypes(pub), "esignature.envelope.sent") {
		t.Fatalf("send: want 200 + sent event, got %d: %s %v", w.Code, w.Body.String(), eventTypes(pub))
	}
}

func TestVoid_AdapterWithoutVoid_Is501_BeforeAnyAttempt(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, func(e *domain.SignatureEnvelope) { e.Status = domain.EnvelopeSent; e.ExternalRef = "ext" })
	gov := &fakeGov{env: env}
	r, _ := govRouter(t, gov, st, provider.NewRegistry(okProviderForGov{}), nil)
	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/void", "tenant-a", domain.VoidEnvelopeRequest{Reason: "wrong party"})
	if w.Code != http.StatusNotImplemented || len(gov.results) != 0 {
		t.Fatalf("want 501 and no attempt, got %d", w.Code)
	}
}

func TestVoid_RequiresReason(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, nil)
	r, _ := govRouter(t, &fakeGov{env: env}, st, provider.NewRegistry(okProviderForGov{}), nil)
	w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/void", "tenant-a", domain.VoidEnvelopeRequest{})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", w.Code)
	}
}

func TestVerifyArtifact_RejectsBadHash(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, nil)
	r, _ := govRouter(t, &fakeGov{env: env}, st, nil, nil)
	for _, h := range []string{"", "xyz", "abc123"} {
		w := doJSON(r, "POST", "/v1/esignature/envelopes/"+env.EnvelopeID+"/verify-artifact", "tenant-a", domain.VerifyArtifactRequest{ArtifactHash: h})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("hash %q: want 400, got %d", h, w.Code)
		}
	}
}

func TestGovernanceRoutes_TenantScoped_NotFoundAcrossTenants(t *testing.T) {
	st := store.NewMemoryStore()
	env := seedEnvelope(t, st, nil)
	r, _ := govRouter(t, &fakeGov{env: env}, st, nil, nil)
	w := doJSON(r, "GET", "/v1/esignature/envelopes/"+env.EnvelopeID+"/audit-trail", "tenant-b", nil)
	if w.Code != http.StatusNotFound {
		t.Fatalf("tenant-b must not reach tenant-a's envelope: got %d", w.Code)
	}
}
