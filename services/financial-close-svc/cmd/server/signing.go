package main

import (
	"context"
	"errors"
	"strings"

	"zoiko.io/financial-close-svc/internal/config"
	"zoiko.io/financial-close-svc/internal/signing"
)

// loadEvidenceSigner builds the evidence key ring from configuration (internal/signing). It returns
// signing.ErrNoSigningKey, with a ring that still verifies, when nothing can sign.
func loadEvidenceSigner(ctx context.Context, cfg *config.Config) (*signing.Ring, error) {
	signers, err := signing.ParseSpecs(cfg.CloseSigningKeys)
	if err != nil {
		return nil, err
	}
	verify, err := signing.ParseSpecs(cfg.CloseVerifyKeys)
	if err != nil {
		return nil, err
	}
	opts := signing.Options{Signing: signers, ActiveKid: cfg.CloseSigningActiveKid, VerifyOnly: verify,
		Revoked: strings.Split(cfg.CloseRevokedKeys, ",")}
	if cfg.CloseSigningKey != "" {
		opts.LegacyHMAC = map[string][]byte{cfg.CloseSigningKeyID: []byte(cfg.CloseSigningKey)}
		// An HMAC secret in configuration signs only locally and only without an asymmetric key; everywhere else it
		// verifies the evidence it signed before.
		opts.LocalHMACSigning, opts.LocalHMACKid = cfg.Env == "local", cfg.CloseSigningKeyID
	}
	for _, s := range signers {
		if strings.HasPrefix(s.Source, "gcpkms://") {
			opts.KMS = signing.NewGCPKMS()
			break
		}
	}
	return signing.Load(ctx, opts)
}

// verifyOnlySigner verifies with the ring and refuses to sign: no signing key is configured.
type verifyOnlySigner struct{ ring *signing.Ring }

func (v verifyOnlySigner) Sign(context.Context, []byte) (string, string, error) {
	return "", "", errors.New("no evidence signing key is configured (CLOSE_SIGNING_KEYS)")
}

func (v verifyOnlySigner) Verify(hash []byte, signature, keyID string) (bool, bool) {
	return v.ring.Verify(hash, signature, keyID)
}

func (v verifyOnlySigner) Revoked(keyID string) bool { return v.ring.Revoked(keyID) }
