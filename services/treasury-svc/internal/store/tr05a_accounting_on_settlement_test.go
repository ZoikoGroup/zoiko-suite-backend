//go:build integration

package store_test

// T8 containment (ZS-FIN-CTO-002, tracker TR-05a) against real Postgres: a
// cross-entity transfer's journal and intercompany pairing are recorded only
// once BNK-07 reports its payment settled; journals posted at submission
// before this rule are kept, reported as such, and not paired until the
// payment settles.

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/treasury-svc/internal/domain"
)

func tr05aCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// tr05aLegacyPosted makes a submitted cross-entity transfer look like one
// posted at submission before migration 000026: LEDGER_POSTED with a journal,
// no settlement, no recorded basis. The constraint is lifted for the write
// and put back NOT VALID, as the migration left it.
func tr05aLegacyPosted(t *testing.T, transferID, journalID string) {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed below
	for _, q := range []string{
		`ALTER TABLE treasury_transfers DROP CONSTRAINT treasury_transfers_accounting_after_settlement`,
		`UPDATE treasury_transfers SET status = 'LEDGER_POSTED', source_journal_id = '` + journalID + `' WHERE transfer_id = '` + transferID + `'`,
		`ALTER TABLE treasury_transfers ADD CONSTRAINT treasury_transfers_accounting_after_settlement
			CHECK (status NOT IN ('LEDGER_POSTED', 'INTERCOMPANY_PAIRED') OR settled_at IS NOT NULL) NOT VALID`,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
}

// Before settlement the store refuses both ledger steps with
// ErrTransferAwaitingSettlement; BNK-07's settlement, through the real
// consumer, lets them run once, on the SETTLEMENT basis, and the
// ledger-posted event carries the settlement it was posted on.
func TestTR05a_TheLedgerStepsWaitForSettlement(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(true)
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "journal-1", "executor-1"); !errors.Is(err, domain.ErrTransferAwaitingSettlement) {
		t.Fatalf("post before settlement: want ErrTransferAwaitingSettlement, got %v", err)
	}
	if got := x.get(tr.TransferID); got.Status != domain.TransferSubmitted || got.SourceJournalID != "" || got.AccountingBasis != "" {
		t.Fatalf("a refused posting changed the transfer: %+v", got)
	}
	if n := x.outboxCount(tr.TransferID, tr16Prefix+"ledger-posted"); n != 0 {
		t.Fatalf("ledger-posted emitted %d times before settlement", n)
	}

	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	posted, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "journal-1", "executor-1")
	if err != nil || posted.AccountingBasis != domain.AccountingBasisSettlement {
		t.Fatalf("post after settlement: %+v %v", posted, err)
	}
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "journal-1", "executor-1"); !errors.Is(err, domain.ErrInvalidTransferTransition) {
		t.Fatalf("a second posting: want ErrInvalidTransferTransition, got %v", err)
	}
	if _, err := testStore.MarkTransferIntercompanyPaired(x.ctx, x.tenantID, tr.TransferID, "ic-1", "executor-1"); err != nil {
		t.Fatal(err)
	}
	done, err := testStore.CompleteSettledTransfer(x.ctx, x.tenantID, tr.TransferID)
	if err != nil || done.Status != domain.TransferCompleted || done.AccountingBasis != domain.AccountingBasisSettlement {
		t.Fatalf("complete: %+v %v", done, err)
	}
	if n := x.outboxCount(tr.TransferID, tr16Prefix+"ledger-posted"); n != 1 {
		t.Fatalf("ledger-posted emitted %d times, want once", n)
	}
	var basis, paymentID, dataSchema string
	if err := testPool.QueryRow(context.Background(), `SELECT convert_from(payload, 'UTF8')::jsonb->'data'->>'accounting_basis',
		convert_from(payload, 'UTF8')::jsonb->'data'->>'settlement_payment_id',
		convert_from(payload, 'UTF8')::jsonb->>'dataschema'
		FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = $2`, tr.TransferID, tr16Prefix+"ledger-posted").Scan(&basis, &paymentID, &dataSchema); err != nil {
		t.Fatal(err)
	}
	if basis != "SETTLEMENT" || paymentID == "" || !strings.HasSuffix(dataSchema, ":1.1.0") {
		t.Fatalf("ledger-posted: basis %q payment %q dataschema %q (want schema 1.1.0)", basis, paymentID, dataSchema)
	}
	// A same-entity transfer has no journal, settled or not.
	same := x.submitted(false)
	recordSettlement(t, x.tenantID, same.TransferID)
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, same.TransferID, "journal-same", "executor-1"); !errors.Is(err, domain.ErrInvalidTransferTransition) {
		t.Fatalf("same-entity posting: want ErrInvalidTransferTransition, got %v", err)
	}
	// Another tenant cannot post it.
	other := uuid.NewString()
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, other, tr.TransferID, "journal-x", "executor-1"); !errors.Is(err, domain.ErrTransferNotFound) {
		t.Fatalf("another tenant: want ErrTransferNotFound, got %v", err)
	}
}

