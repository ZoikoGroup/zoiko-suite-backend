//go:build integration

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

// TR-15 (A26): a transfer carries a value date and purpose (ZS-SVC-E-001
// BNK-09 required inputs), and its approval binds them (§2 invariant 21).

// The value date and purpose every transfer fixture in this package uses.
const (
	tr15ValueDate = "2099-12-31"
	tr15Purpose   = "test transfer"
)

func tr15Fixture(t *testing.T) (context.Context, string, string, string) {
	t.Helper()
	cleanTables(t)
	tenantID := uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	src, tgt := seedTransferPair(t, ctx, tenantID)
	return ctx, tenantID, src, tgt
}

func tr15Create(t *testing.T, ctx context.Context, tenantID, src, tgt, corr, valueDate, purpose string, draft bool) *domain.TreasuryTransfer {
	t.Helper()
	tr, _, err := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt, Amount: "125.5", CurrencyCode: "USD",
		CorrelationID: corr, MakerPrincipalID: "maker-1", SaveAsDraft: draft, ValueDate: valueDate, Purpose: purpose,
	})
	if err != nil {
		t.Fatalf("create %s: %v", corr, err)
	}
	return tr
}

func TestTR15_CreatePersistsValueDateAndPurpose(t *testing.T) {
	ctx, tenantID, src, tgt := tr15Fixture(t)
	tr := tr15Create(t, ctx, tenantID, src, tgt, "tr15-create", "2027-01-04", "sweep | to operating", false)
	if tr.ValueDate != "2027-01-04" || tr.Purpose != "sweep | to operating" {
		t.Fatalf("created %q / %q", tr.ValueDate, tr.Purpose)
	}
	// A transfer's hash also covers its type (v4, Q1) and charge bearer (v5, Q7); an untyped, bearer-less one keeps v3.
	if !strings.HasPrefix(tr.ProtectedFieldHash, "v5:") {
		t.Fatalf("hash %q: a new typed transfer with a charge bearer must carry the v5 hash", tr.ProtectedFieldHash)
	}
	got, err := testStore.GetTreasuryTransfer(ctx, tenantID, tr.TransferID)
	if err != nil || got.ValueDate != "2027-01-04" || got.Purpose != "sweep | to operating" {
		t.Fatalf("read back: %+v, %v", got, err)
	}
	// The column is a DATE, not text.
	var dataType string
	if err := testPool.QueryRow(ctx, `SELECT pg_typeof(value_date)::text FROM treasury_transfers WHERE transfer_id = $1`, tr.TransferID).Scan(&dataType); err != nil || dataType != "date" {
		t.Fatalf("value_date column type %q, %v", dataType, err)
	}
	// A retry of the create returns the original, value date and purpose included.
	again, created, err := testStore.CreateTreasuryTransfer(ctx, domain.CreateTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		TenantID: tenantID, SourceBankAccountID: src, TargetBankAccountID: tgt, Amount: "125.5", CurrencyCode: "USD",
		CorrelationID: "tr15-create", MakerPrincipalID: "maker-1", ValueDate: "2027-01-04", Purpose: "sweep | to operating",
	})
	if err != nil || created || again.TransferID != tr.TransferID || again.ValueDate != "2027-01-04" {
		t.Fatalf("retry: %+v created=%v err=%v", again, created, err)
	}

	var event struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal([]byte(legacyEventTypeOf(t, ctx, tenantID, tr.TransferID, "com.zoikosuite.treasury.treasury-transfer.created")), &event); err != nil {
		t.Fatal(err)
	}
	if event.Data["value_date"] != "2027-01-04" || event.Data["purpose"] != "sweep | to operating" {
		t.Fatalf("created event data %v: want value_date and purpose", event.Data)
	}
}

func TestTR15_AmendRebindsValueDateAndPurpose(t *testing.T) {
	ctx, tenantID, src, tgt := tr15Fixture(t)
	draft := tr15Create(t, ctx, tenantID, src, tgt, "tr15-amend", "2027-01-04", "first", true)
	amended, err := testStore.AmendTreasuryTransfer(ctx, domain.AmendTreasuryTransferParams{ChargeBearer: domain.ChargeBearerOur, TransferType: domain.TransferTypeSweep,
		TenantID: tenantID, TransferID: draft.TransferID, SourceBankAccountID: src, TargetBankAccountID: tgt,
		Amount: "125.5", CurrencyCode: "USD", ActorPrincipalID: "maker-1", ValueDate: "2027-02-01", Purpose: "second",
	})
	if err != nil || amended.ValueDate != "2027-02-01" || amended.Purpose != "second" {
		t.Fatalf("amend: %+v, %v", amended, err)
	}
	if amended.ProtectedFieldHash == draft.ProtectedFieldHash {
		t.Fatal("amending the value date and purpose left the protected hash unchanged")
	}
	if _, err := testStore.SubmitTransferForApproval(ctx, domain.SubmitTransferForApprovalParams{TenantID: tenantID, TransferID: draft.TransferID, ActorPrincipalID: "maker-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: draft.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatalf("approving the amended transfer: %v", err)
	}
}

// A value date or purpose changed by a write that bypassed the service
// invalidates the approval (§2 invariant 21).
func TestTR15_ApproveRefusesAChangedValueDateOrPurpose(t *testing.T) {
	ctx, tenantID, src, tgt := tr15Fixture(t)
	for i, change := range []string{
		`value_date = value_date + 1`,
		`value_date = NULL`,
		`purpose = purpose || ' (edited)'`,
		`purpose = ''`,
	} {
		tr := tr15Create(t, ctx, tenantID, src, tgt, "tr15-tamper-"+string(rune('a'+i)), "2027-01-04", "original", false)
		if _, err := testPool.Exec(ctx, `UPDATE treasury_transfers SET `+change+` WHERE transfer_id = $1`, tr.TransferID); err != nil {
			t.Fatal(err)
		}
		if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); !errors.Is(err, domain.ErrTransferHashMismatch) {
			t.Errorf("%s: approve err = %v, want ErrTransferHashMismatch", change, err)
		}
		got, _ := testStore.GetTreasuryTransfer(ctx, tenantID, tr.TransferID)
		if err := testStore.VerifyTransferSubject(got); !errors.Is(err, domain.ErrTransferHashMismatch) {
			t.Errorf("%s: VerifyTransferSubject err = %v, want ErrTransferHashMismatch", change, err)
		}
	}
}

