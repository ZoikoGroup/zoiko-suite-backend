//go:build integration

package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/eventing/contracttest"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

var (
	testPool  *pgxpool.Pool
	testStore *store.PgStore
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	dsn := os.Getenv("TEST_DATABASE_URL")
	var pg *embeddedpostgres.EmbeddedPostgres
	var runtimePath string

	if dsn == "" {
		dbPort := uint32(15701 + uint32(os.Getpid()%499))
		// The runtime (binaries and data, ~145 MB) is removed when the suite ends and before it starts: a run killed
		// before its teardown (a timeout, a mutation run) otherwise leaves it behind, one per port, until the disk fills.
		runtimePath = filepath.Join(os.TempDir(), fmt.Sprintf("epg-treasury-%d", dbPort))
		_ = os.RemoveAll(runtimePath)
		pg = embeddedpostgres.NewDatabase(
			embeddedpostgres.DefaultConfig().
				// Version pinned explicitly — see the doc comment on
				// embeddedpostgres.DefaultConfig() in audit-event-store-svc's
				// main_integration_test.go for why: the unpinned default floats
				// to whatever major the library calls "latest," and that patch
				// build can stop resolving from the remote binary repo with no
				// code change on our side (this is what broke PR #105's CI).
				Version(embeddedpostgres.PostgresVersion("16.15.0")).
				Port(dbPort).
				Database("treasury_isolation_test").
				Username("postgres").
				Password("postgres").
				RuntimePath(runtimePath),
		)
		if err := pg.Start(); err != nil {
			fmt.Printf("failed to start embedded postgres: %v\n", err)
			os.Exit(1)
		}
		dsn = fmt.Sprintf(
			"host=localhost port=%d dbname=treasury_isolation_test user=postgres password=postgres sslmode=disable",
			dbPort,
		)
	}

	var err error
	testPool, err = pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Printf("failed to connect to postgres: %v\n", err)
		if pg != nil {
			stopEmbedded(pg, runtimePath)
		}
		os.Exit(1)
	}

	for i := 0; i < 75; i++ {
		if err = testPool.Ping(ctx); err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		fmt.Printf("postgres did not become ready: %v\n", err)
		testPool.Close()
		if pg != nil {
			stopEmbedded(pg, runtimePath)
		}
		os.Exit(1)
	}

	_, _ = testPool.Exec(ctx, `DROP TABLE IF EXISTS
		treasury_transfers,
		cash_balances, cash_position_stale_timers, cash_position_snapshots,
		fx_exposure_snapshots, fx_rates,
		bank_account_identifier_tokens,
		bank_account_ownership_evidence, bank_account_history, bank_accounts,
		liquidity_thresholds,
		eventing_outbox
		CASCADE;`)

	for _, migration := range []string{
		"000001_initial_schema.up.sql",
		"000002_add_idempotency_index.up.sql",
		"000003_add_bnk01_identity.up.sql",
		"000004_add_bnk09_treasury_transfer.up.sql",
		"000005_add_bnk10_fx_rates.up.sql",
		"000006_add_bnk01_account_history.up.sql",
		"000007_add_bnk09_lifecycle_extensions.up.sql",
		"000008_add_bnk08_cash_position_snapshot.up.sql",
		"000009_add_bnk10_fx_exposure_snapshot.up.sql",
		"000010_add_bnk09_authorization_and_events.up.sql",
		"000011_add_eventing_outbox.up.sql",
		"000012_eventing_outbox_rls.up.sql",
		"000013_bnk01_history_reason_columns.up.sql",
		"000014_eventing_inbox.up.sql",
		"000015_add_bnk01_identifier_tokens.up.sql",
		"000016_transfer_liquidity_indexes.up.sql",
		"000017_transfer_settlement_evidence.up.sql",
		"000018_transfer_payment_generation.up.sql",
		"000019_bank_account_activation_requires_ownership.up.sql",
		"000020_bank_account_verifier_independence.up.sql",
		"000021_bank_account_masked_number_format.up.sql",
		"000022_transfer_value_date_and_purpose.up.sql",
		"000023_fx_exposure_source_population.up.sql",
		"000024_fx_exposure_single_entity_scope.up.sql",
		"000025_bank_account_row_version.up.sql",
		"000026_transfer_accounting_on_settlement.up.sql",
		"000027_bank_account_restrictions.up.sql",
		"000028_transfer_three_distinct_people.up.sql",
		"000029_cash_position_stale_timers.up.sql",
		"000030_cash_position_translation.up.sql",
		"000031_transfer_returns.up.sql",
		"000032_transfer_types.up.sql",
		"000033_transfer_executor.up.sql",
		"000034_transfer_fees.up.sql",
		"000035_transfer_return_corrections.up.sql",
		"000036_return_correction_workload_reasons.up.sql",
		"000037_transfer_leg_evidence.up.sql",
		"000038_posting_resumer.up.sql",
		"000039_transfer_rail_calendar_evidence.up.sql",
		"000040_fx_exposure_basis.up.sql",
	} {
		sql, err := os.ReadFile("../../deployments/migrations/" + migration)
		if err != nil {
			fmt.Printf("failed to read migration %s: %v\n", migration, err)
			testPool.Close()
			if pg != nil {
				stopEmbedded(pg, runtimePath)
			}
			os.Exit(1)
		}
		if _, err = testPool.Exec(ctx, string(sql)); err != nil {
			fmt.Printf("failed to apply migration %s: %v\n", migration, err)
			testPool.Close()
			if pg != nil {
				stopEmbedded(pg, runtimePath)
			}
			os.Exit(1)
		}
	}

	testStore = store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"))

	code := contracttest.FinishSuite(testPool, "../../contracts/events", m.Run())

	testPool.Close()
	if pg != nil {
		stopEmbedded(pg, runtimePath)
	}
	os.Exit(code)
}

