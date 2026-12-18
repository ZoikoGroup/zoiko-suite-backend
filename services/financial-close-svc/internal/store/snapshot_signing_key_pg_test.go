package store_test

// Migration 000026: the key that sealed a financial snapshot is stored with its signature, so a rotated key still
// verifies what it signed; a snapshot sealed without a key id reads back with none (the legacy HMAC key).

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

func TestPgStore_SealFinancialSnapshot_RecordsTheSigningKey_RealDB(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"))
	ctx := svcmiddleware.WithTenant(context.Background(), uuid.NewString())

	seal := func(kid string) *domain.FinancialSnapshot {
		t.Helper()
		snap := &domain.FinancialSnapshot{
			SnapshotID: uuid.NewString(), LegalEntityID: uuid.NewString(), Purpose: "month_end_close", Content: "{}",
			SourceReferences: "tb-1", Status: domain.SnapshotStatusDraft, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
		}
		if err := s.CreateFinancialSnapshot(ctx, snap); err != nil {
			t.Fatal(err)
		}
		if err := s.SealFinancialSnapshot(ctx, snap.SnapshotID, "hash", "sig", kid, "sealer-1", time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		got, err := s.GetFinancialSnapshot(ctx, snap.SnapshotID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := seal("s1"); got.SigningKeyID == nil || *got.SigningKeyID != "s1" || got.Status != domain.SnapshotStatusSealed {
		t.Fatalf("the sealing key is recorded: %+v", got)
	}
	if got := seal(""); got.SigningKeyID != nil {
		t.Fatalf("no key id reads back as none (legacy): %v", *got.SigningKeyID)
	}
}
