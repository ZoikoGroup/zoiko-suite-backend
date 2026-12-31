package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/zap"

	"zoiko.io/contract-lifecycle-svc/internal/clauses"
	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/jurisdictions"
	"zoiko.io/contract-lifecycle-svc/internal/store"
	"zoiko.io/contract-lifecycle-svc/internal/vault"
)

type fakeTemplates struct {
	answers map[string]string
}

func (f *fakeTemplates) CheckTemplate(_ context.Context, _, _, id string) string {
	if a, ok := f.answers[id]; ok {
		return a
	}
	return clauses.TemplateUnknown
}

type fakeVault struct {
	configured bool
	ver        *vault.Version
	err        error
}

func (f *fakeVault) Configured() bool { return f.configured }
func (f *fakeVault) GetVersion(_ context.Context, _ vault.Caller, _ string) (*vault.Version, error) {
	return f.ver, f.err
}

// fakeExt records the reference checks written and serves them back; it is the only part of the extension store the
// reference flow touches.
type fakeExt struct {
	store.LifecycleExtStore
	recorded []domain.ReferenceCheck
}

func (f *fakeExt) RecordReferenceChecks(_ context.Context, _ string, c []domain.ReferenceCheck, _ store.Audit) error {
	f.recorded = append(f.recorded, c...)
	return nil
}
func (f *fakeExt) ListReferenceChecks(context.Context, string, bool) ([]domain.ReferenceCheck, error) {
	return f.recorded, nil
}

func refRig(t *testing.T, tpl clauses.TemplateChecker, v VaultReader, jur jurisdictions.Checker, ext *fakeExt) (*Handler, http.Handler) {
	t.Helper()
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{
		ContractID: "ctr-001", TenantID: "tenant-test-01", LegalEntityID: "le-001",
		Status: domain.ContractStatusApproved, SignatureStatus: domain.SignatureStatusSent, TotalValue: 1, Currency: "EUR",
	}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).
		WithSignerAuthority(&stubSigner{}, true).
		WithReferenceChecks(tpl, v)
	if jur != nil {
		h.WithJurisdictions(jur)
	}
	if ext != nil {
		h.WithLifecycleExt(ext)
	}
	return h, newChiRouter(h)
}

func createBody(template, jurisdiction string) domain.CreateContractRequest {
	return domain.CreateContractRequest{LegalEntityID: "le-001", ContractType: domain.ContractTypeVendor, Title: "T", CounterpartyID: "cp-1",
		EffectiveFrom: "2026-01-01", Jurisdiction: jurisdiction, TemplateID: template}
}

func refChecksOf(t *testing.T, body []byte) map[string]domain.ReferenceCheck {
	t.Helper()
	var out struct {
		ReferenceChecks []domain.ReferenceCheck `json:"reference_checks"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	m := map[string]domain.ReferenceCheck{}
	for _, c := range out.ReferenceChecks {
		m[c.Kind] = c
	}
	return m
}

func TestReferences_TemplateAndJurisdictionMismatchRefuse422(t *testing.T) {
	tpl := &fakeTemplates{answers: map[string]string{"tpl-ok": clauses.TemplateFound, "tpl-gone": clauses.TemplateNotFound}}
	jur := &fakeChecker{answers: map[string]string{"GB": jurisdictions.Verified, "ZZ": jurisdictions.Unknown, "EU": jurisdictions.Retired}}
	ext := &fakeExt{}
	h, r := refRig(t, tpl, nil, jur, ext)
	_ = h

	for name, body := range map[string]domain.CreateContractRequest{
		"missing template":     createBody("tpl-gone", "GB"),
		"unknown jurisdiction": createBody("tpl-ok", "ZZ"),
		"retired jurisdiction": createBody("tpl-ok", "EU"),
	} {
		w := do(r, http.MethodPost, "/v1/contracts", body, "")
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"reference_mismatch"`) || !strings.Contains(w.Body.String(), `"MISMATCH"`) {
			t.Errorf("%s: want 422 reference_mismatch, got %d %s", name, w.Code, w.Body)
		}
	}
	if len(ext.recorded) != 0 {
		t.Fatalf("a refused write records nothing: %+v", ext.recorded)
	}

	w := do(r, http.MethodPost, "/v1/contracts", createBody("tpl-ok", "GB"), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("verified references: %d %s", w.Code, w.Body)
	}
	got := refChecksOf(t, w.Body.Bytes())
	if got[domain.RefTemplate].Status != domain.RefVerified || got[domain.RefJurisdiction].Status != domain.RefVerified {
		t.Fatalf("checks: %+v", got)
	}
}

func TestReferences_UnreachableOrUnconfiguredIsNeverVerified(t *testing.T) {
	ext := &fakeExt{}
	// Services configured but silent: Unknown / NotChecked answers.
	_, r := refRig(t, &fakeTemplates{}, nil, &fakeChecker{}, ext)
	w := do(r, http.MethodPost, "/v1/contracts", createBody("tpl-x", "GB"), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("an unreachable service must not refuse: %d %s", w.Code, w.Body)
	}
	for kind, c := range refChecksOf(t, w.Body.Bytes()) {
		if c.Status != domain.RefNotChecked || c.Reason == "" {
			t.Errorf("%s: %+v (NOT_CHECKED with a reason expected)", kind, c)
		}
	}
	// Nothing configured at all, including a typed-nil client.
	var nilTpl *clauses.Client
	_, r = refRig(t, nilTpl, nil, nil, &fakeExt{})
	w = do(r, http.MethodPost, "/v1/contracts", createBody("tpl-x", ""), "")
	got := refChecksOf(t, w.Body.Bytes())
	if w.Code != http.StatusCreated || got[domain.RefTemplate].Status != domain.RefNotChecked || !strings.Contains(got[domain.RefTemplate].Reason, "not configured") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// Ambiguous jurisdiction: not a mismatch, not verified.
	_, r = refRig(t, nil, nil, &fakeChecker{answers: map[string]string{"GB": jurisdictions.Ambiguous}}, &fakeExt{})
	w = do(r, http.MethodPost, "/v1/contracts", createBody("", "GB"), "")
	if got := refChecksOf(t, w.Body.Bytes()); w.Code != http.StatusCreated || got[domain.RefJurisdiction].Status != domain.RefNotChecked {
		t.Fatalf("ambiguous: %d %s", w.Code, w.Body)
	}
}

