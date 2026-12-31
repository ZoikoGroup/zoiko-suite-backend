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
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// All data below is synthetic: no jurisdictional rule is asserted by it.
const (
	syntheticJurisdiction = "ZZ"
	syntheticContractType = domain.ContractTypeOther
)

func syntheticProviderPolicy() domain.ExecutionPolicy {
	return domain.ExecutionPolicy{
		PolicyID: "xpol-synthetic-provider", PolicyKey: "SYNTHETIC-PROVIDER", PolicyVersion: 1,
		ContractType: syntheticContractType, Jurisdiction: syntheticJurisdiction, ExecutionForm: domain.FormProviderESign,
		RequiredFormalities: []domain.Formality{domain.FormalitySignature}, AlternativeEvidenceRequired: []string{},
		AuthorityRequirement: domain.AuthorityPlatformSigner, LegalSourceRef: "SYNTHETIC-TEST", EffectiveFrom: "2000-01-01",
		Status: domain.PolicyApproved,
	}
}

func syntheticWetInkPolicy() domain.ExecutionPolicy {
	p := syntheticProviderPolicy()
	p.PolicyID, p.PolicyKey, p.ExecutionForm = "xpol-synthetic-wetink", "SYNTHETIC-WETINK", domain.FormWetInkEvidence
	p.RequiredFormalities = []domain.Formality{domain.FormalitySignature, domain.FormalityWitness}
	p.AuthorityRequirement = domain.AuthorityEvidencedCapacity
	return p
}

// fakeExec is an in-memory store.ExecutionStore double. Unimplemented methods panic (nil embedded interface).
type fakeExec struct {
	store.ExecutionStore
	policies      []domain.ExecutionPolicy
	subs          []domain.ExecutionSubmission
	record        *domain.ExecutionRecord
	submitCalls   int
	reviewCalls   int
	submitErr     error
	reviewErr     error
	lastVersion   int64
	lastVersionOK bool
	lastSubmitted *domain.ValidatedSubmission
}

func newFakeExec(ps ...domain.ExecutionPolicy) *fakeExec { return &fakeExec{policies: ps} }

func (f *fakeExec) ApprovedPoliciesFor(_ context.Context, ct domain.ContractType, j string) ([]domain.ExecutionPolicy, error) {
	var out []domain.ExecutionPolicy
	for _, p := range f.policies {
		if p.Status == domain.PolicyApproved && p.ContractType == ct && p.Jurisdiction == j {
			out = append(out, p)
		}
	}
	return out, nil
}
func (f *fakeExec) GetExecutionRecord(context.Context, string) (*domain.ExecutionRecord, error) {
	return f.record, nil
}
func (f *fakeExec) ListExecutionSubmissions(context.Context, string) ([]domain.ExecutionSubmission, error) {
	return f.subs, nil
}
func (f *fakeExec) GetExecutionSubmission(_ context.Context, _, id string) (*domain.ExecutionSubmission, error) {
	for i := range f.subs {
		if f.subs[i].SubmissionID == id {
			return &f.subs[i], nil
		}
	}
	return nil, domain.ErrExecutionSubmissionNotFound
}
func (f *fakeExec) GetExecutionPolicy(_ context.Context, id string) (*domain.ExecutionPolicy, error) {
	for i := range f.policies {
		if f.policies[i].PolicyID == id {
			return &f.policies[i], nil
		}
	}
	return nil, domain.ErrExecutionPolicyNotFound
}
func (f *fakeExec) SubmitExecutionEvidence(ctx context.Context, id string, v *domain.ValidatedSubmission, a store.Audit) (*domain.ExecutionSubmission, *domain.Contract, error) {
	f.submitCalls++
	f.lastSubmitted = v
	f.lastVersion, f.lastVersionOK = store.ExpectedVersion(ctx)
	if f.submitErr != nil {
		return nil, nil, f.submitErr
	}
	return &domain.ExecutionSubmission{SubmissionID: "xev-1", ContractID: id, Status: domain.SubmissionSubmitted, SubmittedBy: a.ActorID},
		&domain.Contract{ContractID: id, Status: domain.ContractStatusApproved, RowVersion: 8}, nil
}
func (f *fakeExec) ReviewExecutionEvidence(ctx context.Context, id, sub, decision, note string, a store.Audit) (*domain.ExecutionSubmission, *domain.Contract, error) {
	f.reviewCalls++
	f.lastVersion, f.lastVersionOK = store.ExpectedVersion(ctx)
	if f.reviewErr != nil {
		return nil, nil, f.reviewErr
	}
	return &domain.ExecutionSubmission{SubmissionID: sub, Status: domain.SubmissionAccepted},
		&domain.Contract{ContractID: id, Status: domain.ContractStatusEffective, RowVersion: 9}, nil
}
func (f *fakeExec) CreateExecutionPolicy(_ context.Context, p *domain.ExecutionPolicy, a store.Audit) error {
	p.PolicyID, p.PolicyVersion, p.AuthoredBy, p.RowVersion = "xpol-new", 1, a.ActorID, 1
	return nil
}
func (f *fakeExec) ApproveExecutionPolicy(ctx context.Context, id, note string, a store.Audit) (*domain.ExecutionPolicy, error) {
	f.lastVersion, f.lastVersionOK = store.ExpectedVersion(ctx)
	if f.reviewErr != nil {
		return nil, f.reviewErr
	}
	return &domain.ExecutionPolicy{PolicyID: id, Status: domain.PolicyApproved}, nil
}

