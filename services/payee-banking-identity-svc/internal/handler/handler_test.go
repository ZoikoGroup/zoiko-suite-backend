package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	authzpkg "zoiko.io/payee-banking-identity-svc/internal/authz"
	"zoiko.io/payee-banking-identity-svc/internal/counterparty"
	"zoiko.io/payee-banking-identity-svc/internal/domain"
	"zoiko.io/payee-banking-identity-svc/internal/handler"
	"zoiko.io/payee-banking-identity-svc/internal/middleware"
)

// ── stub authz — including the own-object SoD layer and privileged-read gate ─

type stubAuthz struct {
	deny            bool
	sodRules        bool
	denyPrivileged  bool
	privilegedCalls int
}

func (a *stubAuthz) CheckAllowed(_ context.Context, _, _, actionType string) error {
	if a.deny {
		return authzpkg.ErrAuthorizationDenied
	}
	if actionType == handler.PayeeMasterPrivilegedRead {
		a.privilegedCalls++
		if a.denyPrivileged {
			return authzpkg.ErrAuthorizationDenied
		}
	}
	return nil
}

func (a *stubAuthz) CheckAllowedOwnObject(_ context.Context, principalID, _, _, resourceOwnerPrincipalID string) error {
	if a.deny {
		return authzpkg.ErrAuthorizationDenied
	}
	if a.sodRules && principalID == resourceOwnerPrincipalID {
		return authzpkg.ErrAuthorizationDenied
	}
	return nil
}

// ── stub counterparty-management-svc (ORG-07) client ────────────────────────

type stubParty struct {
	parties map[string]counterparty.Counterparty
}

func newStubParty() *stubParty { return &stubParty{parties: map[string]counterparty.Counterparty{}} }

func (p *stubParty) add(id, legalEntityID string) {
	p.parties[id] = counterparty.Counterparty{CounterpartyID: id, LegalEntityID: legalEntityID, Status: "ACTIVE", ComplianceStatus: "VERIFIED"}
}

func (p *stubParty) addWithStatus(id, legalEntityID, status, complianceStatus string) {
	p.parties[id] = counterparty.Counterparty{CounterpartyID: id, LegalEntityID: legalEntityID, Status: status, ComplianceStatus: complianceStatus}
}

func (p *stubParty) GetParty(_ context.Context, _, _, legalEntityID, partyRef string) (*counterparty.Counterparty, error) {
	cp, ok := p.parties[partyRef]
	if !ok || cp.LegalEntityID != legalEntityID {
		return nil, domain.ErrPartyNotFound
	}
	return &cp, nil
}

var _ counterparty.Client = (*stubParty)(nil)

// ── test harness ─────────────────────────────────────────────────────────────

const testTenant = "tenant-org10-1"
const testLegalEntity = "le-org10-1"

func newTestRouter(st *stubStore, az *stubAuthz, party *stubParty) chi.Router {
	logger := zap.NewNop()
	h := handler.New(st, az, party, logger)
	r := chi.NewRouter()
	r.Use(middleware.TenantContext())
	handler.RegisterRoutes(r, h)
	return r
}

var requestSeq uint64

func nextIdempotencyKey() string {
	return fmt.Sprintf("test-key-%d", atomic.AddUint64(&requestSeq, 1))
}

func doRequestAsWithHeaders(r http.Handler, method, path string, body interface{}, tenantID, principalID string, headers map[string]string) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Principal-Id", principalID)
	req.Header.Set("Idempotency-Key", nextIdempotencyKey())
	if tenantID != "" {
		req.Header.Set("X-Tenant-Id", tenantID)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doRequestAs(r http.Handler, method, path string, body interface{}, tenantID, principalID string) *httptest.ResponseRecorder {
	return doRequestAsWithHeaders(r, method, path, body, tenantID, principalID, nil)
}

func doRequestWithKey(r http.Handler, method, path string, body interface{}, tenantID, principalID, idempotencyKey string) *httptest.ResponseRecorder {
	return doRequestAsWithHeaders(r, method, path, body, tenantID, principalID, map[string]string{"Idempotency-Key": idempotencyKey})
}

func doRequest(r http.Handler, method, path string, body interface{}, tenantID string) *httptest.ResponseRecorder {
	return doRequestAs(r, method, path, body, tenantID, "principal-proposer")
}

func proposeDestination(t *testing.T, r http.Handler, partyRef string, source domain.SourceType) *domain.PayeeDestination {
	t.Helper()
	req := domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: partyRef, FinancialInstitution: "First National Bank",
		AccountIdentifier: "1234567890123456", CountryCode: "US", Currency: "USD", PayeeName: "Acme Supplies", SourceType: source,
	}
	w := doRequest(r, http.MethodPost, "/org10/destinations/", req, testTenant)
	if w.Code != http.StatusCreated {
		t.Fatalf("proposeDestination: expected 201, got %d: %s", w.Code, w.Body.String())
	}
	var d domain.PayeeDestination
	_ = json.Unmarshal(w.Body.Bytes(), &d)
	return &d
}