// cleanTables resets all tables between tests. bank_accounts,
// bank_account_ownership_evidence and (as of migration 000004)
// treasury_transfers are all genuinely delete-blocked in production by
// their own triggers. Test cleanup is the one legitimate place to bypass
// that — done explicitly via DISABLE/ENABLE TRIGGER around the delete,
// never by weakening the trigger itself.
func cleanTables(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for _, stmt := range []string{
		"ALTER TABLE bank_accounts DISABLE TRIGGER trg_reject_bank_account_mutation",
		"ALTER TABLE bank_account_ownership_evidence DISABLE TRIGGER trg_reject_ownership_evidence_mutation",
		"ALTER TABLE bank_account_history DISABLE TRIGGER trg_reject_account_history_mutation",
		"ALTER TABLE bank_account_identifier_tokens DISABLE TRIGGER trg_reject_identifier_token_mutation",
		"ALTER TABLE treasury_transfers DISABLE TRIGGER trg_reject_terminal_transfer_mutation",
		"ALTER TABLE cash_position_snapshots DISABLE TRIGGER trg_reject_cash_position_mutation",
		"ALTER TABLE fx_exposure_snapshots DISABLE TRIGGER trg_reject_fx_exposure_snapshot_mutation",
		"ALTER TABLE bank_account_restriction_requests DISABLE TRIGGER trg_guard_bank_account_restriction_request",
		"DELETE FROM bank_account_restriction_requests",
		"ALTER TABLE cash_position_stale_timers DISABLE TRIGGER trg_guard_cash_position_stale_timer",
		"DELETE FROM cash_position_stale_timers",
		"ALTER TABLE transfer_type_enablements DISABLE TRIGGER trg_guard_transfer_type_enablement",
		// TR-05b3: the posting resumer's queue references transfers and is never deleted.
		"ALTER TABLE treasury_posting_work DISABLE TRIGGER trg_guard_treasury_posting_work",
		"DELETE FROM treasury_posting_work",
		"ALTER TABLE treasury_posting_work ENABLE TRIGGER trg_guard_treasury_posting_work",
		"ALTER TABLE treasury_transfer_returns DISABLE TRIGGER trg_guard_treasury_transfer_return",
		"DELETE FROM treasury_transfer_returns",
		"ALTER TABLE treasury_transfer_returns ENABLE TRIGGER trg_guard_treasury_transfer_return",
		// TR-05c3: leg evidence and inbound credits are append-only and reference transfers and accounts.
		"ALTER TABLE treasury_transfer_leg_evidence DISABLE TRIGGER trg_transfer_leg_evidence_immutable",
		"DELETE FROM treasury_transfer_leg_evidence",
		"ALTER TABLE treasury_transfer_leg_evidence ENABLE TRIGGER trg_transfer_leg_evidence_immutable",
		"ALTER TABLE treasury_inbound_transfer_credits DISABLE TRIGGER trg_inbound_transfer_credits_immutable",
		"DELETE FROM treasury_inbound_transfer_credits",
		"ALTER TABLE treasury_inbound_transfer_credits ENABLE TRIGGER trg_inbound_transfer_credits_immutable",
		"ALTER TABLE treasury_inbound_transfer_credit_reversals DISABLE TRIGGER trg_inbound_transfer_credit_reversals_immutable",
		"DELETE FROM treasury_inbound_transfer_credit_reversals",
		"ALTER TABLE treasury_inbound_transfer_credit_reversals ENABLE TRIGGER trg_inbound_transfer_credit_reversals_immutable",
		"ALTER TABLE cash_position_stale_timers ENABLE TRIGGER trg_guard_cash_position_stale_timer",
		"ALTER TABLE bank_account_restriction_requests ENABLE TRIGGER trg_guard_bank_account_restriction_request",
		"DELETE FROM treasury_transfers; DELETE FROM cash_balances; DELETE FROM bank_account_identifier_tokens; DELETE FROM bank_account_ownership_evidence; DELETE FROM bank_account_history; DELETE FROM cash_position_snapshots; DELETE FROM fx_exposure_snapshots; DELETE FROM bank_accounts; DELETE FROM liquidity_thresholds;",
		"DELETE FROM transfer_type_enablements",
		"ALTER TABLE transfer_fee_policies DISABLE TRIGGER trg_guard_transfer_fee_policy",
		"DELETE FROM transfer_fee_policies",
		"ALTER TABLE transfer_fee_policies ENABLE TRIGGER trg_guard_transfer_fee_policy",
		"ALTER TABLE transfer_type_enablements ENABLE TRIGGER trg_guard_transfer_type_enablement",
		"ALTER TABLE bank_accounts ENABLE TRIGGER trg_reject_bank_account_mutation",
		"ALTER TABLE bank_account_ownership_evidence ENABLE TRIGGER trg_reject_ownership_evidence_mutation",
		"ALTER TABLE bank_account_history ENABLE TRIGGER trg_reject_account_history_mutation",
		"ALTER TABLE bank_account_identifier_tokens ENABLE TRIGGER trg_reject_identifier_token_mutation",
		"ALTER TABLE treasury_transfers ENABLE TRIGGER trg_reject_terminal_transfer_mutation",
		"ALTER TABLE cash_position_snapshots ENABLE TRIGGER trg_reject_cash_position_mutation",
		"ALTER TABLE fx_exposure_snapshots ENABLE TRIGGER trg_reject_fx_exposure_snapshot_mutation",
	} {
		if _, err := testPool.Exec(ctx, stmt); err != nil {
			t.Fatalf("failed to clean tables (%s): %v", stmt, err)
		}
	}
}

