package handler

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	"zoiko.io/corporate-actions-svc/internal/callbackauth"
)

func authRouter(fa *fakeAttest, v bool, nonces CallbackNonceStore) http.Handler {
	base := New(newStubStore(), &recordingAuthz{}, &stubEvidenceReq{}, &stubResolutions{}, zap.NewNop()).WithContainmentGuard(allowGuard{})
	r := chi.NewRouter()
	secret := ""
	if v {
		secret = callbackSecret
	}
	RegisterRegisterEvidenceRoutes(r, NewRegisterEvidenceHandler(NewShareRegister(base, &fakeShares{}), fa).WithCallbackAuth(testVerifier(secret), nonces).WithCallbackWorkloads([]string{"wl-registry"}))
	return r
}

func TestRegistryCallbackAuth_Refusals(t *testing.T) {
	ts := testNow.Unix()
	cases := []struct {
		name   string
		tweak  func(*cbSign)
		post   func(*http.Request, []byte)
		status int
		code   string
	}{
		{"missing signature", nil, func(r *http.Request, _ []byte) { r.Header.Del(callbackauth.HeaderSignature) }, 401, "CALLBACK_SIGNATURE_MISSING"},
		{"missing nonce", nil, func(r *http.Request, _ []byte) { r.Header.Del(callbackauth.HeaderNonce) }, 401, "CALLBACK_SIGNATURE_MISSING"},
		{"missing key id", nil, func(r *http.Request, _ []byte) { r.Header.Del(callbackauth.HeaderKeyID) }, 401, "CALLBACK_SIGNATURE_MISSING"},
		{"invalid signature", nil, func(r *http.Request, _ []byte) { r.Header.Set(callbackauth.HeaderSignature, strings.Repeat("0", 64)) }, 401, "CALLBACK_SIGNATURE_INVALID"},
		{"signature not hex", nil, func(r *http.Request, _ []byte) { r.Header.Set(callbackauth.HeaderSignature, "zz") }, 401, "CALLBACK_SIGNATURE_INVALID"},
		{"wrong secret", func(c *cbSign) { c.Secret = "some-other-secret-that-is-long-enough-0000" }, nil, 401, "CALLBACK_SIGNATURE_INVALID"},
		{"header changed after signing (nonce)", nil, func(r *http.Request, _ []byte) { r.Header.Set(callbackauth.HeaderNonce, "another-nonce-0123456789") }, 401, "CALLBACK_SIGNATURE_INVALID"},
		{"path not the signed path", func(c *cbSign) { c.Path = "/v1/registry-callbacks/other" }, nil, 401, "CALLBACK_SIGNATURE_INVALID"},
		{"short nonce", func(c *cbSign) { c.Nonce = "short" }, nil, 401, "CALLBACK_SIGNATURE_INVALID"},
		{"unknown key id", func(c *cbSign) { c.KeyID = "k-nobody" }, nil, 401, "CALLBACK_KEY_UNKNOWN"},
		{"retired key id", func(c *cbSign) { c.KeyID, c.Secret = testRetiredKeyID, callbackSecret2 }, nil, 401, "CALLBACK_KEY_RETIRED"},
		{"wrong audience", func(c *cbSign) { c.Audience = "aud-someone-else" }, nil, 401, "CALLBACK_AUDIENCE_MISMATCH"},
		{"stale timestamp", func(c *cbSign) { c.TS = ts - 301 }, nil, 401, "CALLBACK_TIMESTAMP_STALE"},
		{"future timestamp", func(c *cbSign) { c.TS = ts + 301 }, nil, 401, "CALLBACK_TIMESTAMP_FUTURE"},
		{"timestamp not a number", nil, func(r *http.Request, _ []byte) { r.Header.Set(callbackauth.HeaderTimestamp, "yesterday") }, 401, "CALLBACK_SIGNATURE_INVALID"},
		{"signed tenant is not the acting tenant", func(c *cbSign) { c.Tenant = "tenant-other" }, nil, 403, "CALLBACK_TENANT_MISMATCH"},
		{"acting tenant is not the signed tenant", nil, func(r *http.Request, _ []byte) { r.Header.Set("X-Tenant-Id", "tenant-other") }, 403, "CALLBACK_TENANT_MISMATCH"},
	}
	for _, c := range cases {
		fa := newAttest()
		h := authRouter(fa, true, newFakeNonces())
		rr := signedRequest(t, h, cbBody(), c.tweak, c.post)
		if rr.Code != c.status || !strings.Contains(rr.Body.String(), `"code":"`+c.code+`"`) || fa.callbackCalls != 0 {
			t.Errorf("%s: got %d %s calls=%d, want %d %s", c.name, rr.Code, rr.Body, fa.callbackCalls, c.status, c.code)
		}
	}
	// Window edges are accepted.
	for _, d := range []int64{-300, 0, 300} {
		fa := newAttest()
		if rr := signedRequest(t, authRouter(fa, true, newFakeNonces()), cbBody(), func(c *cbSign) { c.TS = ts + d }, nil); rr.Code != http.StatusCreated {
			t.Errorf("skew %d: %d %s", d, rr.Code, rr.Body)
		}
	}
	// Tampering with the body after signing is caught (the digest is signed).
	fa := newAttest()
	rr := callbackRequest(t, authRouter(fa, true, newFakeNonces()), cbBody(), func(r *http.Request, raw []byte) {
		r.Body = httpBody(strings.Replace(string(raw), "cb-1", "cb-2", 1))
		r.ContentLength = int64(len(raw))
	})
	if rr.Code != http.StatusUnauthorized || fa.callbackCalls != 0 {
		t.Errorf("tampered body: %d %s", rr.Code, rr.Body)
	}
}