func execRouter(t *testing.T, fe *fakeExec, ct domain.ContractType, jurisdiction string) (*Handler, http.Handler) {
	t.Helper()
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001", ContractType: ct, Jurisdiction: jurisdiction,
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent, TotalValue: 1000, Currency: "EUR", RowVersion: 7,
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).WithSignerAuthority(&stubSigner{}, true).WithExecution(fe).WithContainmentGuard(allowGuard{})
	r := chi.NewRouter()
	RegisterRoutes(r, h)
	RegisterExecutionPolicyRoutes(r, h)
	return h, r
}

func execJSON(t *testing.T, body string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("undecodable %q: %v", body, err)
	}
	return m
}

func evidenceBody() map[string]interface{} {
	return map[string]interface{}{
		"expected_version": 7, "execution_form": "WET_INK_EVIDENCE",
		"evidence_artefacts": []map[string]string{{"ref": "scan-001", "sha256": strings.Repeat("ab", 32), "kind": "SCAN"}},
		"signatories":        []map[string]string{{"name": "Jo Synthetic", "capacity": "Director", "party": "COUNTERPARTY"}},
		"execution_date":     "2026-01-02", "formalities_satisfied": []string{"SIGNATURE", "WITNESS"},
	}
}

// --- the provider path keeps working but now needs an execution policy ---

func TestRecordExecution_NoApprovedPolicy_Returns422PolicyRequired(t *testing.T) {
	_, r := execRouter(t, newFakeExec(), syntheticContractType, syntheticJurisdiction)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeExecutionPolicyRequired {
		t.Fatalf("want 422 %s, got %d %s", domain.CodeExecutionPolicyRequired, w.Code, w.Body.String())
	}
}

func TestRecordExecution_NoGoverningLawJurisdiction_BlocksEvenWithPolicies(t *testing.T) {
	_, r := execRouter(t, newFakeExec(syntheticProviderPolicy()), syntheticContractType, "")
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeExecutionPolicyRequired {
		t.Fatalf("want 422 execution_policy_required, got %d %s", w.Code, w.Body.String())
	}
}

func TestRecordExecution_ProviderPolicyDemandingWitness_IsNeverWaived(t *testing.T) {
	p := syntheticProviderPolicy()
	p.RequiredFormalities = []domain.Formality{domain.FormalitySignature, domain.FormalityWitness, domain.FormalityNotary}
	_, r := execRouter(t, newFakeExec(p), syntheticContractType, syntheticJurisdiction)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	m := execJSON(t, w.Body.String())
	if w.Code != http.StatusUnprocessableEntity || m["code"] != domain.CodeExecutionFormalitiesUnmet {
		t.Fatalf("want 422 %s, got %d %s", domain.CodeExecutionFormalitiesUnmet, w.Code, w.Body.String())
	}
}

func TestRecordExecution_ExecutionPoliciesNotConfigured_FailsClosed503(t *testing.T) {
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		ContractType: syntheticContractType, Jurisdiction: syntheticJurisdiction,
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).WithSignerAuthority(&stubSigner{}, true).WithContainmentGuard(allowGuard{})
	r := chi.NewRouter()
	RegisterRoutes(r, h) // h.exec deliberately nil
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", execBody(), "")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"NOT_CONFIGURED"`) {
		t.Fatalf("want 503 with NOT_CONFIGURED execution_policy, got %d %s", w.Code, w.Body.String())
	}
}

