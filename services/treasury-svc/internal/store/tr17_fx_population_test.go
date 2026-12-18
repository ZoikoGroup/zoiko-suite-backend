//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// TR-17 (A31): a snapshot keeps the source population it was calculated
// from, the population cannot be changed afterwards, and the calculated
// event carries its hash.
func TestTR17_SnapshotKeepsItsSourcePopulation(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.New().String()
	legalEntityID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)

	asOf := time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)
	calc := sampleFXExposureCalc(false)
	calc.SourcePopulationHash = "v1:" + strings.Repeat("ab", 32)
	calc.SourcePopulationCount = 3
	calc.BankBalances = []domain.FXBankBalanceRef{{BankAccountID: "acct-1", BalanceID: "bal-1", Amount: "250.5", AsOfTimestamp: asOf}}

	snap, err := testStore.CreateFXExposureSnapshot(ctx, domain.CalculateFXExposureParams{
		TenantID: tenantID, LegalEntityID: legalEntityID, ExposureCurrency: "EUR", FunctionalCurrency: "USD",
		NettingScope: "SINGLE_ENTITY:" + legalEntityID, ActorPrincipalID: "analyst-1", CorrelationID: "corr-tr17",
	}, calc)
	if err != nil {
		t.Fatal(err)
	}
	got, err := testStore.GetFXExposureSnapshot(ctx, tenantID, snap.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if got.SourcePopulationHash != calc.SourcePopulationHash || got.SourcePopulationCount != 3 || len(got.BankBalances) != 1 {
		t.Fatalf("read back hash=%q count=%d balances=%+v", got.SourcePopulationHash, got.SourcePopulationCount, got.BankBalances)
	}
	b := got.BankBalances[0]
	if b.BankAccountID != "acct-1" || b.BalanceID != "bal-1" || b.Amount != "250.5" || !b.AsOfTimestamp.Equal(asOf) {
		t.Fatalf("balance read back as %+v", b)
	}

	for name, set := range map[string]string{
		"hash":          "source_population_hash = 'v1:other'",
		"count":         "source_population_count = 4",
		"bank balances": "bank_balances = '[]'::jsonb",
	} {
		_, err := testPool.Exec(ctx, "UPDATE fx_exposure_snapshots SET "+set+" WHERE tenant_id = $1 AND snapshot_id = $2", tenantID, snap.SnapshotID)
		if err == nil || !strings.Contains(err.Error(), "source population is immutable") {
			t.Errorf("changing the %s: %v, want the immutability trigger", name, err)
		}
	}
	// The trigger leaves other updates alone: publishing still works.
	if _, err := testStore.PublishFXExposureSnapshot(ctx, domain.PublishFXExposureParams{TenantID: tenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: "approver-1"}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	var raw string
	if err := testPool.QueryRow(ctx, `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type LIKE '%fx-exposure.calculated%'`, tenantID, snap.SnapshotID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var ev struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	if ev.Data["source_population_hash"] != calc.SourcePopulationHash || ev.Data["source_population_count"] != float64(3) {
		t.Fatalf("calculated event data %v", ev.Data)
	}
}

// A snapshot calculated with no population (as every pre-TR-17 one was)
// stores the defaults, not NULL.
func TestTR17_SnapshotWithoutPopulationStoresDefaults(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.New().String()
	entityID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	snap, err := testStore.CreateFXExposureSnapshot(ctx, domain.CalculateFXExposureParams{
		TenantID: tenantID, LegalEntityID: entityID, ExposureCurrency: "EUR", FunctionalCurrency: "USD",
		NettingScope: "SINGLE_ENTITY:" + entityID, ActorPrincipalID: "analyst-1", CorrelationID: "corr-tr17-empty",
	}, sampleFXExposureCalc(false))
	if err != nil {
		t.Fatal(err)
	}
	var balances string
	if err := testPool.QueryRow(ctx, `SELECT bank_balances::text FROM fx_exposure_snapshots WHERE tenant_id = $1 AND snapshot_id = $2`,
		tenantID, snap.SnapshotID).Scan(&balances); err != nil {
		t.Fatal(err)
	}
	if balances != "[]" || snap.SourcePopulationHash != "" || snap.SourcePopulationCount != 0 {
		t.Fatalf("defaults: balances=%s hash=%q count=%d", balances, snap.SourcePopulationHash, snap.SourcePopulationCount)
	}
}

// BNK-10 "no silent netting across entities/currencies without approved
// basis": until a netting policy is approved, the database refuses a
// snapshot whose netting scope is not its own legal entity, whatever path
// writes it.
func TestTR17_SnapshotNettingScopeIsItsOwnEntity(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	entity, other := uuid.New().String(), uuid.New().String()
	for _, scope := range []string{"GROUP", "SINGLE_ENTITY:" + other, "", "SINGLE_ENTITY:" + entity + ",SINGLE_ENTITY:" + other} {
		_, err := testStore.CreateFXExposureSnapshot(ctx, domain.CalculateFXExposureParams{
			TenantID: tenantID, LegalEntityID: entity, ExposureCurrency: "EUR", FunctionalCurrency: "USD",
			NettingScope: scope, ActorPrincipalID: "analyst-1",
		}, sampleFXExposureCalc(false))
		if err == nil {
			t.Errorf("netting scope %q stored for entity %s; want it refused", scope, entity)
		}
	}
	snap := createFXExposure(t, ctx, tenantID, entity, "", time.Now().UTC())
	if _, err := testPool.Exec(ctx, `UPDATE fx_exposure_snapshots SET netting_scope = 'GROUP' WHERE tenant_id = $1 AND snapshot_id = $2`,
		tenantID, snap.SnapshotID); err == nil {
		t.Error("an UPDATE widened a stored snapshot's netting scope")
	}
}

// The scope's id is compared as a UUID: the API passes the id as the caller
// sent it, and an upper-case id is the same entity.
func TestTR17_SingleEntityScopeAcceptsAnyUUIDSpelling(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	entity := uuid.New().String()
	if _, err := testStore.CreateFXExposureSnapshot(ctx, domain.CalculateFXExposureParams{
		TenantID: tenantID, LegalEntityID: strings.ToUpper(entity), ExposureCurrency: "EUR", FunctionalCurrency: "USD",
		NettingScope: "SINGLE_ENTITY:" + strings.ToUpper(entity), ActorPrincipalID: "analyst-1",
	}, sampleFXExposureCalc(false)); err != nil {
		t.Fatalf("upper-case entity id refused: %v", err)
	}
}
