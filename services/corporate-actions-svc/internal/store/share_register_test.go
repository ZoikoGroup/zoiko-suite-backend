package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

func openSharePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := openTestPool(t)
	ctx := context.Background()
	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS ownership_snapshots, share_transactions, share_classes CASCADE; DROP FUNCTION IF EXISTS share_register_append_only();`)
	_, filename, _, _ := runtime.Caller(0)
	sql, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "../../deployments/migrations/000004_share_register.up.sql"))
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	if _, err := pool.Exec(ctx, string(sql)); err != nil {
		t.Fatalf("apply migration: %v", err)
	}
	return pool
}

type shareFixture struct {
	s     *store.PgStore
	ctx   context.Context
	class *domain.ShareClass
}

func newShareFixture(t *testing.T, authorized int64) *shareFixture {
	t.Helper()
	s := store.NewPgStore(openSharePool(t))
	ctx := tenantCtx("tenant-a")
	c := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "ORD", Name: "Ordinary", AuthorizedQuantity: authorized,
		VotingRights: true, CreatedBy: "secretary"}
	if err := s.CreateShareClass(ctx, c); err != nil {
		t.Fatalf("create class: %v", err)
	}
	return &shareFixture{s: s, ctx: ctx, class: c}
}

// run proposes, approves (by a different principal) and effects a transaction.
func (f *shareFixture) run(t *testing.T, typ domain.ShareTxnType, qty int64, from, to, date string) *domain.ShareTransaction {
	t.Helper()
	txn := f.propose(t, typ, qty, from, to, date)
	if _, err := f.s.ApproveShareTransaction(f.ctx, txn.TxnID, "approver"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	out, err := f.s.EffectShareTransaction(f.ctx, txn.TxnID, "secretary")
	if err != nil {
		t.Fatalf("effect %s %d: %v", typ, qty, err)
	}
	return out
}

func (f *shareFixture) propose(t *testing.T, typ domain.ShareTxnType, qty int64, from, to, date string) *domain.ShareTransaction {
	t.Helper()
	txn := &domain.ShareTransaction{LegalEntityID: "le-1", ShareClassID: f.class.ShareClassID, TxnType: typ, Quantity: qty,
		FromHolderID: from, ToHolderID: to, EffectiveDate: date, ResolutionID: "res-1", InstrumentRef: "instr-1", CreatedBy: "secretary"}
	if err := f.s.CreateShareTransaction(f.ctx, txn); err != nil {
		t.Fatalf("propose: %v", err)
	}
	return txn
}

func holderQty(ct *domain.CapTable, holder string) int64 {
	for _, c := range ct.Classes {
		for _, h := range c.Holders {
			if h.HolderID == holder {
				return h.Quantity
			}
		}
	}
	return 0
}

func TestShareRegister_IssueTransferCancelCapTable(t *testing.T) {
	f := newShareFixture(t, 1000)
	f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	f.run(t, domain.ShareTxnTransfer, 100, "alice", "bob", "2026-02-10")
	f.run(t, domain.ShareTxnCancel, 50, "alice", "", "2026-03-10")

	ct, err := f.s.CapTable(f.ctx, "le-1", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	if got := ct.Classes[0].IssuedQuantity; got != 550 {
		t.Fatalf("issued = %d, want 550", got)
	}
	if holderQty(ct, "alice") != 450 || holderQty(ct, "bob") != 100 {
		t.Fatalf("positions wrong: %+v", ct.Classes[0].Holders)
	}
	if !ct.Reconciled || ct.HolderIdentity != "UNVERIFIED" {
		t.Fatalf("reconciled=%v identity=%q", ct.Reconciled, ct.HolderIdentity)
	}

	// As of a date before the transfer and the cancellation, only the issue counts.
	early, err := f.s.CapTable(f.ctx, "le-1", "2026-01-31")
	if err != nil {
		t.Fatal(err)
	}
	if holderQty(early, "alice") != 600 || holderQty(early, "bob") != 0 || early.Classes[0].IssuedQuantity != 600 {
		t.Fatalf("as-of cap table wrong: %+v", early.Classes[0])
	}
}

func TestShareRegister_LifecycleGuards(t *testing.T) {
	f := newShareFixture(t, 1000)
	txn := f.propose(t, domain.ShareTxnIssue, 100, "", "alice", "2026-01-10")

	if _, err := f.s.EffectShareTransaction(f.ctx, txn.TxnID, "secretary"); !errors.Is(err, domain.ErrShareTxnWrongStatus) {
		t.Fatalf("effect before approval: %v, want wrong status", err)
	}
	if _, err := f.s.ApproveShareTransaction(f.ctx, txn.TxnID, "secretary"); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("self approval: %v, want ErrSelfApprovalNotAllowed", err)
	}
	if _, err := f.s.RegisterShareTransaction(f.ctx, txn.TxnID, "registrar", "REG-1"); !errors.Is(err, domain.ErrShareTxnWrongStatus) {
		t.Fatalf("register before effect: %v, want wrong status", err)
	}
	if _, err := f.s.ApproveShareTransaction(f.ctx, txn.TxnID, "approver"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ApproveShareTransaction(f.ctx, txn.TxnID, "other"); !errors.Is(err, domain.ErrShareTxnWrongStatus) {
		t.Fatalf("approve twice: %v, want wrong status", err)
	}
	if _, err := f.s.EffectShareTransaction(f.ctx, txn.TxnID, "secretary"); err != nil {
		t.Fatal(err)
	}
	reg, err := f.s.RegisterShareTransaction(f.ctx, txn.TxnID, "registrar", "REG-1")
	if err != nil || reg.Status != domain.ShareTxnRegistered || reg.RegisterRef != "REG-1" || reg.RegisteredBy != "registrar" {
		t.Fatalf("register: %+v err=%v", reg, err)
	}
	// An approved-but-not-effective transaction does not count towards positions.
	f.propose(t, domain.ShareTxnIssue, 500, "", "carol", "2026-01-11")
	ct, _ := f.s.CapTable(f.ctx, "le-1", "2026-12-31")
	if ct.Classes[0].IssuedQuantity != 100 {
		t.Fatalf("a proposed transaction was counted: issued=%d", ct.Classes[0].IssuedQuantity)
	}
}

func TestShareRegister_InvariantsBlockTheEvent(t *testing.T) {
	f := newShareFixture(t, 1000)
	f.run(t, domain.ShareTxnIssue, 800, "", "alice", "2026-01-10")

	// Past the authorised quantity.
	over := f.propose(t, domain.ShareTxnIssue, 201, "", "bob", "2026-01-11")
	_, _ = f.s.ApproveShareTransaction(f.ctx, over.TxnID, "approver")
	if _, err := f.s.EffectShareTransaction(f.ctx, over.TxnID, "secretary"); !errors.Is(err, domain.ErrShareRegisterInvariant) {
		t.Fatalf("over-authorised issue: %v, want invariant", err)
	}
	// More than the transferor holds.
	big := f.propose(t, domain.ShareTxnTransfer, 801, "alice", "bob", "2026-01-12")
	_, _ = f.s.ApproveShareTransaction(f.ctx, big.TxnID, "approver")
	if _, err := f.s.EffectShareTransaction(f.ctx, big.TxnID, "secretary"); !errors.Is(err, domain.ErrShareRegisterInvariant) {
		t.Fatalf("negative position: %v, want invariant", err)
	}
	// A transfer dated before the shares were issued would leave the holder negative at that date.
	early := f.propose(t, domain.ShareTxnTransfer, 10, "alice", "bob", "2025-12-01")
	_, _ = f.s.ApproveShareTransaction(f.ctx, early.TxnID, "approver")
	if _, err := f.s.EffectShareTransaction(f.ctx, early.TxnID, "secretary"); !errors.Is(err, domain.ErrShareRegisterInvariant) {
		t.Fatalf("backdated transfer: %v, want invariant", err)
	}
	// The refused transactions stay APPROVED and changed nothing.
	got, _ := f.s.GetShareTransaction(f.ctx, over.TxnID)
	if got.Status != domain.ShareTxnApproved {
		t.Fatalf("refused transaction moved to %s", got.Status)
	}
	ct, _ := f.s.CapTable(f.ctx, "le-1", "2026-12-31")
	if ct.Classes[0].IssuedQuantity != 800 || holderQty(ct, "bob") != 0 {
		t.Fatalf("a refused transaction changed the register: %+v", ct.Classes[0])
	}
}

func TestShareRegister_ReversalSupersedesNotEdits(t *testing.T) {
	f := newShareFixture(t, 1000)
	issue := f.run(t, domain.ShareTxnIssue, 500, "", "alice", "2026-01-10")
	transfer := f.run(t, domain.ShareTxnTransfer, 200, "alice", "bob", "2026-02-10")

	// Reversing the issue would leave the later transfer unsupported only if alice then held too little: she
	// would hold -200 once the issue is removed.
	rev, err := f.s.ReverseShareTransaction(f.ctx, issue.TxnID, "secretary", "issued in error")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.s.ApproveShareTransaction(f.ctx, rev.TxnID, "approver")
	if _, err := f.s.EffectShareTransaction(f.ctx, rev.TxnID, "secretary"); !errors.Is(err, domain.ErrShareRegisterInvariant) {
		t.Fatalf("reversal that strands a later transfer: %v, want invariant", err)
	}
	orig, _ := f.s.GetShareTransaction(f.ctx, issue.TxnID)
	if orig.Status != domain.ShareTxnEffective {
		t.Fatalf("a refused reversal changed the original to %s", orig.Status)
	}

	// Reversing the transfer is fine.
	rev2, err := f.s.ReverseShareTransaction(f.ctx, transfer.TxnID, "secretary", "wrong transferee")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ReverseShareTransaction(f.ctx, transfer.TxnID, "secretary", "again"); !errors.Is(err, domain.ErrShareTxnReversed) {
		t.Fatalf("second reversal: %v, want ErrShareTxnReversed", err)
	}
	_, _ = f.s.ApproveShareTransaction(f.ctx, rev2.TxnID, "approver")
	if _, err := f.s.EffectShareTransaction(f.ctx, rev2.TxnID, "secretary"); err != nil {
		t.Fatal(err)
	}
	orig2, _ := f.s.GetShareTransaction(f.ctx, transfer.TxnID)
	if orig2.Status != domain.ShareTxnSuperseded {
		t.Fatalf("original is %s, want SUPERSEDED", orig2.Status)
	}
	ct, _ := f.s.CapTable(f.ctx, "le-1", "2026-12-31")
	if holderQty(ct, "alice") != 500 || holderQty(ct, "bob") != 0 {
		t.Fatalf("positions after reversal: %+v", ct.Classes[0].Holders)
	}
	// A reversed transaction cannot be reversed again, and a reversal row cannot itself be reversed.
	if _, err := f.s.ReverseShareTransaction(f.ctx, transfer.TxnID, "secretary", "x"); !errors.Is(err, domain.ErrShareTxnReversed) {
		t.Fatalf("reverse superseded: %v", err)
	}
	if _, err := f.s.ReverseShareTransaction(f.ctx, rev2.TxnID, "secretary", "x"); !errors.Is(err, domain.ErrShareTxnWrongStatus) {
		t.Fatalf("reverse a reversal: %v", err)
	}
}

func TestShareRegister_SnapshotIsCertifiedAndImmutable(t *testing.T) {
	f := newShareFixture(t, 1000)
	f.run(t, domain.ShareTxnIssue, 300, "", "alice", "2026-01-10")

	snap, err := f.s.CertifySnapshot(f.ctx, "le-1", "2026-06-30", "certifier")
	if err != nil {
		t.Fatal(err)
	}
	got, err := f.s.GetSnapshot(f.ctx, snap.SnapshotID)
	if err != nil || got.ContentHash != snap.ContentHash || holderQty(&got.CapTable, "alice") != 300 {
		t.Fatalf("snapshot round trip: %+v err=%v", got, err)
	}
	// A later issue does not change the certified snapshot.
	f.run(t, domain.ShareTxnIssue, 100, "", "bob", "2026-07-10")
	again, _ := f.s.GetSnapshot(f.ctx, snap.SnapshotID)
	if again.CapTable.Classes[0].IssuedQuantity != 300 {
		t.Fatalf("certified snapshot moved: %+v", again.CapTable.Classes[0])
	}
	// The database refuses to edit or delete it.
	pool := openPoolDirect(t)
	if _, err := pool.Exec(context.Background(), `UPDATE ownership_snapshots SET content_hash = 'x'`); err == nil {
		t.Fatal("ownership_snapshots accepted an UPDATE")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM share_transactions`); err == nil {
		t.Fatal("share_transactions accepted a DELETE")
	}
	if _, err := pool.Exec(context.Background(), `UPDATE share_transactions SET quantity = quantity + 1`); err == nil {
		t.Fatal("share_transactions accepted an edit of a transaction's quantity")
	}
	if _, err := f.s.CertifySnapshot(f.ctx, "le-none", "2026-06-30", "certifier"); !errors.Is(err, domain.ErrShareClassNotFound) {
		t.Fatalf("certify with no classes: %v", err)
	}
}

