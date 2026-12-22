package handler_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"zoiko.io/obligations-svc/internal/domain"
)

func TestCreateApplicabilityDecision_Created(t *testing.T) {
	store := &stubStore{
		applicabilityDecision: &domain.ApplicabilityDecision{
			ApplicabilityDecisionID: "ad-1",
			ObligationID:            "o-1",
			Decision:                "APPLICABLE",
		},
	}
	r := newApplicabilityTestRouter(store)

	body := `{
		"jurisdiction_code": "IN-KA",
		"entity_ref": "2e000000-0000-4000-8000-000000000001",
		"decision": "APPLICABLE",
		"source_rule_ref": "IN-GST-FILING-RULE-07",
		"source_rule_version": "v3",
		"effective_from": "2026-01-01T00:00:00Z",
		"decided_by_system": "obligation-rule-engine",
		"created_by_principal_id": "admin-1"
	}`
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations/o-1/applicability-decisions", bytes.NewBufferString(body)))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", w.Code, w.Body.String())
	}
}

// TestCreateApplicabilityDecision_RequiresActorOrSystem proves doc7 §E2's
// "actor/system" requirement is enforced: a decision with neither set must
// be rejected, not silently recorded as attributable to nobody.
func TestCreateApplicabilityDecision_RequiresActorOrSystem(t *testing.T) {
	r := newApplicabilityTestRouter(&stubStore{})

	body := `{
		"jurisdiction_code": "IN-KA",
		"entity_ref": "2e000000-0000-4000-8000-000000000001",
		"decision": "APPLICABLE",
		"source_rule_ref": "IN-GST-FILING-RULE-07",
		"source_rule_version": "v3",
		"effective_from": "2026-01-01T00:00:00Z",
		"created_by_principal_id": "admin-1"
	}`
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations/o-1/applicability-decisions", bytes.NewBufferString(body)))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when neither decided_by_principal_id nor decided_by_system is set, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateApplicabilityDecision_ObligationNotFound(t *testing.T) {
	// findErr, not applicabilityCreateErr: the handler resolves the parent
	// obligation before it authorizes, so "not found" is now decided by the
	// lookup. Leaving this on the create error would have passed for the wrong
	// reason -- the handler would never have reached the create at all.
	store := &stubStore{findErr: domain.ErrObligationNotFound}
	r := newApplicabilityTestRouter(store)

	body := `{
		"jurisdiction_code": "IN-KA",
		"entity_ref": "2e000000-0000-4000-8000-000000000001",
		"decision": "APPLICABLE",
		"source_rule_ref": "rule-1",
		"source_rule_version": "v1",
		"effective_from": "2026-01-01T00:00:00Z",
		"decided_by_system": "obligation-rule-engine",
		"created_by_principal_id": "admin-1"
	}`
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations/does-not-exist/applicability-decisions", bytes.NewBufferString(body)))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d: %s", w.Code, w.Body.String())
	}
}

// TestGetCurrentApplicability_UnassessedWhenNoDecisionExists is doc7 §E2's
// core guarantee: absence of any decision must read as UNASSESSED, never
// silently coerced into NOT_APPLICABLE.
func TestGetCurrentApplicability_UnassessedWhenNoDecisionExists(t *testing.T) {
	store := &stubStore{
		currentApplicability: &domain.CurrentApplicability{
			ObligationID:     "o-1",
			JurisdictionCode: "IN-KA",
			EntityRef:        "2e000000-0000-4000-8000-000000000001",
			Status:           "UNASSESSED",
		},
	}
	r := newApplicabilityTestRouter(store)

	req := withIdentity(httptest.NewRequest(http.MethodGet, "/v1/obligations/o-1/applicability?jurisdiction_code=IN-KA&entity_ref=2e000000-0000-4000-8000-000000000001", nil))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var got domain.CurrentApplicability
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("failed to unmarshal response: %v", err)
	}
	if got.Status != "UNASSESSED" {
		t.Fatalf("expected UNASSESSED for a scope with no decision, got %q", got.Status)
	}
	if got.Decision != nil {
		t.Fatalf("expected no decision object for an UNASSESSED status, got %+v", got.Decision)
	}
}