func newTestAccount(tenantID, legalEntityID string) *domain.BankAccount {
	return &domain.BankAccount{
		BankAccountID:       uuid.New().String(),
		TenantID:            tenantID,
		LegalEntityID:       legalEntityID,
		AccountName:         "Corporate Checking",
		MaskedAccountNumber: "****1234",
		BankIdentifier:      "SWIFT-TEST",
		CurrencyCode:        "USD",
		AccountStatus:       "ACTIVE",

		CreatedByPrincipalID: "fixture-creator", // TR-12: verification needs a known creator
	}
}

// TestPgStore_CreateTreasuryTransfer_RetriedCorrelationID_DoesNotCreateASecondTransfer
// proves BNK-09's idempotency guarantee against a REAL Postgres unique
// index — this is the exact scenario a network-timeout-triggered client
// retry produces, and it must return the ORIGINAL transfer rather than
// creating a second one.
func TestPgStore_CreateTreasuryTransfer_RetriedCorrelationID_DoesNotCreateASecondTransfer(t *testing.T) {
	cleanTables(t)
	s := testStore

	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)

	src := newTestAccount(tenantID, uuid.New().String())
	tgt := newTestAccount(tenantID, uuid.New().String())
	if _, err := createBankAccount(t, s, ctx, src); err != nil {
		t.Fatalf("failed to create source account: %v", err)
	}
	if _, err := createBankAccount(t, s, ctx, tgt); err != nil {
		t.Fatalf("failed to create target account: %v", err)
	}
	fundAccount(t, ctx, src.TenantID, src.BankAccountID, "1000000000", time.Now().UTC().Add(-time.Hour)) // TR-02

	params := domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: tenantID, SourceBankAccountID: src.BankAccountID, TargetBankAccountID: tgt.BankAccountID,
		Amount: "200", CurrencyCode: "USD", CorrelationID: "corr-retry-1", MakerPrincipalID: "maker-1",
	}
	first, created1, err := s.CreateTreasuryTransfer(ctx, params)
	if err != nil {
		t.Fatalf("first CreateTreasuryTransfer failed: %v", err)
	}
	if !created1 {
		t.Fatal("expected created=true on the first call")
	}

	// Simulate a client retry: identical call, same correlation_id.
	second, created2, err := s.CreateTreasuryTransfer(ctx, params)
	if err != nil {
		t.Fatalf("retried CreateTreasuryTransfer failed: %v", err)
	}
	if created2 {
		t.Fatal("expected created=false on the retried call — this is a duplicate-transfer bug if it's true")
	}
	if second.TransferID != first.TransferID {
		t.Fatalf("expected the retried call to return the ORIGINAL transfer id %s, got %s", first.TransferID, second.TransferID)
	}

	var transferCount int
	if err := testPool.QueryRow(ctx, `SELECT COUNT(*) FROM treasury_transfers WHERE tenant_id = $1 AND correlation_id = $2`,
		tenantID, "corr-retry-1").Scan(&transferCount); err != nil {
		t.Fatalf("count query failed: %v", err)
	}
	if transferCount != 1 {
		t.Fatalf("expected exactly 1 treasury_transfers row for this correlation_id, got %d", transferCount)
	}
}

