package kernel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// Idempotency-Key replay for kernel commands that create a new record on every call (tracker ID-09). The key a command ran under
// is recorded in command_idempotency (migrations 000017 and 000041) in the same transaction as the record it created, with the
// command's name, the record's id and a hash of the request. A retry with the same key and the same request returns that record;
// the same key with another command or another request is refused (ErrIdempotency), never executed.
//
// The key travels on the HTTP request struct, never on the Actor: consolidation creates snapshots internally with the caller's
// Actor, once per entity, and a key carried there would make every one of them replay the first.

// Command names recorded in command_idempotency.command by kernel commands.
const (
	CommandRunReconciliation     = "RUN_RECONCILIATION"
	CommandCreateBalanceSnapshot = "CREATE_BALANCE_SNAPSHOT"
	// tracker ID-10: versioned creates and requests that took a new version or row on every call
	CommandCreateAllocationRule    = "CREATE_ALLOCATION_RULE"
	CommandCreateReconTolerance    = "CREATE_RECON_TOLERANCE"
	CommandRequestFXOverride       = "REQUEST_FX_OVERRIDE"
	CommandPutConsolidationMapping = "PUT_CONSOL_MAPPING"
	CommandReopenPeriod            = "REOPEN_PERIOD"
	CommandResealPeriod            = "RESEAL_PERIOD"
)

// KeyClaim is what an Idempotency-Key was recorded under.
type KeyClaim struct {
	Command     string
	EntityID    string
	RequestHash string
}

// KeyClaims reads the claim of an Idempotency-Key. The claim is written by the insert it protects, in the same transaction.
type KeyClaims interface {
	// CommandClaim returns the claim of the key, or nil when the key has not been used in the tenant.
	CommandClaim(ctx context.Context, tenant, key string) (*KeyClaim, error)
}

// ErrKeyClaimed is returned by an insert whose Idempotency-Key was claimed by a concurrent request first. Nothing was written; the
// caller replays the winner.
var ErrKeyClaimed = errors.New("idempotency key claimed by a concurrent request")

// MaxIdempotencyKey is the longest key command_idempotency.idempotency_key holds.
const MaxIdempotencyKey = 255

// RequestHash is the hash a claim is recorded with: SHA-256 over the request as JSON (the key itself is excluded by its json tag).
func RequestHash(req any) string {
	b, _ := json.Marshal(req)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// claimFor resolves a key before any work: "" when unclaimed, the claimed record's id when this command already ran with this exact
// request, ErrIdempotency when the key belongs to another command or another request.
func claimFor(ctx context.Context, claims KeyClaims, tenant, key, command, hash string) (string, error) {
	if claims == nil {
		return "", exc(FamExt, "IDEMPOTENCY_UNAVAILABLE", "the Idempotency-Key cannot be checked, so the command was not run")
	}
	c, err := claims.CommandClaim(ctx, tenant, key)
	if err != nil || c == nil {
		return "", err
	}
	if c.Command != command || c.RequestHash != hash {
		return "", ErrIdempotency
	}
	return c.EntityID, nil
}

// replayClaimed returns the record an Idempotency-Key already created, read by get from the id the key was claimed with, and
// ok=false when the key is unclaimed.
func replayClaimed[T any](ctx context.Context, claims KeyClaims, tenant, key, command, hash string, get func(id string) (*T, error)) (*T, bool, error) {
	id, err := claimFor(ctx, claims, tenant, key, command, hash)
	if err != nil || id == "" {
		return nil, false, err
	}
	rec, err := get(id)
	if err != nil {
		return nil, false, err
	}
	return rec, true, nil
}