// --- external evidence: submit ---

func TestSubmitEvidence_ExpectedVersionIsMandatory_EvenWithTheSwitchOff(t *testing.T) {
	SetRequireExpectedVersion(false)
	fe := newFakeExec(syntheticWetInkPolicy())
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	body := evidenceBody()
	delete(body, "expected_version")
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", body, "")
	if w.Code != http.StatusPreconditionRequired || execJSON(t, w.Body.String())["code"] != "expected_version_required" {
		t.Fatalf("want 428 expected_version_required, got %d %s", w.Code, w.Body.String())
	}
	if fe.submitCalls != 0 {
		t.Fatal("nothing may be written without an expected version")
	}
	body["expected_version"] = "abc"
	if w = do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", body, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed version: want 400, got %d", w.Code)
	}
}

func TestSubmitEvidence_Accepted_IsSubmittedNotExecuted(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", evidenceBody(), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d %s", w.Code, w.Body.String())
	}
	m := execJSON(t, w.Body.String())
	if m["execution_state"] != domain.ExecutionStateEvidenceSubmitted || m["contract_status"] != string(domain.ContractStatusApproved) {
		t.Fatalf("evidence submission must not execute the contract: %s", w.Body.String())
	}
	if !fe.lastVersionOK || fe.lastVersion != 7 {
		t.Fatalf("expected_version 7 must reach the store, got %d/%v", fe.lastVersion, fe.lastVersionOK)
	}
}

func TestSubmitEvidence_StaleVersion_Is409VersionConflict(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	fe.submitErr = &domain.VersionConflict{Current: 9}
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", evidenceBody(), "")
	if w.Code != http.StatusConflict || execJSON(t, w.Body.String())["code"] != "version_conflict" {
		t.Fatalf("want 409 version_conflict, got %d %s", w.Code, w.Body.String())
	}
}

func TestSubmitEvidence_NoPolicyForTheFormBlocks(t *testing.T) {
	fe := newFakeExec(syntheticProviderPolicy()) // only a provider policy: wet-ink is not permitted
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", evidenceBody(), "")
	if w.Code != 422 || execJSON(t, w.Body.String())["code"] != domain.CodeExecutionPolicyRequired || fe.submitCalls != 0 {
		t.Fatalf("want 422 execution_policy_required and no write, got %d %s", w.Code, w.Body.String())
	}
}

func TestSubmitEvidence_MissingMandatoryFormalityIsNeverWaived(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	body := evidenceBody()
	body["formalities_satisfied"] = []string{"SIGNATURE"} // WITNESS is mandatory under the policy
	w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", body, "")
	m := execJSON(t, w.Body.String())
	if w.Code != 422 || m["code"] != domain.CodeExecutionFormalitiesUnmet || fe.submitCalls != 0 {
		t.Fatalf("want 422 %s, got %d %s", domain.CodeExecutionFormalitiesUnmet, w.Code, w.Body.String())
	}
	if u, _ := m["unmet"].([]interface{}); len(u) != 1 || u[0] != "WITNESS" {
		t.Fatalf("unmet must name WITNESS: %s", w.Body.String())
	}
}

func TestSubmitEvidence_ShapeErrors(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	cases := map[string]func(map[string]interface{}){
		"future date":  func(b map[string]interface{}) { b["execution_date"] = "2999-01-01" },
		"no artefacts": func(b map[string]interface{}) { b["evidence_artefacts"] = []string{} },
		"bad hash": func(b map[string]interface{}) {
			b["evidence_artefacts"] = []map[string]string{{"ref": "x", "sha256": "zz"}}
		},
		"provider form":  func(b map[string]interface{}) { b["execution_form"] = "PROVIDER_ESIGN" },
		"no signatories": func(b map[string]interface{}) { b["signatories"] = []string{} },
		"signatory no cap": func(b map[string]interface{}) {
			b["signatories"] = []map[string]string{{"name": "A", "capacity": "", "party": "OWN_ENTITY"}}
		},
	}
	for name, mut := range cases {
		b := evidenceBody()
		mut(b)
		w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", b, "")
		if w.Code != 422 || execJSON(t, w.Body.String())["code"] != domain.CodeExecutionEvidenceInvalid {
			t.Errorf("%s: want 422 %s, got %d %s", name, domain.CodeExecutionEvidenceInvalid, w.Code, w.Body.String())
		}
	}
	if fe.submitCalls != 0 {
		t.Fatal("invalid evidence must not reach the store")
	}
}