func TestPgStore_CreateAndGetBankAccount(t *testing.T) {
	cleanTables(t)
	s := testStore

	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)

	acct := newTestAccount(tenantID, uuid.New().String())
	if _, err := createBankAccount(t, s, ctx, acct); err != nil {
		t.Fatalf("CreateBankAccount failed: %v", err)
	}

	got, err := s.GetBankAccount(ctx, acct.BankAccountID)
	if err != nil {
		t.Fatalf("GetBankAccount failed: %v", err)
	}
	if got == nil {
		t.Fatal("expected bank account to be found")
	}
	if got.AccountName != acct.AccountName {
		t.Fatalf("expected account name %s, got %s", acct.AccountName, got.AccountName)
	}
}

func TestPgStore_RLS_TenantIsolation(t *testing.T) {
	cleanTables(t)
	s := testStore

	tenantA := uuid.New().String()
	tenantB := uuid.New().String()
	ctxA := svcmiddleware.WithTenant(context.Background(), tenantA)
	ctxB := svcmiddleware.WithTenant(context.Background(), tenantB)

	acctA := newTestAccount(tenantA, uuid.New().String())
	if _, err := createBankAccount(t, s, ctxA, acctA); err != nil {
		t.Fatalf("CreateBankAccount (tenant A) failed: %v", err)
	}

	// Query tenant A's account while scoped to tenant B's context — must return nil/error
	got, err := s.GetBankAccount(ctxB, acctA.BankAccountID)
	if err != nil && err != domain.ErrIdentityMissing {
		t.Fatalf("GetBankAccount under tenant B's context returned an unexpected error: %v", err)
	}
	if got != nil {
		t.Fatal("tenant isolation failure: tenant B was able to read tenant A's bank account")
	}

	// Verify Tenant B cannot change Tenant A's account
	_, err = s.SuspendBankAccount(ctxB, domain.SuspendAccountParams{BankAccountID: acctA.BankAccountID, TenantID: tenantB, Reason: "x", ActorPrincipalID: "ops-b"})
	if err == nil {
		t.Fatal("tenant isolation failure: tenant B was able to update tenant A's status")
	}
}

