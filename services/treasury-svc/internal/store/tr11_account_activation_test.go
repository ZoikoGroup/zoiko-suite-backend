//go:build integration

package store_test

// Tracker TR-11 (treasury A2) against real Postgres: "Draft →
// PendingVerification → Active". An account is created
// PENDING_VERIFICATION and becomes ACTIVE when its ownership is verified;
// the database refuses ACTIVE without ownership evidence (migration 000019).

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

// createBankAccount is the fixture for an account a test needs: one it
// wants ACTIVE is created PENDING_VERIFICATION and verified by a different
// principal, the only way an account becomes ACTIVE since TR-11. Other
// statuses are created as asked. The (created, error) result is
// CreateBankAccount's.
func createBankAccount(t *testing.T, st *store.PgStore, ctx context.Context, acct *domain.BankAccount) (bool, error) {
	t.Helper()
	wantActive := acct.AccountStatus == domain.BankAccountActive
	if wantActive {
		acct.AccountStatus = domain.BankAccountPendingVerification
		if acct.CreatedByPrincipalID == "" {
			acct.CreatedByPrincipalID = "fixture-creator" // TR-12: a verifiable account has a known creator
		}
	}
	created, err := st.CreateBankAccount(ctx, acct)
	if err != nil || !created || !wantActive {
		return created, err
	}
	if _, err := st.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{
		BankAccountID: acct.BankAccountID, TenantID: acct.TenantID,
		VerificationMethod: "TEST_FIXTURE", EvidenceRef: "fixture-evidence", VerifiedByPrincipalID: "fixture-verifier",
	}); err != nil {
		return created, err
	}
	got, err := st.GetBankAccount(svcmiddleware.WithTenant(ctx, acct.TenantID), acct.BankAccountID)
	if err != nil {
		return created, err
	}
	*acct = *got
	return created, nil
}