func TestSubmitEvidence_ActorMismatchAndAuthzDenied(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	h, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	b := evidenceBody()
	b["submitted_by"] = "someone-else"
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", b, ""); w.Code != http.StatusForbidden {
		t.Fatalf("actor mismatch: want 403, got %d", w.Code)
	}
	h.authz = &stubAuthzClient{deny: true}
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", evidenceBody(), ""); w.Code != http.StatusForbidden || fe.submitCalls != 0 {
		t.Fatalf("authz denied: want 403 and no write, got %d", w.Code)
	}
}

func TestSubmitEvidence_PlatformSignerAuthorityIsChecked(t *testing.T) {
	p := syntheticWetInkPolicy()
	p.AuthorityRequirement = domain.AuthorityPlatformSigner
	fe := newFakeExec(p)
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	b := evidenceBody() // no signatory_principal_id
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", b, ""); w.Code != 422 {
		t.Fatalf("platform signatory missing: want 422, got %d %s", w.Code, w.Body.String())
	}
	b["signatory_principal_id"] = "signer-001"
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence", b, ""); w.Code != http.StatusCreated {
		t.Fatalf("authorised signatory: want 201, got %d %s", w.Code, w.Body.String())
	}
}

// --- review ---

func TestReviewEvidence_ExpectedVersionMandatory_AndRejectNeedsNote(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	fe.subs = []domain.ExecutionSubmission{{SubmissionID: "xev-1", ContractID: "ctr-001", PolicyID: "xpol-synthetic-wetink", SubmittedBy: "user-a", Status: domain.SubmissionSubmitted}}
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	url := "/v1/contracts/ctr-001/execution-evidence/xev-1/review"
	if w := do(r, http.MethodPost, url, map[string]interface{}{"decision": "ACCEPT"}, ""); w.Code != http.StatusPreconditionRequired {
		t.Fatalf("no expected_version: want 428, got %d %s", w.Code, w.Body.String())
	}
	if w := do(r, http.MethodPost, url, map[string]interface{}{"decision": "REJECT", "expected_version": 8}, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("reject without note: want 400, got %d %s", w.Code, w.Body.String())
	}
	if w := do(r, http.MethodPost, url, map[string]interface{}{"decision": "MAYBE", "expected_version": 8}, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad decision: want 400, got %d", w.Code)
	}
	if fe.reviewCalls != 0 {
		t.Fatal("nothing may be written for an invalid review")
	}
	w := do(r, http.MethodPost, url, map[string]interface{}{"decision": "ACCEPT", "expected_version": 8}, "")
	if w.Code != http.StatusOK || execJSON(t, w.Body.String())["execution_state"] != domain.ExecutionStateExecuted {
		t.Fatalf("accept: want 200 EXECUTED, got %d %s", w.Code, w.Body.String())
	}
	if !fe.lastVersionOK || fe.lastVersion != 8 {
		t.Fatalf("expected_version must reach the store: %d/%v", fe.lastVersion, fe.lastVersionOK)
	}
}

func TestReviewEvidence_IndependenceRefusalIs403_StaleIs409_UnknownIs404(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	fe.subs = []domain.ExecutionSubmission{{SubmissionID: "xev-1", ContractID: "ctr-001", PolicyID: "xpol-synthetic-wetink", SubmittedBy: "user-test-01", Status: domain.SubmissionSubmitted}}
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	url := "/v1/contracts/ctr-001/execution-evidence/xev-1/review"
	body := map[string]interface{}{"decision": "ACCEPT", "expected_version": 8}
	fe.reviewErr = &domain.ExecutionError{Code: domain.CodeReviewerNotIndependent, Status: 403, Message: "x"}
	if w := do(r, http.MethodPost, url, body, ""); w.Code != http.StatusForbidden || execJSON(t, w.Body.String())["code"] != domain.CodeReviewerNotIndependent {
		t.Fatalf("want 403 %s, got %d %s", domain.CodeReviewerNotIndependent, w.Code, w.Body.String())
	}
	fe.reviewErr = &domain.VersionConflict{Current: 12}
	if w := do(r, http.MethodPost, url, body, ""); w.Code != http.StatusConflict || execJSON(t, w.Body.String())["code"] != "version_conflict" {
		t.Fatalf("want 409 version_conflict, got %d %s", w.Code, w.Body.String())
	}
	if w := do(r, http.MethodPost, "/v1/contracts/ctr-001/execution-evidence/nope/review", body, ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown submission: want 404, got %d", w.Code)
	}
}

