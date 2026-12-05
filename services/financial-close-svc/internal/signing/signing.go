// Package signing is the key ring financial-close-svc signs evidence with: close evidence (the certified trial-balance
// hash and the reliance manifest) and ACC-16 financial snapshots. It is general-ledger-svc's internal/signing, over the
// raw evidence hash bytes this service has always signed.
//
// Evidence is signed with an asymmetric key: ECDSA P-256 over SHA-256 of the evidence hash, the signature stored as
// hex of its ASN.1 DER form. The private key is either a PEM file mounted from the secret store or a Cloud
// KMS key version (gcpkms://projects/.../cryptoKeyVersions/N; HSM-protected in production), whose private half never
// leaves KMS. Anyone holding the public key can verify a snapshot; the service cannot be asked to produce a signature
// it did not make.
//
// Rotation: one key is active for signing; every other configured key, and every verify-only public key, still
// verifies the snapshots it signed, by key id. Retiring a key moves it to the verify-only list; nothing already signed
// stops verifying.
//
// Legacy: evidence signed before this ring (HMAC-SHA256 under CLOSE_SIGNING_KEY) keeps verifying through verify-only
// HMAC keys. An HMAC key signs only when no asymmetric key is configured, and only with ENV=local.
package signing

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

)

// KMSClient is the slice of Cloud KMS the ring uses.
type KMSClient interface {
	PublicKey(ctx context.Context, name string) (pemKey, algorithm string, err error)
	AsymmetricSign(ctx context.Context, name string, digest []byte) ([]byte, error)
}

// key is one entry of the ring: something that verifies, and possibly signs.
type key interface {
	verify(hash []byte, signature string) bool
}

type signer interface {
	key
	sign(ctx context.Context, hash []byte) (string, error)
}

// ecKey verifies (and, with priv or kms, signs) ECDSA P-256.
type ecKey struct {
	pub     *ecdsa.PublicKey
	priv    *ecdsa.PrivateKey
	kms     KMSClient
	kmsName string
}

func digestOf(hash []byte) []byte {
	d := sha256.Sum256(hash)
	return d[:]
}

func (k *ecKey) verify(hash []byte, signature string) bool {
	sig, err := hex.DecodeString(signature)
	if err != nil {
		return false
	}
	return ecdsa.VerifyASN1(k.pub, digestOf(hash), sig)
}

func (k *ecKey) sign(ctx context.Context, hash []byte) (string, error) {
	digest := digestOf(hash)
	var sig []byte
	var err error
	if k.kms != nil {
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		sig, err = k.kms.AsymmetricSign(cctx, k.kmsName, digest) // KMS returns ASN.1 DER for EC keys
	} else if k.priv != nil {
		sig, err = ecdsa.SignASN1(randReader, k.priv, digest)
	} else {
		return "", errors.New("verify-only key")
	}
	if err != nil {
		return "", err
	}
	if !ecdsa.VerifyASN1(k.pub, digest, sig) { // never store a signature the public key does not accept
		return "", errors.New("the signature does not verify under the key's public half")
	}
	return hex.EncodeToString(sig), nil
}

// hmacKey is a legacy symmetric key (HMAC-SHA256 over the evidence hash bytes, hex), as signEvidence signed.
type hmacKey struct{ secret []byte }

func (k *hmacKey) verify(hash []byte, signature string) bool {
	m := hmac.New(sha256.New, k.secret)
	m.Write([]byte(hash))
	return hmac.Equal([]byte(hex.EncodeToString(m.Sum(nil))), []byte(signature))
}

func (k *hmacKey) sign(_ context.Context, hash []byte) (string, error) {
	m := hmac.New(sha256.New, k.secret)
	m.Write(hash)
	return hex.EncodeToString(m.Sum(nil)), nil
}

// Ring signs evidence with its active key and verifies with any key it holds.
type Ring struct {
	activeKid string
	active    signer
	keys      map[string]key
	alg       string
	revoked   map[string]bool
}

// Sign signs an evidence hash with the active key and returns the signature and its key id. A failure (KMS
// unreachable) is an error, never unsigned evidence.
func (r *Ring) Sign(ctx context.Context, hash []byte) (string, string, error) {
	sig, err := r.active.sign(ctx, hash)
	if err != nil {
		return "", "", fmt.Errorf("signing key %s: %w", r.activeKid, err)
	}
	return sig, r.activeKid, nil
}

