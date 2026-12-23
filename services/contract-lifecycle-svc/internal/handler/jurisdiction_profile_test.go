package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/vault"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// profileStub is an in-memory JurisdictionProfileStore.
type profileStub struct {
	byContract map[string]domain.JurisdictionProfile
	policy     bool
}

func (p *profileStub) LoadJurisdictionProfile(_ context.Context, id string) (*domain.JurisdictionProfile, error) {
	if v, ok := p.byContract[id]; ok {
		return &v, nil
	}
	l := domain.LegacyJurisdictionProfile()
	return &l, nil
}
func (p *profileStub) JurisdictionPolicyRequired(context.Context, string) (bool, error) {
	return p.policy, nil
}

var _ store.JurisdictionProfileStore = (*profileStub)(nil)

// rulesStub is both a Checker and a Prober.
type rulesStub struct{ up bool }

func (r rulesStub) Check(context.Context, string, string, string) string   { return "NOT_CHECKED" }
func (r rulesStub) Reachable(context.Context, string, string, string) bool { return r.up }

func profileHandler(up bool) (*Handler, *stubStore, *profileStub) {
	h := newTestHandler()
	st := newStubStore()
	h.store = st
	ps := &profileStub{byContract: map[string]domain.JurisdictionProfile{}}
	h.WithJurisdictionProfiles(ps).WithJurisdictions(rulesStub{up: up})
	h.WithReferenceChecks(nil, &fakeVault{configured: true, ver: &vault.Version{VersionID: importVID, ContentHash: importHash, CommitStatus: "COMMITTED"}})
	return h, st, ps
}

func createWith(h *Handler, mutate func(*domain.CreateContractRequest)) *httptest.ResponseRecorder {
	req := createReq("GB", nil)
	mutate(&req)
	w := httptest.NewRecorder()
	h.CreateContract(w, buildRequest(http.MethodPost, "/v1/contracts", req))
	return w
}

func decodeJSON(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return m
}

