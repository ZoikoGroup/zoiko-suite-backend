// Package callbackauth authenticates registry callbacks (directive ZS-LEG-DEC-055 S2).
//
// A callback carries an HMAC-SHA256 signature, made under a keyring key named by key id, over a canonical string of
// the method, path, tenant id, audience, timestamp, nonce, key id and the SHA-256 digest of the body. Verifying it gives
// a cryptographic caller identity (possession of a keyring key), an audience binding, a timestamp window, a nonce for
// single use (the caller of Verify must consume it, see Result) and a tenant binding. Nothing here has a default key,
// audience or secret: an unconfigured Verifier is not Configured and the handler refuses every callback (fail closed).
package callbackauth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Headers carried by a signed callback.
const (
	HeaderKeyID     = "X-Registry-Key-Id"
	HeaderTimestamp = "X-Registry-Timestamp" // unix seconds
	HeaderNonce     = "X-Registry-Nonce"
	HeaderAudience  = "X-Registry-Audience"
	HeaderTenant    = "X-Registry-Tenant" // the tenant the callback acts on, as signed by the registry
	HeaderSignature = "X-Registry-Signature"
)

// Stable codes for refusals. CodeNotConfigured is a 503, the rest are refusals of the caller.
const (
	CodeNotConfigured     = "CALLBACK_NOT_CONFIGURED"
	CodeSignatureMissing  = "CALLBACK_SIGNATURE_MISSING"
	CodeSignatureInvalid  = "CALLBACK_SIGNATURE_INVALID"
	CodeKeyUnknown        = "CALLBACK_KEY_UNKNOWN"
	CodeKeyRetired        = "CALLBACK_KEY_RETIRED"
	CodeAudienceMismatch  = "CALLBACK_AUDIENCE_MISMATCH"
	CodeTimestampStale    = "CALLBACK_TIMESTAMP_STALE"
	CodeTimestampFuture   = "CALLBACK_TIMESTAMP_FUTURE"
	CodeNonceReplayed     = "CALLBACK_NONCE_REPLAYED"
	CodeTenantMismatch    = "CALLBACK_TENANT_MISMATCH"
	canonicalVersion      = "zoiko-registry-callback-v1"
	DefaultMaxSkew        = 5 * time.Minute
	DefaultNonceTTL       = 15 * time.Minute
	MinSecretBytes        = 32
	maxSkewCeiling        = time.Hour
	nonceMin, nonceMax    = 16, 128
)

var (
	keyIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)
	nonceRe = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)
)

// Key is one keyring entry.
type Key struct {
	ID     string
	Secret []byte
}

// Refusal is a refused callback: HTTP status, stable code and a message that never contains key material.
type Refusal struct {
	Status int
	Code   string
	Msg    string
}

func refuse(status int, code, msg string) *Refusal { return &Refusal{status, code, msg} }

// Result of a verified callback. The caller MUST consume (KeyID, Nonce) once, until ExpiresAt, and refuse a repeat.
type Result struct {
	KeyID     string
	Nonce     string
	ExpiresAt time.Time
}

// Verifier holds the keyring and policy. The zero value is not configured.
type Verifier struct {
	active   map[string]Key
	retired  map[string]bool
	audience string
	maxSkew  time.Duration
	nonceTTL time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// New builds a Verifier. keys are the active keys; retiredIDs are key ids that are refused outright (a retired id that
// also appears in keys is retired). maxSkew and nonceTTL of zero take the defaults. nonceTTL must be at least twice
// maxSkew, otherwise a nonce could expire while its timestamp is still acceptable and be replayed.
func New(keys []Key, retiredIDs []string, audience string, maxSkew, nonceTTL time.Duration) (*Verifier, error) {
	if maxSkew == 0 {
		maxSkew = DefaultMaxSkew
	}
	if nonceTTL == 0 {
		nonceTTL = DefaultNonceTTL
	}
	if maxSkew < 0 || maxSkew > maxSkewCeiling {
		return nil, fmt.Errorf("timestamp skew must be between 0 and %s", maxSkewCeiling)
	}
	if nonceTTL < 2*maxSkew {
		return nil, fmt.Errorf("nonce ttl %s must be at least twice the timestamp skew %s", nonceTTL, maxSkew)
	}
	v := &Verifier{active: map[string]Key{}, retired: map[string]bool{}, audience: strings.TrimSpace(audience), maxSkew: maxSkew, nonceTTL: nonceTTL}
	for _, id := range retiredIDs {
		v.retired[strings.TrimSpace(id)] = true
	}
	for _, k := range keys {
		if !keyIDRe.MatchString(k.ID) {
			return nil, fmt.Errorf("invalid key id %q", k.ID)
		}
		if len(k.Secret) < MinSecretBytes {
			return nil, fmt.Errorf("key %q: secret must be at least %d bytes", k.ID, MinSecretBytes)
		}
		if _, dup := v.active[k.ID]; dup {
			return nil, fmt.Errorf("duplicate key id %q", k.ID)
		}
		if !v.retired[k.ID] {
			v.active[k.ID] = k
		}
	}
	return v, nil
}

// Configured is true only with an audience and at least one active key.
func (v *Verifier) Configured() bool {
	return v != nil && v.audience != "" && len(v.active) > 0
}

// NonceTTL is how long a consumed nonce must be remembered.
func (v *Verifier) NonceTTL() time.Duration { return v.nonceTTL }

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Canonical is the string that is signed. Fields are newline separated; none of them can contain a newline (header
// values cannot, the path is URL-decoded form without one is rejected by the router).
func Canonical(method, path, tenant, audience, timestamp, nonce, keyID string, body []byte) string {
	sum := sha256.Sum256(body)
	return strings.Join([]string{canonicalVersion, strings.ToUpper(method), path, tenant, audience, timestamp, nonce, keyID, hex.EncodeToString(sum[:])}, "\n")
}

// Sign returns the hex HMAC-SHA256 of canonical under secret. Callers (the registry, and tests) use it.
func Sign(secret []byte, canonical string) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(canonical))
	return hex.EncodeToString(m.Sum(nil))
}

