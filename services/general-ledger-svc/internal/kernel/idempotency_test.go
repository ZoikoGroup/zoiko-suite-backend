package kernel

import (
	"context"
	"errors"
	"testing"
)

type oneClaim struct{ c *KeyClaim }

func (o oneClaim) CommandClaim(context.Context, string, string) (*KeyClaim, error) { return o.c, nil }

// claimFor decides a retry from the claim alone. The command is compared as well as the hash: a hash only names the request body,
// and a key reused by another command must never replay that command's record, even with an identical body.
func TestClaimForReplaysOnlyTheSameCommandAndRequest(t *testing.T) {
	ctx := context.Background()
	claim := &KeyClaim{Command: CommandCreateAllocationRule, EntityID: "rec-1", RequestHash: "h1"}
	cases := []struct {
		name          string
		claims        KeyClaims
		command, hash string
		wantID        string
		wantErr       error
	}{
		{"unclaimed key", oneClaim{nil}, CommandCreateAllocationRule, "h1", "", nil},
		{"same command, same request", oneClaim{claim}, CommandCreateAllocationRule, "h1", "rec-1", nil},
		{"same command, other request", oneClaim{claim}, CommandCreateAllocationRule, "h2", "", ErrIdempotency},
		{"other command, same request hash", oneClaim{claim}, CommandCreateReconTolerance, "h1", "", ErrIdempotency},
		{"claim recorded without a hash (ACC-01/02)", oneClaim{&KeyClaim{Command: CommandCreateAllocationRule, EntityID: "rec-1"}}, CommandCreateAllocationRule, "h1", "", ErrIdempotency},
	}
	for _, c := range cases {
		id, err := claimFor(ctx, c.claims, "tenant", "key", c.command, c.hash)
		if id != c.wantID || !errors.Is(err, c.wantErr) {
			t.Errorf("%s: got %q %v, want %q %v", c.name, id, err, c.wantID, c.wantErr)
		}
	}
	// without a claim store the key cannot be checked, so the command is refused rather than run unprotected
	if _, err := claimFor(ctx, nil, "tenant", "key", CommandCreateAllocationRule, "h1"); err == nil || errors.Is(err, ErrIdempotency) {
		t.Fatalf("nil claims: expected an unavailable exception, got %v", err)
	}
}
