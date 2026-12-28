package store_test

import (
	"context"
	"errors"
	"testing"

	"zoiko.io/obligation-tracking-svc/internal/domain"
	"zoiko.io/obligation-tracking-svc/internal/store"
)

func withdrawWith(t *testing.T, s *store.PgStore, tenant, actor, le, check string) *domain.Dispute {
	t.Helper()
	ctx := tenantCtx(tenant)
	o := activeObligation(t, s, ctx, tenant, le, "2027-06-01", "HIGH", domain.ScheduleBasis{})
	a := asActor(tenant, actor)
	d, err := s.RaiseDispute(a, o.ObligationID, raiseReq())
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	w, err := s.WithdrawDispute(a, d.DisputeID, domain.WithdrawDisputeRequest{WithdrawalReason: "settled", LegalHoldCheck: check})
	if err != nil {
		t.Fatalf("withdraw with check %q: %v", check, err)
	}
	return w
}

// HELD is NOT a bar (directive 083 B9): the withdrawal proceeds, the answer is stored and read back. NOT_HELD likewise.
func TestWithdraw_HeldAndNotHeldProceed(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	for i, c := range []struct{ in, want string }{{domain.HoldCheckHeld, "HELD"}, {domain.HoldCheckNotHeld, "NOT_HELD"}} {
		w := withdrawWith(t, s, "tenant-hold", "alice", "le-"+string(rune('a'+i)), c.in)
		if w.Status != domain.DisputeWithdrawn || w.WithdrawalLegalHoldCheck != c.want {
			t.Fatalf("%q: status %s check %q, want WITHDRAWN %s", c.in, w.Status, w.WithdrawalLegalHoldCheck, c.want)
		}
		got, err := s.GetDispute(tenantCtx("tenant-hold"), w.DisputeID)
		if err != nil || got.WithdrawalLegalHoldCheck != c.want {
			t.Fatalf("read back %q: %v / %q", c.in, err, got.WithdrawalLegalHoldCheck)
		}
		// the withdrawal event carries the recorded answer
		var n int
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE payload::text LIKE '%'||$1||'%' AND event_type='obligation.dispute_withdrawn'`, w.DisputeID).Scan(&n); err != nil || n != 1 {
			t.Fatalf("withdrawn event for %s: n=%d err=%v", w.DisputeID, n, err)
		}
	}
}

// An answer outside the vocabulary (notably CLEAR or anything implying "no hold") is refused and nothing changes.
func TestWithdraw_RefusesInvalidHoldCheck(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-hold2")
	o := activeObligation(t, s, ctx, "tenant-hold2", "le-us", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	a := asActor("tenant-hold2", "alice")
	d, _ := s.RaiseDispute(a, o.ObligationID, raiseReq())
	for _, bad := range []string{"CLEAR", "held", "OK"} {
		_, err := s.WithdrawDispute(a, d.DisputeID, domain.WithdrawDisputeRequest{WithdrawalReason: "r", LegalHoldCheck: bad})
		var inv domain.InvalidFact
		if !errors.As(err, &inv) {
			t.Fatalf("%q: err = %v, want InvalidFact", bad, err)
		}
	}
	if got, _ := s.GetDispute(ctx, d.DisputeID); got.Status != domain.DisputeOpen {
		t.Fatalf("case changed to %s after refused withdrawals", got.Status)
	}
}

// The database itself refuses a bad value, and refuses a rewrite of the recorded answer.
func TestWithdraw_HoldCheckIsImmutableAndConstrained(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bg := context.Background()
	w := withdrawWith(t, s, "tenant-hold3", "alice", "le-us", domain.HoldCheckHeld)
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET withdrawal_legal_hold_check='NOT_HELD' WHERE dispute_id=$1`, w.DisputeID); err == nil {
		t.Fatal("a recorded hold check was rewritten")
	}
	// an open case cannot carry a check; a closed-by-withdrawal case cannot carry a made-up value
	o := activeObligation(t, s, tenantCtx("tenant-hold3"), "tenant-hold3", "le-eu", "2027-06-01", "HIGH", domain.ScheduleBasis{})
	d, _ := s.RaiseDispute(asActor("tenant-hold3", "alice"), o.ObligationID, raiseReq())
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET withdrawal_legal_hold_check='NOT_HELD' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("an OPEN case accepted a withdrawal hold check")
	}
	if _, err := pool.Exec(bg, `UPDATE obligation_disputes SET status='WITHDRAWN', withdrawn_by='alice', withdrawn_at=now(), withdrawal_reason='r', outcome_code='WITHDRAWN', withdrawal_legal_hold_check='CLEAR' WHERE dispute_id=$1`, d.DisputeID); err == nil {
		t.Fatal("the database accepted CLEAR as a hold check")
	}
}