func TestGetCurrentApplicability_MissingQueryParams(t *testing.T) {
	r := newApplicabilityTestRouter(&stubStore{})

	req := withIdentity(httptest.NewRequest(http.MethodGet, "/v1/obligations/o-1/applicability", nil))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when jurisdiction_code/entity_ref are omitted, got %d", w.Code)
	}
}

// ── the gates added when the applicability write was closed ──────────────────
//
// Recording an applicability decision was the one ungated write left in this
// service after the others were closed. These tests exist so it cannot quietly
// become ungated again: each one asserts a refusal, because an authorization
// gate is only demonstrated by the request it turns away.

func applicabilityBody(createdBy, decidedBy, decidedBySystem string) string {
	return `{
		"jurisdiction_code": "IN-KA",
		"entity_ref": "2e000000-0000-4000-8000-000000000001",
		"decision": "APPLICABLE",
		"source_rule_ref": "IN-GST-FILING-RULE-07",
		"source_rule_version": "v3",
		"effective_from": "2026-01-01T00:00:00Z",
		"decided_by_principal_id": "` + decidedBy + `",
		"decided_by_system": "` + decidedBySystem + `",
		"created_by_principal_id": "` + createdBy + `"
	}`
}

func postApplicability(t *testing.T, r chi.Router, body string, identity bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/obligations/o-1/applicability-decisions", bytes.NewBufferString(body))
	if identity {
		req = withIdentity(req)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestCreateApplicabilityDecision_RefusesWithoutIdentity(t *testing.T) {
	r := newApplicabilityTestRouter(&stubStore{})
	w := postApplicability(t, r, applicabilityBody(testPrincipal, "", "rule-engine"), false)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for a request the gateway never identified, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCreateApplicabilityDecision_RefusesTenantWithoutPrincipal(t *testing.T) {
	r := newApplicabilityTestRouter(&stubStore{})
	req := httptest.NewRequest(http.MethodPost, "/v1/obligations/o-1/applicability-decisions",
		bytes.NewBufferString(applicabilityBody(testPrincipal, "", "rule-engine")))
	req.Header.Set("X-Tenant-Id", testTenant) // tenant but no principal
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 when a tenant is scoped but no principal is named, got %d: %s", w.Code, w.Body.String())
	}
}

// The action string matters as much as the refusal: a gate that checks the
// wrong action is a gate on nothing. APPLICABILITY_DECISION_RECORD must also
// exist in seed-demo-rbac.ps1, or every caller is refused instead — the
// missing-bundle shape that had four separate instances on this platform.
func TestCreateApplicabilityDecision_DeniedIsForbiddenOnTheRightAction(t *testing.T) {
	a := &stubAuthz{err: domain.ErrAuthorizationDenied}
	r := newApplicabilityTestRouterAuthz(&stubStore{}, a)

	w := postApplicability(t, r, applicabilityBody(testPrincipal, "", "rule-engine"), true)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when the principal holds no grant, got %d: %s", w.Code, w.Body.String())
	}
	if len(a.calls) != 1 || a.calls[0] != "APPLICABILITY_DECISION_RECORD" {
		t.Fatalf("expected one check on APPLICABILITY_DECISION_RECORD, got %v", a.calls)
	}
}

// Ordering, not just presence: an obligation the caller cannot see must answer
// 404 and must never reach the authorization check. If it did, the pair of
// answers (403 for a real obligation, 404 for an imaginary one) would tell an
// outsider which obligation ids exist in another tenant's register.
func TestCreateApplicabilityDecision_UnknownParentIsNotAnOracle(t *testing.T) {
	a := &stubAuthz{err: domain.ErrAuthorizationDenied}
	r := newApplicabilityTestRouterAuthz(&stubStore{findErr: domain.ErrObligationNotFound}, a)

	w := postApplicability(t, r, applicabilityBody(testPrincipal, "", "rule-engine"), true)
	if w.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for an obligation this tenant cannot see, got %d: %s", w.Code, w.Body.String())
	}
	if len(a.calls) != 0 {
		t.Fatalf("authorization must not run for an obligation that was never found, got calls %v", a.calls)
	}
}

