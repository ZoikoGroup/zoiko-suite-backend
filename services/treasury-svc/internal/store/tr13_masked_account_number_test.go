//go:build integration

package store_test

// Tracker TR-13 (treasury A3) against real Postgres. BNK-01: "sensitive
// values are never exposed in ordinary list/log/search APIs". The database
// refuses a new masked account number that is not masked (migration 000021);
// a value stored before TR-13 is masked by every read and does not stop the
// account's other commands.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

func TestTR13_TheDatabaseRefusesAnUnmaskedNumber(t *testing.T) {
	cleanTables(t)
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)

	for _, bad := range []string{"12345678", "****12345", "XXXX1234", "**12*34"} {
		acct := newTestAccount(tenant, uuid.NewString())
		acct.AccountStatus = domain.BankAccountPendingVerification
		acct.MaskedAccountNumber = bad
		if _, err := testStore.CreateBankAccount(ctx, acct); err == nil {
			t.Errorf("stored %q as the masked number", bad)
		}
	}
	for _, good := range []string{"****1234", "*", ""} {
		acct := newTestAccount(tenant, uuid.NewString())
		acct.AccountStatus = domain.BankAccountPendingVerification
		acct.MaskedAccountNumber = good
		if _, err := testStore.CreateBankAccount(ctx, acct); err != nil {
			t.Errorf("refused %q: %v", good, err)
		}
	}

	acct := newTestAccount(tenant, uuid.NewString())
	if _, err := createBankAccount(t, testStore, ctx, acct); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.RotateAccountIdentifierToken(ctx, domain.RotateAccountTokenParams{
		BankAccountID: acct.BankAccountID, TenantID: tenant, NewMaskedAccountNumber: "87654321",
		NewBankIdentifier: acct.BankIdentifier, ActorPrincipalID: "ops-1",
	}); err == nil {
		t.Fatal("rotated to an unmasked number")
	}
	if _, err := testStore.RotateAccountIdentifierToken(ctx, domain.RotateAccountTokenParams{
		BankAccountID: acct.BankAccountID, TenantID: tenant, NewMaskedAccountNumber: "****4321",
		NewBankIdentifier: acct.BankIdentifier, ActorPrincipalID: "ops-1",
	}); err != nil {
		t.Fatalf("a masked rotation refused: %v", err)
	}
}

func TestTR13_ANumberStoredBeforeMaskingIsMaskedWhenRead(t *testing.T) {
	cleanTables(t)
	tenant := uuid.NewString()
	entity := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)
	acct := newTestAccount(tenant, entity)
	if _, err := createBankAccount(t, testStore, ctx, acct); err != nil {
		t.Fatal(err)
	}
	// As a caller could have stored it before TR-13: the real number in the
	// masked column, in the account and in its history.
	legacySQL(t, "bank_accounts", "trg_require_masked_account_number",
		`UPDATE bank_accounts SET masked_account_number = 'GB29NWBK60161331926819', token_version = token_version + 1
		 WHERE bank_account_id = '`+acct.BankAccountID+`'`)
	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO bank_account_history (history_id, bank_account_id, tenant_id, account_name, masked_account_number, bank_identifier,
			account_status, branch_ref, country, account_type, requested_operational_use, token_version, changed_by_principal_id,
			suspend_reason, close_reason, effective_at)
		SELECT $1, bank_account_id, tenant_id, account_name, masked_account_number, bank_identifier, account_status, branch_ref,
			country, account_type, requested_operational_use, token_version, 'legacy', '', '', now() + interval '1 minute'
		FROM bank_accounts WHERE bank_account_id = $2`, uuid.NewString(), acct.BankAccountID); err != nil {
		t.Fatal(err)
	}
	const want = "******************6819"

	// A write that repeats the stored value (an UPDATE naming every column)
	// is not a new value and is not refused.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE bank_accounts SET masked_account_number = masked_account_number WHERE bank_account_id = $1`, acct.BankAccountID); err != nil {
		t.Fatalf("an unchanged legacy value refused: %v", err)
	}

	got, err := testStore.GetBankAccount(ctx, acct.BankAccountID)
	if err != nil || got.MaskedAccountNumber != want {
		t.Fatalf("GetBankAccount: %v %q", err, got.MaskedAccountNumber)
	}
	list, err := testStore.ListBankAccounts(ctx, entity)
	if err != nil || len(list) != 1 || list[0].MaskedAccountNumber != want {
		t.Fatalf("ListBankAccounts: %v %+v", err, list)
	}
	asOf, err := testStore.GetBankAccountAsOf(ctx, tenant, acct.BankAccountID, time.Now().Add(time.Hour))
	if err != nil || asOf == nil || asOf.MaskedAccountNumber != want {
		t.Fatalf("GetBankAccountAsOf: %v %+v", err, asOf)
	}

	// Its other commands still work, and what they return and record is
	// masked.
	suspended, err := testStore.SuspendBankAccount(ctx, domain.SuspendAccountParams{
		BankAccountID: acct.BankAccountID, TenantID: tenant, Reason: "review", ActorPrincipalID: "ops-1"})
	if err != nil || suspended.MaskedAccountNumber != want {
		t.Fatalf("suspend: %v %+v", err, suspended)
	}
	var events int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM eventing_outbox WHERE convert_from(payload, 'UTF8') LIKE '%NWBK6016%'`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("%d events carry the real number", events)
	}
	var history int
	if err := testPool.QueryRow(context.Background(), `
		SELECT count(*) FROM bank_account_history WHERE bank_account_id = $1 AND changed_by_principal_id = 'ops-1'
		AND masked_account_number = $2`, acct.BankAccountID, want).Scan(&history); err != nil {
		t.Fatal(err)
	}
	if history != 1 {
		t.Fatalf("the suspension's history row does not hold the masked number (%d)", history)
	}
	if strings.Contains(suspended.MaskedAccountNumber, "NWBK") {
		t.Fatal("real number returned")
	}
}
