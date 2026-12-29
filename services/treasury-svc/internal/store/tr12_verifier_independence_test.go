//go:build integration

package store_test

// Tracker TR-12 (treasury A7) against real Postgres. BNK-01 SoD: "Creator
// cannot approve own high-risk ownership change where maker-checker
// applies". The verifier of an account's ownership, first or later, is never
// its creator; an account with no recorded creator cannot be verified; the
// database refuses both (migration 000020).

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// legacyEvidence writes an ownership evidence row the way data written
// before TR-12 could look (for instance recorded by the account's creator),
// superseding the current one. The TR-12 guard is off for that one insert.
func legacyEvidence(t *testing.T, tenantID, bankAccountID, verifiedBy string) {
	t.Helper()
	id := uuid.NewString()
	legacySQL(t, "bank_account_ownership_evidence", "trg_require_independent_ownership_verifier",
		`INSERT INTO bank_account_ownership_evidence (evidence_id, bank_account_id, tenant_id, verification_method, evidence_ref, verified_by_principal_id)
		 VALUES ('`+id+`', '`+bankAccountID+`', '`+tenantID+`', 'LEGACY', 'legacy-evidence', '`+verifiedBy+`')`,
		`UPDATE bank_account_ownership_evidence SET superseded_by = '`+id+`'
		 WHERE tenant_id = '`+tenantID+`' AND bank_account_id = '`+bankAccountID+`' AND evidence_id <> '`+id+`' AND superseded_by IS NULL`)
}

// legacyBlankCreator gives an account the empty creator of an account
// registered before migration 000003.
func legacyBlankCreator(t *testing.T, bankAccountID string) {
	t.Helper()
	legacySQL(t, "bank_accounts", "trg_reject_bank_account_creator_change",
		`UPDATE bank_accounts SET created_by_principal_id = '' WHERE bank_account_id = '`+bankAccountID+`'`)
}

// legacySQL runs statements with one trigger of one table disabled, in a
// single transaction.
func legacySQL(t *testing.T, table, trigger string, statements ...string) {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	qs := append([]string{`ALTER TABLE ` + table + ` DISABLE TRIGGER ` + trigger}, statements...)
	qs = append(qs, `ALTER TABLE `+table+` ENABLE TRIGGER `+trigger)
	for _, q := range qs {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTR12_TheVerifierIsNeverTheCreator(t *testing.T) {
	cleanTables(t)
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)
	verify := func(id, by string) error {
		_, err := testStore.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{
			BankAccountID: id, TenantID: tenant, VerificationMethod: "MICRO_DEPOSIT", EvidenceRef: "ev-" + by, VerifiedByPrincipalID: by})
		return err
	}
	evidenceCount := func(id string) int {
		var n int
		if err := testPool.QueryRow(context.Background(),
			`SELECT count(*) FROM bank_account_ownership_evidence WHERE bank_account_id = $1`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	acct := newTestAccount(tenant, uuid.NewString())
	acct.AccountStatus = domain.BankAccountPendingVerification
	acct.CreatedByPrincipalID = "maker-1"
	if _, err := testStore.CreateBankAccount(ctx, acct); err != nil {
		t.Fatal(err)
	}
	// The creator, also with stray whitespace, cannot verify.
	for _, by := range []string{"maker-1", " maker-1 "} {
		if err := verify(acct.BankAccountID, by); !errors.Is(err, domain.ErrSelfVerificationForbidden) {
			t.Fatalf("creator %q verified: %v", by, err)
		}
	}
	if n := evidenceCount(acct.BankAccountID); n != 0 {
		t.Fatalf("a refused verification left %d evidence rows", n)
	}
	got, _ := testStore.GetBankAccount(ctx, acct.BankAccountID)
	if got.AccountStatus != domain.BankAccountPendingVerification {
		t.Fatalf("a refused verification moved the account to %s", got.AccountStatus)
	}

	// An independent verifier activates it; re-verification is held to the
	// same rule: the creator cannot replace the standing evidence.
	if err := verify(acct.BankAccountID, "checker-1"); err != nil {
		t.Fatal(err)
	}
	if err := verify(acct.BankAccountID, "maker-1"); !errors.Is(err, domain.ErrSelfVerificationForbidden) {
		t.Fatalf("creator re-verified: %v", err)
	}
	current, err := testStore.ListOwnershipEvidence(ctx, tenant, acct.BankAccountID)
	if err != nil || len(current) != 1 || current[0].VerifiedByPrincipalID != "checker-1" || current[0].SupersededBy != nil {
		t.Fatalf("standing evidence changed: %v %+v", err, current)
	}
	if err := verify(acct.BankAccountID, "checker-2"); err != nil {
		t.Fatalf("an independent re-verification: %v", err)
	}
}

func TestTR12_AnAccountWithNoRecordedCreatorCannotBeVerified(t *testing.T) {
	cleanTables(t)
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)

	for _, status := range []string{domain.BankAccountPendingVerification, domain.BankAccountActive} {
		acct := newTestAccount(tenant, uuid.NewString())
		acct.AccountStatus = status // ACTIVE: verified by the fixture before its creator is blanked
		if _, err := createBankAccount(t, testStore, ctx, acct); err != nil {
			t.Fatal(err)
		}
		legacyBlankCreator(t, acct.BankAccountID)
		_, err := testStore.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{
			BankAccountID: acct.BankAccountID, TenantID: tenant, VerificationMethod: "MICRO_DEPOSIT", EvidenceRef: "ev", VerifiedByPrincipalID: "anyone"})
		if !errors.Is(err, domain.ErrAccountCreatorUnknown) {
			t.Fatalf("%s account with no creator verified: %v", status, err)
		}
		got, _ := testStore.GetBankAccount(ctx, acct.BankAccountID)
		if got.AccountStatus != status {
			t.Fatalf("status moved from %s to %s", status, got.AccountStatus)
		}
	}
}