// Verify checks a callback. tenant is the tenant the callback acts on (the verified X-Tenant-Id). Checks run in this
// order, and everything after the signature is judged on signed values only: configuration, headers present, key id
// known and active, signature, audience, timestamp window, tenant binding.
func (v *Verifier) Verify(r *http.Request, tenant string, body []byte) (*Result, *Refusal) {
	if !v.Configured() {
		return nil, refuse(http.StatusServiceUnavailable, CodeNotConfigured, "registry callbacks are not configured")
	}
	keyID := strings.TrimSpace(r.Header.Get(HeaderKeyID))
	ts := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
	nonce := strings.TrimSpace(r.Header.Get(HeaderNonce))
	aud := strings.TrimSpace(r.Header.Get(HeaderAudience))
	signedTenant := strings.TrimSpace(r.Header.Get(HeaderTenant))
	sigHex := strings.TrimPrefix(strings.TrimSpace(r.Header.Get(HeaderSignature)), "sha256=")
	if keyID == "" || ts == "" || nonce == "" || aud == "" || signedTenant == "" || sigHex == "" {
		return nil, refuse(http.StatusUnauthorized, CodeSignatureMissing, "the callback is not signed: key id, timestamp, nonce, audience, tenant and signature headers are all required")
	}
	if v.retired[keyID] {
		return nil, refuse(http.StatusUnauthorized, CodeKeyRetired, "the signing key has been retired")
	}
	key, ok := v.active[keyID]
	if !ok {
		return nil, refuse(http.StatusUnauthorized, CodeKeyUnknown, "the signing key id is not known")
	}
	got, err := hex.DecodeString(sigHex)
	if err != nil || len(nonce) < nonceMin || len(nonce) > nonceMax || !nonceRe.MatchString(nonce) {
		return nil, refuse(http.StatusUnauthorized, CodeSignatureInvalid, "the callback signature does not verify")
	}
	want := Sign(key.Secret, Canonical(r.Method, r.URL.Path, signedTenant, aud, ts, nonce, keyID, body))
	wantRaw, _ := hex.DecodeString(want)
	if !hmac.Equal(got, wantRaw) {
		return nil, refuse(http.StatusUnauthorized, CodeSignatureInvalid, "the callback signature does not verify")
	}
	// Authentic from here on: the remaining checks are on signed values.
	if subtle.ConstantTimeCompare([]byte(aud), []byte(v.audience)) != 1 {
		return nil, refuse(http.StatusUnauthorized, CodeAudienceMismatch, "the callback is signed for a different audience")
	}
	secs, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return nil, refuse(http.StatusUnauthorized, CodeSignatureInvalid, "the callback timestamp is not unix seconds")
	}
	now := v.now()
	sent := time.Unix(secs, 0)
	switch {
	case now.Sub(sent) > v.maxSkew:
		return nil, refuse(http.StatusUnauthorized, CodeTimestampStale, "the callback timestamp is outside the accepted window (too old)")
	case sent.Sub(now) > v.maxSkew:
		return nil, refuse(http.StatusUnauthorized, CodeTimestampFuture, "the callback timestamp is outside the accepted window (in the future)")
	}
	if tenant == "" || subtle.ConstantTimeCompare([]byte(signedTenant), []byte(tenant)) != 1 {
		return nil, refuse(http.StatusForbidden, CodeTenantMismatch, "the signed tenant is not the tenant this callback acts on")
	}
	return &Result{KeyID: keyID, Nonce: nonce, ExpiresAt: now.Add(v.nonceTTL)}, nil
}

// ParseKeyring parses "id=secret,id2=secret2" (split on the first "="; secrets cannot contain commas). Empty input is
// an empty keyring. An empty token, bad id, short secret or duplicate id is an error, so a typo cannot silently drop a key.
func ParseKeyring(raw string) ([]Key, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var out []Key
	seen := map[string]bool{}
	for _, tok := range strings.Split(raw, ",") {
		tok = strings.TrimSpace(tok)
		id, secret, ok := strings.Cut(tok, "=")
		id = strings.TrimSpace(id)
		if !ok || id == "" || secret == "" {
			return nil, fmt.Errorf("each key must be written id=secret (check for an empty entry)")
		}
		if !keyIDRe.MatchString(id) {
			return nil, fmt.Errorf("invalid key id %q (use 1-64 of A-Z a-z 0-9 . _ -)", id)
		}
		if len(secret) < MinSecretBytes {
			return nil, fmt.Errorf("key %q: secret must be at least %d bytes", id, MinSecretBytes)
		}
		if seen[id] {
			return nil, fmt.Errorf("duplicate key id %q", id)
		}
		seen[id] = true
		out = append(out, Key{ID: id, Secret: []byte(secret)})
	}
	return out, nil
}