// verifyDestination acts as "principal-verifier" — deliberately NOT
// "principal-proposer" (proposeDestination's actor): SPEC_DEVIATIONS A6's
// verifier/activator SoD check means the destination's own proposer can no
// longer verify it, so every existing test that walks a destination through
// its lifecycle needs an independent verifier too.
func verifyDestination(t *testing.T, r http.Handler, destinationID, method string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequestAs(r, http.MethodPost, "/org10/destinations/"+destinationID+"/verify",
		domain.VerifyDestinationRequest{VerificationMethod: method, VerificationEvidenceRef: "evidence-ref-1"}, testTenant, "principal-verifier")
}

func approveDestination(t *testing.T, r http.Handler, destinationID string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequestAs(r, http.MethodPost, "/org10/destinations/"+destinationID+"/approve", nil, testTenant, "principal-checker")
}

// activateDestination acts as "principal-activator" — deliberately NOT
// "principal-proposer", for the same SPEC_DEVIATIONS A6 reason as
// verifyDestination.
func activateDestination(t *testing.T, r http.Handler, destinationID string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequestAs(r, http.MethodPost, "/org10/destinations/"+destinationID+"/activate", nil, testTenant, "principal-activator")
}

// ── tests ────────────────────────────────────────────────────────────────────

func TestProposePayeeDestination(t *testing.T) {
	party := newStubParty()
	party.add("party-1", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)

	d := proposeDestination(t, r, "party-1", domain.SourceSupplierPortal)
	// SPEC_DEVIATIONS A4: the candidate's resting state is now
	// VERIFICATION_PENDING, not CANDIDATE — proven directly off the real
	// response, not inferred from the final state after a later command.
	if d.Status != domain.StatusVerificationPending {
		t.Fatalf("expected VERIFICATION_PENDING, got %s", d.Status)
	}
	if d.AccountLast4 != "3456" {
		t.Fatalf("expected masked last4 3456, got %q", d.AccountLast4)
	}
	if d.ChangeRiskClassification != domain.ChangeRiskNewDestination {
		t.Fatalf("expected NEW_DESTINATION for a party with no prior active destination, got %s", d.ChangeRiskClassification)
	}
	if d.PriorDestinationID != "" {
		t.Fatalf("expected no prior destination id for a first-time proposal, got %q", d.PriorDestinationID)
	}
}

// TestProposePayeeDestination_BlockedParty_Rejected and
// TestProposePayeeDestination_NonCompliantParty_Rejected are the literal fix
// for SPEC_DEVIATIONS A3's "party status"/compliance gap: the ORG-07
// Status/ComplianceStatus the client already returns is no longer discarded.
func TestProposePayeeDestination_BlockedParty_Rejected(t *testing.T) {
	party := newStubParty()
	party.addWithStatus("party-blocked", testLegalEntity, "SUSPENDED", "VERIFIED")
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)
	w := doRequest(r, http.MethodPost, "/org10/destinations/", domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "party-blocked", FinancialInstitution: "Bank",
		AccountIdentifier: "1234567890123456", CountryCode: "US", Currency: "USD", PayeeName: "Acme", SourceType: domain.SourceSupplierPortal,
	}, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for a SUSPENDED party, got %d: %s", w.Code, w.Body.String())
	}
}

func TestProposePayeeDestination_NonCompliantParty_Rejected(t *testing.T) {
	party := newStubParty()
	party.addWithStatus("party-rejected", testLegalEntity, "ACTIVE", "REJECTED")
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)
	w := doRequest(r, http.MethodPost, "/org10/destinations/", domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "party-rejected", FinancialInstitution: "Bank",
		AccountIdentifier: "1234567890123456", CountryCode: "US", Currency: "USD", PayeeName: "Acme", SourceType: domain.SourceSupplierPortal,
	}, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for REJECTED compliance, got %d: %s", w.Code, w.Body.String())
	}
}