// --- the explanation endpoint ---

func TestExecutionGate_NoPolicy_ExplainsTheBlock(t *testing.T) {
	_, r := execRouter(t, newFakeExec(), syntheticContractType, syntheticJurisdiction)
	w := do(r, http.MethodGet, "/v1/contracts/ctr-001/execution-gate", nil, "")
	if w.Code != 200 {
		t.Fatalf("got %d %s", w.Code, w.Body.String())
	}
	m := execJSON(t, w.Body.String())
	if m["verified_execution_allowed"] != false {
		t.Fatalf("no policy must block verified execution: %s", w.Body.String())
	}
	if b, _ := m["blocking"].([]interface{}); len(b) == 0 || b[0] != domain.CheckExecutionPolicy {
		t.Fatalf("blocking must name execution_policy: %s", w.Body.String())
	}
	if pf, _ := m["permitted_forms"].([]interface{}); len(pf) != 0 {
		t.Fatalf("no forms are permitted without a policy: %s", w.Body.String())
	}
	if pp, _ := m["provider_path"].(map[string]interface{}); pp["provider_connection"] != "NOT_CHECKED" {
		t.Fatalf("provider connection must not be asserted: %s", w.Body.String())
	}
}

func TestExecutionGate_WithPolicies_ListsPermittedFormsAndTheProviderCaveat(t *testing.T) {
	prov := syntheticProviderPolicy()
	prov.RequiredFormalities = []domain.Formality{domain.FormalitySignature, domain.FormalitySeal}
	_, r := execRouter(t, newFakeExec(prov, syntheticWetInkPolicy()), syntheticContractType, syntheticJurisdiction)
	m := execJSON(t, do(r, http.MethodGet, "/v1/contracts/ctr-001/execution-gate", nil, "").Body.String())
	forms, _ := m["permitted_forms"].([]interface{})
	if len(forms) != 2 {
		t.Fatalf("want 2 forms, got %v", m["permitted_forms"])
	}
	usable := map[string]bool{}
	for _, f := range forms {
		fm := f.(map[string]interface{})
		usable[fm["execution_form"].(string)] = fm["usable"].(bool)
	}
	if usable["PROVIDER_ESIGN"] || !usable["WET_INK_EVIDENCE"] {
		t.Fatalf("provider path with a SEAL requirement must be unusable, wet-ink usable: %v", usable)
	}
}

func TestExecutionGate_UnknownContract404(t *testing.T) {
	_, r := execRouter(t, newFakeExec(), syntheticContractType, syntheticJurisdiction)
	if w := do(r, http.MethodGet, "/v1/contracts/nope/execution-gate", nil, ""); w.Code != http.StatusNotFound {
		t.Fatalf("got %d", w.Code)
	}
}

// --- policy commands ---