// legacyActivate makes an account ACTIVE without ownership evidence, as
// accounts created before TR-11 are, bypassing migration 000019's guard.
func legacyActivate(t *testing.T, bankAccountID string) {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	for _, q := range []string{
		`ALTER TABLE bank_accounts DISABLE TRIGGER trg_require_ownership_evidence_for_activation`,
		`UPDATE bank_accounts SET account_status = 'ACTIVE' WHERE bank_account_id = '` + bankAccountID + `'`,
		`ALTER TABLE bank_accounts ENABLE TRIGGER trg_require_ownership_evidence_for_activation`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTR11_AnAccountIsActiveOnlyOnceItsOwnershipIsVerified(t *testing.T) {
	cleanTables(t)
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)
	acct := newTestAccount(tenant, uuid.NewString())
	acct.AccountStatus = domain.BankAccountPendingVerification
	if _, err := testStore.CreateBankAccount(ctx, acct); err != nil {
		t.Fatal(err)
	}
	if acct.AccountStatus != domain.BankAccountPendingVerification {
		t.Fatalf("created %s", acct.AccountStatus)
	}
	if _, err := testStore.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{
		BankAccountID: acct.BankAccountID, TenantID: tenant, VerificationMethod: "BANK_LETTER", EvidenceRef: "doc-1", VerifiedByPrincipalID: "checker-1",
	}); err != nil {
		t.Fatal(err)
	}
	got, err := testStore.GetBankAccount(ctx, acct.BankAccountID)
	if err != nil || got.AccountStatus != domain.BankAccountActive {
		t.Fatalf("verified: %+v %v", got, err)
	}
	// History records the activation; the event carries both statuses.
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1
		AND event_type LIKE '%ownership-verified' AND convert_from(payload, 'UTF8') LIKE '%"previous_account_status":"PENDING_VERIFICATION"%'
		AND convert_from(payload, 'UTF8') LIKE '%"account_status":"ACTIVE"%'`, acct.BankAccountID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("ownership-verified event with the activation: %d %v", n, err)
	}
	asOf, err := testStore.GetBankAccountAsOf(ctx, tenant, acct.BankAccountID, got.UpdatedAt)
	if err != nil || asOf.AccountStatus != domain.BankAccountActive {
		t.Fatalf("history after activation: %+v %v", asOf, err)
	}

	// Re-verification of an ACTIVE account keeps it ACTIVE and supersedes
	// the evidence.
	if _, err := testStore.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{
		BankAccountID: acct.BankAccountID, TenantID: tenant, VerificationMethod: "BANK_API", EvidenceRef: "doc-2", VerifiedByPrincipalID: "checker-2",
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := testStore.GetBankAccount(ctx, acct.BankAccountID); got.AccountStatus != domain.BankAccountActive {
		t.Fatalf("re-verified: %s", got.AccountStatus)
	}
}

// A suspended account verified again stays suspended: verification is not
// reactivation. A closed one cannot be verified.
func TestTR11_VerificationDoesNotReopenOrReactivate(t *testing.T) {
	cleanTables(t)
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)
	acct := newTestAccount(tenant, uuid.NewString())
	if _, err := createBankAccount(t, testStore, ctx, acct); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.SuspendBankAccount(ctx, domain.SuspendAccountParams{TenantID: tenant, BankAccountID: acct.BankAccountID, Reason: "fraud review", ActorPrincipalID: "ops-1"}); err != nil {
		t.Fatal(err)
	}
	verify := func() error {
		_, err := testStore.VerifyBankAccountOwnership(ctx, domain.VerifyOwnershipParams{
			BankAccountID: acct.BankAccountID, TenantID: tenant, VerificationMethod: "BANK_LETTER", EvidenceRef: "doc-3", VerifiedByPrincipalID: "checker-1",
		})
		return err
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	if got, _ := testStore.GetBankAccount(ctx, acct.BankAccountID); got.AccountStatus != domain.BankAccountSuspended {
		t.Fatalf("suspended then verified: %s", got.AccountStatus)
	}
	if _, err := testStore.CloseBankAccount(ctx, domain.CloseAccountParams{TenantID: tenant, BankAccountID: acct.BankAccountID, Reason: "closed", ActorPrincipalID: "ops-1"}); err != nil {
		t.Fatal(err)
	}
	if err := verify(); !errors.Is(err, domain.ErrInvalidTransition) {
		t.Fatalf("verify a closed account: %v", err)
	}
}

// The database refuses ACTIVE without ownership evidence, by insert or from
// PENDING_VERIFICATION, whatever path writes it. Reactivation and accounts
// already ACTIVE are not affected.
func TestTR11_TheDatabaseRefusesActiveWithoutOwnershipEvidence(t *testing.T) {
	cleanTables(t)
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)

	direct := newTestAccount(tenant, uuid.NewString()) // ACTIVE
	if _, err := testStore.CreateBankAccount(ctx, direct); err == nil || !strings.Contains(err.Error(), "ownership evidence") {
		t.Fatalf("created ACTIVE without evidence: %v", err)
	}

	pending := newTestAccount(tenant, uuid.NewString())
	pending.AccountStatus = domain.BankAccountPendingVerification
	if _, err := testStore.CreateBankAccount(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE bank_accounts SET account_status = 'ACTIVE' WHERE bank_account_id = $1`, pending.BankAccountID); err == nil {
		t.Fatal("PENDING_VERIFICATION moved to ACTIVE without evidence")
	}

	// Only CURRENT evidence counts. superseded_by may point at evidence of
	// another account, so an account can be left holding nothing but
	// superseded evidence; that is no ownership proof.
	other := newTestAccount(tenant, uuid.NewString())
	if _, err := createBankAccount(t, testStore, ctx, other); err != nil {
		t.Fatal(err)
	}
	otherEvidence, err := testStore.ListOwnershipEvidence(ctx, tenant, other.BankAccountID)
	if err != nil || len(otherEvidence) != 1 {
		t.Fatalf("other account evidence: %v %+v", err, otherEvidence)
	}
	staleID := uuid.NewString()
	if _, err := testPool.Exec(context.Background(), `
		INSERT INTO bank_account_ownership_evidence (evidence_id, bank_account_id, tenant_id, verification_method, evidence_ref, verified_by_principal_id)
		VALUES ($1, $2, $3, 'MANUAL', 'stale-evidence', 'checker-1')`, staleID, pending.BankAccountID, tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE bank_account_ownership_evidence SET superseded_by = $1 WHERE evidence_id = $2`,
		otherEvidence[0].EvidenceID, staleID); err != nil {
		t.Fatal(err)
	}
	if _, err := testPool.Exec(context.Background(), `UPDATE bank_accounts SET account_status = 'ACTIVE' WHERE bank_account_id = $1`, pending.BankAccountID); err == nil {
		t.Fatal("PENDING_VERIFICATION moved to ACTIVE on superseded evidence only")
	}
}
