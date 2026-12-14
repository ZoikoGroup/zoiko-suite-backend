package signing

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func writeKey(t *testing.T, dir, name string) (privPath, pubPath string, priv *ecdsa.PrivateKey) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(priv)
	privPath = filepath.Join(dir, name+".pem")
	_ = os.WriteFile(privPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	pubDER, _ := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	pubPath = filepath.Join(dir, name+".pub.pem")
	_ = os.WriteFile(pubPath, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}), 0o600)
	return privPath, pubPath, priv
}

func TestRingSignsWithTheActiveKeyAndVerifiesEveryKey(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	k1, _, _ := writeKey(t, dir, "k1")
	k2, _, _ := writeKey(t, dir, "k2")

	old, err := Load(ctx, Options{Signing: []Spec{{"k1", k1}}})
	if err != nil {
		t.Fatal(err)
	}
	sig1, kid1, err := old.Sign(ctx, []byte("hash-a"))
	if err != nil || kid1 != "k1" || old.Algorithm() != "ES256" {
		t.Fatalf("%q %q %v", sig1, kid1, err)
	}

	// rotation: k2 signs, k1 still verifies what it signed
	ring, err := Load(ctx, Options{Signing: []Spec{{"k1", k1}, {"k2", k2}}, ActiveKid: "k2"})
	if err != nil {
		t.Fatal(err)
	}
	sig2, kid2, err := ring.Sign(ctx, []byte("hash-b"))
	if err != nil || kid2 != "k2" {
		t.Fatal(kid2, err)
	}
	if ok, known := ring.Verify([]byte("hash-a"), sig1, "k1"); !ok || !known {
		t.Fatal("a rotated-out key still verifies")
	}
	if ok, _ := ring.Verify([]byte("hash-b"), sig2, "k2"); !ok {
		t.Fatal("the active key verifies")
	}
	if ok, known := ring.Verify([]byte("hash-a"), sig1, "k2"); ok || !known {
		t.Fatal("a signature does not verify under another key")
	}
	if ok, _ := ring.Verify([]byte("hash-x"), sig2, "k2"); ok {
		t.Fatal("a signature does not verify for another hash")
	}
	if _, known := ring.Verify([]byte("hash-a"), sig1, "k9"); known {
		t.Fatal("an unknown key id is unknown")
	}
	if ring.PublicKeyPEM("k2") == "" {
		t.Fatal("the public key is publishable")
	}
}

func TestVerifyOnlyPublicKeys(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	k1, k1pub, _ := writeKey(t, dir, "k1")
	k2, _, _ := writeKey(t, dir, "k2")
	signedBefore, _ := Load(ctx, Options{Signing: []Spec{{"k1", k1}}})
	sig, _, _ := signedBefore.Sign(ctx, []byte("h"))

	// k1's private key is gone; its public key is kept to verify
	ring, err := Load(ctx, Options{Signing: []Spec{{"k2", k2}}, VerifyOnly: []Spec{{"k1", k1pub}}})
	if err != nil {
		t.Fatal(err)
	}
	if ok, known := ring.Verify([]byte("h"), sig, "k1"); !ok || !known {
		t.Fatal("a retired key's public half verifies")
	}
	if _, err := Load(ctx, Options{Signing: []Spec{{"k1", k1}}, ActiveKid: "k9"}); err == nil {
		t.Fatal("an active kid that is not a signing key is refused")
	}
	if _, err := Load(ctx, Options{Signing: []Spec{{"k1", k1}}, VerifyOnly: []Spec{{"k1", k1pub}}}); err == nil {
		t.Fatal("a key id configured twice is refused")
	}
}

func legacyHMAC(secret, hash string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(hash))
	return hex.EncodeToString(m.Sum(nil))
}

func TestLegacyHMACVerifiesAndSignsOnlyLocally(t *testing.T) {
	ctx := context.Background()
	secret := "0123456789abcdef0123456789abcdef" // gitleaks:allow
	old := legacyHMAC(secret, "h")

	// not local, no asymmetric key: nothing signs, legacy snapshots still verify
	ring, err := Load(ctx, Options{LegacyHMAC: map[string][]byte{"k1": []byte(secret)}, LocalHMACKid: "k1"})
	if !errors.Is(err, ErrNoSigningKey) || ring == nil {
		t.Fatalf("%v", err)
	}
	if ok, known := ring.Verify([]byte("h"), old, "k1"); !ok || !known {
		t.Fatal("legacy HMAC snapshots verify")
	}

	// local: the HMAC key signs
	local, err := Load(ctx, Options{LegacyHMAC: map[string][]byte{"k1": []byte(secret)}, LocalHMACSigning: true, LocalHMACKid: "k1"})
	if err != nil || local.Algorithm() != "HS256" {
		t.Fatal(err)
	}
	if sig, kid, _ := local.Sign(ctx, []byte("h")); sig != old || kid != "k1" {
		t.Fatal("the HMAC ring signs as kernel.HMACSigner did")
	}

	// with an asymmetric key configured, HMAC only verifies, even locally
	dir := t.TempDir()
	ec, _, _ := writeKey(t, dir, "e1")
	mixed, err := Load(ctx, Options{Signing: []Spec{{"e1", ec}}, LegacyHMAC: map[string][]byte{"k1": []byte(secret)}, LocalHMACSigning: true, LocalHMACKid: "k1"})
	if err != nil || mixed.ActiveKid() != "e1" {
		t.Fatal(err)
	}
	if _, err := Load(ctx, Options{LegacyHMAC: map[string][]byte{"k1": []byte("short")}}); err == nil {
		t.Fatal("a short HMAC key is refused")
	}
}