func openPoolDirect(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestShareRegister_TenantIsolation(t *testing.T) {
	f := newShareFixture(t, 1000)
	txn := f.run(t, domain.ShareTxnIssue, 100, "", "alice", "2026-01-10")
	other := tenantCtx("tenant-b")

	if _, err := f.s.GetShareClass(other, f.class.ShareClassID); !errors.Is(err, domain.ErrShareClassNotFound) {
		t.Fatalf("class visible to another tenant: %v", err)
	}
	if _, err := f.s.GetShareTransaction(other, txn.TxnID); !errors.Is(err, domain.ErrShareTxnNotFound) {
		t.Fatalf("transaction visible to another tenant: %v", err)
	}
	if _, err := f.s.ApproveShareTransaction(other, txn.TxnID, "x"); !errors.Is(err, domain.ErrShareTxnNotFound) {
		t.Fatalf("another tenant could act on the transaction: %v", err)
	}
	ct, err := f.s.CapTable(other, "le-1", "2026-12-31")
	if err != nil || len(ct.Classes) != 0 {
		t.Fatalf("another tenant sees the cap table: %+v err=%v", ct, err)
	}
	// The same class code can exist in another tenant.
	c := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "ORD", Name: "Ordinary", AuthorizedQuantity: 5, CreatedBy: "x"}
	if err := f.s.CreateShareClass(other, c); err != nil {
		t.Fatalf("class code clashed across tenants: %v", err)
	}
	dup := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "ORD", Name: "Dup", AuthorizedQuantity: 5, CreatedBy: "x"}
	if err := f.s.CreateShareClass(f.ctx, dup); !errors.Is(err, domain.ErrShareClassExists) {
		t.Fatalf("duplicate class code: %v", err)
	}
}