// The database refuses the ledger steps without settlement, whatever path
// writes them, and stores no basis but SETTLEMENT, and none without a journal.
func TestTR05a_TheDatabaseRefusesAccountingBeforeSettlement(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(true)
	bg := context.Background()
	for name, q := range map[string]string{
		"ledger posted, not settled":       `UPDATE treasury_transfers SET status = 'LEDGER_POSTED', source_journal_id = 'j' WHERE transfer_id = $1`,
		"intercompany paired, not settled": `UPDATE treasury_transfers SET status = 'INTERCOMPANY_PAIRED', source_journal_id = 'j' WHERE transfer_id = $1`,
		"unknown basis":                    `UPDATE treasury_transfers SET source_journal_id = 'j', accounting_basis = 'SUBMISSION' WHERE transfer_id = $1`,
		"basis without a journal":          `UPDATE treasury_transfers SET accounting_basis = 'SETTLEMENT' WHERE transfer_id = $1`,
	} {
		if _, err := testPool.Exec(bg, q, tr.TransferID); tr05aCode(err) != "23514" {
			t.Errorf("%s: want check violation 23514, got %v", name, err)
		}
	}
}

// A journal posted at submission before this rule: reported as SUBMISSION,
// not paired until the payment settles, then paired and completed without a
// second journal, keeping its basis.
func TestTR05a_AJournalPostedAtSubmissionWaitsForSettlement(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(true)
	tr05aLegacyPosted(t, tr.TransferID, "journal-legacy")

	if got := x.get(tr.TransferID); got.AccountingBasis != domain.AccountingBasisSubmission || got.Status != domain.TransferLedgerPosted {
		t.Fatalf("legacy journal: basis %q status %s, want SUBMISSION, LEDGER_POSTED", got.AccountingBasis, got.Status)
	}
	if _, err := testStore.MarkTransferIntercompanyPaired(x.ctx, x.tenantID, tr.TransferID, "ic-1", "executor-1"); !errors.Is(err, domain.ErrTransferAwaitingSettlement) {
		t.Fatalf("pair before settlement: want ErrTransferAwaitingSettlement, got %v", err)
	}

	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	if got := x.get(tr.TransferID); got.SettledAt == nil || got.Status != domain.TransferLedgerPosted {
		t.Fatalf("settlement of a legacy posting must be recorded: %+v", got)
	}
	if _, err := testStore.MarkTransferIntercompanyPaired(x.ctx, x.tenantID, tr.TransferID, "ic-1", "executor-1"); err != nil {
		t.Fatal(err)
	}
	done, err := testStore.CompleteSettledTransfer(x.ctx, x.tenantID, tr.TransferID)
	if err != nil || done.Status != domain.TransferCompleted || done.AccountingBasis != domain.AccountingBasisSubmission || done.SourceJournalID != "journal-legacy" {
		t.Fatalf("legacy completion: %+v %v", done, err)
	}
}

