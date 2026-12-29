//go:build integration

package store_test

// BR-11a (SPEC_DEVIATIONS A12, entity scope). Security Architecture §3.6:
// "Entity Scope Is a Runtime Control"; Data Model §5.3: every material
// execution object resolves to one legal entity. A bank account belongs to one
// legal entity, so lines, runs and policies for it must all agree.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"zoiko.io/bank-reconciliation-svc/internal/domain"
	"zoiko.io/bank-reconciliation-svc/internal/exact"
)

func lineFor(t *testing.T, tenantID, leID, acctID, date string) error {
	t.Helper()
	parsed, err := time.Parse("2006-01-02", date)
	require.NoError(t, err)
	acct := "1000"
	_, err = testStore.CreateStatementLine(context.Background(), &domain.StatementLine{
		StatementLineID: uuid.New().String(), TenantID: tenantID, LegalEntityID: leID, BankAccountID: acctID,
		StatementDate: parsed, Amount: exact.Must("10"), CurrencyCode: "EUR", BankReference: "REF-" + uuid.New().String()[:6],
		GLCashAccountCode: &acct, Status: domain.StatementLineStatusUnmatched, CorrelationID: newCorr(),
	}, "ingestor-1")
	return err
}

func runFor(tenantID, leID, acctID, date, corr string) (*domain.ReconciliationRun, bool, error) {
	return testStore.StartRun(context.Background(), tenantID, domain.StartRunRequest{
		TenantID: tenantID, LegalEntityID: leID, BankAccountID: acctID, StatementDate: date, CorrelationID: corr,
	}, "creator-1")
}

// Another entity's line can't be put on an account that belongs to entity A.
func TestEntityScope_LineForAnotherEntitysAccountIsRefused(t *testing.T) {
	tenantID, entityA, entityB, acct := newTenant(), newLE(), newLE(), newAcct()
	require.NoError(t, lineFor(t, tenantID, entityA, acct, "2026-11-30"))
	require.ErrorIs(t, lineFor(t, tenantID, entityB, acct, "2026-11-30"), domain.ErrEntityScopeMismatch)
}

// A run for entity B can't be started on entity A's account.
func TestEntityScope_RunForAnotherEntitysAccountIsRefused(t *testing.T) {
	tenantID, entityA, entityB, acct := newTenant(), newLE(), newLE(), newAcct()
	require.NoError(t, lineFor(t, tenantID, entityA, acct, "2026-11-30"))
	_, _, err := runFor(tenantID, entityB, acct, "2026-11-30", newCorr())
	require.ErrorIs(t, err, domain.ErrEntityScopeMismatch)
}

// StartRun's idempotent retry must not hand entity A's run to a caller who
// asked (and was authorized) for entity B.
func TestEntityScope_StartRunRetryDoesNotCrossEntities(t *testing.T) {
	tenantID, entityA, entityB, acct := newTenant(), newLE(), newLE(), newAcct()
	corr := newCorr()
	first, created, err := runFor(tenantID, entityA, acct, "2026-11-30", corr)
	require.NoError(t, err)
	require.True(t, created)
	again, _, err := runFor(tenantID, entityA, acct, "2026-11-30", corr)
	require.NoError(t, err)
	require.Equal(t, first.RunID, again.RunID, "same entity: the idempotent retry still works")

	got, _, err := runFor(tenantID, entityB, acct, "2026-11-30", corr)
	require.ErrorIs(t, err, domain.ErrEntityScopeMismatch)
	require.Nil(t, got, "entity A's run must not be returned to entity B")
}

// A run can only be governed by its own entity's policy.
func TestEntityScope_BindPolicyOfAnotherEntityIsRefused(t *testing.T) {
	tenantID, entityA, entityB, acct := newTenant(), newLE(), newLE(), newAcct()
	run := mustRun(t, tenantID, entityA, acct, "2026-11-30", "creator-1")
	foreign := mustPolicy(t, tenantID, entityB, 10, exact.Must("1"), exact.Must("1000000"), "EUR")
	_, err := testStore.BindPolicy(context.Background(), tenantID, run.RunID, foreign.PolicyID)
	require.ErrorIs(t, err, domain.ErrEntityScopeMismatch)

	own := mustPolicy(t, tenantID, entityA, 0, exact.Must("0"), exact.Must("0"), "EUR")
	_, err = testStore.BindPolicy(context.Background(), tenantID, run.RunID, own.PolicyID)
	require.NoError(t, err)
}