func TestCreateExecutionPolicy_ContentComesFromLegal(t *testing.T) {
	fe := newFakeExec()
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	good := map[string]interface{}{
		"policy_key": "SYNTH-1", "contract_type": "OTHER", "jurisdiction": "ZZ", "execution_form": "WET_INK_EVIDENCE",
		"required_formalities": []string{"SIGNATURE"}, "authority_requirement": "EVIDENCED_CAPACITY",
		"legal_source_ref": "SYNTHETIC-COUNSEL-NOTE", "effective_from": "2026-01-01",
	}
	post := func(mut func(map[string]interface{})) int {
		b := map[string]interface{}{}
		for k, v := range good {
			b[k] = v
		}
		mut(b)
		return do(r, http.MethodPost, "/v1/execution-policies?legal_entity_id=le-001", b, "").Code
	}
	if c := post(func(map[string]interface{}) {}); c != http.StatusCreated {
		t.Fatalf("valid policy: want 201, got %d", c)
	}
	for name, mut := range map[string]func(map[string]interface{}){
		"no legal source":   func(b map[string]interface{}) { delete(b, "legal_source_ref") },
		"no jurisdiction":   func(b map[string]interface{}) { b["jurisdiction"] = "" },
		"no formalities":    func(b map[string]interface{}) { b["required_formalities"] = []string{} },
		"unknown formality": func(b map[string]interface{}) { b["required_formalities"] = []string{"FAX"} },
		"no-signature without basis": func(b map[string]interface{}) {
			b["execution_form"] = "NO_SIGNATURE_PROFILE"
			b["required_formalities"] = []string{}
			b["alternative_evidence_required"] = []string{"ACCEPTANCE"}
		},
		"alt evidence on signed": func(b map[string]interface{}) { b["alternative_evidence_required"] = []string{"ACCEPTANCE"} },
		"bad authority":          func(b map[string]interface{}) { b["authority_requirement"] = "ANYONE" },
		"window reversed":        func(b map[string]interface{}) { b["effective_to"] = "2025-01-01" },
	} {
		if c := post(mut); c != http.StatusUnprocessableEntity {
			t.Errorf("%s: want 422, got %d", name, c)
		}
	}
	if w := do(r, http.MethodPost, "/v1/execution-policies", good, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("missing legal_entity_id: want 400, got %d", w.Code)
	}
}

func TestApproveExecutionPolicy_ExpectedVersionMandatory_SelfApprovalIs403(t *testing.T) {
	fe := newFakeExec()
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	url := "/v1/execution-policies/xpol-1/approve?legal_entity_id=le-001"
	if w := do(r, http.MethodPost, url, map[string]interface{}{}, ""); w.Code != http.StatusPreconditionRequired {
		t.Fatalf("want 428, got %d %s", w.Code, w.Body.String())
	}
	fe.reviewErr = &domain.ExecutionError{Code: domain.CodePolicySelfApproval, Status: 403, Message: "no"}
	if w := do(r, http.MethodPost, url, map[string]interface{}{"expected_version": 1}, ""); w.Code != http.StatusForbidden || execJSON(t, w.Body.String())["code"] != domain.CodePolicySelfApproval {
		t.Fatalf("want 403 self approval, got %d %s", w.Code, w.Body.String())
	}
}

// Every Q11 route is documented in openapi.yaml and every documented Q11 operation is registered.
func TestExecutionRoutesMatchOpenAPI(t *testing.T) {
	_, r := execRouter(t, newFakeExec(), syntheticContractType, syntheticJurisdiction)
	routes := map[string]bool{}
	if err := chi.Walk(r.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ops := openAPIOperations(t)
	for _, op := range []string{
		"GET /v1/contracts/{id}/execution-gate",
		"GET /v1/contracts/{id}/execution-evidence",
		"POST /v1/contracts/{id}/execution-evidence",
		"POST /v1/contracts/{id}/execution-evidence/{submission_id}/review",
		"GET /v1/execution-policies",
		"POST /v1/execution-policies",
		"GET /v1/execution-policies/{policy_id}",
		"POST /v1/execution-policies/{policy_id}/approve",
		"POST /v1/execution-policies/{policy_id}/retire",
	} {
		if !routes[op] {
			t.Errorf("%s is not registered", op)
		}
		if !ops[op] {
			t.Errorf("%s is not in openapi.yaml", op)
		}
	}
	// Q7 routes exist only when the authority store is wired; they are checked against the same document.
	for _, op := range []string{
		"GET /v1/signing-authority-profiles",
		"POST /v1/signing-authority-profiles",
		"GET /v1/signing-authority-profiles/{profile_id}",
		"POST /v1/signing-authority-profiles/{profile_id}/approve",
		"POST /v1/signing-authority-profiles/{profile_id}/retire",
	} {
		if !ops[op] {
			t.Errorf("%s is not in openapi.yaml", op)
		}
		if !authorityRoutes(t)[op] {
			t.Errorf("%s is not registered", op)
		}
	}
	for _, op := range []string{} {
		if !routes[op] {
			t.Errorf("%s is not registered", op)
		}
		if !ops[op] {
			t.Errorf("%s is not in openapi.yaml", op)
		}
	}
	for route := range routes {
		if (strings.Contains(route, "/execution-evidence") || strings.Contains(route, "/execution-policies") || strings.Contains(route, "/execution-gate")) && !ops[route] {
			t.Errorf("%s is registered but undocumented", route)
		}
	}
}