// 422 (malformed identifier) vs NOT_CHECKED (well-formed, no certified rule pack) vs 503 (rules dependency down on a
// protected action only).
func TestJurisdictionMatrix(t *testing.T) {
	// 422: syntactically invalid identifiers, each field with its own code.
	for name, tc := range map[string]struct {
		mutate func(*domain.CreateContractRequest)
		code   string
	}{
		"governing law":   {func(r *domain.CreateContractRequest) { r.Jurisdiction = "not valid!" }, "invalid_jurisdiction"},
		"forum":           {func(r *domain.CreateContractRequest) { r.ForumJurisdiction = "x" }, "invalid_forum_jurisdiction"},
		"incorporation":   {func(r *domain.CreateContractRequest) { r.IncorporationJurisdiction = "no way" }, "invalid_incorporation_jurisdiction"},
		"performance":     {func(r *domain.CreateContractRequest) { r.PerformanceLocation = "??" }, "invalid_performance_location"},
		"regime":          {func(r *domain.CreateContractRequest) { r.RegulatoryRegimes = []string{"GDPR", "bad regime!"} }, "invalid_regulatory_regime"},
		"unresolved+code": {func(r *domain.CreateContractRequest) { r.JurisdictionUnresolvedRef = "somewhere in Europe" }, "jurisdiction_conflict"},
		"import no ref":   {func(r *domain.CreateContractRequest) { r.ImportedExecutedInstrument = true }, "import_source_reference_required"},
	} {
		h, st, _ := profileHandler(false) // rules down: must not matter for a draft
		w := createWith(h, tc.mutate)
		if w.Code != http.StatusUnprocessableEntity || decodeJSON(t, w)["code"] != tc.code {
			t.Errorf("%s: got %d %s, want 422 %s", name, w.Code, w.Body, tc.code)
		}
		if len(st.contracts) != 0 {
			t.Errorf("%s: a refused create stored a contract", name)
		}
	}

	// NOT_CHECKED: well-formed geography no rule pack certifies; drafting works even with the rules service down.
	h, _, _ := profileHandler(false)
	w := createWith(h, func(r *domain.CreateContractRequest) { r.Jurisdiction = "ZZ" })
	b := decodeJSON(t, w)
	if w.Code != http.StatusCreated || b["jurisdiction_review"] != "NOT_CHECKED" || b["jurisdiction_warning"] == "" || b["jurisdiction_warning"] == nil {
		t.Fatalf("draft of an unchecked geography: %d %s", w.Code, w.Body)
	}
	if strings.Contains(strings.ToLower(w.Body.String()), `"jurisdiction_review":"certified"`) {
		t.Fatal("an unchecked contract was presented as certified")
	}

	// An explicitly unresolved raw reference is also allowed as a draft, and says so.
	w = createWith(h, func(r *domain.CreateContractRequest) {
		r.Jurisdiction, r.JurisdictionUnresolvedRef = "", "  the courts of wherever the supplier is based "
	})
	b = decodeJSON(t, w)
	if w.Code != http.StatusCreated || b["jurisdiction_unresolved_ref"] != "the courts of wherever the supplier is based" ||
		!strings.Contains(b["jurisdiction_warning"].(string), "unresolved reference") {
		t.Fatalf("unresolved ref: %d %s", w.Code, w.Body)
	}

	// 503 on protected actions only, when the rules dependency is down.
	for _, tc := range []struct {
		name, path string
		status     domain.ContractStatus
		body       string
	}{
		{"approve", "/v1/contracts/c-1/approve", domain.ContractStatusReview, `{"approved_by":"user-test-01","governance_decision_id":"gd-1"}`},
		{"send", "/v1/contracts/c-1/send-for-signature", domain.ContractStatusApproved, `{}`},
		{"execute", "/v1/contracts/c-1/record-execution", domain.ContractStatusApproved, `{"signed_by":"x","signatory_principal_id":"p-2"}`},
	} {
		h, st, ps := profileHandler(false)
		st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", Jurisdiction: "GB", Status: tc.status, LegalEntityID: "le-001"}
		ps.byContract["c-1"] = domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "CERTIFIED", Provenance: "NATIVE"}
		req := buildRequest(http.MethodPost, tc.path, nil)
		req.Body = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)).Body
		rec := httptest.NewRecorder()
		newChiRouter(h).ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || decodeJSON(t, rec)["code"] != "jurisdiction_rules_unavailable" {
			t.Errorf("%s with rules down: %d %s", tc.name, rec.Code, rec.Body)
		}
	}
	// The same dependency being up does not produce 503.
	h, st, ps := profileHandler(true)
	st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", Jurisdiction: "GB", Status: domain.ContractStatusApproved, LegalEntityID: "le-001"}
	ps.byContract["c-1"] = domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "CERTIFIED", Provenance: "NATIVE"}
	rec := httptest.NewRecorder()
	newChiRouter(h).ServeHTTP(rec, buildRequest(http.MethodPost, "/v1/contracts/c-1/send-for-signature", nil))
	if rec.Code == http.StatusServiceUnavailable {
		t.Errorf("rules up but got 503: %s", rec.Body)
	}
}

func TestJurisdiction_SeparateFieldsAndImport(t *testing.T) {
	h, st, _ := profileHandler(true)
	w := createWith(h, func(r *domain.CreateContractRequest) {
		r.ForumJurisdiction, r.IncorporationJurisdiction, r.PerformanceLocation = " de ", "us-de", "fr"
		r.RegulatoryRegimes = []string{"gdpr", "GDPR", "dora"}
	})
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	c := st.contracts["ctr-test-001"]
	p := c.JurisdictionProfile
	if c.Jurisdiction != "GB" || p.ForumJurisdiction != "DE" || p.IncorporationJurisdiction != "US-DE" || p.PerformanceLocation != "FR" ||
		len(p.RegulatoryRegimes) != 2 || p.RegulatoryRegimes[0] != "GDPR" || p.RegulatoryRegimes[1] != "DORA" {
		t.Fatalf("fields were merged or not normalised: governing=%q profile=%+v", c.Jurisdiction, p)
	}
	if p.JurisdictionGate != "ENFORCED" || p.JurisdictionReview != "NOT_CHECKED" {
		t.Fatalf("a new contract must start ENFORCED and NOT_CHECKED: %+v", p)
	}

	w = createWith(h, importReq)
	b := decodeJSON(t, w)
	if w.Code != http.StatusCreated || b["provenance"] != "IMPORTED_UNVERIFIED" || !strings.Contains(b["jurisdiction_warning"].(string), "UNVERIFIED") {
		t.Fatalf("import: %d %s", w.Code, w.Body)
	}
}

