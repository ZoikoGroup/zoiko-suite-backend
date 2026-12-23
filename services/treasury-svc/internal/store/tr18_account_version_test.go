//go:build integration

package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// TR-18 (treasury A8): ZS-SVC-E-001 §4 "Mutable aggregates use
// expected-version/ETag semantics." A bank account's row_version starts at 1,
// every update adds one, and a command naming another version is refused
// with nothing written.

func tr18Account(t *testing.T) (context.Context, string, *domain.BankAccount) {
	t.Helper()
	cleanTables(t)
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	acct := newTestAccount(tenantID, uuid.New().String())
	if _, err := createBankAccount(t, testStore, ctx, acct); err != nil {
		t.Fatal(err)
	}
	return ctx, tenantID, acct
}

func tr18Get(t *testing.T, ctx context.Context, id string) *domain.BankAccount {
	t.Helper()
	a, err := testStore.GetBankAccount(ctx, id)
	if err != nil || a == nil {
		t.Fatalf("get account: %+v %v", a, err)
	}
	return a
}

func tr18Count(t *testing.T, ctx context.Context, query, id string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(ctx, query, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestTR18_EveryUpdateIsANewVersion(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	acct := newTestAccount(tenantID, uuid.New().String())
	acct.AccountStatus = domain.BankAccountPendingVerification
	if _, err := testStore.CreateBankAccount(ctx, acct); err != nil {
		t.Fatal(err)
	}
	if acct.RowVersion != 1 || tr18Get(t, ctx, acct.BankAccountID).RowVersion != 1 {
		t.Fatalf("a new account is at version %d, want 1", acct.RowVersion)
	}
	id := acct.BankAccountID
	ev, err := testStore.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{
		BankAccountID: id, TenantID: tenantID, VerificationMethod: "M", EvidenceRef: "r", VerifiedByPrincipalID: "verifier-1", ExpectedVersion: 1,
	})
	if err != nil || ev.AccountRowVersion != 2 {
		t.Fatalf("verify: %+v %v, want version 2", ev, err)
	}
	// A re-verification of an ACTIVE account is a new version too.
	ev, err = testStore.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{
		BankAccountID: id, TenantID: tenantID, VerificationMethod: "M", EvidenceRef: "r2", VerifiedByPrincipalID: "verifier-1", ExpectedVersion: 2,
	})
	if err != nil || ev.AccountRowVersion != 3 {
		t.Fatalf("re-verify: %+v %v, want version 3", ev, err)
	}
	v := int64(3)
	steps := []func() (*domain.BankAccount, error){
		func() (*domain.BankAccount, error) {
			return testStore.AmendBankAccountMetadata(ctx, domain.AmendBankAccountMetadataParams{BankAccountID: id, TenantID: tenantID, AccountName: "New", ActorPrincipalID: "ops", ExpectedVersion: v})
		},
		func() (*domain.BankAccount, error) {
			return testStore.ChangeOperationalUse(ctx, domain.ChangeOperationalUseParams{BankAccountID: id, TenantID: tenantID, RequestedOperationalUse: "PAYROLL", ActorPrincipalID: "ops", ExpectedVersion: v})
		},
		func() (*domain.BankAccount, error) {
			return testStore.SuspendBankAccount(ctx, domain.SuspendAccountParams{BankAccountID: id, TenantID: tenantID, Reason: "r", ActorPrincipalID: "ops", ExpectedVersion: v})
		},
		func() (*domain.BankAccount, error) {
			return testStore.ReactivateBankAccount(ctx, domain.ReactivateAccountParams{BankAccountID: id, TenantID: tenantID, ActorPrincipalID: "ops", ExpectedVersion: v})
		},
		func() (*domain.BankAccount, error) {
			return testStore.RotateAccountIdentifierToken(ctx, domain.RotateAccountTokenParams{BankAccountID: id, TenantID: tenantID, NewMaskedAccountNumber: "****9999", NewBankIdentifier: "SWIFT-TEST", ActorPrincipalID: "ops", ExpectedVersion: v})
		},
		func() (*domain.BankAccount, error) {
			return testStore.CloseBankAccount(ctx, domain.CloseAccountParams{BankAccountID: id, TenantID: tenantID, Reason: "r", ActorPrincipalID: "ops", ExpectedVersion: v})
		},
	}
	for i, step := range steps {
		got, err := step()
		if err != nil || got.RowVersion != v+1 {
			t.Fatalf("step %d at version %d: %+v %v, want version %d", i, v, got, err, v+1)
		}
		v++
	}
}