// TestPgStore_CreateTreasuryTransfer_Isolation proves tenant B cannot
// read tenant A's treasury transfer, and a transfer genuinely created
// under tenant A's context is readable back under that same context.
func TestPgStore_CreateTreasuryTransfer_Isolation(t *testing.T) {
	cleanTables(t)
	s := testStore

	tenantA := uuid.New().String()
	tenantB := uuid.New().String()
	ctxA := svcmiddleware.WithTenant(context.Background(), tenantA)
	ctxB := svcmiddleware.WithTenant(context.Background(), tenantB)

	acctA1 := newTestAccount(tenantA, uuid.New().String())
	acctA2 := newTestAccount(tenantA, uuid.New().String())
	if _, err := createBankAccount(t, s, ctxA, acctA1); err != nil {
		t.Fatalf("failed to create source account A1: %v", err)
	}
	if _, err := createBankAccount(t, s, ctxA, acctA2); err != nil {
		t.Fatalf("failed to create target account A2: %v", err)
	}
	fundAccount(t, ctxA, acctA1.TenantID, acctA1.BankAccountID, "1000000000", time.Now().UTC().Add(-time.Hour)) // TR-02

	created, _, err := s.CreateTreasuryTransfer(ctxA, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		ValueDate: tr15ValueDate, Purpose: tr15Purpose,
		TenantID: tenantA, SourceBankAccountID: acctA1.BankAccountID, TargetBankAccountID: acctA2.BankAccountID,
		Amount: "200", CurrencyCode: "USD", CorrelationID: "valid-transfer", MakerPrincipalID: "maker-1",
	})
	if err != nil {
		t.Fatalf("transfer creation failed: %v", err)
	}

	// Tenant B, holding tenant A's transfer_id, must not be able to read it.
	if got, err := s.GetTreasuryTransfer(ctxB, tenantB, created.TransferID); err == nil {
		t.Fatalf("tenant isolation failure: tenant B read tenant A's treasury transfer: %+v", got)
	}

	// Tenant A must still read its own.
	own, err := s.GetTreasuryTransfer(ctxA, tenantA, created.TransferID)
	if err != nil {
		t.Fatalf("tenant A must still read its own transfer: %v", err)
	}
	if own.Status != domain.TransferPendingApproval {
		t.Fatalf("expected a freshly created transfer to be PENDING_APPROVAL, got %q", own.Status)
	}
}

// stopEmbedded stops the embedded server and removes its runtime directory.
func stopEmbedded(pg *embeddedpostgres.EmbeddedPostgres, runtimePath string) {
	_ = pg.Stop()
	if runtimePath != "" {
		_ = os.RemoveAll(runtimePath)
	}
}
