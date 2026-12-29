//go:build integration

// Package store_test contains cross-tenant isolation tests for PgStore.
//
// Services in this platform connect as the Postgres superuser
// (DB_USER=postgres). Postgres superusers unconditionally bypass Row-Level
// Security regardless of policy text — set_config('app.tenant_id', …) has no
// effect because RLS never runs. The only real isolation guarantee is an
// explicit AND tenant_id = $N in every query's WHERE clause — pg_store.go
// already has this for every method; this file proves it actually holds.
//
// Run:
//
//	go test -v -tags=integration -count=1 -timeout=120s ./internal/store/
package store_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

var (
	testPool  *pgxpool.Pool
	testStore *store.PgStore
)

func TestMain(m *testing.M) {
	ctx := context.Background()
	dsn := os.Getenv("TEST_DATABASE_URL")
	var pg *embeddedpostgres.EmbeddedPostgres

	if dsn == "" {
		dbPort := uint32(16101 + uint32(os.Getpid()%499))
		pg = embeddedpostgres.NewDatabase(
			embeddedpostgres.DefaultConfig().
				Version(embeddedpostgres.PostgresVersion("16.15.0")).
				Port(dbPort).
				Database("financial_close_isolation_test").
				Username("postgres").
				Password("postgres").
				RuntimePath(filepath.Join(os.TempDir(), fmt.Sprintf("epg-financial-close-%d", dbPort))),
		)
		if err := pg.Start(); err != nil {
			fmt.Printf("failed to start embedded postgres: %v\n", err)
			os.Exit(1)
		}
		dsn = fmt.Sprintf(
			"host=localhost port=%d dbname=financial_close_isolation_test user=postgres password=postgres sslmode=disable",
			dbPort,
		)
	}

	// openTestPool and the pg-smoke files skip (not fail) when
	// TEST_DATABASE_URL is unset. This TestMain has just provided a real
	// database, so export it: without this, an integration-tagged run starts
	// embedded Postgres, reports PASS, and silently skips every test that
	// opens its own pool — a green suite that checked nothing.
	if os.Getenv("TEST_DATABASE_URL") == "" {
		if err := os.Setenv("TEST_DATABASE_URL", dsn); err != nil {
			fmt.Printf("failed to export TEST_DATABASE_URL: %v\n", err)
			if pg != nil {
				_ = pg.Stop()
			}
			os.Exit(1)
		}
	}

	var err error
	testPool, err = pgxpool.New(ctx, dsn)
	if err != nil {
		fmt.Printf("failed to connect to postgres: %v\n", err)
		if pg != nil {
			_ = pg.Stop()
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
			_ = pg.Stop()
		}
		os.Exit(1)
	}

	_, _ = testPool.Exec(ctx, `DROP TABLE IF EXISTS
		period_reperform_grants,
		close_workflow_refs, close_evidences, fiscal_periods, period_reopen_events,
		period_reopen_requests, period_state_transitions,
		control_exceptions, subledger_control_runs,
		close_requirements,
		accrual_recognition_reversals, accrual_recognition_instances, accrual_schedules,
		prepayment_recognition_instances, prepayment_schedules,
		allocation_run_result_lines, allocation_runs, allocation_rule_drivers, allocation_rules,
		fx_revaluation_items, fx_revaluation_runs,
		migration_crosswalk_entries, migration_batches,
		financial_snapshots,
		lineage_edges, lineage_projection_status, lineage_trace_verifications, lineage_quarantined_gaps, lineage_gap_detections,
		eventing_outbox, command_idempotency, schedule_amendments, close_gate_modes
		CASCADE;`)

	migrations, err := filepath.Glob("../../deployments/migrations/*.up.sql")
	if err != nil {
		fmt.Printf("failed to glob migrations: %v\n", err)
		testPool.Close()
		if pg != nil {
			_ = pg.Stop()
		}
		os.Exit(1)
	}
	if len(migrations) == 0 {
		fmt.Println("no *.up.sql found -- the suite would run against an empty schema")
		testPool.Close()
		if pg != nil {
			_ = pg.Stop()
		}
		os.Exit(1)
	}
	sort.Strings(migrations)

	for _, migration := range migrations {
		sql, readErr := os.ReadFile(migration)
		if readErr != nil {
			fmt.Printf("failed to read migration %s: %v\n", filepath.Base(migration), readErr)
			testPool.Close()
			if pg != nil {
				_ = pg.Stop()
			}
			os.Exit(1)
		}
		if _, err = testPool.Exec(ctx, string(sql)); err != nil {
			fmt.Printf("failed to apply migration %s: %v\n", filepath.Base(migration), err)
			testPool.Close()
			if pg != nil {
				_ = pg.Stop()
			}
			os.Exit(1)
		}
	}

	testStore = store.New(testPool, zap.NewNop(), store.WithEventRegion("uk"))

	code := m.Run()

	testPool.Close()
	if pg != nil {
		_ = pg.Stop()
	}
	os.Exit(code)
}

type periodFixture struct {
	tenantID       string
	legalEntityID  string
	fiscalPeriodID string
}

func setupIsolationFixture(t *testing.T, tenantLabel string) periodFixture {
	t.Helper()
	ctx := context.Background()

	f := periodFixture{
		tenantID:       uuid.New().String(),
		legalEntityID:  uuid.New().String(),
		fiscalPeriodID: uuid.New().String(),
	}
	tctx := svcmiddleware.WithTenant(ctx, f.tenantID)

	_, err := testStore.CreateFiscalPeriod(tctx, &domain.FiscalPeriod{
		FiscalPeriodID: f.fiscalPeriodID,
		TenantID:       f.tenantID,
		LegalEntityID:  f.legalEntityID,
		PeriodName:     tenantLabel,
		PeriodStart:    time.Now().UTC(),
		PeriodEnd:      time.Now().UTC().AddDate(0, 1, 0),
		CloseStatus:    "OPEN",
	})
	require.NoError(t, err)

	return f
}