// Verify reports whether signature is keyID's signature of hash; keyKnown is false for a key the ring does not hold.
// Any key of the ring, active or retired, verifies what it signed.
func (r *Ring) Verify(hash []byte, signature, keyID string) (valid, keyKnown bool) {
	k, ok := r.keys[keyID]
	if !ok {
		return false, false
	}
	if r.revoked[keyID] {
		return false, true // a revoked key's signatures are not trusted, whatever they say
	}
	return k.verify(hash, signature), true
}

// Revoked reports whether keyID has been revoked: what it signed no longer verifies, and it never signs.
func (r *Ring) Revoked(keyID string) bool { return r.revoked[keyID] }

// ActiveKid is the key id new evidence is signed with.
func (r *Ring) ActiveKid() string { return r.activeKid }

// Algorithm is the active key's algorithm: ES256, or HS256 for a local-only HMAC key.
func (r *Ring) Algorithm() string { return r.alg }

// Kids lists every key id that verifies, sorted.
func (r *Ring) Kids() []string {
	out := make([]string, 0, len(r.keys))
	for k := range r.keys {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Spec is one configured key: kid=source.
type Spec struct{ Kid, Source string }

// ParseSpecs reads "kid=source,kid=source".
func ParseSpecs(s string) ([]Spec, error) {
	var out []Spec
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kid, src, ok := strings.Cut(part, "=")
		kid, src = strings.TrimSpace(kid), strings.TrimSpace(src)
		if !ok || kid == "" || src == "" {
			return nil, fmt.Errorf("signing key %q: want kid=source", part)
		}
		if seen[kid] {
			return nil, fmt.Errorf("signing key id %q appears twice", kid)
		}
		seen[kid] = true
		out = append(out, Spec{Kid: kid, Source: src})
	}
	return out, nil
}

// Options are the ring's inputs.
type Options struct {
	// Signing: private keys, a PEM file path (EC P-256, PKCS#8 or SEC 1) or gcpkms://<key version name>.
	Signing   []Spec
	ActiveKid string // default: the first signing key
	// VerifyOnly: public-key PEM files of retired keys.
	VerifyOnly []Spec
	// LegacyHMAC: retired HMAC secrets by key id (verify only, unless LocalHMACSigning and no Signing key).
	LegacyHMAC map[string][]byte
	// LocalHMACSigning lets the HMAC key LocalHMACKid sign when no asymmetric key is configured (ENV=local only).
	LocalHMACSigning bool
	LocalHMACKid     string
	KMS              KMSClient
	// Revoked: key ids that are compromised or withdrawn. Their signatures no longer verify, and a revoked key
	// cannot be the active signer (Load refuses). A revoked key id need not still be configured.
	Revoked []string
}

// ErrNoSigningKey: nothing in the configuration can sign; signing is refused until a key is configured.
var ErrNoSigningKey = errors.New("no evidence signing key is configured")

// Load builds the ring.
func Load(ctx context.Context, o Options) (*Ring, error) {
	r := &Ring{keys: map[string]key{}, revoked: map[string]bool{}}
	for _, kid := range o.Revoked {
		if kid = strings.TrimSpace(kid); kid != "" {
			r.revoked[kid] = true
		}
	}
	add := func(kid string, k key) error {
		if _, dup := r.keys[kid]; dup {
			return fmt.Errorf("signing key id %q is configured twice", kid)
		}
		r.keys[kid] = k
		return nil
	}
	var signers []string
	for _, sp := range o.Signing {
		k, err := loadSigner(ctx, sp, o.KMS)
		if err != nil {
			return nil, err
		}
		if err := add(sp.Kid, k); err != nil {
			return nil, err
		}
		signers = append(signers, sp.Kid)
	}
	for _, v := range o.VerifyOnly {
		b, err := os.ReadFile(v.Source)
		if err != nil {
			return nil, fmt.Errorf("verify-only key %q: %w", v.Kid, err)
		}
		pub, err := parseECPublic(b)
		if err != nil {
			return nil, fmt.Errorf("verify-only key %q: %w", v.Kid, err)
		}
		if err := add(v.Kid, &ecKey{pub: pub}); err != nil {
			return nil, err
		}
	}
	for kid, secret := range o.LegacyHMAC {
		if len(secret) < 32 {
			return nil, fmt.Errorf("HMAC key %q must be at least 32 bytes", kid)
		}
		if err := add(kid, &hmacKey{secret: secret}); err != nil {
			return nil, err
		}
	}

	if len(signers) > 0 && o.ActiveKid == "" {
		// the default signer is the first signing key that is not revoked
		for _, kid := range signers {
			if !r.revoked[kid] {
				o.ActiveKid = kid
				break
			}
		}
	}
	if o.ActiveKid != "" && r.revoked[o.ActiveKid] {
		return nil, fmt.Errorf("active signing key %q is revoked", o.ActiveKid)
	}
	if o.LocalHMACSigning && len(signers) == 0 && r.revoked[o.LocalHMACKid] {
		return nil, fmt.Errorf("local HMAC key %q is revoked", o.LocalHMACKid)
	}
	switch {
	case len(signers) > 0 && o.ActiveKid == "":
		return nil, errors.New("every configured signing key is revoked")
	case len(signers) > 0:
		r.activeKid = signers[0]
		if o.ActiveKid != "" {
			r.activeKid = o.ActiveKid
		}
		s, ok := r.keys[r.activeKid].(signer)
		if !ok {
			return nil, fmt.Errorf("active signing key %q is not a configured signing key", r.activeKid)
		}
		if _, isHMAC := s.(*hmacKey); isHMAC {
			return nil, fmt.Errorf("active signing key %q is an HMAC key; with asymmetric keys configured, HMAC keys only verify", r.activeKid)
		}
		r.active, r.alg = s, "ES256"
	case o.LocalHMACSigning && o.LocalHMACKid != "":
		s, ok := r.keys[o.LocalHMACKid].(signer)
		if !ok {
			return nil, fmt.Errorf("local HMAC key %q is not configured", o.LocalHMACKid)
		}
		r.activeKid, r.active, r.alg = o.LocalHMACKid, s, "HS256"
	default:
		return r, ErrNoSigningKey // the ring still verifies; signing refuses
	}
	return r, nil
}

func loadSigner(ctx context.Context, sp Spec, kms KMSClient) (*ecKey, error) {
	if name, ok := strings.CutPrefix(sp.Source, "gcpkms://"); ok {
		if kms == nil {
			return nil, fmt.Errorf("key %q: a gcpkms source needs a KMS client", sp.Kid)
		}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		pemKey, alg, err := kms.PublicKey(cctx, name)
		if err != nil {
			return nil, fmt.Errorf("key %q: KMS public key: %w", sp.Kid, err)
		}
		if alg != "EC_SIGN_P256_SHA256" {
			return nil, fmt.Errorf("key %q: KMS algorithm %s; evidence is signed with EC_SIGN_P256_SHA256", sp.Kid, alg)
		}
		pub, err := parseECPublic([]byte(pemKey))
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", sp.Kid, err)
		}
		return &ecKey{pub: pub, kms: kms, kmsName: name}, nil
	}
	b, err := os.ReadFile(sp.Source)
	if err != nil {
		return nil, fmt.Errorf("key %q: %w", sp.Kid, err)
	}
	priv, err := parseECPrivate(b)
	if err != nil {
		return nil, fmt.Errorf("key %q: %w", sp.Kid, err)
	}
	return &ecKey{pub: &priv.PublicKey, priv: priv}, nil
}

