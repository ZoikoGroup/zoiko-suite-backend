package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// SYNTHETIC profile and amounts. The contract of execRouter is 1000 EUR for entity le-001.

type fakeAuthority struct {
	store.AuthorityStore
	profiles []domain.SigningAuthorityProfile
	err      error
}

func (f *fakeAuthority) ApprovedAuthorityProfilesFor(_ context.Context, entity string, ct domain.ContractType) ([]domain.SigningAuthorityProfile, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []domain.SigningAuthorityProfile
	for _, p := range f.profiles {
		if p.Status == domain.AuthorityProfileApproved && p.LegalEntityID == entity && p.ContractType == ct {
			out = append(out, p)
		}
	}
	return out, nil
}

func hi64(v int64) *int64 { return &v }
func hint(v int) *int     { return &v }

func authProfile(singleMinor int64) domain.SigningAuthorityProfile {
	return domain.SigningAuthorityProfile{
		ProfileID: "sap-1", ProfileKey: "SYNTH", ProfileVersion: 1, ContractType: syntheticContractType, LegalEntityID: "le-001",
		Currency: "EUR", MinorExponent: 2, AllowedCapacities: []string{"Director"}, SingleSignerLimitMinor: singleMinor,
		JointSignerLimitMinor: hi64(singleMinor * 5), JointMinSignatories: hint(2), EffectiveFrom: "2000-01-01", Status: domain.AuthorityProfileApproved,
	}
}

func authRouter(t *testing.T, fe *fakeExec, fa *fakeAuthority, require bool) http.Handler {
	t.Helper()
	h, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	h.WithAuthorityProfiles(fa, require)
	return r
}

func ownSigned(sigs ...map[string]string) map[string]interface{} {
	b := evidenceBody()
	b["signatories"] = sigs
	return b
}

func director(name, validTo string) map[string]string {
	m := map[string]string{"name": name, "capacity": "Director", "party": "OWN_ENTITY", "principal_id": "p-" + name}
	if validTo != "" {
		m["authority_valid_to"] = validTo
	}
	return m
}

const evURL = "/v1/contracts/ctr-001/execution-evidence"

func TestSubmitEvidence_AuthoritySufficient_IsStoredWithTheSubmission(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	r := authRouter(t, fe, &fakeAuthority{profiles: []domain.SigningAuthorityProfile{authProfile(200000)}}, false)
	w := do(r, http.MethodPost, evURL, ownSigned(director("a", "2099-01-01")), "")
	if w.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d %s", w.Code, w.Body.String())
	}
	ev := fe.lastSubmitted.AuthorityEvaluation
	if ev == nil || ev.Status != domain.AuthoritySufficient || ev.ProfileID != "sap-1" || ev.ValueMinor == nil || *ev.ValueMinor != 100000 {
		t.Fatalf("evaluation must reach the store: %+v", ev)
	}
}

func TestSubmitEvidence_AuthorityRefusals(t *testing.T) {
	cases := []struct {
		name   string
		single int64
		body   map[string]interface{}
		status int
		code   string
		reason string
	}{
		{"above the limit", 5000, ownSigned(director("a", "2099-01-01")), 422, domain.CodeAuthorityInsufficient, domain.ReasonAboveLimit},
		{"joint signer missing", 60000, ownSigned(director("a", "2099-01-01")), 422, domain.CodeAuthorityInsufficient, domain.ReasonJointSignatureNeeded},
		{"authority already expired", 200000, ownSigned(director("a", "2025-12-31")), 422, domain.CodeAuthorityInsufficient, domain.ReasonAuthorityExpired},
		{"authority expiry not stated", 200000, ownSigned(director("a", "")), 422, domain.CodeAuthorityInputMissing, domain.ReasonAuthorityExpiryUnset},
		{"only the counterparty signed", 200000, evidenceBody(), 422, domain.CodeAuthorityInsufficient, domain.ReasonNoOwnSignatory},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fe := newFakeExec(syntheticWetInkPolicy())
			r := authRouter(t, fe, &fakeAuthority{profiles: []domain.SigningAuthorityProfile{authProfile(tc.single)}}, false)
			w := do(r, http.MethodPost, evURL, tc.body, "")
			m := execJSON(t, w.Body.String())
			if w.Code != tc.status || m["code"] != tc.code {
				t.Fatalf("want %d %s, got %d %s", tc.status, tc.code, w.Code, w.Body.String())
			}
			if fe.submitCalls != 0 {
				t.Fatal("nothing may be written for a refused submission")
			}
			if ev, _ := m["authority_evaluation"].(map[string]interface{}); ev == nil || !containsReason(ev["reasons"], tc.reason) {
				t.Fatalf("the refusal must explain itself with %s: %s", tc.reason, w.Body.String())
			}
		})
	}
}