func TestCreateApplicabilityDecision_RefusesForeignAttribution(t *testing.T) {
	for _, tc := range []struct {
		name, createdBy, decidedBy, wantErr string
	}{
		{"created_by names someone else", "someone-else", "", "created_by_mismatch"},
		{"decided_by names someone else", testPrincipal, "someone-else", "decided_by_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newApplicabilityTestRouter(&stubStore{})
			w := postApplicability(t, r, applicabilityBody(tc.createdBy, tc.decidedBy, "rule-engine"), true)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if body["code"] != tc.wantErr {
				t.Fatalf("expected code %q, got %q", tc.wantErr, body["code"])
			}
		})
	}
}

// The automated case has to stay legitimate: doc7 §E2 allows a decision reached
// by a rule engine, which names decided_by_system and leaves decided_by empty.
// The attribution check must not turn that into a 400.
func TestCreateApplicabilityDecision_SystemDecisionStillAllowed(t *testing.T) {
	store := &stubStore{applicabilityDecision: &domain.ApplicabilityDecision{ApplicabilityDecisionID: "ad-1"}}
	r := newApplicabilityTestRouter(store)

	w := postApplicability(t, r, applicabilityBody(testPrincipal, "", "obligation-rule-engine"), true)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 for a system-attributed decision, got %d: %s", w.Code, w.Body.String())
	}
}

// A caller deciding in their own name is the ordinary human case.
func TestCreateApplicabilityDecision_SelfAttributedDecisionAllowed(t *testing.T) {
	store := &stubStore{applicabilityDecision: &domain.ApplicabilityDecision{ApplicabilityDecisionID: "ad-1"}}
	r := newApplicabilityTestRouter(store)

	w := postApplicability(t, r, applicabilityBody(testPrincipal, testPrincipal, ""), true)
	if w.Code != http.StatusCreated {
		t.Fatalf("expected 201 when the caller decides in their own name, got %d: %s", w.Code, w.Body.String())
	}
}

// TestCreateApplicabilityDecision_IdempotentReplay proves the Idempotency-Key
// replay contract: same key + same body → 200 with the original decision.
func TestCreateApplicabilityDecision_IdempotentReplay(t *testing.T) {
	store := &stubStore{
		applicabilityDecision: &domain.ApplicabilityDecision{ApplicabilityDecisionID: "ad-1"},
		idempotencyReplay:     true, // stub signals this is a replay
	}
	r := newApplicabilityTestRouter(store)

	body := applicabilityBody(testPrincipal, testPrincipal, "")
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations/o-1/applicability-decisions", bytes.NewBufferString(body)))
	req.Header.Set("Idempotency-Key", "idem-key-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 on idempotent replay, got %d: %s", w.Code, w.Body.String())
	}
	var got domain.ApplicabilityDecision
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got.ApplicabilityDecisionID != "ad-1" {
		t.Fatalf("expected original decision id ad-1, got %q", got.ApplicabilityDecisionID)
	}
}

// TestCreateApplicabilityDecision_IdempotencyMismatch proves that reusing
// an Idempotency-Key with a different body is refused (409).
func TestCreateApplicabilityDecision_IdempotencyMismatch(t *testing.T) {
	store := &stubStore{
		idempotencyMismatch: true, // stub signals mismatch
	}
	r := newApplicabilityTestRouter(store)

	body := applicabilityBody(testPrincipal, testPrincipal, "")
	req := withIdentity(httptest.NewRequest(http.MethodPost, "/v1/obligations/o-1/applicability-decisions", bytes.NewBufferString(body)))
	req.Header.Set("Idempotency-Key", "idem-key-1")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 on idempotency mismatch, got %d: %s", w.Code, w.Body.String())
	}
	var bodyMap map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &bodyMap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// RFC 9457: the stable code is the problem's "code" member.
	if bodyMap["code"] != "IDEMPOTENCY_KEY_CONFLICT" {
		t.Fatalf("expected code IDEMPOTENCY_KEY_CONFLICT, got %v (%v)", bodyMap["code"], bodyMap)
	}
}

