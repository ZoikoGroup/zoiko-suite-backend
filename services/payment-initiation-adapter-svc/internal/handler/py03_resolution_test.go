package handler_test

// PY-03 (A5): resolving an ambiguous (PENDING_UNKNOWN) submission is an
// operator's assertion of what the provider did. BNK-06 requires the
// evidence it rests on ("provider ID, raw response reference"), BNK-07's
// SoD keeps the person who created the payment from asserting its outcome
// ("same actor should not create payment and manually assert"), and the
// outcome is the spec's own event (PaymentSubmitted /
// PaymentSubmissionRejected), so downstream services learn it.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	authzpkg "zoiko.io/payment-initiation-adapter-svc/internal/authz"
	"zoiko.io/payment-initiation-adapter-svc/internal/domain"
	"zoiko.io/payment-initiation-adapter-svc/internal/provideradapter"
)

const py03Resolver = "principal-ops-resolver"

func py03Ambiguous(t *testing.T, key string) (http.Handler, *stubStore, *domain.PaymentInitiationAttempt) {
	t.Helper()
	st := newStubStore()
	r := newTestRouter(st, &stubAuthz{}, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq(key, "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatalf("setup: attempt is %s, want PENDING_UNKNOWN", st.attempts[a.AttemptID].Status)
	}
	return r, st, a
}

func py03Body(status domain.AttemptStatus, note, evidence, providerRef string) map[string]any {
	return map[string]any{"ResolvedStatus": status, "Note": note, "EvidenceRef": evidence, "ProviderRef": providerRef}
}

func py03Resolve(r http.Handler, attemptID, principal string, body map[string]any) (int, string) {
	w := doRequestAs(r, http.MethodPost, "/bnk06/attempts/"+attemptID+"/resolve-ambiguous", body, testTenant, principal)
	return w.Code, w.Body.String()
}

func TestPY03_ResolutionRequiresItsEvidence(t *testing.T) {
	long := strings.Repeat("x", 2001)
	for name, body := range map[string]map[string]any{
		"no evidence reference":          py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "", "PRV-123"),
		"blank evidence reference":       py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "   ", "PRV-123"),
		"no reason":                      py03Body(domain.StatusSubmitted, "", "query-provider:result-9", "PRV-123"),
		"submitted without provider ref": py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "query-provider:result-9", ""),
		"reason too long":                py03Body(domain.StatusSubmitted, long, "query-provider:result-9", "PRV-123"),
		"evidence too long":              py03Body(domain.StatusSubmitted, "ok", strings.Repeat("e", 256), "PRV-123"),
		"provider ref too long":          py03Body(domain.StatusSubmitted, "ok", "query-provider:result-9", strings.Repeat("p", 256)),
		"not a resolution status":        py03Body(domain.StatusCancelled, "ok", "query-provider:result-9", ""),
	} {
		r, st, a := py03Ambiguous(t, "idem-py03-"+name)
		if code, body := py03Resolve(r, a.AttemptID, py03Resolver, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, code, body)
		}
		if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
			t.Errorf("%s: attempt moved to %s", name, st.attempts[a.AttemptID].Status)
		}
	}
}

// The person who created the payment cannot assert its outcome.
func TestPY03_CreatorCannotResolve(t *testing.T) {
	r, st, a := py03Ambiguous(t, "idem-py03-sod")
	code, body := py03Resolve(r, a.AttemptID, a.CreatedByPrincipalID,
		py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "query-provider:result-9", "PRV-123"))
	if code != http.StatusForbidden || !strings.Contains(body, "created") {
		t.Fatalf("creator resolving: %d %s, want 403", code, body)
	}
	if st.attempts[a.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatalf("attempt moved to %s", st.attempts[a.AttemptID].Status)
	}
}

func TestPY03_ResolvedAsSubmittedCarriesTheEvidence(t *testing.T) {
	r, st, a := py03Ambiguous(t, "idem-py03-ok")
	code, body := py03Resolve(r, a.AttemptID, py03Resolver,
		py03Body(domain.StatusSubmitted, "  provider portal shows it accepted ", " query-provider:result-9 ", " PRV-123 "))
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	var got domain.PaymentInitiationAttempt
	_ = json.Unmarshal([]byte(body), &got)
	stored := st.attempts[a.AttemptID]
	if got.Status != domain.StatusSubmitted || stored.ResolutionEvidenceRef != "query-provider:result-9" ||
		stored.ProviderRequestID != "PRV-123" || stored.ResolvedByPrincipalID != py03Resolver ||
		stored.AmbiguousResolutionNote != "provider portal shows it accepted" {
		t.Fatalf("resolved attempt %+v; want SUBMITTED with trimmed evidence, provider ref, reason and resolver", *stored)
	}
}

