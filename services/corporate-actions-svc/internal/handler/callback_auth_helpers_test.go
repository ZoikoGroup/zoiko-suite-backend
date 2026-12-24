package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"zoiko.io/corporate-actions-svc/internal/callbackauth"
	"zoiko.io/corporate-actions-svc/internal/middleware"
)

// Test keys are generated for the tests only; they are not real credentials.
const (
	callbackSecret   = "test-only-callback-secret-0123456789abcdef"
	callbackSecret2  = "test-only-second-callback-secret-fedcba9876"
	testKeyID        = "k-test-1"
	testKeyID2       = "k-test-2"
	testRetiredKeyID = "k-test-retired"
	testAudience     = "aud-test-registry-callbacks"
	testTenant       = "tenant-test-01"
	cbPath           = "/v1/registry-callbacks/share-filings"
)

var testNow = time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)

// testVerifier builds the callback verifier for the router helpers. secret "" means callbacks are not configured.
func testVerifier(secret string) *callbackauth.Verifier {
	if secret == "" {
		return nil
	}
	v, err := callbackauth.New([]callbackauth.Key{{ID: testKeyID, Secret: []byte(secret)}, {ID: testKeyID2, Secret: []byte(callbackSecret2)}, {ID: testRetiredKeyID, Secret: []byte(callbackSecret2)}},
		[]string{testRetiredKeyID}, testAudience, 5*time.Minute, 15*time.Minute)
	if err != nil {
		panic(err)
	}
	v.Now = func() time.Time { return testNow }
	return v
}

// fakeNonces is an in-memory single-use nonce store (the PostgreSQL one is tested in the store package).
type fakeNonces struct {
	mu   sync.Mutex
	seen map[string]bool
	err  error
}

func newFakeNonces() *fakeNonces { return &fakeNonces{seen: map[string]bool{}} }

func (f *fakeNonces) ConsumeCallbackNonce(_ context.Context, keyID, nonce string, _, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return false, f.err
	}
	k := keyID + "/" + nonce
	if f.seen[k] {
		return false, nil
	}
	f.seen[k] = true
	return true, nil
}

// cbSign is what a registry signs. A zero field takes the valid default, so a test names only what it breaks.
type cbSign struct {
	KeyID, Secret, Audience, Tenant, Nonce, Path string
	TS                                           int64
}

var nonceCounter int64

func (c cbSign) fill() cbSign {
	if c.KeyID == "" {
		c.KeyID = testKeyID
	}
	if c.Secret == "" {
		c.Secret = callbackSecret
	}
	if c.Audience == "" {
		c.Audience = testAudience
	}
	if c.Tenant == "" {
		c.Tenant = testTenant
	}
	if c.Nonce == "" {
		c.Nonce = fmt.Sprintf("nonce-%016d", atomic.AddInt64(&nonceCounter, 1))
	}
	if c.Path == "" {
		c.Path = cbPath
	}
	if c.TS == 0 {
		c.TS = testNow.Unix()
	}
	return c
}

func signatureFor(c cbSign, r *http.Request, body []byte) string {
	c = c.fill()
	return callbackauth.Sign([]byte(c.Secret), callbackauth.Canonical(r.Method, c.Path, c.Tenant, c.Audience, strconv.FormatInt(c.TS, 10), c.Nonce, c.KeyID, body))
}

// signedRequest sends a callback signed per sign (after tweak) and then applies post to the request.
func signedRequest(t *testing.T, h http.Handler, body map[string]interface{}, tweak func(*cbSign), post func(*http.Request, []byte)) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	var c cbSign
	if tweak != nil {
		tweak(&c)
	}
	c = c.fill()
	req := httptest.NewRequest("POST", cbPath, bytes.NewReader(raw))
	req.Header.Set("X-Tenant-Id", testTenant)
	req.Header.Set("X-Workload-Id", "wl-registry")
	req.Header.Set(callbackauth.HeaderKeyID, c.KeyID)
	req.Header.Set(callbackauth.HeaderTimestamp, strconv.FormatInt(c.TS, 10))
	req.Header.Set(callbackauth.HeaderNonce, c.Nonce)
	req.Header.Set(callbackauth.HeaderAudience, c.Audience)
	req.Header.Set(callbackauth.HeaderTenant, c.Tenant)
	req.Header.Set(callbackauth.HeaderSignature, signatureFor(c, req, raw))
	if post != nil {
		post(req, raw)
	}
	// The tenant middleware does this in production; the router helpers here do not mount it.
	req = req.WithContext(middleware.WithTenant(req.Context(), req.Header.Get("X-Tenant-Id")))
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// callbackRequest sends a correctly signed callback (fresh nonce each call), then lets mutate change the request.
func callbackRequest(t *testing.T, h http.Handler, body map[string]interface{}, mutate func(*http.Request, []byte)) *httptest.ResponseRecorder {
	t.Helper()
	return signedRequest(t, h, body, nil, mutate)
}

func httpBody(s string) *readCloser { return &readCloser{bytes.NewReader([]byte(s))} }

type readCloser struct{ *bytes.Reader }

func (readCloser) Close() error { return nil }