func TestShareRegister_SnapshotGoesStaleWhenTheRegisterChangesForItsDate(t *testing.T) {
	f := newShareFixture(t, 1000)
	f.run(t, domain.ShareTxnIssue, 300, "", "alice", "2026-01-10")
	snap, err := f.s.CertifySnapshot(f.ctx, "le-1", "2026-06-30", "certifier")
	if err != nil || !snap.Current || len(snap.Drift) != 0 {
		t.Fatalf("a snapshot is current when certified: %v %+v", err, snap)
	}
	state := func() *domain.OwnershipSnapshot {
		t.Helper()
		got, err := f.s.GetSnapshot(f.ctx, snap.SnapshotID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	// a later issue and a new, empty class change nothing about 30 June
	f.run(t, domain.ShareTxnIssue, 100, "", "bob", "2026-07-10")
	if err := f.s.CreateShareClass(f.ctx, &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "PREF", Name: "Preference", AuthorizedQuantity: 500, CreatedBy: "secretary"}); err != nil {
		t.Fatal(err)
	}
	if got := state(); !got.Current || len(got.Drift) != 0 {
		t.Fatalf("a later transaction and an empty class must not stale the snapshot: %+v", got.Drift)
	}
	// a back-dated issue takes effect for a date inside the certified one
	f.run(t, domain.ShareTxnIssue, 50, "", "carol", "2026-03-01")
	got := state()
	if got.Current || len(got.Drift) != 2 {
		t.Fatalf("a back-dated issue must make the snapshot stale, with the reasons: current=%v drift=%v", got.Current, got.Drift)
	}
	if got.CapTable.Classes[0].IssuedQuantity != 300 || got.ContentHash != snap.ContentHash {
		t.Fatalf("the certified content itself must not move: %+v", got.CapTable.Classes[0])
	}
	// the list shows the same, and a fresh certification of the same date is current while the old one stays stale
	fresh, err := f.s.CertifySnapshot(f.ctx, "le-1", "2026-06-30", "certifier")
	if err != nil || !fresh.Current {
		t.Fatalf("recertifying: %v %+v", err, fresh)
	}
	list, _ := f.s.ListSnapshots(f.ctx, "le-1")
	current := map[string]bool{}
	for _, s := range list {
		current[s.SnapshotID] = s.Current
	}
	if len(list) != 2 || current[snap.SnapshotID] || !current[fresh.SnapshotID] {
		t.Fatalf("list currency: %v", current)
	}
	// a snapshot for a date before the back-dated transaction is untouched
	early, err := f.s.CertifySnapshot(f.ctx, "le-1", "2026-02-01", "certifier")
	if err != nil || !early.Current {
		t.Fatal(err)
	}
	f.run(t, domain.ShareTxnIssue, 10, "", "dave", "2026-03-15")
	if e, _ := f.s.GetSnapshot(f.ctx, early.SnapshotID); !e.Current {
		t.Fatalf("a transaction after the snapshot date must not stale it: %v", e.Drift)
	}
}