// Every command refuses a version the account is no longer at, names the
// current one, and writes nothing: no status change, history row or event.
func TestTR18_AStaleVersionChangesNothing(t *testing.T) {
	commands := map[string]func(context.Context, string, string, int64) error{
		"amend": func(ctx context.Context, tenant, id string, v int64) error {
			_, err := testStore.AmendBankAccountMetadata(ctx, domain.AmendBankAccountMetadataParams{BankAccountID: id, TenantID: tenant, AccountName: "X", ActorPrincipalID: "ops", ExpectedVersion: v})
			return err
		},
		"operational use": func(ctx context.Context, tenant, id string, v int64) error {
			_, err := testStore.ChangeOperationalUse(ctx, domain.ChangeOperationalUseParams{BankAccountID: id, TenantID: tenant, RequestedOperationalUse: "X", ActorPrincipalID: "ops", ExpectedVersion: v})
			return err
		},
		"suspend": func(ctx context.Context, tenant, id string, v int64) error {
			_, err := testStore.SuspendBankAccount(ctx, domain.SuspendAccountParams{BankAccountID: id, TenantID: tenant, Reason: "x", ActorPrincipalID: "ops", ExpectedVersion: v})
			return err
		},
		"close": func(ctx context.Context, tenant, id string, v int64) error {
			_, err := testStore.CloseBankAccount(ctx, domain.CloseAccountParams{BankAccountID: id, TenantID: tenant, Reason: "x", ActorPrincipalID: "ops", ExpectedVersion: v})
			return err
		},
		"rotate": func(ctx context.Context, tenant, id string, v int64) error {
			_, err := testStore.RotateAccountIdentifierToken(ctx, domain.RotateAccountTokenParams{BankAccountID: id, TenantID: tenant, NewMaskedAccountNumber: "****0000", NewBankIdentifier: "SWIFT-TEST", ActorPrincipalID: "ops", ExpectedVersion: v})
			return err
		},
		"verify": func(ctx context.Context, tenant, id string, v int64) error {
			_, err := testStore.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{BankAccountID: id, TenantID: tenant, VerificationMethod: "M", EvidenceRef: "r", VerifiedByPrincipalID: "verifier-2", ExpectedVersion: v})
			return err
		},
	}
	for name, run := range commands {
		ctx, tenantID, acct := tr18Account(t)
		id := acct.BankAccountID
		current := acct.RowVersion
		history := tr18Count(t, ctx, `SELECT count(*) FROM bank_account_history WHERE bank_account_id = $1`, id)
		evidence := tr18Count(t, ctx, `SELECT count(*) FROM bank_account_ownership_evidence WHERE bank_account_id = $1`, id)
		events := tr18Count(t, ctx, `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1`, id)

		err := run(ctx, tenantID, id, current-1)
		var stale *domain.StaleAccountVersionError
		if !errors.As(err, &stale) || stale.Current != current || !errors.Is(err, domain.ErrStaleAccountVersion) {
			t.Errorf("%s at version %d (account at %d): %v, want stale naming %d", name, current-1, current, err, current)
			continue
		}
		after := tr18Get(t, ctx, id)
		if after.RowVersion != current || after.AccountStatus != acct.AccountStatus || after.AccountName != acct.AccountName || after.MaskedAccountNumber != acct.MaskedAccountNumber {
			t.Errorf("%s: a refused command changed the account: %+v", name, after)
		}
		if h := tr18Count(t, ctx, `SELECT count(*) FROM bank_account_history WHERE bank_account_id = $1`, id); h != history {
			t.Errorf("%s: history rows %d -> %d", name, history, h)
		}
		if e := tr18Count(t, ctx, `SELECT count(*) FROM bank_account_ownership_evidence WHERE bank_account_id = $1`, id); e != evidence {
			t.Errorf("%s: evidence rows %d -> %d", name, evidence, e)
		}
		if e := tr18Count(t, ctx, `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1`, id); e != events {
			t.Errorf("%s: events %d -> %d", name, events, e)
		}
		// The current version is accepted.
		if err := run(ctx, tenantID, id, current); err != nil {
			t.Errorf("%s at the current version: %v", name, err)
		}
	}
}

// A stale version is reported before a status the command cannot apply to:
// either way the caller must read the account again.
func TestTR18_StaleIsReportedBeforeInvalidTransition(t *testing.T) {
	ctx, tenantID, acct := tr18Account(t)
	_, err := testStore.ReactivateBankAccount(ctx, domain.ReactivateAccountParams{BankAccountID: acct.BankAccountID, TenantID: tenantID, ActorPrincipalID: "ops", ExpectedVersion: acct.RowVersion + 5})
	if !errors.Is(err, domain.ErrStaleAccountVersion) {
		t.Fatalf("reactivate an ACTIVE account at a wrong version: %v, want stale", err)
	}
	_, err = testStore.ReactivateBankAccount(ctx, domain.ReactivateAccountParams{BankAccountID: acct.BankAccountID, TenantID: tenantID, ActorPrincipalID: "ops", ExpectedVersion: acct.RowVersion})
	if !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("reactivate an ACTIVE account at its version: %v, want invalid transition", err)
	}
	_, err = testStore.SuspendBankAccount(ctx, domain.SuspendAccountParams{BankAccountID: uuid.New().String(), TenantID: tenantID, Reason: "x", ActorPrincipalID: "ops", ExpectedVersion: 1})
	if !errors.Is(err, domain.ErrBankAccountNotFound) {
		t.Fatalf("suspend a missing account: %v, want not found", err)
	}
}

