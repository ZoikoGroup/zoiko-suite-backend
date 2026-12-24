package handler

import (
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/containment"
)

func cbRouter(fa *fakeAttest, secret string, workloads []string) http.Handler {
	base := New(newStubStore(), &recordingAuthz{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()).WithContainmentGuard(allowGuard{})
	r := chi.NewRouter()
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(NewShareRegister(base, &fakeShares{}), fa).WithCallbackAuth(testVerifier(secret), newFakeNonces()).WithCallbackWorkloads(workloads))
	return r
}

func TestRegistryCallback_WorkloadAllowList(t *testing.T) {
	// listed -> recorded
	fa := newAttest()
	h := cbRouter(fa, callbackSecret, []string{" wl-other ", "wl-registry"})
	if rr := callbackRequest(t, h, cbBody(), nil); rr.Code != http.StatusCreated || fa.callbackCalls != 1 {
		t.Fatalf("listed: %d %s", rr.Code, rr.Body)
	}
	// replay of a listed workload still 200 duplicate
	fa.callbackDup = true
	if rr := callbackRequest(t, h, cbBody(), nil); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"duplicate":true`) {
		t.Fatalf("replay: %d %s", rr.Code, rr.Body)
	}
	// unlisted (validly signed) -> 403 with a stable code, nothing recorded
	fa = newAttest()
	h = cbRouter(fa, callbackSecret, []string{"wl-other"})
	rr := callbackRequest(t, h, cbBody(), nil)
	if rr.Code != http.StatusForbidden || fa.callbackCalls != 0 || !strings.Contains(rr.Body.String(), `"code":"CALLBACK_WORKLOAD_NOT_ALLOWED"`) {
		t.Fatalf("unlisted: %d %s", rr.Code, rr.Body)
	}
	// allow-list is exact match, not prefix/case-insensitive
	for _, w := range []string{"WL-REGISTRY", "wl-registry-2", "wl-"} {
		w := w
		if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Set("X-Workload-Id", w) }); rr.Code != http.StatusForbidden {
			t.Fatalf("%s: %d", w, rr.Code)
		}
	}
	// empty / nil allow-list with the secret set -> 503, even for a validly signed callback
	for _, list := range [][]string{nil, {}, {"", "  "}} {
		fa = newAttest()
		rr := callbackRequest(t, cbRouter(fa, callbackSecret, list), cbBody(), nil)
		if rr.Code != http.StatusServiceUnavailable || fa.callbackCalls != 0 || !strings.Contains(rr.Body.String(), `"code":"CALLBACK_WORKLOADS_NOT_CONFIGURED"`) {
			t.Fatalf("empty list %v: %d %s", list, rr.Code, rr.Body)
		}
	}
	// secret unset (even with a list) -> 503 CALLBACK_NOT_CONFIGURED
	fa = newAttest()
	rr = callbackRequest(t, cbRouter(fa, "", []string{"wl-registry"}), cbBody(), nil)
	if rr.Code != http.StatusServiceUnavailable || fa.callbackCalls != 0 || !strings.Contains(rr.Body.String(), `"code":"CALLBACK_NOT_CONFIGURED"`) {
		t.Fatalf("secret unset: %d %s", rr.Code, rr.Body)
	}
	// a human principal is refused even when the header workload is listed; a bad signature is 401 before the allow-list
	fa = newAttest()
	h = cbRouter(fa, callbackSecret, []string{"wl-registry"})
	if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Set("X-Principal-Id", "human-1") }); rr.Code != http.StatusForbidden || fa.callbackCalls != 0 {
		t.Fatalf("human: %d", rr.Code)
	}
	if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Set("X-Registry-Signature", "00") }); rr.Code != http.StatusUnauthorized || fa.callbackCalls != 0 {
		t.Fatalf("bad signature: %d", rr.Code)
	}
}

// Q13: the allow-list is authentication, not containment. A listed workload's in-flight callback is STILL RECORDED
// while the share-filing certification switch is engaged; an unlisted one is refused regardless of the switch.
func TestRegistryCallback_AllowList_DoesNotChangeContainment(t *testing.T) {
	g := &scopedGuard{entity: "le-9", class: containment.ClassShareFilingCertification}
	fa := newAttest()
	h := containedRouter(fa, g, callbackSecret)
	if rr := callbackRequest(t, h, cbBody(), nil); rr.Code != http.StatusCreated || fa.callbackCalls != 1 {
		t.Fatalf("listed callback while contained: %d %s", rr.Code, rr.Body)
	}
	fa = newAttest()
	h = containedRouter(fa, g, callbackSecret)
	if rr := callbackRequest(t, h, cbBody(), func(r *http.Request, _ []byte) { r.Header.Set("X-Workload-Id", "wl-evil") }); rr.Code != http.StatusForbidden || fa.callbackCalls != 0 {
		t.Fatalf("unlisted while contained: %d", rr.Code)
	}
}