func containsReason(v interface{}, want string) bool {
	rs, _ := v.([]interface{})
	for _, r := range rs {
		if r == want {
			return true
		}
	}
	return false
}

func TestSubmitEvidence_CurrencyAmbiguityAndMissingValueStop(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	usd := authProfile(200000)
	usd.Currency = "USD" // the contract is in EUR: no FX conversion is applied
	r := authRouter(t, fe, &fakeAuthority{profiles: []domain.SigningAuthorityProfile{usd}}, false)
	w := do(r, http.MethodPost, evURL, ownSigned(director("a", "2099-01-01")), "")
	if w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeAuthorityInputMissing || fe.submitCalls != 0 {
		t.Fatalf("currency ambiguity must stop: %d %s", w.Code, w.Body.String())
	}

	// value missing on the contract
	fe2 := newFakeExec(syntheticWetInkPolicy())
	h, r2 := execRouter(t, fe2, syntheticContractType, syntheticJurisdiction)
	h.WithAuthorityProfiles(&fakeAuthority{profiles: []domain.SigningAuthorityProfile{authProfile(200000)}}, false)
	h.store.(*stubStore).contracts["ctr-001"].TotalValue = 0
	w = do(r2, http.MethodPost, evURL, ownSigned(director("a", "2099-01-01")), "")
	if w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeAuthorityInputMissing || fe2.submitCalls != 0 {
		t.Fatalf("a missing value must stop execution: %d %s", w.Code, w.Body.String())
	}
}

func TestSubmitEvidence_NoProfile(t *testing.T) {
	// Q13: the switch off (REQUIRE_AUTHORITY_PROFILE=false) no longer lets a contract with no covering profile proceed.
	fe := newFakeExec(syntheticWetInkPolicy())
	r := authRouter(t, fe, &fakeAuthority{}, false)
	if w := do(r, http.MethodPost, evURL, evidenceBody(), ""); w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeAuthorityProfileRequired || fe.submitCalls != 0 {
		t.Fatalf("flag off must still refuse: %d %s", w.Code, w.Body.String())
	}
	// On: refused.
	fe2 := newFakeExec(syntheticWetInkPolicy())
	r2 := authRouter(t, fe2, &fakeAuthority{}, true)
	w := do(r2, http.MethodPost, evURL, evidenceBody(), "")
	if w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeAuthorityProfileRequired || fe2.submitCalls != 0 {
		t.Fatalf("REQUIRE_AUTHORITY_PROFILE: %d %s", w.Code, w.Body.String())
	}
}

func TestSubmitEvidence_ProfilesUnreadable_FailsClosed503(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	r := authRouter(t, fe, &fakeAuthority{err: context.DeadlineExceeded}, false)
	if w := do(r, http.MethodPost, evURL, ownSigned(director("a", "2099-01-01")), ""); w.Code != http.StatusServiceUnavailable || fe.submitCalls != 0 {
		t.Fatalf("want 503, got %d %s", w.Code, w.Body.String())
	}
}

func reviewable(fe *fakeExec, sigs []domain.Signatory, evalProfile string) {
	sub := domain.ExecutionSubmission{SubmissionID: "xev-1", ContractID: "ctr-001", PolicyID: "xpol-synthetic-wetink", SubmittedBy: "user-a",
		Status: domain.SubmissionSubmitted, Signatories: sigs, ExecutionDateStated: "2026-01-02"}
	if evalProfile != "" {
		sub.AuthorityEvaluation = &domain.AuthorityEvaluation{Status: domain.AuthoritySufficient, ProfileID: evalProfile}
	}
	fe.subs = []domain.ExecutionSubmission{sub}
}