// Approving a transfer whose value date has passed would approve a payment
// that cannot be sent as approved. Since TR-15b4c "passed" means passed in every time zone: the UTC day
// before is still today west of UTC until 12:00 UTC (the exact bound: TestTR15b4c_TheStoreHoldsTheZoneBound).
func TestTR15_ApproveRefusesAPassedValueDate(t *testing.T) {
	ctx, tenantID, src, tgt := tr15Fixture(t)
	tr := tr15Create(t, ctx, tenantID, src, tgt, "tr15-passed", "2027-01-04", "original", false)
	passed := time.Now().UTC().AddDate(0, 0, -2).Format(time.DateOnly)
	today := time.Now().UTC().Format(time.DateOnly)
	setDate := func(d string) {
		t.Helper()
		hash := store.TransferSubjectHashForTest(tr.Amount, tr.CurrencyCode, tr.SourceBankAccountID, tr.TargetBankAccountID, d, tr.Purpose, tr.TransferType, tr.ChargeBearer)
		if _, err := testPool.Exec(ctx, `UPDATE treasury_transfers SET value_date = $2::date, protected_field_hash = $3 WHERE transfer_id = $1`, tr.TransferID, d, hash); err != nil {
			t.Fatal(err)
		}
	}
	setDate(passed)
	if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); !errors.Is(err, domain.ErrValueDatePassed) {
		t.Fatalf("approve with value date %s: err = %v, want ErrValueDatePassed", passed, err)
	}
	if got, _ := testStore.GetTreasuryTransfer(ctx, tenantID, tr.TransferID); got.Status != domain.TransferPendingApproval {
		t.Fatalf("status %s after a refused approval", got.Status)
	}
	setDate(today)
	if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); err != nil {
		t.Fatalf("a value date of today is approvable: %v", err)
	}
}

// A transfer created before TR-15 (v2 hash, no value date, no purpose, no type) still verifies, and since
// ZS-FIN-CTO-003 Q1 is refused approval as untyped: it is re-raised with a type.
func TestTR15_PreTR15TransferStillApproves(t *testing.T) {
	ctx, tenantID, src, tgt := tr15Fixture(t)
	tr := tr15Create(t, ctx, tenantID, src, tgt, "tr15-legacy", "2027-01-04", "original", false)
	v2 := legacyTransferHash("125.5", "USD", src, tgt)
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`SET LOCAL session_replication_role = replica`,
		`UPDATE treasury_transfers SET value_date = NULL, purpose = '', transfer_type = NULL, charge_bearer = NULL, protected_field_hash = '` + v2 + `' WHERE transfer_id = '` + tr.TransferID + `'`} {
		if _, err := tx.Exec(ctx, q); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := testStore.GetTreasuryTransfer(ctx, tenantID, tr.TransferID)
	if err := testStore.VerifyTransferSubject(got); err != nil {
		t.Fatalf("pre-TR-15 transfer must still verify: %v", err)
	}
	if _, err := approveTyped(ctx, domain.ApproveTreasuryTransferParams{TenantID: tenantID, TransferID: tr.TransferID, CheckerPrincipalID: "checker-1"}); !errors.Is(err, domain.ErrTransferTypeRequired) {
		t.Fatalf("pre-TR-15 untyped transfer approved: %v", err)
	}
}

// Migration 000022's purpose length limit holds even for a write that
// bypasses the service.
func TestTR15_PurposeLengthIsEnforcedByTheDatabase(t *testing.T) {
	ctx, tenantID, src, tgt := tr15Fixture(t)
	tr := tr15Create(t, ctx, tenantID, src, tgt, "tr15-length", "2027-01-04", "original", false)
	if _, err := testPool.Exec(ctx, `UPDATE treasury_transfers SET purpose = repeat('x', 500) WHERE transfer_id = $1`, tr.TransferID); err != nil {
		t.Fatalf("500 characters must fit: %v", err)
	}
	// char_length counts characters only in a UTF8 database (the deployed
	// one); the embedded test server may be initialised as SQL_ASCII.
	var encoding string
	if err := testPool.QueryRow(ctx, `SHOW server_encoding`).Scan(&encoding); err != nil {
		t.Fatal(err)
	}
	if encoding == "UTF8" {
		if _, err := testPool.Exec(ctx, `UPDATE treasury_transfers SET purpose = repeat('é', 500) WHERE transfer_id = $1`, tr.TransferID); err != nil {
			t.Fatalf("500 two-byte characters must fit: %v", err)
		}
	} else {
		t.Logf("server_encoding %s: the multi-byte case is covered by the domain test only", encoding)
	}
	if _, err := testPool.Exec(ctx, `UPDATE treasury_transfers SET purpose = repeat('x', 501) WHERE transfer_id = $1`, tr.TransferID); err == nil || !strings.Contains(err.Error(), "treasury_transfers_purpose_length") {
		t.Fatalf("501 characters: err = %v, want the purpose length check", err)
	}
}