func TestReferences_UpdateChecksOnlyWhatChanged(t *testing.T) {
	tpl := &fakeTemplates{answers: map[string]string{"tpl-gone": clauses.TemplateNotFound, "tpl-ok": clauses.TemplateFound}}
	_, r := refRig(t, tpl, nil, nil, &fakeExt{})
	w := do(r, http.MethodPost, "/v1/contracts", createBody("", ""), "")
	var c domain.Contract
	_ = json.Unmarshal(w.Body.Bytes(), &c)
	put := func(tmpl string) int {
		return do(r, http.MethodPut, "/v1/contracts/"+c.ContractID, map[string]string{"template_id": tmpl, "change_summary": "x"}, "").Code
	}
	if code := put("tpl-gone"); code != http.StatusUnprocessableEntity {
		t.Errorf("update to a missing template: %d", code)
	}
	if code := put("tpl-ok"); code != http.StatusOK {
		t.Errorf("update to a real template: %d", code)
	}
}

func TestReferences_VaultAtExecution(t *testing.T) {
	const vid = "6f1c1c58-6a64-4b0e-9d5c-2f9a3f9c1a11"
	hash := strings.Repeat("ab", 32)
	exec := func(v VaultReader, ref string, docHash string) (*fakeExt, int, string) {
		ext := &fakeExt{}
		_, r := refRig(t, nil, v, nil, ext)
		body := domain.RecordExecutionRequest{SignedBy: "J", SignatoryPrincipalID: "s1", DocumentVaultID: &ref, DocumentHash: docHash}
		w := do(r, http.MethodPost, "/v1/contracts/ctr-001/record-execution", body, "")
		return ext, w.Code, w.Body.String()
	}

	// Vault has the version and its hash equals the executed document's: VERIFIED and recorded.
	ext, code, body := exec(&fakeVault{configured: true, ver: &vault.Version{ContentHash: strings.ToUpper(hash)}}, vid, hash)
	if code != http.StatusOK || len(ext.recorded) != 1 || ext.recorded[0].Status != domain.RefVerified || ext.recorded[0].Kind != domain.RefDocumentVault {
		t.Fatalf("verified: %d %s %+v", code, body, ext.recorded)
	}
	// A hash that differs from what the vault holds is a MISMATCH: refused, nothing executed.
	ext, code, body = exec(&fakeVault{configured: true, ver: &vault.Version{ContentHash: strings.Repeat("cd", 32)}}, vid, hash)
	if code != http.StatusUnprocessableEntity || !strings.Contains(body, "reference_mismatch") || len(ext.recorded) != 0 {
		t.Fatalf("hash mismatch: %d %s", code, body)
	}
	// The vault has no such version: MISMATCH.
	if _, code, _ := exec(&fakeVault{configured: true, err: vault.ErrNotFound}, vid, hash); code != http.StatusUnprocessableEntity {
		t.Fatalf("not found: %d", code)
	}
	// Anything else leaves it NOT_CHECKED with a reason, and execution proceeds.
	for name, v := range map[string]VaultReader{
		"unavailable":    &fakeVault{configured: true, err: vault.ErrUnavailable},
		"denied":         &fakeVault{configured: true, err: vault.ErrAccessDenied},
		"not configured": &fakeVault{configured: false},
		"nil":            nil,
	} {
		ext, code, body := exec(v, vid, hash)
		if code != http.StatusOK || len(ext.recorded) != 1 || ext.recorded[0].Status != domain.RefNotChecked || ext.recorded[0].Reason == "" {
			t.Errorf("%s: %d %s %+v", name, code, body, ext.recorded)
		}
	}
	// Not a vault reference: cannot be looked up, so NOT_CHECKED, never VERIFIED.
	ext, code, _ = exec(&fakeVault{configured: true, ver: &vault.Version{ContentHash: hash}}, "vault-1", hash)
	if code != http.StatusOK || ext.recorded[0].Status != domain.RefNotChecked {
		t.Fatalf("non-uuid ref: %d %+v", code, ext.recorded)
	}
}

func TestReferences_ApproveRefusesVaultMismatch(t *testing.T) {
	st := newStubStore()
	st.contracts["ctr-001"] = &domain.Contract{ContractID: "ctr-001", TenantID: "t", LegalEntityID: "le-001", Status: domain.ContractStatusReview}
	h := New(st, &stubAuthzClient{}, &stubGovernanceLogClient{}, zap.NewNop()).
		WithReferenceChecks(nil, &fakeVault{configured: true, err: vault.ErrNotFound})
	body := domain.ApproveContractRequest{GovernanceDecisionID: "dec-1", DocumentVaultID: "6f1c1c58-6a64-4b0e-9d5c-2f9a3f9c1a11"}
	w := do(newChiRouter(h), http.MethodPost, "/v1/contracts/ctr-001/approve", body, "")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "reference_mismatch") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

func (f *fakeExt) ListClauseLinks(context.Context, string, bool) ([]domain.ContractClause, error) {
	return nil, nil
}
func (f *fakeExt) GetApprovedDigest(context.Context, string) (string, error) { return "", nil }