// Two people acting on the same version: exactly one command applies.
func TestTR18_ConcurrentCommandsOnOneVersion(t *testing.T) {
	ctx, tenantID, acct := tr18Account(t)
	v := acct.RowVersion
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_, errs[i] = testStore.SuspendBankAccount(ctx, domain.SuspendAccountParams{BankAccountID: acct.BankAccountID, TenantID: tenantID, Reason: "r", ActorPrincipalID: "ops", ExpectedVersion: v})
			} else {
				_, errs[i] = testStore.AmendBankAccountMetadata(ctx, domain.AmendBankAccountMetadataParams{BankAccountID: acct.BankAccountID, TenantID: tenantID, AccountName: "N", ActorPrincipalID: "ops", ExpectedVersion: v})
			}
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, domain.ErrStaleAccountVersion):
			t.Errorf("a losing command failed with %v, want stale", err)
		}
	}
	if ok != 1 || tr18Get(t, ctx, acct.BankAccountID).RowVersion != v+1 {
		t.Fatalf("%d commands applied at version %d, want exactly 1", ok, v)
	}
}

// The trigger sets the version: an UPDATE cannot choose or keep it.
func TestTR18_TheDatabaseSetsTheVersion(t *testing.T) {
	ctx, tenantID, acct := tr18Account(t)
	for _, set := range []string{"row_version = 99", "row_version = row_version", "account_name = 'raw'"} {
		before := tr18Get(t, ctx, acct.BankAccountID).RowVersion
		if _, err := testPool.Exec(ctx, "UPDATE bank_accounts SET "+set+" WHERE tenant_id = $1 AND bank_account_id = $2", tenantID, acct.BankAccountID); err != nil {
			t.Fatal(err)
		}
		if after := tr18Get(t, ctx, acct.BankAccountID).RowVersion; after != before+1 {
			t.Errorf("UPDATE SET %s: version %d -> %d, want %d", set, before, after, before+1)
		}
	}
}

// ExpectedVersion 0 is an internal, unconditional command; the API never
// sends it.
func TestTR18_VersionZeroIsUnconditional(t *testing.T) {
	ctx, tenantID, acct := tr18Account(t)
	got, err := testStore.SuspendBankAccount(ctx, domain.SuspendAccountParams{BankAccountID: acct.BankAccountID, TenantID: tenantID, Reason: "r", ActorPrincipalID: "ops"})
	if err != nil || got.RowVersion != acct.RowVersion+1 {
		t.Fatalf("unconditional suspend: %+v %v", got, err)
	}
}

// Reactivate needs a SUSPENDED account, so it is checked on its own.
func TestTR18_ReactivateRefusesAStaleVersion(t *testing.T) {
	ctx, tenantID, acct := tr18Account(t)
	suspended, err := testStore.SuspendBankAccount(ctx, domain.SuspendAccountParams{BankAccountID: acct.BankAccountID, TenantID: tenantID, Reason: "r", ActorPrincipalID: "ops", ExpectedVersion: acct.RowVersion})
	if err != nil {
		t.Fatal(err)
	}
	_, err = testStore.ReactivateBankAccount(ctx, domain.ReactivateAccountParams{BankAccountID: acct.BankAccountID, TenantID: tenantID, ActorPrincipalID: "ops", ExpectedVersion: suspended.RowVersion - 1})
	var stale *domain.StaleAccountVersionError
	if !errors.As(err, &stale) || stale.Current != suspended.RowVersion {
		t.Fatalf("reactivate at a stale version: %v", err)
	}
	if got := tr18Get(t, ctx, acct.BankAccountID); got.AccountStatus != domain.BankAccountSuspended || got.RowVersion != suspended.RowVersion {
		t.Fatalf("a refused reactivate changed the account: %+v", got)
	}
	if _, err := testStore.ReactivateBankAccount(ctx, domain.ReactivateAccountParams{BankAccountID: acct.BankAccountID, TenantID: tenantID, ActorPrincipalID: "ops", ExpectedVersion: suspended.RowVersion}); err != nil {
		t.Fatalf("reactivate at the current version: %v", err)
	}
}