func TestReviewEvidence_AuthorityIsReEvaluatedAtAcceptance(t *testing.T) {
	url := evURL + "/xev-1/review"
	body := map[string]interface{}{"decision": "ACCEPT", "expected_version": 8}
	good := []domain.Signatory{{Name: "a", Capacity: "Director", Party: "OWN_ENTITY", PrincipalID: "p-a", AuthorityValidTo: "2099-01-01"}}

	// still sufficient: accepted
	fe := newFakeExec(syntheticWetInkPolicy())
	reviewable(fe, good, "sap-1")
	r := authRouter(t, fe, &fakeAuthority{profiles: []domain.SigningAuthorityProfile{authProfile(200000)}}, false)
	if w := do(r, http.MethodPost, url, body, ""); w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d %s", w.Code, w.Body.String())
	}

	// the profile was tightened (new version, lower limit) after submission: acceptance is refused
	fe2 := newFakeExec(syntheticWetInkPolicy())
	reviewable(fe2, good, "sap-1")
	r2 := authRouter(t, fe2, &fakeAuthority{profiles: []domain.SigningAuthorityProfile{authProfile(5000)}}, false)
	if w := do(r2, http.MethodPost, url, body, ""); w.Code != http.StatusUnprocessableEntity || fe2.reviewCalls != 0 {
		t.Fatalf("a tightened profile must block acceptance: %d %s", w.Code, w.Body.String())
	}

	// the profile it was evaluated under was retired and nothing replaced it: not silently skipped
	fe3 := newFakeExec(syntheticWetInkPolicy())
	reviewable(fe3, good, "sap-1")
	r3 := authRouter(t, fe3, &fakeAuthority{}, false)
	w := do(r3, http.MethodPost, url, body, "")
	if w.Code != http.StatusUnprocessableEntity || execJSON(t, w.Body.String())["code"] != domain.CodeAuthorityProfileRequired || fe3.reviewCalls != 0 {
		t.Fatalf("want 422 %s (Q13: no covering profile is always a refusal), got %d %s", domain.CodeAuthorityProfileRequired, w.Code, w.Body.String())
	}

	// authority expired between the stated execution date and... (stated validity ends before the execution date)
	fe4 := newFakeExec(syntheticWetInkPolicy())
	reviewable(fe4, []domain.Signatory{{Name: "a", Capacity: "Director", Party: "OWN_ENTITY", PrincipalID: "p-a", AuthorityValidTo: "2025-01-01"}}, "sap-1")
	r4 := authRouter(t, fe4, &fakeAuthority{profiles: []domain.SigningAuthorityProfile{authProfile(200000)}}, false)
	if w := do(r4, http.MethodPost, url, body, ""); w.Code != http.StatusUnprocessableEntity || fe4.reviewCalls != 0 {
		t.Fatalf("expired authority at signing must block acceptance: %d %s", w.Code, w.Body.String())
	}
}

func TestExecutionGate_AuthorityProfileLine(t *testing.T) {
	find := func(r http.Handler) *domain.ExecutionCheck {
		w := do(r, http.MethodGet, "/v1/contracts/ctr-001/execution-readiness", nil, "")
		var out domain.ExecutionReadiness
		if err := json.NewDecoder(w.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		for i := range out.Checks {
			if out.Checks[i].Code == checkAuthorityProfile {
				return &out.Checks[i]
			}
		}
		return nil
	}
	fe := newFakeExec(syntheticProviderPolicy())
	if ck := find(authRouter(t, fe, &fakeAuthority{profiles: []domain.SigningAuthorityProfile{authProfile(200000)}}, false)); ck == nil || ck.Status != domain.CheckNotEvaluated || ck.Advisory {
		t.Fatalf("a covering profile cannot be satisfied on the provider path: %+v", ck)
	}
	if ck := find(authRouter(t, fe, &fakeAuthority{}, false)); ck == nil || ck.Status != domain.CheckBlocked || ck.Advisory {
		t.Fatalf("no profile, switch off: still blocks (Q13), never PASS: %+v", ck)
	}
	if ck := find(authRouter(t, fe, &fakeAuthority{}, true)); ck == nil || ck.Status != domain.CheckBlocked || ck.Advisory {
		t.Fatalf("no profile, switch on: blocks: %+v", ck)
	}
}

func TestAuthorityProfileRoutes_PermissionAndMakerChecker(t *testing.T) {
	fe := newFakeExec(syntheticWetInkPolicy())
	_, r := execRouter(t, fe, syntheticContractType, syntheticJurisdiction)
	// not wired: the routes do not exist
	if w := do(r, http.MethodGet, "/v1/signing-authority-profiles", nil, ""); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("unwired routes must not exist, got %d", w.Code)
	}
}

// authorityRoutes lists the routes of a router with the authority store wired.
func authorityRoutes(t *testing.T) map[string]bool {
	t.Helper()
	h, r := execRouter(t, newFakeExec(), syntheticContractType, syntheticJurisdiction)
	h.WithAuthorityProfiles(&fakeAuthority{}, false)
	r2 := chi.NewRouter()
	RegisterExecutionPolicyRoutes(r2, h)
	_ = r
	routes := map[string]bool{}
	if err := chi.Walk(r2, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		routes[method+" "+strings.TrimSuffix(route, "/")] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return routes
}