// A legacy posting the bank returns can still be returned (the inventory
// keeps it), and a resubmission keeps its journal: when it settles,
// general-ledger-svc answers the same journal, which keeps its SUBMISSION
// basis. A journal first posted on settlement keeps SETTLEMENT the same way.
func TestTR05a_AResubmissionKeepsTheEarlierJournal(t *testing.T) {
	x := newTR05(t)
	legacy := x.submitted(true)
	tr05aLegacyPosted(t, legacy.TransferID, "journal-legacy")
	settledFirst := x.submitted(true)
	x.report(uuid.NewString(), settledFirst.TransferID, "SETTLED", false)
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, settledFirst.TransferID, "journal-s", "executor-1"); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		id, journal, basis string
	}{{legacy.TransferID, "journal-legacy", domain.AccountingBasisSubmission}, {settledFirst.TransferID, "journal-s", domain.AccountingBasisSettlement}} {
		x.report(uuid.NewString(), c.id, "RETURNED", false)
		again, err := testStore.ResolveTreasuryTransfer(x.ctx, domain.ResolveTreasuryTransferParams{
			TenantID: x.tenantID, TransferID: c.id, Resolution: domain.ResolutionResubmit, Note: "retry", ActorPrincipalID: "maker-1",
		})
		if err != nil {
			t.Fatal(err)
		}
		if again.SourceJournalID != c.journal || again.AccountingBasis != c.basis || again.SettledAt != nil {
			t.Fatalf("resubmitted %s: journal %q basis %q settled %v; want the earlier journal and basis kept, settlement cleared",
				c.id, again.SourceJournalID, again.AccountingBasis, again.SettledAt)
		}
		if _, err := testStore.ApproveTreasuryTransfer(x.ctx, domain.ApproveTreasuryTransferParams{TenantID: x.tenantID, TransferID: c.id, CheckerPrincipalID: "checker-2"}); err != nil {
			t.Fatal(err)
		}
		if _, err := testStore.AuthorizeTreasuryTransfer(x.ctx, domain.AuthorizeTreasuryTransferParams{TenantID: x.tenantID, TransferID: c.id, AuthorizerPrincipalID: "authorizer-2"}); err != nil {
			t.Fatal(err)
		}
		if _, err := testStore.MarkTransferSubmitted(x.ctx, x.tenantID, c.id, "attempt-2-"+c.id, "executor-1"); err != nil {
			t.Fatal(err)
		}
		if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, c.id, c.journal, "executor-1"); !errors.Is(err, domain.ErrTransferAwaitingSettlement) {
			t.Fatalf("resubmission posted before its own settlement: %v", err)
		}
		recordSettlement(t, x.tenantID, c.id)
		posted, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, c.id, c.journal, "executor-1")
		if err != nil || posted.AccountingBasis != c.basis {
			t.Fatalf("re-posted %s: %+v %v, want basis %s", c.id, posted, err, c.basis)
		}
	}
}

// Two Execute calls racing after settlement record the journal once.
func TestTR05a_ConcurrentPostingsRecordOneJournal(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(true)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "journal-1", "executor-1")
		}(i)
	}
	wg.Wait()
	ok := 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case !errors.Is(err, domain.ErrInvalidTransferTransition):
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if ok != 1 || x.outboxCount(tr.TransferID, tr16Prefix+"ledger-posted") != 1 {
		t.Fatalf("%d postings recorded, %d events; want exactly one", ok, x.outboxCount(tr.TransferID, tr16Prefix+"ledger-posted"))
	}
}

// Migration 000026 down is refused while a basis is recorded; without one it
// reverts, and up applies again. Run in a transaction that is rolled back.
func TestTR05a_MigrationDownAndUp(t *testing.T) {
	x := newTR05(t)
	tr := x.submitted(true)
	x.report(uuid.NewString(), tr.TransferID, "SETTLED", false)
	if _, err := testStore.MarkTransferLedgerPosted(x.ctx, x.tenantID, tr.TransferID, "journal-1", "executor-1"); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000026_transfer_accounting_on_settlement.down.sql"), read("000026_transfer_accounting_on_settlement.up.sql")
	ctx := context.Background()

	refused := func() error {
		tx, err := testPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx) //nolint:errcheck // never committed; releases the DDL locks even on failure
		_, err = tx.Exec(ctx, down)
		return err
	}
	if refused() == nil {
		t.Fatal("down ran while a SETTLEMENT basis is recorded")
	}

	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rolled back on purpose
	for _, q := range []string{
		`SET LOCAL session_replication_role = replica`, // completed rows are otherwise immutable
		`UPDATE treasury_transfers SET accounting_basis = NULL`,
		down, up,
	} {
		if _, err := tx.Exec(ctx, q); err != nil {
			t.Fatalf("down/up: %v", err)
		}
	}
}
