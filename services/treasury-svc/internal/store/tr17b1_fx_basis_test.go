//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// TR-17b1 (B56, migration 000040): a snapshot records the entity's functional currency from REF-01, its coverage and
// its rate basis; the database refuses a snapshot without them or with an inconsistent one, and never changes them.

func tr17b1Create(t *testing.T, ctx context.Context, tenantID, entity string, calc domain.FXExposureCalculation) (*domain.FXExposureSnapshot, error) {
	t.Helper()
	return testStore.CreateFXExposureSnapshot(ctx, domain.CalculateFXExposureParams{
		TenantID: tenantID, LegalEntityID: entity, ExposureCurrency: "EUR", FunctionalCurrency: "USD",
		NettingScope: "SINGLE_ENTITY:" + entity, ActorPrincipalID: "analyst-1", CorrelationID: "corr-tr17b1",
	}, calc)
}

func TestTR17b1_SnapshotStoresItsBasis(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	snap, err := tr17b1Create(t, ctx, tenantID, entity, sampleFXExposureCalc(false))
	if err != nil {
		t.Fatal(err)
	}
	got, err := testStore.GetFXExposureSnapshot(ctx, tenantID, snap.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if got.ReportingCurrency != "USD" || got.FunctionalCurrency != "USD" || got.EntityFunctionalCurrency != "JPY" ||
		got.EntityFunctionalCurrencySource != "REF-01" || got.EntityFunctionalCurrencyVersion == nil || *got.EntityFunctionalCurrencyVersion != 7 ||
		got.RateBasis != domain.FXRateBasisTreasuryRecorded || got.RateBasisNote != domain.FXRateBasisNote(domain.FXRateBasisTreasuryRecorded) ||
		!reflect.DeepEqual(got.Coverage, domain.FXCoverage()) {
		t.Fatalf("read back %+v", got)
	}

	data := tr17b1EventData(t, ctx, tenantID, snap.SnapshotID, "calculated")
	cov, _ := data["coverage"].([]any)
	if data["reporting_currency"] != "USD" || data["entity_functional_currency"] != "JPY" || data["entity_functional_currency_source"] != "REF-01" ||
		data["entity_functional_currency_version"] != float64(7) || data["rate_basis"] != domain.FXRateBasisTreasuryRecorded || len(cov) != 7 {
		t.Fatalf("calculated event data %v", data)
	}

	if _, err := testStore.PublishFXExposureSnapshot(ctx, domain.PublishFXExposureParams{TenantID: tenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: "approver-1"}); err != nil {
		t.Fatal(err)
	}
	if data := tr17b1EventData(t, ctx, tenantID, snap.SnapshotID, "published"); data["reporting_currency"] != "USD" || data["entity_functional_currency"] != "JPY" {
		t.Fatalf("published event data %v", data)
	}

	staleEntity := uuid.New().String()
	stale, err := tr17b1Create(t, ctx, tenantID, staleEntity, sampleFXExposureCalc(true))
	if err != nil {
		t.Fatal(err)
	}
	if data := tr17b1EventData(t, ctx, tenantID, stale.SnapshotID, "became-stale"); data["reporting_currency"] != "USD" || data["entity_functional_currency"] != "JPY" {
		t.Fatalf("became-stale event data %v", data)
	}
}

// tr17b1EventData is the data of the one fx-exposure event of a kind (calculated, became-stale, published) a snapshot sent.
func tr17b1EventData(t *testing.T, ctx context.Context, tenantID, snapshotID, kind string) map[string]any {
	t.Helper()
	var raw string
	if err := testPool.QueryRow(ctx, `SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = 'com.zoikosuite.treasury.fx-exposure.' || $3`, tenantID, snapshotID, kind).Scan(&raw); err != nil {
		t.Fatalf("%s event: %v", kind, err)
	}
	var ev struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	return ev.Data
}

// Since migration 000040 no snapshot is written without its basis, whatever is missing.
func TestTR17b1_SnapshotWithoutBasisIsRefused(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	for name, change := range map[string]func(*domain.FXExposureCalculation){
		"no basis at all": func(c *domain.FXExposureCalculation) {
			*c = domain.FXExposureCalculation{AsOfTimestamp: c.AsOfTimestamp}
		},
		"no functional":         func(c *domain.FXExposureCalculation) { c.EntityFunctional = domain.EntityFunctionalCurrency{} },
		"no coverage":           func(c *domain.FXExposureCalculation) { c.Coverage = nil },
		"empty coverage":        func(c *domain.FXExposureCalculation) { c.Coverage = []domain.FXCoverageEntry{} },
		"no rate basis":         func(c *domain.FXExposureCalculation) { c.RateBasis = "" },
		"unknown rate basis":    func(c *domain.FXExposureCalculation) { c.RateBasis = "FORWARD" },
		"hypothetical stored":   func(c *domain.FXExposureCalculation) { c.RateBasis = domain.FXRateBasisHypothetical },
		"identity, translated":  func(c *domain.FXExposureCalculation) { c.RateBasis = domain.FXRateBasisIdentity },
		"functional = exposure": func(c *domain.FXExposureCalculation) { c.EntityFunctional.Currency = "EUR" },
		"lower-case functional": func(c *domain.FXExposureCalculation) { c.EntityFunctional.Currency = "jpy" },
		"negative version":      func(c *domain.FXExposureCalculation) { c.EntityFunctional.EntityVersion = -1 },
	} {
		calc := sampleFXExposureCalc(false)
		change(&calc)
		if _, err := tr17b1Create(t, ctx, tenantID, entity, calc); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	var n int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM fx_exposure_snapshots WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d snapshots stored (%v)", n, err)
	}
}

// The checks hold for any writer, not only the store: raw inserts, including a snapshot in the exposure currency
// (IDENTITY) and a basis whose source is not REF-01.
func TestTR17b1_DatabaseChecksAnyWriter(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	insert := func(exposure, reporting, functional, source, coverage, basis string, version int64) error {
		_, err := testPool.Exec(ctx, `INSERT INTO fx_exposure_snapshots (tenant_id, legal_entity_id, exposure_currency, functional_currency,
			as_of_timestamp, rate_used, rate_as_of, netting_scope, gross_exposure_amount, net_exposure_amount, calculated_by_principal_id,
			entity_functional_currency, entity_functional_currency_source, entity_functional_currency_version, coverage, rate_basis)
			VALUES ($1, $2, $3, $4, now(), 1, now(), $10, 0, 0, 'analyst-1', $5, $6, $7, $8::jsonb, $9)`,
			tenantID, entity, exposure, reporting, functional, source, version, coverage, basis, "SINGLE_ENTITY:"+entity)
		return err
	}
	cov, _ := json.Marshal(domain.FXCoverage())
	if err := insert("EUR", "USD", "GBP", "REF-01", string(cov), "REF03_SPOT", 1); err != nil {
		t.Fatalf("a consistent basis: %v", err)
	}
	if err := insert("EUR", "EUR", "GBP", "REF-01", string(cov), "IDENTITY", 1); err != nil {
		t.Fatalf("an exposure shown in its own currency: %v", err)
	}
	for name, args := range map[string][]any{
		"identity, two currencies":   {"EUR", "USD", "GBP", "REF-01", string(cov), "IDENTITY", int64(1)},
		"translated, one currency":   {"EUR", "EUR", "GBP", "REF-01", string(cov), "REF03_SPOT", int64(1)},
		"functional = exposure":      {"EUR", "USD", "EUR", "REF-01", string(cov), "REF03_SPOT", int64(1)},
		"caller's functional":        {"EUR", "USD", "GBP", "CALLER", string(cov), "REF03_SPOT", int64(1)},
		"coverage an object":         {"EUR", "USD", "GBP", "REF-01", `{"BANK_BALANCE":"COUNTED"}`, "REF03_SPOT", int64(1)},
		"coverage empty":             {"EUR", "USD", "GBP", "REF-01", `[]`, "REF03_SPOT", int64(1)},
		"forward":                    {"EUR", "USD", "GBP", "REF-01", string(cov), "FORWARD", int64(1)},
		"functional not a code":      {"EUR", "USD", "GB1", "REF-01", string(cov), "REF03_SPOT", int64(1)},
		"negative entity version":    {"EUR", "USD", "GBP", "REF-01", string(cov), "REF03_SPOT", int64(-1)},
		"translated, treasury, same": {"USD", "USD", "GBP", "REF-01", string(cov), "TREASURY_RECORDED", int64(1)},
	} {
		if err := insert(args[0].(string), args[1].(string), args[2].(string), args[3].(string), args[4].(string), args[5].(string), args[6].(int64)); err == nil {
			t.Errorf("%s: stored", name)
		}
	}
	// Part of a basis is no basis.
	if _, err := testPool.Exec(ctx, `INSERT INTO fx_exposure_snapshots (tenant_id, legal_entity_id, exposure_currency, functional_currency,
		as_of_timestamp, rate_used, rate_as_of, netting_scope, gross_exposure_amount, net_exposure_amount, calculated_by_principal_id,
		entity_functional_currency, entity_functional_currency_source, entity_functional_currency_version)
		VALUES ($1, $2, 'EUR', 'USD', now(), 1, now(), $3, 0, 0, 'analyst-1', 'GBP', 'REF-01', 1)`, tenantID, entity, "SINGLE_ENTITY:"+entity); err == nil {
		t.Error("a basis without coverage or rate basis was stored")
	}
}

// The basis never changes once written; status transitions still work.
func TestTR17b1_BasisIsImmutable(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	snap, err := tr17b1Create(t, ctx, tenantID, entity, sampleFXExposureCalc(false))
	if err != nil {
		t.Fatal(err)
	}
	for name, set := range map[string]string{
		"functional currency": "entity_functional_currency = 'CHF'",
		"source":              "entity_functional_currency_source = 'CALLER'",
		"entity version":      "entity_functional_currency_version = 8",
		"coverage":            `coverage = '[{"source_class":"BANK_BALANCE","status":"COUNTED"}]'::jsonb`,
		"rate basis":          "rate_basis = 'REF03_SPOT'",
		"all erased":          "entity_functional_currency = NULL, entity_functional_currency_source = NULL, entity_functional_currency_version = NULL, coverage = NULL, rate_basis = NULL",
	} {
		_, err := testPool.Exec(ctx, "UPDATE fx_exposure_snapshots SET "+set+" WHERE tenant_id = $1 AND snapshot_id = $2", tenantID, snap.SnapshotID)
		if err == nil || !strings.Contains(err.Error(), "basis is immutable") {
			t.Errorf("changing the %s: %v, want the immutability trigger", name, err)
		}
	}
	if _, err := testStore.PublishFXExposureSnapshot(ctx, domain.PublishFXExposureParams{TenantID: tenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: "approver-1"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

// A snapshot written before migration 000040 has no basis: it reads with none (its functional_currency was the
// caller's), can still be published, and a new snapshot for the same pair supersedes it.
func TestTR17b1_SnapshotStoredBeforeReadsWithoutBasis(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	bg := context.Background()
	if _, err := testPool.Exec(bg, `ALTER TABLE fx_exposure_snapshots DISABLE TRIGGER trg_require_fx_exposure_basis`); err != nil {
		t.Fatal(err)
	}
	var legacyID string
	err := testPool.QueryRow(ctx, `INSERT INTO fx_exposure_snapshots (tenant_id, legal_entity_id, exposure_currency, functional_currency,
		as_of_timestamp, rate_used, rate_as_of, rate_version, netting_scope, gross_exposure_amount, net_exposure_amount, calculated_by_principal_id)
		VALUES ($1, $2, 'EUR', 'USD', now(), 1.1, now(), 'rate-1', $3, 0, 0, 'analyst-1') RETURNING snapshot_id`,
		tenantID, entity, "SINGLE_ENTITY:"+entity).Scan(&legacyID)
	if _, rerr := testPool.Exec(bg, `ALTER TABLE fx_exposure_snapshots ENABLE TRIGGER trg_require_fx_exposure_basis`); rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := testStore.GetFXExposureSnapshot(ctx, tenantID, legacyID)
	if err != nil {
		t.Fatal(err)
	}
	if legacy.ReportingCurrency != "USD" || legacy.EntityFunctionalCurrency != "" || legacy.EntityFunctionalCurrencySource != "" ||
		legacy.EntityFunctionalCurrencyVersion != nil || legacy.Coverage != nil || legacy.RateBasis != "" || legacy.RateBasisNote != "" {
		t.Fatalf("legacy read %+v", legacy)
	}
	if _, err := testStore.PublishFXExposureSnapshot(ctx, domain.PublishFXExposureParams{TenantID: tenantID, SnapshotID: legacyID, ActorPrincipalID: "approver-1"}); err != nil {
		t.Fatalf("publish legacy: %v", err)
	}
	// Its published event says it has no recorded functional currency rather than guessing one.
	if data := tr17b1EventData(t, ctx, tenantID, legacyID, "published"); data["reporting_currency"] != "USD" || data["entity_functional_currency"] != "" {
		t.Fatalf("legacy published event data %v", data)
	}
	next, err := testStore.RefreshFXExposureSnapshot(ctx, domain.RefreshFXExposureParams{
		CalculateFXExposureParams: domain.CalculateFXExposureParams{TenantID: tenantID, LegalEntityID: entity, ExposureCurrency: "EUR", FunctionalCurrency: "USD",
			NettingScope: "SINGLE_ENTITY:" + entity, ActorPrincipalID: "analyst-1"},
		PriorSnapshotID: legacyID,
	}, sampleFXExposureCalc(false))
	if err != nil {
		t.Fatalf("refresh over a legacy snapshot: %v", err)
	}
	old, _ := testStore.GetFXExposureSnapshot(ctx, tenantID, legacyID)
	if old.Status != domain.FXExposureSuperseded || next.EntityFunctionalCurrency != "JPY" {
		t.Fatalf("legacy %s, next functional %q", old.Status, next.EntityFunctionalCurrency)
	}
}

// Down is refused while a snapshot records its basis; without one, down and up apply.
func TestTR17b1_MigrationDownAndUp(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	if _, err := tr17b1Create(t, ctx, tenantID, entity, sampleFXExposureCalc(false)); err != nil {
		t.Fatal(err)
	}
	read := func(n string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + n)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000040_fx_exposure_basis.down.sql"), read("000040_fx_exposure_basis.up.sql")
	bg := context.Background()
	run := func(stmts ...string) error {
		tx, err := testPool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(bg) //nolint:errcheck // never committed
		for _, q := range stmts {
			if _, err := tx.Exec(bg, q); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(down); err == nil || !strings.Contains(err.Error(), "000040 down refused") {
		t.Fatalf("down with a basis recorded: %v", err)
	}
	if err := run(`SET LOCAL session_replication_role = replica`, `DELETE FROM fx_exposure_snapshots`, down, up); err != nil {
		t.Fatalf("down/up: %v", err)
	}
}