// Defence in depth: a line already stored for another entity (data from
// before the constraint) is never frozen into this run; the freeze refuses.
func TestEntityScope_FreezeRefusesAMisScopedLegacyLine(t *testing.T) {
	tenantID, entityA, entityB, acct, date := newTenant(), newLE(), newLE(), newAcct(), "2026-11-30"
	require.NoError(t, lineFor(t, tenantID, entityA, acct, date))
	run := mustRun(t, tenantID, entityA, acct, date, "creator-1")

	// Simulate pre-BR-11a data: a line for entity B on the same account and
	// date, inserted with triggers bypassed on a dedicated connection.
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(context.Background(), `SET session_replication_role = replica`)
	require.NoError(t, err)
	_, err = conn.Exec(context.Background(), `
		INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
		                             amount, currency_code, bank_reference, status, gl_cash_account_code, correlation_id)
		VALUES ($1, $2, $3, $4, $5::date, 99, 'EUR', 'LEGACY', 'UNMATCHED', '1000', $6)`,
		uuid.New().String(), tenantID, entityB, acct, date, newCorr())
	_, _ = conn.Exec(context.Background(), `RESET session_replication_role`)
	require.NoError(t, err)

	_, _, err = testStore.FreezePopulation(context.Background(), tenantID, run.RunID, "freezer-1", newCorr(), emptyBook(), nil)
	require.ErrorIs(t, err, domain.ErrEntityScopeMismatch)
}

// An account existing data ties to two entities is a conflict: refused until a
// person resolves it, never guessed.
func TestEntityScope_LegacyConflictIsDetectedAndRefused(t *testing.T) {
	tenantID, entityA, entityB, acct := newTenant(), newLE(), newLE(), newAcct()
	conn, err := testPool.Acquire(context.Background())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(context.Background(), `SET session_replication_role = replica`)
	require.NoError(t, err)
	for _, le := range []string{entityA, entityB} {
		_, err = conn.Exec(context.Background(), `
			INSERT INTO statement_lines (statement_line_id, tenant_id, legal_entity_id, bank_account_id, statement_date,
			                             amount, currency_code, bank_reference, status, gl_cash_account_code, correlation_id)
			VALUES ($1, $2, $3, $4, '2026-11-01', 1, 'EUR', 'LEGACY', 'UNMATCHED', '1000', $5)`,
			uuid.New().String(), tenantID, le, acct, newCorr())
		require.NoError(t, err)
	}
	_, _ = conn.Exec(context.Background(), `RESET session_replication_role`)

	// The same backfill the migration runs.
	_, err = testPool.Exec(context.Background(), `SELECT backfill_bank_account_scopes()`)
	require.NoError(t, err)
	var conflict bool
	require.NoError(t, testPool.QueryRow(context.Background(),
		`SELECT conflict FROM bank_account_scopes WHERE tenant_id = $1 AND bank_account_id = $2`, tenantID, acct).Scan(&conflict))
	require.True(t, conflict)

	require.ErrorIs(t, lineFor(t, tenantID, entityA, acct, "2026-11-30"), domain.ErrBankAccountScopeConflict)
	_, _, err = runFor(tenantID, entityA, acct, "2026-11-30", newCorr())
	require.ErrorIs(t, err, domain.ErrBankAccountScopeConflict)
}

// Scope is per tenant: the same account id in another tenant is unrelated.
func TestEntityScope_IsPerTenant(t *testing.T) {
	acct := newAcct()
	require.NoError(t, lineFor(t, newTenant(), newLE(), acct, "2026-11-30"))
	require.NoError(t, lineFor(t, newTenant(), newLE(), acct, "2026-11-30"))
}

// BNK-01 verification of the registry: binds an unused account, upgrades an
// agreeing unverified binding, and refuses one that disagrees (never re-points).
func TestEntityScope_VerifyAgainstBNK01(t *testing.T) {
	ctx := context.Background()
	tenantID, entityA, entityB := newTenant(), newLE(), newLE()

	fresh := newAcct()
	sc, err := testStore.GetBankAccountScope(ctx, tenantID, fresh)
	require.NoError(t, err)
	require.Nil(t, sc, "an unused account has no scope")
	require.NoError(t, testStore.VerifyBankAccountScope(ctx, tenantID, fresh, entityA))
	sc, err = testStore.GetBankAccountScope(ctx, tenantID, fresh)
	require.NoError(t, err)
	require.True(t, sc.Verified())
	require.Equal(t, entityA, *sc.LegalEntityID)

	firstUse := newAcct()
	require.NoError(t, lineFor(t, tenantID, entityA, firstUse, "2026-11-30"))
	sc, _ = testStore.GetBankAccountScope(ctx, tenantID, firstUse)
	require.Equal(t, "first-use", sc.Source)
	require.NoError(t, testStore.VerifyBankAccountScope(ctx, tenantID, firstUse, entityA))
	sc, _ = testStore.GetBankAccountScope(ctx, tenantID, firstUse)
	require.True(t, sc.Verified(), "an agreeing unverified binding is upgraded")

	wrong := newAcct()
	require.NoError(t, lineFor(t, tenantID, entityB, wrong, "2026-11-30")) // bound to B on first use
	require.ErrorIs(t, testStore.VerifyBankAccountScope(ctx, tenantID, wrong, entityA), domain.ErrBankAccountScopeConflict)
	sc, _ = testStore.GetBankAccountScope(ctx, tenantID, wrong)
	require.Equal(t, entityB, *sc.LegalEntityID, "a disagreeing binding is refused, never silently re-pointed")
	require.Equal(t, "first-use", sc.Source)
}