// Both reads used to answer 503 store_unavailable when no tenant header was
// present: the store returned ErrTenantMissing and the handler's switch folded
// it into the default branch, blaming the database for an unscoped request.
//
// THE STUB HERE SUCCEEDS ON PURPOSE. An earlier version of this test had the
// stub return ErrTenantMissing, and it passed with the handler's tenant check
// deleted — because the error mapping added in the same change ALSO answers 401
// for that error. It asserted the right status for the wrong reason and would
// not have noticed the gate going away. With a stub that would happily return
// rows, only the handler refusing the request can produce a 401, and the
// unscoped read shows up as the 200 it would be.
func TestApplicabilityReads_MissingTenantIsUnauthorizedNotUnavailable(t *testing.T) {
	for _, path := range []string{
		"/v1/obligations/o-1/applicability-decisions?jurisdiction_code=IN-KA&entity_ref=2e000000-0000-4000-8000-000000000001",
		"/v1/obligations/o-1/applicability?jurisdiction_code=IN-KA&entity_ref=2e000000-0000-4000-8000-000000000001",
	} {
		t.Run(path, func(t *testing.T) {
			r := newApplicabilityTestRouter(&stubStore{
				applicabilityList:    []*domain.ApplicabilityDecision{{ApplicabilityDecisionID: "ad-1"}},
				currentApplicability: &domain.CurrentApplicability{ObligationID: "o-1", Status: "APPLICABLE"},
			})
			req := httptest.NewRequest(http.MethodGet, path, nil) // deliberately no identity
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401 for an unscoped read, got %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

// OB-S3 (doc7 §E2): exactly one decider, and UNASSESSED is never stored.
func TestOB2_BothDecidersAreRefused(t *testing.T) {
	store := &stubStore{findObligation: &domain.Obligation{ObligationID: "o-1", LegalEntityID: "2e000000-0000-4000-8000-000000000001"}}
	w := postApplicability(t, newApplicabilityTestRouter(store), applicabilityBody(testPrincipal, testPrincipal, "rule-engine"), true)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("both deciders: %d %s", w.Code, w.Body.String())
	}
	if store.applicabilityParams.ObligationID != "" {
		t.Fatal("a decision with two deciders reached the store")
	}
}

func TestOB2_UnassessedIsNeverStored(t *testing.T) {
	store := &stubStore{findObligation: &domain.Obligation{ObligationID: "o-1", LegalEntityID: "2e000000-0000-4000-8000-000000000001"}}
	body := strings.Replace(applicabilityBody(testPrincipal, testPrincipal, ""), `"APPLICABLE"`, `"UNASSESSED"`, 1)
	if w := postApplicability(t, newApplicabilityTestRouter(store), body, true); w.Code != http.StatusBadRequest {
		t.Fatalf("UNASSESSED: %d %s", w.Code, w.Body.String())
	}
	if store.applicabilityParams.ObligationID != "" {
		t.Fatal("UNASSESSED reached the store")
	}
}

// confidence is a probability (Doc 01 §14: intelligence records its
// confidence). The column is NUMERIC(5,4), so 1.7 was stored as given and 12
// overflowed into a 503 (live test 21 Dec 2026).
func TestCreateApplicabilityDecision_ConfidenceIsBetweenZeroAndOne(t *testing.T) {
	for _, c := range []string{"1.7", "-0.1", "12"} {
		store := &stubStore{findObligation: &domain.Obligation{ObligationID: "o-1", LegalEntityID: "2e000000-0000-4000-8000-000000000001"}}
		body := strings.Replace(applicabilityBody(testPrincipal, testPrincipal, ""), `"decision"`, `"confidence": `+c+`, "decision"`, 1)
		w := postApplicability(t, newApplicabilityTestRouter(store), body, true)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "confidence") {
			t.Fatalf("confidence %s: expected 400 naming confidence, got %d %s", c, w.Code, w.Body.String())
		}
		if store.applicabilityParams.ObligationID != "" {
			t.Fatalf("confidence %s reached the store", c)
		}
	}
	store := &stubStore{findObligation: &domain.Obligation{ObligationID: "o-1", LegalEntityID: "2e000000-0000-4000-8000-000000000001"},
		applicabilityDecision: &domain.ApplicabilityDecision{ApplicabilityDecisionID: "d-1"}}
	body := strings.Replace(applicabilityBody(testPrincipal, testPrincipal, ""), `"decision"`, `"confidence": 1, "decision"`, 1)
	if w := postApplicability(t, newApplicabilityTestRouter(store), body, true); w.Code != http.StatusCreated && w.Code != http.StatusOK {
		t.Fatalf("confidence 1: %d %s", w.Code, w.Body.String())
	}
}
