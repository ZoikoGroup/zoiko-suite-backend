package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/secret-vault-integration-svc/internal/domain"
	"zoiko.io/secret-vault-integration-svc/internal/store"
)

// Found live on 3 Dec 2026: the revoke reported changed=false on a real
// ACTIVE -> REVOKED transition (it checked the row AFTER its own UPDATE), so
// the route always answered "already_revoked". And a repeat revoke matched
// REVOKED rows too and rewrote revoked_at, revoked_by and record_version: the
// record of who closed the break-glass window, and when, was overwritten by
// whoever repeated the call.
func TestPgStore_RevokeSharedSecretException_ReportsTheTransitionAndKeepsTheFirstRevoker(t *testing.T) {
	ctx := context.Background()
	s := store.New(openTestPool(t), zap.NewNop())
	tenant := "11111111-1111-1111-1111-111111111111"

	e, _, err := s.CreateSharedSecretException(ctx, domain.SharedSecretException{
		ExceptionID: uuid.NewString(), SecretPath: "kv/revoke-once", Reason: "r", EvidenceReference: "INC-9",
		ApprovedByPrincipalID: "approver", TenantID: &tenant, ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	first, changed, err := s.RevokeSharedSecretException(ctx, e.ExceptionID, tenant, "ops-1")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("the ACTIVE -> REVOKED transition must report changed=true")
	}
	if first.Status != "REVOKED" || first.RevokedAt == nil || first.RevokedBy == nil || *first.RevokedBy != "ops-1" {
		t.Fatalf("expected REVOKED by ops-1, got %+v", first)
	}

	again, changed, err := s.RevokeSharedSecretException(ctx, e.ExceptionID, tenant, "ops-2")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("revoking a REVOKED exception must report changed=false")
	}
	if again.RevokedBy == nil || *again.RevokedBy != "ops-1" {
		t.Fatalf("a repeat must not overwrite who revoked it, got %v", again.RevokedBy)
	}
	if !again.RevokedAt.Equal(*first.RevokedAt) || again.RecordVersion != first.RecordVersion {
		t.Fatalf("a repeat must not rewrite revoked_at or record_version: first %v v%d, again %v v%d",
			first.RevokedAt, first.RecordVersion, again.RevokedAt, again.RecordVersion)
	}
}