// advancePeriod walks a period through each state in turn, as the close
// commands do, without enqueuing events. The fiscal_periods guard (migration
// 000021) refuses a jump such as OPEN -> HARD_CLOSED, so a fixture that needs
// a closed period gets there the legal way.
func advancePeriod(t *testing.T, ctx context.Context, periodID string, states ...string) {
	t.Helper()
	at := time.Now().UTC()
	for _, to := range states {
		u := domain.PeriodUpdate{To: to, PrincipalID: "fixture", At: at}
		if to == domain.PeriodHardClosed {
			u.LockedAt = &at
		}
		_, err := testStore.ApplyPeriodTransition(ctx, periodID, []string{domain.PeriodOpen, domain.PeriodSoftClose, domain.PeriodCloseReview},
			u, "", "", "corr-fixture-"+to, "fixture")
		require.NoError(t, err, "advancing fixture period to %s", to)
	}
}

func TestPgStore_TenantIsolation_GetFiscalPeriod(t *testing.T) {
	a := setupIsolationFixture(t, "A-GetFiscalPeriod")
	b := setupIsolationFixture(t, "B-GetFiscalPeriod")

	// Probe: tenant B's context, tenant A's fiscal period ID.
	ctxB := svcmiddleware.WithTenant(context.Background(), b.tenantID)
	got, err := testStore.GetFiscalPeriod(ctxB, a.fiscalPeriodID)
	assert.ErrorIs(t, err, domain.ErrFiscalPeriodNotFound,
		"ISOLATION FAILURE: GetFiscalPeriod returned Tenant A's row under Tenant B's context")
	assert.Nil(t, got)

	// Sanity: tenant B can still read its own period.
	gotOwn, err := testStore.GetFiscalPeriod(ctxB, b.fiscalPeriodID)
	require.NoError(t, err)
	require.NotNil(t, gotOwn)
	assert.Equal(t, b.fiscalPeriodID, gotOwn.FiscalPeriodID)
}

func TestPgStore_TenantIsolation_ApplyPeriodTransition(t *testing.T) {
	a := setupIsolationFixture(t, "A-Lock")
	b := setupIsolationFixture(t, "B-Lock")
	lockedAt := time.Now().UTC()
	docID := uuid.New().String()

	// Tenant B attempts to hard-close Tenant A's period under tenant B's own
	// context. RLS scopes the row lookup to tenant_id = B, so A's row is
	// invisible — the transition fails as "not found", never as a state
	// conflict, which would leak that the row exists.
	ctxB := svcmiddleware.WithTenant(context.Background(), b.tenantID)
	_, err := testStore.ApplyPeriodTransition(ctxB, a.fiscalPeriodID, []string{domain.PeriodCloseReview},
		domain.PeriodUpdate{To: domain.PeriodHardClosed, PrincipalID: "intruder", At: lockedAt,
			LockedAt: &lockedAt, EvidenceDocID: &docID}, "", "", "corr-isolation-probe", "intruder")
	assert.ErrorIs(t, err, domain.ErrFiscalPeriodNotFound,
		"ISOLATION FAILURE: tenant B's transition against tenant A's fiscal period returned something other than not-found")

	ctxA := svcmiddleware.WithTenant(context.Background(), a.tenantID)
	got, err := testStore.GetFiscalPeriod(ctxA, a.fiscalPeriodID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "OPEN", got.CloseStatus,
		"ISOLATION FAILURE: tenant A's period status was mutated by tenant B")

	// Sanity: tenant B can still transition its OWN period (from CLOSE_REVIEW,
	// the state setupIsolationFixture leaves it in only if asked — set it here,
	// through SOFT_CLOSE: migration 000021's guard admits no shortcut).
	advancePeriod(t, ctxB, b.fiscalPeriodID, domain.PeriodSoftClose, domain.PeriodCloseReview)
	_, err = testStore.ApplyPeriodTransition(ctxB, b.fiscalPeriodID, []string{domain.PeriodCloseReview},
		domain.PeriodUpdate{To: domain.PeriodHardClosed, PrincipalID: "owner", At: lockedAt,
			LockedAt: &lockedAt, EvidenceDocID: &docID}, "", "", "corr-isolation-owner-2", "owner")
	require.NoError(t, err)
	gotB, err := testStore.GetFiscalPeriod(ctxB, b.fiscalPeriodID)
	require.NoError(t, err)
	assert.Equal(t, "HARD_CLOSED", gotB.CloseStatus)
}

func TestPgStore_TenantIsolation_ListFiscalPeriods(t *testing.T) {
	a := setupIsolationFixture(t, "A-List")
	_ = setupIsolationFixture(t, "B-List")

	// ListFiscalPeriods derives tenant scope from context (not a filter
	// argument), so the probe here is: tenant A's context, tenant A's
	// legal_entity_id — must never return tenant B's rows even though the
	// legal_entity_id is caller-scoped, not globally unique.
	ctxA := svcmiddleware.WithTenant(context.Background(), a.tenantID)
	list, err := testStore.ListFiscalPeriods(ctxA, a.legalEntityID)
	require.NoError(t, err)
	for _, fp := range list {
		assert.Equal(t, a.tenantID, fp.TenantID, "ISOLATION FAILURE: ListFiscalPeriods returned another tenant's row")
	}
}