func TestRegistryCallbackAuth_RotationAndSuccess(t *testing.T) {
	// Two active keys both work (rotation); each is bound to its own secret.
	for _, k := range []struct{ id, secret string }{{testKeyID, callbackSecret}, {testKeyID2, callbackSecret2}} {
		fa := newAttest()
		rr := signedRequest(t, authRouter(fa, true, newFakeNonces()), cbBody(), func(c *cbSign) { c.KeyID, c.Secret = k.id, k.secret }, nil)
		if rr.Code != http.StatusCreated || fa.callbackCalls != 1 {
			t.Errorf("key %s: %d %s", k.id, rr.Code, rr.Body)
		}
	}
	// key 2's id with key 1's secret does not verify.
	if rr := signedRequest(t, authRouter(newAttest(), true, newFakeNonces()), cbBody(), func(c *cbSign) { c.KeyID = testKeyID2 }, nil); rr.Code != http.StatusUnauthorized {
		t.Errorf("key id / secret crossed: %d", rr.Code)
	}
}

func TestRegistryCallbackAuth_NonceIsSingleUse(t *testing.T) {
	fa := newAttest()
	h := authRouter(fa, true, newFakeNonces())
	first := signedRequest(t, h, cbBody(), func(c *cbSign) { c.Nonce = "nonce-replay-0000000001" }, nil)
	if first.Code != http.StatusCreated {
		t.Fatalf("first: %d %s", first.Code, first.Body)
	}
	again := signedRequest(t, h, cbBody(), func(c *cbSign) { c.Nonce = "nonce-replay-0000000001" }, nil)
	if again.Code != http.StatusConflict || !strings.Contains(again.Body.String(), `"code":"CALLBACK_NONCE_REPLAYED"`) || fa.callbackCalls != 1 {
		t.Fatalf("replay: %d %s calls=%d", again.Code, again.Body, fa.callbackCalls)
	}
	// A nonce is per key: the same nonce under the other key is a different triple.
	if rr := signedRequest(t, h, cbBody(), func(c *cbSign) { c.Nonce, c.KeyID, c.Secret = "nonce-replay-0000000001", testKeyID2, callbackSecret2 }, nil); rr.Code != http.StatusCreated {
		t.Fatalf("same nonce under another key: %d %s", rr.Code, rr.Body)
	}
	// A refused callback must not burn its nonce (bad body, unlisted workload, human principal).
	nonces := newFakeNonces()
	h = authRouter(newAttest(), true, nonces)
	signedRequest(t, h, cbBody(), func(c *cbSign) { c.Nonce = "nonce-burn-00000000001" }, func(r *http.Request, _ []byte) { r.Header.Set("X-Workload-Id", "wl-evil") })
	signedRequest(t, h, cbBody(), func(c *cbSign) { c.Nonce = "nonce-burn-00000000001"; c.Audience = "aud-wrong" }, nil)
	if rr := signedRequest(t, h, cbBody(), func(c *cbSign) { c.Nonce = "nonce-burn-00000000001" }, nil); rr.Code != http.StatusCreated {
		t.Fatalf("a refused callback burned the nonce: %d %s", rr.Code, rr.Body)
	}
	// A failing nonce store fails closed.
	nonces = newFakeNonces()
	nonces.err = errors.New("db down")
	fa = newAttest()
	if rr := callbackRequest(t, authRouter(fa, true, nonces), cbBody(), nil); rr.Code < 500 || fa.callbackCalls != 0 {
		t.Fatalf("nonce store error: %d", rr.Code)
	}
}

