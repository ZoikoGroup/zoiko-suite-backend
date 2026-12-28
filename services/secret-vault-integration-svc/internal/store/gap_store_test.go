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

// The tenant predicate was an unparenthesised OR joined with AND, so every
// GLOBAL exception came back whatever its status or path — and emergency
// retrieval took a revoked exception for another secret as authority.
func TestPgStore_ListSharedSecretExceptions_FiltersApplyToGlobalRows(t *testing.T) {
	ctx := context.Background()
	s := store.New(openTestPool(t), zap.NewNop())

	other, _, err := s.CreateSharedSecretException(ctx, domain.SharedSecretException{
		ExceptionID: uuid.NewString(), SecretPath: "kv/other", Reason: "r", EvidenceReference: "INC-1",
		ApprovedByPrincipalID: "ops", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RevokeSharedSecretException(ctx, other.ExceptionID, "", "ops"); err != nil {
		t.Fatal(err)
	}

	got, err := s.ListSharedSecretExceptions(ctx, domain.ListSharedSecretExceptionsFilter{SecretPath: "kv/db", Status: "ACTIVE"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("ACTIVE kv/db must not return a REVOKED kv/other global exception, got %+v", got[0])
	}

	mine, _, err := s.CreateSharedSecretException(ctx, domain.SharedSecretException{
		ExceptionID: uuid.NewString(), SecretPath: "kv/db", Reason: "r", EvidenceReference: "INC-2",
		ApprovedByPrincipalID: "ops", ExpiresAt: time.Now().Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ = s.ListSharedSecretExceptions(ctx, domain.ListSharedSecretExceptionsFilter{SecretPath: "kv/db", Status: "ACTIVE"})
	if len(got) != 1 || got[0].ExceptionID != mine.ExceptionID {
		t.Fatalf("expected exactly the ACTIVE kv/db exception, got %d rows", len(got))
	}
}

// Two sweepers listing the same due slot: exactly one claim succeeds.
func TestPgStore_ClaimDueRotation_OneClaimPerDueSlot(t *testing.T) {
	ctx := context.Background()
	s := store.New(openTestPool(t), zap.NewNop())
	p := createTestPolicy(t, ctx, s, "DATABASE_CREDENTIAL", "kv/rot")
	v, _, err := s.CreateSecretPolicyVersion(ctx, domain.CreateSecretPolicyVersionParams{
		SecretPolicyID: p.SecretPolicyID, AllowedWorkloadIDs: []byte(`["svc-a"]`),
		MaxLeaseDurationSeconds: 300, EffectiveFrom: time.Now().UTC(), CreatedByPrincipalID: "admin-1",
		RotationIntervalSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	due := time.Now().Add(-time.Minute).UTC().Truncate(time.Microsecond)
	if err := s.UpsertRotationSchedule(ctx, v.SecretPolicyVersionID, 3600, due); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListDueRotations(ctx, time.Now())
	if err != nil || len(list) != 1 {
		t.Fatalf("expected one due rotation, got %d (%v)", len(list), err)
	}
	listed := list[0].NextRotationAt

	a, err := s.ClaimDueRotation(ctx, v.SecretPolicyVersionID, listed, time.Now().Add(10*time.Minute))
	if err != nil || !a {
		t.Fatalf("first claim must succeed: %v %v", a, err)
	}
	b, err := s.ClaimDueRotation(ctx, v.SecretPolicyVersionID, listed, time.Now().Add(10*time.Minute))
	if err != nil || b {
		t.Fatalf("second claim on the same listed slot must fail: %v %v", b, err)
	}
	if again, _ := s.ListDueRotations(ctx, time.Now()); len(again) != 0 {
		t.Fatal("a claimed rotation must not be listed as due until its claim lapses")
	}
}

// A due rotation carries its version's tenant, so the sweeper can file the
// automatic rotation (audit row and event) under that tenant. A global
// version lists no tenant.
func TestPgStore_ListDueRotations_CarriesTheVersionsTenant(t *testing.T) {
	ctx := context.Background()
	s := store.New(openTestPool(t), zap.NewNop())
	tenant := uuid.NewString()
	due := time.Now().Add(-time.Minute).UTC()

	scheduled := map[string]*string{}
	for path, versionTenant := range map[string]*string{"kv/rot-tenant": &tenant, "kv/rot-global": nil} {
		p := createTestPolicy(t, ctx, s, "DATABASE_CREDENTIAL", path)
		v, _, err := s.CreateSecretPolicyVersion(ctx, domain.CreateSecretPolicyVersionParams{
			SecretPolicyID: p.SecretPolicyID, TenantID: versionTenant, AllowedWorkloadIDs: []byte(`["svc-a"]`),
			MaxLeaseDurationSeconds: 300, EffectiveFrom: time.Now().UTC(), CreatedByPrincipalID: "admin-1",
			RotationIntervalSeconds: 3600,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.UpsertRotationSchedule(ctx, v.SecretPolicyVersionID, 3600, due); err != nil {
			t.Fatal(err)
		}
		scheduled[v.SecretPolicyVersionID] = versionTenant
	}

	list, err := s.ListDueRotations(ctx, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, d := range list {
		want, ok := scheduled[d.SecretPolicyVersionID]
		if !ok {
			continue
		}
		seen++
		switch {
		case want == nil && d.TenantID != nil:
			t.Fatalf("global version listed tenant %q, want none", *d.TenantID)
		case want != nil && (d.TenantID == nil || *d.TenantID != *want):
			t.Fatalf("tenant version listed tenant %v, want %s", d.TenantID, *want)
		}
	}
	if seen != 2 {
		t.Fatalf("expected both scheduled versions listed as due, saw %d", seen)
	}
}

// The applicable list carries each version's rotation schedule (28 Dec 2026),
// so the console shows the real next rotation instead of a guessed target; a
// version without a schedule answers none, and the by-path lookup agrees.
func TestPgStore_FindApplicableVersions_CarriesTheRotationSchedule(t *testing.T) {
	ctx := context.Background()
	s := store.New(openTestPool(t), zap.NewNop())
	tenant := uuid.NewString()

	newVersion := func(path string, interval int) string {
		p := createTestPolicy(t, ctx, s, "WEBHOOK_SIGNING", path)
		v, _, err := s.CreateSecretPolicyVersion(ctx, domain.CreateSecretPolicyVersionParams{
			SecretPolicyID: p.SecretPolicyID, TenantID: &tenant, AllowedWorkloadIDs: []byte(`["svc-a"]`),
			MaxLeaseDurationSeconds: 300, EffectiveFrom: time.Now().UTC(), CreatedByPrincipalID: "admin-1",
			RotationIntervalSeconds: interval,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := s.ActivateVersion(ctx, v.SecretPolicyVersionID, "admin-2"); err != nil {
			t.Fatal(err)
		}
		return v.SecretPolicyVersionID
	}
	scheduled := newVersion("kv/sched-yes", 7200)
	unscheduled := newVersion("kv/sched-no", 0)

	list, err := s.FindApplicableVersions(ctx, "WEBHOOK_SIGNING", &tenant, nil)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, v := range list {
		switch v.SecretPolicyVersionID {
		case scheduled:
			found++
			if v.RotationIntervalSeconds == nil || *v.RotationIntervalSeconds != 7200 || v.NextRotationAt == nil {
				t.Fatalf("scheduled version: interval %v next %v, want 7200 and a time", v.RotationIntervalSeconds, v.NextRotationAt)
			}
			if d := time.Until(*v.NextRotationAt); d < 115*time.Minute || d > 125*time.Minute {
				t.Fatalf("next rotation %v from now, want about 2h", d)
			}
		case unscheduled:
			found++
			if v.RotationIntervalSeconds != nil || v.NextRotationAt != nil {
				t.Fatalf("unscheduled version must carry no schedule, got %v %v", v.RotationIntervalSeconds, v.NextRotationAt)
			}
		}
	}
	if found != 2 {
		t.Fatalf("expected both versions listed, found %d", found)
	}

	byPath, err := s.FindApplicableVersionByPath(ctx, "kv/sched-yes", &tenant, nil)
	if err != nil {
		t.Fatal(err)
	}
	if byPath.RotationIntervalSeconds == nil || *byPath.RotationIntervalSeconds != 7200 {
		t.Fatalf("by-path lookup lost the schedule: %v", byPath.RotationIntervalSeconds)
	}
}