func TestProposePayeeDestination_OnboardingPendingCompliance_Allowed(t *testing.T) {
	party := newStubParty()
	party.addWithStatus("party-onboarding", testLegalEntity, "ONBOARDING", "PENDING")
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)
	w := doRequest(r, http.MethodPost, "/org10/destinations/", domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "party-onboarding", FinancialInstitution: "Bank",
		AccountIdentifier: "1234567890123456", CountryCode: "US", Currency: "USD", PayeeName: "Acme", SourceType: domain.SourceSupplierPortal,
	}, testTenant)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for ONBOARDING/PENDING (not blocked/inactive, not non-compliant), got %d: %s", w.Code, w.Body.String())
	}
}

// TestProposePayeeDestination_InvalidIBAN_Rejected and
// TestProposePayeeDestination_ValidIBAN_Accepted are the literal fix for
// SPEC_DEVIATIONS A3's format-validation gap.
func TestProposePayeeDestination_InvalidIBAN_Rejected(t *testing.T) {
	party := newStubParty()
	party.add("party-iban-bad", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)
	w := doRequest(r, http.MethodPost, "/org10/destinations/", domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "party-iban-bad", FinancialInstitution: "Deutsche Bank",
		// DE89370400440532013000 is a real, valid test IBAN; flip the last
		// digit so the mod-97 checksum fails.
		AccountIdentifier: "DE89370400440532013001", CountryCode: "DE", Currency: "EUR", PayeeName: "Acme GmbH", SourceType: domain.SourceSupplierPortal,
	}, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for an IBAN that fails its checksum, got %d: %s", w.Code, w.Body.String())
	}
}

func TestProposePayeeDestination_ValidIBAN_Accepted(t *testing.T) {
	party := newStubParty()
	party.add("party-iban-good", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)
	w := doRequest(r, http.MethodPost, "/org10/destinations/", domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "party-iban-good", FinancialInstitution: "Deutsche Bank",
		AccountIdentifier: "DE89370400440532013000", CountryCode: "DE", Currency: "EUR", PayeeName: "Acme GmbH", SourceType: domain.SourceSupplierPortal,
	}, testTenant)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for a structurally valid IBAN, got %d: %s", w.Code, w.Body.String())
	}
}

// TestProposePayeeDestination_ChangeRiskClassification_DestinationChange
// proves the first-time-vs-change distinction described in the task: a
// party that already has an ACTIVE destination gets DESTINATION_CHANGE
// with PriorDestinationID pointing at it when a new one is proposed.
func TestProposePayeeDestination_ChangeRiskClassification_DestinationChange(t *testing.T) {
	party := newStubParty()
	party.add("party-change-risk", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{sodRules: true}, party)

	first := proposeDestination(t, r, "party-change-risk", domain.SourceSupplierPortal)
	verifyDestination(t, r, first.DestinationID, "OUTBOUND_CALL_TO_SUPPLIER")
	approveDestination(t, r, first.DestinationID)
	w := activateDestination(t, r, first.DestinationID)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 activating first destination, got %d: %s", w.Code, w.Body.String())
	}

	req := domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "party-change-risk", FinancialInstitution: "Second Bank",
		AccountIdentifier: "9999999999999999", CountryCode: "US", Currency: "USD", PayeeName: "Acme Supplies", SourceType: domain.SourceSupplierPortal,
	}
	w = doRequest(r, http.MethodPost, "/org10/destinations/", req, testTenant)
	var second domain.PayeeDestination
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	if second.ChangeRiskClassification != domain.ChangeRiskDestinationChange {
		t.Fatalf("expected DESTINATION_CHANGE once the party has an active destination, got %s", second.ChangeRiskClassification)
	}
	if second.PriorDestinationID != first.DestinationID {
		t.Fatalf("expected PriorDestinationID to point at the prior active destination %s, got %s", first.DestinationID, second.PriorDestinationID)
	}
}

// TestVerifyPayeeDestination_SelfVerification_Denied and
// TestActivateDestination_SelfActivation_Denied are the verifier/activator
// half of SPEC_DEVIATIONS A6: the same own-object SoD check
// ApprovePayeeDestination already enforces, mirrored onto Verify and
// Activate.
func TestVerifyPayeeDestination_SelfVerification_Denied(t *testing.T) {
	party := newStubParty()
	party.add("party-verify-sod", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{sodRules: true}, party)
	d := proposeDestination(t, r, "party-verify-sod", domain.SourceSupplierPortal) // proposed by "principal-proposer"

	w := doRequestAs(r, http.MethodPost, "/org10/destinations/"+d.DestinationID+"/verify",
		domain.VerifyDestinationRequest{VerificationMethod: "OUTBOUND_CALL_TO_SUPPLIER", VerificationEvidenceRef: "evidence-ref-1"},
		testTenant, "principal-proposer")
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 self-verification denied, got %d: %s", w.Code, w.Body.String())
	}

	w = doRequestAs(r, http.MethodPost, "/org10/destinations/"+d.DestinationID+"/verify",
		domain.VerifyDestinationRequest{VerificationMethod: "OUTBOUND_CALL_TO_SUPPLIER", VerificationEvidenceRef: "evidence-ref-1"},
		testTenant, "principal-independent-verifier")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for an independent verifier, got %d: %s", w.Code, w.Body.String())
	}
}