type fakeKMS struct {
	priv *ecdsa.PrivateKey
	alg  string
	down bool
}

func (f *fakeKMS) PublicKey(context.Context, string) (string, string, error) {
	der, _ := x509.MarshalPKIXPublicKey(&f.priv.PublicKey)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), f.alg, nil
}

func (f *fakeKMS) AsymmetricSign(_ context.Context, _ string, digest []byte) ([]byte, error) {
	if f.down {
		return nil, errors.New("kms unavailable")
	}
	return ecdsa.SignASN1(rand.Reader, f.priv, digest)
}

func TestKMSKey(t *testing.T) {
	ctx := context.Background()
	priv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	kms := &fakeKMS{priv: priv, alg: "EC_SIGN_P256_SHA256"}
	ring, err := Load(ctx, Options{Signing: []Spec{{"kms1", "gcpkms://projects/p/locations/l/keyRings/r/cryptoKeys/k/cryptoKeyVersions/1"}}, KMS: kms})
	if err != nil {
		t.Fatal(err)
	}
	sig, kid, err := ring.Sign(ctx, []byte("h"))
	if err != nil || kid != "kms1" {
		t.Fatal(err)
	}
	if ok, _ := ring.Verify([]byte("h"), sig, "kms1"); !ok {
		t.Fatal("a KMS signature verifies with the public key alone")
	}
	kms.down = true
	if _, _, err := ring.Sign(ctx, []byte("h")); err == nil {
		t.Fatal("an unreachable KMS is an error, never an unsigned snapshot")
	}
	if _, err := Load(ctx, Options{Signing: []Spec{{"kms1", "gcpkms://x"}}, KMS: &fakeKMS{priv: priv, alg: "RSA_SIGN_PKCS1_2048_SHA256"}}); err == nil {
		t.Fatal("a KMS key of another algorithm is refused")
	}
	if _, err := Load(ctx, Options{Signing: []Spec{{"kms1", "gcpkms://x"}}}); err == nil {
		t.Fatal("a gcpkms key without a KMS client is refused")
	}
}

func TestParseSpecs(t *testing.T) {
	got, err := ParseSpecs(" a=/k/a.pem , b=gcpkms://x ,")
	if err != nil || len(got) != 2 || got[1].Source != "gcpkms://x" {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"a", "=x", "a=", "a=x,a=y"} {
		if _, err := ParseSpecs(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// ACC-16 negative path "signing key invalid/revoked": a revoked key never signs, and what it signed no longer verifies.
func TestRevokedKey(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	k1, _, _ := writeKey(t, dir, "k1")
	k2, _, _ := writeKey(t, dir, "k2")
	before, _ := Load(ctx, Options{Signing: []Spec{{"k1", k1}}})
	sig, _, _ := before.Sign(ctx, []byte("h"))

	ring, err := Load(ctx, Options{Signing: []Spec{{"k1", k1}, {"k2", k2}}, Revoked: []string{"k1"}})
	if err != nil || ring.ActiveKid() != "k2" {
		t.Fatalf("the default signer skips a revoked key: %v %s", err, ring.ActiveKid())
	}
	if ok, known := ring.Verify([]byte("h"), sig, "k1"); ok || !known || !ring.Revoked("k1") {
		t.Fatal("a revoked key's signature does not verify, and is reported as revoked")
	}
	if _, err := Load(ctx, Options{Signing: []Spec{{"k1", k1}, {"k2", k2}}, ActiveKid: "k1", Revoked: []string{"k1"}}); err == nil {
		t.Fatal("a revoked key cannot be the active signer")
	}
	if _, err := Load(ctx, Options{Signing: []Spec{{"k1", k1}}, Revoked: []string{"k1"}}); err == nil {
		t.Fatal("with every signing key revoked nothing signs")
	}
	if _, err := Load(ctx, Options{LegacyHMAC: map[string][]byte{"h1": []byte("0123456789abcdef0123456789abcdef")}, LocalHMACSigning: true, LocalHMACKid: "h1", Revoked: []string{"h1"}}); err == nil {
		t.Fatal("a revoked HMAC key does not sign either")
	}
}