// A rejection needs evidence and a reason, not a provider reference.
func TestPY03_ResolvedAsRejected(t *testing.T) {
	r, st, a := py03Ambiguous(t, "idem-py03-rej")
	code, body := py03Resolve(r, a.AttemptID, py03Resolver,
		py03Body(domain.StatusRejectedBeforeSubmission, "provider has no record of it", "provider-ticket:4411", ""))
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	if s := st.attempts[a.AttemptID]; s.Status != domain.StatusRejectedBeforeSubmission || s.ResolutionEvidenceRef != "provider-ticket:4411" {
		t.Fatalf("resolved attempt %+v", *s)
	}
}

// The same resolver repeating the same resolution gets the result again;
// a different resolution of an already resolved attempt is a conflict.
func TestPY03_RepeatedResolutionIsIdempotent(t *testing.T) {
	r, _, a := py03Ambiguous(t, "idem-py03-replay")
	same := py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "query-provider:result-9", "PRV-123")
	if code, body := py03Resolve(r, a.AttemptID, py03Resolver, same); code != http.StatusOK {
		t.Fatalf("first: %d %s", code, body)
	}
	if code, body := py03Resolve(r, a.AttemptID, py03Resolver, same); code != http.StatusOK {
		t.Fatalf("replay: %d %s, want 200", code, body)
	}
	for name, c := range map[string]struct {
		principal string
		body      map[string]any
	}{
		"other evidence": {py03Resolver, py03Body(domain.StatusSubmitted, "x", "query-provider:result-10", "PRV-123")},
		"other outcome":  {py03Resolver, py03Body(domain.StatusRejectedBeforeSubmission, "x", "query-provider:result-9", "")},
		"other provider": {py03Resolver, py03Body(domain.StatusSubmitted, "x", "query-provider:result-9", "PRV-999")},
		"other resolver": {"principal-someone-else", same},
	} {
		if code, body := py03Resolve(r, a.AttemptID, c.principal, c.body); code != http.StatusConflict {
			t.Errorf("%s: %d %s, want 409", name, code, body)
		}
	}
}

// Without the permission, nothing is resolved (unchanged behaviour).
func TestPY03_ResolveNeedsThePermission(t *testing.T) {
	st := newStubStore()
	az := &stubAuthz{}
	r := newTestRouter(st, az, provideradapter.NewStubProviderAdapter())
	a := prepareAttempt(t, r, newPrepareReq("idem-py03-authz", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r, http.MethodPost, "/bnk06/attempts/"+a.AttemptID+"/submit", nil, testTenant)
	az.deny = true
	if code, body := py03Resolve(r, a.AttemptID, py03Resolver,
		py03Body(domain.StatusSubmitted, "ok", "query-provider:result-9", "PRV-123")); code != http.StatusForbidden {
		t.Fatalf("%d %s, want 403", code, body)
	}
}

// Failure: when the store or authorization-svc is down, the resolution fails closed (503) and nothing changes; a
// caller with no principal is refused before anything is read (401).
func TestPY03_ResolveFailsClosedWhenADependencyIsDown(t *testing.T) {
	body := py03Body(domain.StatusSubmitted, "provider portal shows it accepted", "query-provider:result-9", "PRV-123")

	r, st, a := py03Ambiguous(t, "idem-py03-store-down")
	st.resolveErr = domain.ErrStoreUnavailable
	if code, resp := py03Resolve(r, a.AttemptID, py03Resolver, body); code != http.StatusServiceUnavailable {
		t.Fatalf("store down: %d %s, want 503", code, resp)
	}
	if got := st.attempts[a.AttemptID]; got.Status != domain.StatusPendingUnknown || got.ResolvedAt != nil {
		t.Fatalf("store down: attempt changed to %s", got.Status)
	}
	// Recovery: once the store is back, the same request succeeds.
	st.resolveErr = nil
	if code, resp := py03Resolve(r, a.AttemptID, py03Resolver, body); code != http.StatusOK {
		t.Fatalf("after recovery: %d %s, want 200", code, resp)
	}

	st2 := newStubStore()
	az := &stubAuthz{}
	r2 := newTestRouter(st2, az, provideradapter.NewStubProviderAdapter())
	a2 := prepareAttempt(t, r2, newPrepareReq("idem-py03-authz-down", "SIMULATE_TIMEOUT-invoice-payment"))
	doRequest(r2, http.MethodPost, "/bnk06/attempts/"+a2.AttemptID+"/submit", nil, testTenant)
	az.err = authzpkg.ErrAuthzServiceUnavailable
	if code, resp := py03Resolve(r2, a2.AttemptID, py03Resolver, body); code != http.StatusServiceUnavailable {
		t.Fatalf("authorization-svc down: %d %s, want 503", code, resp)
	}
	if st2.attempts[a2.AttemptID].Status != domain.StatusPendingUnknown {
		t.Fatal("authorization-svc down: the attempt moved")
	}

	if code, resp := py03Resolve(r2, a2.AttemptID, "", body); code != http.StatusUnauthorized {
		t.Fatalf("no principal: %d %s, want 401", code, resp)
	}
}
