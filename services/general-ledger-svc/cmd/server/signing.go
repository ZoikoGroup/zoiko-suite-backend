package main

import (
	"context"
	"errors"
	"strings"

	"zoiko.io/general-ledger-svc/internal/config"
	"zoiko.io/general-ledger-svc/internal/signing"
)

// loadSnapshotSigner builds the balance-snapshot key ring from configuration (ACC-16; internal/signing). It returns
// signing.ErrNoSigningKey, with a ring that still verifies, when nothing can sign.
func loadSnapshotSigner(ctx context.Context, cfg *config.Config) (*signing.Ring, error) {
	signers, err := signing.ParseSpecs(cfg.SnapshotSigningKeys)
	if err != nil {
		return nil, err
	}
	verify, err := signing.ParseSpecs(cfg.SnapshotVerifyKeys)
	if err != nil {
		return nil, err
	}
	opts := signing.Options{Signing: signers, ActiveKid: cfg.SnapshotSigningActiveKid, VerifyOnly: verify,
		Revoked: strings.Split(cfg.SnapshotRevokedKeys, ",")}
	if cfg.SnapshotSigningKey != "" {
		opts.LegacyHMAC = map[string][]byte{cfg.SnapshotSigningKeyID: []byte(cfg.SnapshotSigningKey)}
		// An HMAC secret in configuration is a development convenience: it signs only locally, and only when no
		// asymmetric key is configured. Everywhere else it verifies the snapshots it signed before.
		opts.LocalHMACSigning, opts.LocalHMACKid = cfg.Env == "local", cfg.SnapshotSigningKeyID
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

func (v verifyOnlySigner) Sign(context.Context, string) (string, string, error) {
	return "", "", errors.New("no snapshot signing key is configured (SNAPSHOT_SIGNING_KEYS)")
}

func (v verifyOnlySigner) Verify(hash, signature, keyID string) (bool, bool) {
	return v.ring.Verify(hash, signature, keyID)
}

func (v verifyOnlySigner) Revoked(keyID string) bool { return v.ring.Revoked(keyID) }