func TestJurisdiction_LegacyContractReadsNotChecked(t *testing.T) {
	h, st, _ := profileHandler(true)
	st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", Status: domain.ContractStatusEffective, Jurisdiction: "GB"}
	rec := httptest.NewRecorder()
	newChiRouter(h).ServeHTTP(rec, buildRequest(http.MethodGet, "/v1/contracts/c-1", nil))
	b := decodeJSON(t, rec)
	if rec.Code != http.StatusOK || b["jurisdiction_review"] != "NOT_CHECKED" || b["jurisdiction_gate"] != "LEGACY" || b["jurisdiction_warning"] == nil {
		t.Fatalf("legacy contract: %d %s", rec.Code, rec.Body)
	}
}

func TestJurisdictionGateEndpoint(t *testing.T) {
	h, st, ps := profileHandler(true)
	st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", Status: domain.ContractStatusDraft, Jurisdiction: "GB"}
	ps.byContract["c-1"] = domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "NOT_CHECKED", Provenance: "NATIVE"}
	get := func(action string) (int, map[string]interface{}) {
		rec := httptest.NewRecorder()
		newChiRouter(h).ServeHTTP(rec, buildRequest(http.MethodGet, "/v1/contracts/c-1/jurisdiction-gate?action="+action, nil))
		return rec.Code, decodeJSON(t, rec)
	}
	for _, a := range []string{"SEND_FOR_SIGNATURE", "EXECUTE", "REGULATORY_SUBMISSION", "LEGAL_DEADLINE_CERTIFICATION"} {
		code, b := get(a)
		if code != 200 || b["allowed"] != false || b["code"] != "jurisdiction_not_certified" {
			t.Errorf("%s while NOT_CHECKED: %d %v", a, code, b)
		}
	}
	// Approval is only blocked where policy requires a jurisdiction review.
	if _, b := get("APPROVE"); b["allowed"] != true {
		t.Errorf("approve without a policy must not be blocked: %v", b)
	}
	ps.policy = true
	if _, b := get("APPROVE"); b["allowed"] != false || b["code"] != "jurisdiction_review_required" {
		t.Errorf("approve with policy: %v", b)
	}
	if code, _ := get("NONSENSE"); code != http.StatusBadRequest {
		t.Errorf("unknown action: %d", code)
	}
	ps.byContract["c-1"] = domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "CERTIFIED", Provenance: "NATIVE"}
	for _, a := range []string{"APPROVE", "SEND_FOR_SIGNATURE", "EXECUTE", "REGULATORY_SUBMISSION", "LEGAL_DEADLINE_CERTIFICATION"} {
		if _, b := get(a); b["allowed"] != true {
			t.Errorf("%s once certified: %v", a, b)
		}
	}
	ps.byContract["c-1"] = domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "CERTIFIED", Provenance: "IMPORTED_UNVERIFIED"}
	if _, b := get("EXECUTE"); b["allowed"] != false || b["code"] != "unverified_import_not_activatable" {
		t.Errorf("an unverified import must not be activatable even when 'certified': %v", b)
	}
}

// A block raised by the store is a stable 422 with its code.
type blockingStore struct {
	*stubStore
	err error
}

func (b blockingStore) SendForSignature(context.Context, string, store.Audit) (*domain.Contract, error) {
	return nil, b.err
}

