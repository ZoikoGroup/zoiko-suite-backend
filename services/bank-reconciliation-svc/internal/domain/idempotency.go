package domain

import (
	"context"
	"errors"
	"sync"
)

// BR-13: the durable Idempotency-Key contract (ZS-API-001 §9, §9.1). The HTTP layer resolves the claim (tenant,
// principal, route template, key, request hash) and carries it to the store in the context; the store records it in
// the command's own transaction (migration 000033).

// IdempotencyClaim is what identifies one command attempt.
type IdempotencyClaim struct {
	PrincipalID   string
	RouteTemplate string
	Key           string
	RequestHash   string
	// Authz collects the authorization checks the command passes while it runs, to be stored with the claim so a
	// replay can repeat them (CTO directive D7). Shared by pointer: filled after the claim is built.
	Authz *AuthzRecorder
}

// AuthzCheck is one authorization the command passed: the legal entity and the action.
type AuthzCheck struct {
	LegalEntityID string `json:"legal_entity_id"`
	Action        string `json:"action"`
}

// AuthzRecorder collects the distinct authorization checks a command passed.
type AuthzRecorder struct {
	mu     sync.Mutex
	checks []AuthzCheck
}

// Record adds a passed check once.
func (r *AuthzRecorder) Record(c AuthzCheck) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, e := range r.checks {
		if e == c {
			return
		}
	}
	r.checks = append(r.checks, c)
}

// Snapshot returns a copy of the checks recorded so far (never nil).
func (r *AuthzRecorder) Snapshot() []AuthzCheck {
	if r == nil {
		return []AuthzCheck{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]AuthzCheck, len(r.checks))
	copy(out, r.checks)
	return out
}

type authzRecorderKey struct{}

// WithAuthzRecorder attaches the recorder so authorization checks made further down are collected.
func WithAuthzRecorder(ctx context.Context, r *AuthzRecorder) context.Context {
	return context.WithValue(ctx, authzRecorderKey{}, r)
}

// AuthzRecorderFrom returns the recorder, if a keyed command is running.
func AuthzRecorderFrom(ctx context.Context) *AuthzRecorder {
	r, _ := ctx.Value(authzRecorderKey{}).(*AuthzRecorder)
	return r
}

type idempotencyKey struct{}

// WithIdempotency attaches the claim to the context.
func WithIdempotency(ctx context.Context, c IdempotencyClaim) context.Context {
	return context.WithValue(ctx, idempotencyKey{}, c)
}

// IdempotencyFrom returns the claim, if the caller supplied one.
func IdempotencyFrom(ctx context.Context) (IdempotencyClaim, bool) {
	c, ok := ctx.Value(idempotencyKey{}).(IdempotencyClaim)
	return c, ok
}

type batchClaimKey struct{}

// WithBatchClaim carries the claim of a multi-transaction batch command (auto-match). Unlike WithIdempotency it is
// NOT taken by the store inside every transaction: the handler derives one claim per candidate from it, so each
// inner command is atomic with its own stored result, and the batch summary is recorded last.
func WithBatchClaim(ctx context.Context, c IdempotencyClaim) context.Context {
	return context.WithValue(ctx, batchClaimKey{}, c)
}

// BatchClaimFrom returns the batch claim of the request, if it carries one.
func BatchClaimFrom(ctx context.Context) (IdempotencyClaim, bool) {
	c, ok := ctx.Value(batchClaimKey{}).(IdempotencyClaim)
	return c, ok
}

// CommandRecord is a stored, completed claim: the original result of the command.
type CommandRecord struct {
	RequestHash string
	Status      int
	Body        []byte
	// AuthzChecks are the authorizations the command passed when it first ran; nil on claims written before
	// migration 000040 (not re-checkable).
	AuthzChecks []AuthzCheck
	// Archived is true when the record comes from the archive (the hot row is gone). BodyExpired: the payload was
	// lawfully expired, only the tombstone remains; the command is not re-executed and the original body is not
	// available (CTO directive D7).
	Archived    bool
	BodyExpired bool
}

// ErrIdempotencyResultExpired: the key completed earlier and its result payload has been lawfully expired from the
// archive; the command is NOT executed again.
var ErrIdempotencyResultExpired = errorString("this Idempotency-Key already completed and its result is no longer retained; the command is not executed again")

// IdempotentReplay is returned by a store command that found its key already completed with the same request: the
// original result, to be written as the response. It is an error only so that it unwinds the (empty) transaction.
type IdempotentReplay struct {
	Status int
	Body   []byte
}

func (r *IdempotentReplay) Error() string { return "idempotent replay of an earlier result" }

// AsReplay reports whether err is (or wraps) an IdempotentReplay.
func AsReplay(err error) (*IdempotentReplay, bool) {
	var r *IdempotentReplay
	if errors.As(err, &r) {
		return r, true
	}
	return nil, false
}

// ErrIdempotencyKeyConflict: the key was already used for a different request in the same scope. HTTP 409
// idempotency_key_reuse_conflict (ZS-API-001 §9, §12).
var ErrIdempotencyKeyConflict = errorString("this Idempotency-Key was already used for a different request")

// ErrIdempotencyKeyRequired: a replay-capable command was sent without an Idempotency-Key. HTTP 400.
var ErrIdempotencyKeyRequired = errorString("an Idempotency-Key header is required for this command")