func parseECPrivate(b []byte) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("not a PEM private key")
	}
	var k any
	var err error
	if blk.Type == "EC PRIVATE KEY" {
		k, err = x509.ParseECPrivateKey(blk.Bytes)
	} else {
		k, err = x509.ParsePKCS8PrivateKey(blk.Bytes)
	}
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("evidence signing keys are EC P-256")
	}
	return ec, nil
}

func parseECPublic(b []byte) (*ecdsa.PublicKey, error) {
	blk, _ := pem.Decode(b)
	if blk == nil {
		return nil, errors.New("not a PEM public key")
	}
	k, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PublicKey)
	if !ok || ec.Curve != elliptic.P256() {
		return nil, errors.New("evidence signing keys are EC P-256")
	}
	return ec, nil
}

// PublicKeyPEM returns the PEM public key of kid, for publishing to verifiers ("" for an HMAC or unknown key).
func (r *Ring) PublicKeyPEM(kid string) string {
	k, ok := r.keys[kid].(*ecKey)
	if !ok {
		return ""
	}
	der, err := x509.MarshalPKIXPublicKey(k.pub)
	if err != nil {
		return ""
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

var _ crypto.PublicKey = (*ecdsa.PublicKey)(nil)

// randReader is the entropy for file-key signatures.
var randReader = rand.Reader