func TestRegistryCallbackAuth_FailClosedWhenAnythingUnset(t *testing.T) {
	// no verifier, or no nonce store -> 503 CALLBACK_NOT_CONFIGURED even for a perfectly signed callback.
	fa := newAttest()
	for name, h := range map[string]http.Handler{"no keyring": authRouter(fa, false, newFakeNonces()), "no nonce store": authRouter(fa, true, nil)} {
		rr := callbackRequest(t, h, cbBody(), nil)
		if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), `"code":"CALLBACK_NOT_CONFIGURED"`) || fa.callbackCalls != 0 {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body)
		}
	}
	// keys but no audience, and an audience but only retired keys: not configured.
	for name, mk := range map[string]func() (*callbackauth.Verifier, error){
		"no audience":     func() (*callbackauth.Verifier, error) { return callbackauth.New([]callbackauth.Key{{ID: "a", Secret: []byte(callbackSecret)}}, nil, "", 0, 0) },
		"only retired":    func() (*callbackauth.Verifier, error) { return callbackauth.New([]callbackauth.Key{{ID: "a", Secret: []byte(callbackSecret)}}, []string{"a"}, "aud", 0, 0) },
		"no keys at all":  func() (*callbackauth.Verifier, error) { return callbackauth.New(nil, nil, "aud", 0, 0) },
	} {
		v, err := mk()
		if err != nil || v.Configured() {
			t.Errorf("%s: configured=%v err=%v", name, v != nil && v.Configured(), err)
		}
	}
}

func TestCallbackAuth_PolicyValidation(t *testing.T) {
	k := []callbackauth.Key{{ID: "a", Secret: []byte(callbackSecret)}}
	if _, err := callbackauth.New(k, nil, "aud", 10*time.Minute, 15*time.Minute); err == nil {
		t.Error("nonce ttl below twice the skew must be refused")
	}
	if _, err := callbackauth.New(k, nil, "aud", 2*time.Hour, 6*time.Hour); err == nil {
		t.Error("skew above one hour must be refused")
	}
	if _, err := callbackauth.New([]callbackauth.Key{{ID: "a", Secret: []byte("short")}}, nil, "aud", 0, 0); err == nil {
		t.Error("a short secret must be refused")
	}
	if _, err := callbackauth.ParseKeyring("a=" + callbackSecret + ",a=" + callbackSecret2); err == nil {
		t.Error("duplicate key id must be refused")
	}
	if _, err := callbackauth.ParseKeyring("a=" + callbackSecret + ","); err == nil {
		t.Error("empty entry must be refused")
	}
	if ks, err := callbackauth.ParseKeyring("a=" + callbackSecret + ", b=" + callbackSecret2); err != nil || len(ks) != 2 {
		t.Errorf("valid keyring: %v %v", ks, err)
	}
}
