//go:build integration

package store_test

// TR-16c (treasury B9/B38; CTO directive ZS-FIN-CTO-002 T14) against real Postgres: a cross-entity transfer's maker,
// approver and authorizer are three different people, in the service and in the database (migration 000028).

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// tr16cApproved creates a cross-entity transfer by maker-1 and has checker-1 approve it.
func tr16cApproved(t *testing.T) (context.Context, string, string) {
	t.Helper()
	tenantID := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	src, tgt := seedTransferPair(t, ctx, tenantID)
	transfer, _, err := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: typeFor(true),
		ValueDate: tr15ValueDate, Purpose: tr15Purpose, TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt,
		Amount: "5000000", CurrencyCode: "USD", IsCrossEntity: true, CorrelationID: "corr-tr16c", MakerPrincipalID: "maker-1",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: transfer.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	return ctx, tenantID, transfer.TransferID
}

func tr16cAuthorize(ctx context.Context, tenantID, id, who string) (*domain.TreasuryTransfer, error) {
	return testStore.AuthorizeTreasuryTransfer(ctx, domain.AuthorizeTreasuryTransferParams{TenantID: tenantID, TransferID: id, AuthorizerPrincipalID: who})
}

func tr16cEvents(t *testing.T, tenantID, id string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2
		AND event_type LIKE '%.authorized'`, tenantID, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The approver cannot authorize; nothing changes and nothing is published; a third person can.
func TestTR16c_TheApproverCannotAuthorize(t *testing.T) {
	cleanTables(t)
	ctx, tenantID, id := tr16cApproved(t)
	if _, err := tr16cAuthorize(ctx, tenantID, id, "checker-1"); !errors.Is(err, domain.ErrTransferAuthorizerIsApprover) {
		t.Fatalf("the approver authorizes: %v, want ErrTransferAuthorizerIsApprover", err)
	}
	if _, err := tr16cAuthorize(ctx, tenantID, id, "maker-1"); !errors.Is(err, domain.ErrTransferSelfAuthorization) {
		t.Fatalf("the maker authorizes: %v, want ErrTransferSelfAuthorization", err)
	}
	got, err := testStore.GetTreasuryTransfer(ctx, tenantID, id)
	if err != nil || got.Status != domain.TransferApproved || got.AuthorizerPrincipalID != "" {
		t.Fatalf("after the refusals: %+v %v", got, err)
	}
	if n := tr16cEvents(t, tenantID, id); n != 0 {
		t.Fatalf("a refused authorization published %d events", n)
	}
	authorized, err := tr16cAuthorize(ctx, tenantID, id, "authorizer-1")
	if err != nil || authorized.Status != domain.TransferAuthorized || authorized.AuthorizerPrincipalID != "authorizer-1" ||
		authorized.CheckerPrincipalID != "checker-1" || authorized.MakerPrincipalID != "maker-1" {
		t.Fatalf("a third person authorizes: %+v %v", authorized, err)
	}
	if n := tr16cEvents(t, tenantID, id); n != 1 {
		t.Fatalf("authorized events: %d, want 1", n)
	}
}

// The approver and a third person race: the approver never succeeds (refused as the approver, or as too late), and the
// third person wins once.
func TestTR16c_ARaceStillNeedsAThirdPerson(t *testing.T) {
	cleanTables(t)
	ctx, tenantID, id := tr16cApproved(t)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			who := "checker-1"
			if i%2 == 1 {
				who = "authorizer-1"
			}
			_, errs[i] = tr16cAuthorize(ctx, tenantID, id, who)
		}(i)
	}
	wg.Wait()
	won := 0
	for i, err := range errs {
		switch {
		case i%2 == 0 && !errors.Is(err, domain.ErrTransferAuthorizerIsApprover) && !errors.Is(err, domain.ErrInvalidTransferTransition):
			t.Errorf("approver #%d: %v", i, err) // refused as the approver, or because the third person already authorized
		case i%2 == 1 && err == nil:
			won++
		case i%2 == 1 && !errors.Is(err, domain.ErrInvalidTransferTransition):
			t.Errorf("third person #%d: %v", i, err)
		}
	}
	if won != 1 {
		t.Fatalf("third-person wins: %d, want 1", won)
	}
	got, _ := testStore.GetTreasuryTransfer(ctx, tenantID, id)
	if got.AuthorizerPrincipalID != "authorizer-1" || tr16cEvents(t, tenantID, id) != 1 {
		t.Fatalf("after the race: %+v", got)
	}
}

func tr16cConstraint(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code + " " + pg.ConstraintName
	}
	return ""
}

func tr16cInTx(t *testing.T, fn func(tx pgx.Tx) error) error {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // never committed
	return fn(tx)
}

// The database refuses the approver as authorizer whatever writes the row, and refuses moving the approver onto the
// authorizer; a legacy row authorized by its approver before 000028 still moves on (only the setting write is bound).
func TestTR16c_TheDatabaseHoldsTheRule(t *testing.T) {
	cleanTables(t)
	ctx, tenantID, id := tr16cApproved(t)
	bg := context.Background()
	const want = "23514 sod_transfer_authorizer_not_approver"

	err := tr16cInTx(t, func(tx pgx.Tx) error {
		_, err := tx.Exec(bg, `UPDATE treasury_transfers SET status = 'AUTHORIZED', authorizer_principal_id = checker_principal_id
			WHERE tenant_id = $1 AND transfer_id = $2`, tenantID, id)
		return err
	})
	if got := tr16cConstraint(err); got != want {
		t.Fatalf("raw authorization by the approver: %v (%q)", err, got)
	}
	// Valid control: the same write by a third person succeeds.
	if err := tr16cInTx(t, func(tx pgx.Tx) error {
		_, err := tx.Exec(bg, `UPDATE treasury_transfers SET status = 'AUTHORIZED', authorizer_principal_id = 'authorizer-9'
			WHERE tenant_id = $1 AND transfer_id = $2`, tenantID, id)
		return err
	}); err != nil {
		t.Fatalf("raw authorization by a third person: %v", err)
	}

	if _, err := tr16cAuthorize(ctx, tenantID, id, "authorizer-1"); err != nil {
		t.Fatal(err)
	}
	err = tr16cInTx(t, func(tx pgx.Tx) error {
		_, err := tx.Exec(bg, `UPDATE treasury_transfers SET checker_principal_id = authorizer_principal_id WHERE tenant_id = $1 AND transfer_id = $2`, tenantID, id)
		return err
	})
	if got := tr16cConstraint(err); got != want {
		t.Fatalf("moving the approver onto the authorizer: %v (%q)", err, got)
	}

	// A legacy row (authorized by its approver before 000028, written here with the trigger off) can still move on:
	// the rule binds the write that sets the approver or the authorizer.
	if err := tr16cInTx(t, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bg, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		if _, err := tx.Exec(bg, `UPDATE treasury_transfers SET authorizer_principal_id = checker_principal_id WHERE tenant_id = $1 AND transfer_id = $2`, tenantID, id); err != nil {
			return err
		}
		if _, err := tx.Exec(bg, `SET LOCAL session_replication_role = origin`); err != nil {
			return err
		}
		_, err := tx.Exec(bg, `UPDATE treasury_transfers SET status = 'SUBMITTED', submitted_by_principal_id = 'executor-1', dispatch_rail_profile_id = 'rp', dispatch_rail_profile_digest = 'rd', updated_at = now() WHERE tenant_id = $1 AND transfer_id = $2`, tenantID, id)
		return err
	}); err != nil {
		t.Fatalf("a legacy row moving on: %v", err)
	}
}

// Down restores 000010's rule (the approver may authorize again); up binds it once more.
func TestTR16c_MigrationDownAndUp(t *testing.T) {
	cleanTables(t)
	_, tenantID, id := tr16cApproved(t)
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000028_transfer_three_distinct_people.down.sql"), read("000028_transfer_three_distinct_people.up.sql")
	bg := context.Background()
	authorizeAsApprover := `UPDATE treasury_transfers SET status = 'AUTHORIZED', authorizer_principal_id = checker_principal_id
		WHERE tenant_id = $1 AND transfer_id = $2`
	err := tr16cInTx(t, func(tx pgx.Tx) error {
		if _, err := tx.Exec(bg, down); err != nil {
			t.Fatalf("down: %v", err)
		}
		if _, err := tx.Exec(bg, `SAVEPOINT s`); err != nil {
			return err
		}
		if _, err := tx.Exec(bg, authorizeAsApprover, tenantID, id); err != nil {
			t.Fatalf("after down the approver may authorize (000010's rule): %v", err)
		}
		if _, err := tx.Exec(bg, `ROLLBACK TO SAVEPOINT s`); err != nil {
			return err
		}
		if _, err := tx.Exec(bg, `UPDATE treasury_transfers SET authorizer_principal_id = maker_principal_id WHERE tenant_id = $1 AND transfer_id = $2`, tenantID, id); err == nil ||
			!strings.Contains(err.Error(), "authorizer cannot be the same principal as the maker") {
			t.Fatalf("after down the maker rule must remain: %v", err)
		}
		if _, err := tx.Exec(bg, `ROLLBACK TO SAVEPOINT s`); err != nil {
			return err
		}
		if _, err := tx.Exec(bg, up); err != nil {
			t.Fatalf("up again: %v", err)
		}
		_, err := tx.Exec(bg, authorizeAsApprover, tenantID, id)
		return err
	})
	if got := tr16cConstraint(err); got != "23514 sod_transfer_authorizer_not_approver" {
		t.Fatalf("after up: %v (%q)", err, got)
	}
}