func TestTR12_TheDatabaseRefusesADependentVerifier(t *testing.T) {
	cleanTables(t)
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)
	acct := newTestAccount(tenant, uuid.NewString())
	acct.AccountStatus = domain.BankAccountPendingVerification
	acct.CreatedByPrincipalID = "maker-1"
	if _, err := testStore.CreateBankAccount(ctx, acct); err != nil {
		t.Fatal(err)
	}
	insert := func(accountTenant, verifier string) error {
		_, err := testPool.Exec(context.Background(), `
			INSERT INTO bank_account_ownership_evidence (evidence_id, bank_account_id, tenant_id, verification_method, evidence_ref, verified_by_principal_id)
			VALUES ($1, $2, $3, 'MANUAL', 'raw', $4)`, uuid.NewString(), acct.BankAccountID, accountTenant, verifier)
		return err
	}
	for name, err := range map[string]error{
		"creator":                    insert(tenant, "maker-1"),
		"creator with whitespace":    insert(tenant, "  maker-1"),
		"blank verifier":             insert(tenant, "  "),
		"evidence in another tenant": insert(uuid.NewString(), "checker-1"),
	} {
		if err == nil {
			t.Errorf("%s: evidence accepted", name)
		}
	}
	if err := insert(tenant, "checker-1"); err != nil {
		t.Fatalf("an independent verifier refused: %v", err)
	}

	// The creator cannot be blanked or changed to make a verifier look independent.
	for _, creator := range []string{"", "checker-1"} {
		if _, err := testPool.Exec(context.Background(),
			`UPDATE bank_accounts SET created_by_principal_id = $1 WHERE bank_account_id = $2`, creator, acct.BankAccountID); err == nil {
			t.Errorf("creator changed to %q", creator)
		}
	}
	// Writing the same value is not a change.
	if _, err := testPool.Exec(context.Background(),
		`UPDATE bank_accounts SET created_by_principal_id = 'maker-1' WHERE bank_account_id = $1`, acct.BankAccountID); err != nil {
		t.Fatalf("unchanged creator refused: %v", err)
	}
	// A legacy account with no creator cannot be verified in the database either.
	legacyBlankCreator(t, acct.BankAccountID)
	if err := insert(tenant, "checker-2"); err == nil {
		t.Fatal("evidence accepted for an account with no recorded creator")
	}
}