// A withdrawal recorded before migration 000016 has no stored check and must read NOT_CONNECTED, never NOT_HELD.
func TestWithdraw_LegacyNullReadsNotConnected(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	bg := context.Background()
	w := withdrawWith(t, s, "tenant-hold4", "alice", "le-us", domain.HoldCheckNotHeld)
	// simulate a pre-000016 row: clear the column with the guard out of the way (maintenance, as the migrations do)
	for _, q := range []string{
		`ALTER TABLE obligation_disputes DISABLE TRIGGER trg_obligation_disputes_guard`,
		`UPDATE obligation_disputes SET withdrawal_legal_hold_check=NULL WHERE dispute_id='` + w.DisputeID + `'`,
		`ALTER TABLE obligation_disputes ENABLE TRIGGER trg_obligation_disputes_guard`,
	} {
		if _, err := pool.Exec(bg, q); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.GetDispute(tenantCtx("tenant-hold4"), w.DisputeID)
	if err != nil || got.WithdrawalLegalHoldCheck != "NOT_CONNECTED" {
		t.Fatalf("legacy row reads %q (%v), want NOT_CONNECTED", got.WithdrawalLegalHoldCheck, err)
	}
}

// Migration 000016 round trip: up, down, up. Down drops the column and restores the 000012 guard; up restores both.
func TestMigration000016_UpDownUp(t *testing.T) {
	pool := openTestPool(t)
	bg := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(bg, sql); err != nil {
			t.Fatalf("exec: %v", err)
		}
	}
	hasColumn := func() (b bool) {
		_ = pool.QueryRow(bg, `SELECT EXISTS (SELECT 1 FROM information_schema.columns WHERE table_name='obligation_disputes' AND column_name='withdrawal_legal_hold_check')`).Scan(&b)
		return
	}
	guardKnowsColumn := func() (b bool) {
		_ = pool.QueryRow(bg, `SELECT prosrc LIKE '%withdrawal_legal_hold_check%' FROM pg_proc WHERE proname='obligation_disputes_guard'`).Scan(&b)
		return
	}
	if !hasColumn() || !guardKnowsColumn() {
		t.Fatal("000016 up left no column or guard clause")
	}
	w := withdrawWith(t, store.NewPgStore(pool), "tenant-mig", "alice", "le-us", domain.HoldCheckHeld)
	// 000017 sits on top of 000016: step it down first (nothing 000017 owns is in use), and back up before the service is used again
	exec(readMigration(t, "000017_withdrawal_review_urgent_escalation_remedy_fulfilment.down.sql"))
	exec(readMigration(t, "000016_withdrawal_legal_hold_check.down.sql"))
	if hasColumn() || guardKnowsColumn() {
		t.Fatal("down left the column or the guard clause behind")
	}
	var forced bool
	if err := pool.QueryRow(bg, `SELECT relforcerowsecurity FROM pg_class WHERE relname='obligation_disputes'`).Scan(&forced); err != nil || !forced {
		t.Fatalf("down left FORCE RLS off: %v %v", forced, err)
	}
	// the case itself survives the rollback and still reads (as NOT_CONNECTED once the column is gone it is not selected)
	if _, err := pool.Exec(bg, `SELECT status FROM obligation_disputes WHERE dispute_id=$1`, w.DisputeID); err != nil {
		t.Fatal(err)
	}
	exec(readMigration(t, "000016_withdrawal_legal_hold_check.down.sql")) // idempotent
	exec(readMigration(t, "000016_withdrawal_legal_hold_check.up.sql"))
	exec(readMigration(t, "000016_withdrawal_legal_hold_check.up.sql"))                           // idempotent
	exec(readMigration(t, "000017_withdrawal_review_urgent_escalation_remedy_fulfilment.up.sql")) // restore the 000017 shape the service reads
	exec(readMigration(t, "000018_withdrawal_review_voided_on_resolve.up.sql"))                   // and the 000018 shape on top of it
	if !hasColumn() || !guardKnowsColumn() {
		t.Fatal("up after down did not restore the column and guard clause")
	}
	w2 := withdrawWith(t, store.NewPgStore(pool), "tenant-mig", "alice", "le-eu", domain.HoldCheckNotHeld)
	if w2.WithdrawalLegalHoldCheck != "NOT_HELD" {
		t.Fatalf("after round trip: %q", w2.WithdrawalLegalHoldCheck)
	}
}