func TestActivateDestination_SelfActivation_Denied(t *testing.T) {
	party := newStubParty()
	party.add("party-activate-sod", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{sodRules: true}, party)
	d := proposeDestination(t, r, "party-activate-sod", domain.SourceSupplierPortal) // proposed by "principal-proposer"
	verifyDestination(t, r, d.DestinationID, "OUTBOUND_CALL_TO_SUPPLIER")
	approveDestination(t, r, d.DestinationID) // approved by "principal-checker"

	w := doRequestAs(r, http.MethodPost, "/org10/destinations/"+d.DestinationID+"/activate", nil, testTenant, "principal-proposer")
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 self-activation denied, got %d: %s", w.Code, w.Body.String())
	}

	w = doRequestAs(r, http.MethodPost, "/org10/destinations/"+d.DestinationID+"/activate", nil, testTenant, "principal-independent-activator")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for an independent activator, got %d: %s", w.Code, w.Body.String())
	}
}

func TestProposePayeeDestination_UnknownParty_Rejected(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, newStubParty())
	w := doRequest(r, http.MethodPost, "/org10/destinations/", domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "does-not-exist", FinancialInstitution: "Bank", AccountIdentifier: "12345",
		CountryCode: "US", Currency: "USD", PayeeName: "Acme", SourceType: domain.SourceSupplierPortal,
	}, testTenant)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 unknown party, got %d: %s", w.Code, w.Body.String())
	}
}

// TestVerifyPayeeDestination_InvoiceSourced_RequiresIndependentMethod is
// negative-path acceptance #1 ("invoice-supplied bank data never activates
// destination").
func TestVerifyPayeeDestination_InvoiceSourced_RequiresIndependentMethod(t *testing.T) {
	party := newStubParty()
	party.add("party-2", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)
	d := proposeDestination(t, r, "party-2", domain.SourceInvoiceOCR)

	w := verifyDestination(t, r, d.DestinationID, "INVOICE_OCR")
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 non-independent verification, got %d: %s", w.Code, w.Body.String())
	}

	w = verifyDestination(t, r, d.DestinationID, "OUTBOUND_CALL_TO_SUPPLIER")
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 with a genuinely independent method, got %d: %s", w.Code, w.Body.String())
	}
}

func TestApprovePayeeDestination_SelfApproval_Denied(t *testing.T) {
	party := newStubParty()
	party.add("party-3", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{sodRules: true}, party)
	d := proposeDestination(t, r, "party-3", domain.SourceSupplierPortal) // proposed by "principal-proposer"
	verifyDestination(t, r, d.DestinationID, "OUTBOUND_CALL_TO_SUPPLIER")

	w := doRequestAs(r, http.MethodPost, "/org10/destinations/"+d.DestinationID+"/approve", nil, testTenant, "principal-proposer")
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 self-approval denied, got %d: %s", w.Code, w.Body.String())
	}
}

func TestApprovePayeeDestination_IndependentApprover_Succeeds(t *testing.T) {
	party := newStubParty()
	party.add("party-4", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{sodRules: true}, party)
	d := proposeDestination(t, r, "party-4", domain.SourceSupplierPortal)
	verifyDestination(t, r, d.DestinationID, "OUTBOUND_CALL_TO_SUPPLIER")

	w := approveDestination(t, r, d.DestinationID)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 independent approval, got %d: %s", w.Code, w.Body.String())
	}
	var approved domain.PayeeDestination
	_ = json.Unmarshal(w.Body.Bytes(), &approved)
	if approved.Status != domain.StatusApprovalPending {
		t.Fatalf("expected APPROVAL_PENDING, got %s", approved.Status)
	}
}

