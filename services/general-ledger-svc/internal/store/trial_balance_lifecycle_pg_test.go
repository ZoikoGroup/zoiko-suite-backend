//go:build integration

package store_test

// ACC-15 against real Postgres: a dataset is generated at a watermark, validated against the ledger, supersedes the
// earlier validated dataset of its scope, records a mismatch instead of validating, and raises its events.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/general-ledger-svc/internal/domain"
)

func TestTrialBalanceLifecycle_RealDB(t *testing.T) {
	f := newW4Fixture(t)
	ctx := context.Background()
	d := domain.NewDate(2026, 9, 3)
	f.journal(t, "2026-09", "USD", d, dr("1200", 100.10), cr("4000", 100.10))

	a, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != domain.TrialBalanceGenerated || a.LedgerEntryWatermark == nil || *a.LedgerEntryWatermark == 0 ||
		*a.TotalDebit != "100.10" || *a.TotalCredit != "100.10" || *a.LineCount != 2 || a.BookID != nil {
		t.Fatalf("generation metadata: %+v", a)
	}
	got, err := f.s.GetTrialBalance(f.ctx, f.tenant, a.TrialBalanceSnapshotID)
	if err != nil || got.Status != domain.TrialBalanceGenerated || len(got.Lines) != 2 || *got.Lines[0].DebitTotal != "100.10" {
		t.Fatalf("read back: %+v %v", got, err)
	}

	va, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, a.TrialBalanceSnapshotID, "controller-1")
	if err != nil || va.Status != domain.TrialBalanceValidated || !va.Validation.Matched || va.Validation.LedgerTotalDebit != "100.10" {
		t.Fatalf("validate: %+v %v", va, err)
	}
	if again, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, a.TrialBalanceSnapshotID, "controller-1"); err != nil || again.Status != domain.TrialBalanceValidated {
		t.Fatalf("validating again returns it unchanged: %v", err)
	}

	// A newer watermark supersedes the earlier validated dataset of the scope.
	f.journal(t, "2026-09", "USD", d, dr("1200", 5), cr("4000", 5))
	b, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	vb, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, b.TrialBalanceSnapshotID, "controller-1")
	if err != nil || len(vb.Validation.Superseded) != 1 || vb.Validation.Superseded[0] != a.TrialBalanceSnapshotID {
		t.Fatalf("supersede: %+v %v", vb, err)
	}
	if old, _ := f.s.GetTrialBalance(f.ctx, f.tenant, a.TrialBalanceSnapshotID); old.Status != domain.TrialBalanceSuperseded || old.SupersededBy == nil || *old.SupersededBy != b.TrialBalanceSnapshotID {
		t.Fatalf("the earlier dataset is superseded by the newer: %+v", old)
	}
	if _, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, a.TrialBalanceSnapshotID, "controller-1"); !errors.Is(err, domain.ErrTrialBalanceSuperseded) {
		t.Fatalf("a superseded dataset is not validated again: %v", err)
	}

	// An older dataset is not validated over a newer validated one.
	c, _, _ := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", uuid.NewString())
	time.Sleep(5 * time.Millisecond)
	dd, _, _ := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "", "preparer-1", uuid.NewString())
	if _, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, dd.TrialBalanceSnapshotID, "controller-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, c.TrialBalanceSnapshotID, "controller-1"); !errors.Is(err, domain.ErrTrialBalanceNewerValidated) {
		t.Fatalf("older over newer: %v", err)
	}

	// Book scope: journals without a book are not in book X's dataset.
	x, _, err := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-09", "X", "preparer-1", uuid.NewString())
	if err != nil || len(x.Lines) != 0 || x.BookID == nil || *x.BookID != "X" {
		t.Fatalf("book scope: %+v %v", x, err)
	}

	// ACC-15 negative path 1: a ledger that disagrees with the journals is a recorded mismatch, not a validation.
	f.journal(t, "2026-10", "USD", d, dr("1200", 10), cr("4000", 10))
	if err := execLegacyLedger(ctx, f.pool, `
		INSERT INTO ledger_entries (ledger_entry_id, tenant_id, legal_entity_id, book_id, fiscal_period, journal_id, journal_line_id, line_number,
			account_code, debit_amount, credit_amount, currency_code, transaction_date, posting_date, correlation_id, created_at)
		VALUES ($1, $2, $3, '', '2026-10', $4, $5, 1, '1200', 4.00, 0, 'USD', '2026-10-01', '2026-10-01', 'stray', now())`,
		uuid.NewString(), f.tenant, f.entity, uuid.NewString(), uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	e, _, _ := f.s.CompileTrialBalance(f.ctx, f.tenant, f.entity, "2026-10", "", "preparer-1", uuid.NewString())
	ve, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, e.TrialBalanceSnapshotID, "controller-1")
	if !errors.Is(err, domain.ErrTrialBalanceMismatch) || ve == nil || ve.Validation.Matched || len(ve.Validation.Differences) != 1 ||
		ve.Validation.Differences[0].AccountCode != "1200" || ve.Validation.Differences[0].DifferenceNet != "-4.00" {
		t.Fatalf("mismatch: %+v %v", ve, err)
	}
	md, err := f.s.GetTrialBalanceMetadata(f.ctx, f.tenant, e.TrialBalanceSnapshotID)
	if err != nil || md.Snapshot.Status != domain.TrialBalanceGenerated || len(md.History) != 1 || md.History[0].EventType != "MISMATCH_DETECTED" {
		t.Fatalf("the mismatch is recorded and the dataset stays generated: %+v %v", md, err)
	}

	// A dataset compiled before its generation metadata existed cannot be validated.
	legacy := uuid.NewString()
	if _, err := f.pool.Exec(ctx, `INSERT INTO trial_balance_snapshots (trial_balance_snapshot_id, tenant_id, legal_entity_id, fiscal_period, ledger_watermark, compiled_at, compiled_by_principal_id)
		VALUES ($1, $2, $3, '2026-08', 0, now(), 'old')`, legacy, f.tenant, f.entity); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ValidateTrialBalance(f.ctx, f.tenant, legacy, "controller-1"); !errors.Is(err, domain.ErrTrialBalanceNotValidatable) {
		t.Fatalf("legacy: %v", err)
	}
	if _, err := f.s.GetTrialBalance(f.ctx, f.tenant, "not-a-uuid"); !errors.Is(err, domain.ErrTrialBalanceNotFound) {
		t.Fatalf("not found: %v", err)
	}

	seen := assertEventsMatchSchemas(t, f.pool, "com.zoikosuite.accounting.kernel.trial-balance.")
	if seen["com.zoikosuite.accounting.kernel.trial-balance.generated"] < 6 || seen["com.zoikosuite.accounting.kernel.trial-balance.validated"] != 3 ||
		seen["com.zoikosuite.accounting.kernel.trial-balance.mismatch-detected"] != 1 {
		t.Fatalf("events: %v", seen)
	}
}