func TestJurisdictionBlockIs422WithStableCode(t *testing.T) {
	h := newTestHandler()
	st := newStubStore()
	st.contracts["c-1"] = &domain.Contract{ContractID: "c-1", Status: domain.ContractStatusApproved, LegalEntityID: "le-001"}
	h.store = blockingStore{st, &domain.JurisdictionBlock{Code: domain.CodeJurisdictionNotCertified, Action: domain.ActionSendForSignature, Reason: "r"}}
	rec := httptest.NewRecorder()
	newChiRouter(h).ServeHTTP(rec, buildRequest(http.MethodPost, "/v1/contracts/c-1/send-for-signature", nil))
	if rec.Code != 422 || decodeJSON(t, rec)["code"] != "jurisdiction_not_certified" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestEvaluateJurisdictionGate_Table(t *testing.T) {
	cert := domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "CERTIFIED", Provenance: "NATIVE"}
	unc := domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "NOT_CHECKED", Provenance: "NATIVE"}
	legacy := domain.LegacyJurisdictionProfile()
	imp := domain.JurisdictionProfile{JurisdictionGate: "ENFORCED", JurisdictionReview: "CERTIFIED", Provenance: "IMPORTED_UNVERIFIED"}
	cases := []struct {
		name   string
		p      domain.JurisdictionProfile
		action string
		policy bool
		want   string
	}{
		{"approve certified", cert, "APPROVE", true, ""},
		{"approve policy uncertified", unc, "APPROVE", true, "jurisdiction_review_required"},
		{"approve no policy", unc, "APPROVE", false, ""},
		{"send uncertified", unc, "SEND_FOR_SIGNATURE", false, "jurisdiction_not_certified"},
		{"execute uncertified", unc, "EXECUTE", false, "jurisdiction_not_certified"},
		{"execute certified", cert, "EXECUTE", false, ""},
		{"legacy send keeps working", legacy, "SEND_FOR_SIGNATURE", false, ""},
		{"legacy approve with policy", legacy, "APPROVE", true, "jurisdiction_review_required"},
		{"import never activates", imp, "EXECUTE", false, "unverified_import_not_activatable"},
		{"import never approves", imp, "APPROVE", false, "unverified_import_not_activatable"},
	}
	for _, tc := range cases {
		got := ""
		if b := domain.EvaluateJurisdictionGate(tc.p, tc.action, tc.policy); b != nil {
			got = b.Code
		}
		if got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestRequireExpectedVersionSwitch(t *testing.T) {
	t.Cleanup(func() { SetRequireExpectedVersion(false) })
	// OFF (default): a missing version is accepted exactly as before.
	SetRequireExpectedVersion(false)
	_, router := versionedRouter(t)
	if w := submit(router, "", ""); w.Code != http.StatusOK {
		t.Fatalf("switch off, missing version: %d %s", w.Code, w.Body)
	}
	// ON: missing -> 428 expected_version_required, nothing changed; never a silent bypass.
	SetRequireExpectedVersion(true)
	for _, body := range []string{"", `{}`, `{"expected_version":null}`} {
		st, router := versionedRouter(t)
		w := submit(router, body, "")
		if w.Code != http.StatusPreconditionRequired || decodeJSON(t, w)["code"] != "expected_version_required" {
			t.Fatalf("switch on, body %q: %d %s", body, w.Code, w.Body)
		}
		if st.contracts["c-1"].Status != domain.ContractStatusDraft {
			t.Fatal("a refused command changed the contract")
		}
	}
	// ON: correct version passes (body and header), stale is still 409 version_conflict, malformed still 400.
	if _, router := versionedRouter(t); submit(router, `{"expected_version":4}`, "").Code != http.StatusOK {
		t.Fatal("switch on, current version in body must pass")
	}
	if _, router := versionedRouter(t); submit(router, "", "4").Code != http.StatusOK {
		t.Fatal("switch on, current version in header must pass")
	}
	_, router = versionedRouter(t)
	if w := submit(router, `{"expected_version":3}`, ""); w.Code != http.StatusConflict || decodeJSON(t, w)["code"] != "version_conflict" {
		t.Fatalf("stale: %d %s", w.Code, w.Body)
	}
	if w := submit(router, "", "abc"); w.Code != http.StatusBadRequest {
		t.Fatalf("malformed: %d", w.Code)
	}
}