// TestActivateDestination_SupersedesPriorActive is the literal enforcement
// of "only one active version per party/scope."
func TestActivateDestination_SupersedesPriorActive(t *testing.T) {
	party := newStubParty()
	party.add("party-5", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{sodRules: true}, party)

	first := proposeDestination(t, r, "party-5", domain.SourceSupplierPortal)
	verifyDestination(t, r, first.DestinationID, "OUTBOUND_CALL_TO_SUPPLIER")
	approveDestination(t, r, first.DestinationID)
	w := activateDestination(t, r, first.DestinationID)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 activating first destination, got %d: %s", w.Code, w.Body.String())
	}

	// A second, later destination for the same party supersedes the first.
	req := domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "party-5", FinancialInstitution: "Second Bank",
		AccountIdentifier: "9999999999999999", CountryCode: "US", Currency: "USD", PayeeName: "Acme Supplies", SourceType: domain.SourceSupplierPortal,
	}
	w = doRequest(r, http.MethodPost, "/org10/destinations/", req, testTenant)
	var second domain.PayeeDestination
	_ = json.Unmarshal(w.Body.Bytes(), &second)
	verifyDestination(t, r, second.DestinationID, "OUTBOUND_CALL_TO_SUPPLIER")
	approveDestination(t, r, second.DestinationID)
	w = activateDestination(t, r, second.DestinationID)
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 activating second destination, got %d: %s", w.Code, w.Body.String())
	}

	w = doRequest(r, http.MethodGet, "/org10/destinations/"+first.DestinationID, nil, testTenant)
	var reFetchedFirst domain.PayeeDestination
	_ = json.Unmarshal(w.Body.Bytes(), &reFetchedFirst)
	if reFetchedFirst.Status != domain.StatusSuperseded {
		t.Fatalf("expected first destination SUPERSEDED after second activated, got %s", reFetchedFirst.Status)
	}

	w = doRequest(r, http.MethodGet, "/org10/parties/party-5/active", nil, testTenant)
	var active domain.PayeeDestination
	_ = json.Unmarshal(w.Body.Bytes(), &active)
	if active.DestinationID != second.DestinationID {
		t.Fatalf("expected the second destination to be the active one, got %s", active.DestinationID)
	}
}

// TestProposePayeeDestination_DuplicateFingerprint_Rejected verifies the
// spec's own named "destination candidate fingerprint detects duplicates."
func TestProposePayeeDestination_DuplicateFingerprint_Rejected(t *testing.T) {
	party := newStubParty()
	party.add("party-6", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)
	proposeDestination(t, r, "party-6", domain.SourceSupplierPortal)

	req := domain.ProposeDestinationRequest{
		LegalEntityID: testLegalEntity, PartyRef: "party-6", FinancialInstitution: "First National Bank",
		AccountIdentifier: "1234567890123456", CountryCode: "US", Currency: "USD", PayeeName: "Acme Supplies", SourceType: domain.SourceSupplierPortal,
	}
	w := doRequest(r, http.MethodPost, "/org10/destinations/", req, testTenant)
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 duplicate destination, got %d: %s", w.Code, w.Body.String())
	}
}

// TestGetPayeeDestination_PrivilegedRead_ReturnsFullAccount is the other
// half of "full account never overexposed."
func TestGetPayeeDestination_PrivilegedRead_ReturnsFullAccount(t *testing.T) {
	party := newStubParty()
	party.add("party-7", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{}, party)
	d := proposeDestination(t, r, "party-7", domain.SourceSupplierPortal)

	w := doRequest(r, http.MethodGet, "/org10/destinations/"+d.DestinationID, nil, testTenant)
	var privileged domain.PayeeDestination
	_ = json.Unmarshal(w.Body.Bytes(), &privileged)
	if privileged.AccountIdentifier != "1234567890123456" {
		t.Fatalf("expected privileged caller to see the full account identifier, got %q", privileged.AccountIdentifier)
	}
}

func TestGetPayeeDestination_UnprivilegedRead_Masked(t *testing.T) {
	party := newStubParty()
	party.add("party-8", testLegalEntity)
	r := newTestRouter(newStubStore(), &stubAuthz{denyPrivileged: true}, party)
	d := proposeDestination(t, r, "party-8", domain.SourceSupplierPortal)

	w := doRequest(r, http.MethodGet, "/org10/destinations/"+d.DestinationID, nil, testTenant)
	var masked domain.PayeeDestination
	_ = json.Unmarshal(w.Body.Bytes(), &masked)
	if masked.AccountIdentifier != "" {
		t.Fatalf("expected unprivileged caller to see a masked account identifier, got %q", masked.AccountIdentifier)
	}
	if masked.AccountLast4 == "" {
		t.Fatalf("expected the masked last4 to still be visible")
	}
}

func TestGetPayeeDestination_NotFound(t *testing.T) {
	r := newTestRouter(newStubStore(), &stubAuthz{}, newStubParty())
	w := doRequest(r, http.MethodGet, "/org10/destinations/does-not-exist", nil, testTenant)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}
