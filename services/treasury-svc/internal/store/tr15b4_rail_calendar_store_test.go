//go:build integration

package store_test

// TR-15b4b (B54): a transfer's approval and its release record the certified rail calendar they were checked against.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"zoiko.io/treasury-svc/internal/domain"
)

var (
	railA = domain.RailCalendarEvidence{ProfileID: "rail-a", ProfileDigest: "v1:sha256:a"}
	railB = domain.RailCalendarEvidence{ProfileID: "rail-b", ProfileDigest: "v1:sha256:b"}
	railC = domain.RailCalendarEvidence{ProfileID: "rail-c", ProfileDigest: "v1:sha256:c"}
	railD = domain.RailCalendarEvidence{ProfileID: "rail-d", ProfileDigest: "v1:sha256:d"}
)

func tr15b4Get(t *testing.T, f *r5Fixture, id string) *domain.TreasuryTransfer {
	t.Helper()
	tr, err := testStore.GetTreasuryTransfer(f.ctx, f.tenantID, id)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func tr15b4Approve(f *r5Fixture, id string, rail domain.RailCalendarEvidence) (*domain.TreasuryTransfer, error) {
	return testStore.ApproveTreasuryTransfer(f.ctx, domain.ApproveTreasuryTransferParams{TenantID: f.tenantID, TransferID: id, CheckerPrincipalID: "checker-1", Rail: rail})
}

// railOf reads an event's rail_calendar member.
func railOf(e tr16Event) domain.RailCalendarEvidence {
	m, _ := e.Data["rail_calendar"].(map[string]any)
	id, _ := m["profile_id"].(string)
	dg, _ := m["profile_digest"].(string)
	return domain.RailCalendarEvidence{ProfileID: id, ProfileDigest: dg}
}

func tr15b4Events(t *testing.T, f *r5Fixture, id, fact string) []tr16Event {
	t.Helper()
	var out []tr16Event
	for _, e := range tr16Events(t, f.ctx, f.tenantID, id) {
		if e.Type == "com.zoikosuite.treasury.treasury-transfer."+fact {
			out = append(out, e)
		}
	}
	return out
}

func TestTR15b4b_ApprovalAndReleaseBindTheRailCalendar(t *testing.T) {
	f := newR5(t)
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	tr := f.create(t, "c1", "OUR", "100")

	for name, rail := range map[string]domain.RailCalendarEvidence{"none": {}, "no digest": {ProfileID: "rail-a"}, "no profile": {ProfileDigest: "v1:sha256:a"}} {
		if _, err := tr15b4Approve(f, tr.TransferID, rail); !errors.Is(err, domain.ErrRailCalendarNotBound) {
			t.Fatalf("approve with %s: %v", name, err)
		}
	}
	if got := tr15b4Get(t, f, tr.TransferID); got.Status != domain.TransferPendingApproval || got.ApprovalRailProfileID != "" || got.CheckerPrincipalID != "" {
		t.Fatalf("a refused approval changed the transfer: %+v", got)
	}
	approved, err := tr15b4Approve(f, tr.TransferID, railA)
	if err != nil || approved.Status != domain.TransferApproved || approved.ApprovalRail() != railA || approved.DispatchRail().Bound() {
		t.Fatalf("approve: %v %+v", err, approved)
	}
	if got := tr15b4Get(t, f, tr.TransferID); got.ApprovalRail() != railA {
		t.Fatalf("read back: %+v", got.ApprovalRail())
	}

	if _, err := testStore.MarkTransferSubmitted(f.ctx, f.tenantID, tr.TransferID, "att-1", "executor-1", domain.RailCalendarEvidence{ProfileID: "rail-b"}); !errors.Is(err, domain.ErrRailCalendarNotBound) {
		t.Fatalf("release without a calendar: %v", err)
	}
	if got := tr15b4Get(t, f, tr.TransferID); got.Status != domain.TransferApproved || got.PaymentAttemptID != "" {
		t.Fatalf("a refused release changed the transfer: %+v", got)
	}
	sub, err := testStore.MarkTransferSubmitted(f.ctx, f.tenantID, tr.TransferID, "att-1", "executor-1", railB)
	if err != nil || sub.Status != domain.TransferSubmitted || sub.DispatchRail() != railB || sub.ApprovalRail() != railA {
		t.Fatalf("release: %v %+v", err, sub)
	}

	ap, su := tr15b4Events(t, f, tr.TransferID, "approved"), tr15b4Events(t, f, tr.TransferID, "submitted")
	if len(ap) != 1 || railOf(ap[0]) != railA || ap[0].Data["value_date"] != tr15ValueDate {
		t.Fatalf("approved event: %+v", ap)
	}
	if len(su) != 1 || railOf(su[0]) != railB || su[0].Data["value_date"] != tr15ValueDate {
		t.Fatalf("submitted event: %+v", su)
	}
}

// A resubmission is a fresh cycle: the last approval's and release's calendars are cleared with its checker and payment
// attempt, the new approval and release each bind the calendar they were checked against, and the events keep every
// cycle's.
func TestTR15b4b_AResubmissionBindsItsOwnCalendar(t *testing.T) {
	f := newR5(t)
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	tr := f.create(t, "c2", "OUR", "100")
	if _, err := tr15b4Approve(f, tr.TransferID, railA); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferSubmitted(f.ctx, f.tenantID, tr.TransferID, "att-1", "executor-1", railB); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.MarkTransferReturned(f.ctx, domain.MarkTransferReturnedParams{TenantID: f.tenantID, TransferID: tr.TransferID, Reason: "bank phoned", ActorPrincipalID: "ops-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := testStore.ResolveTreasuryTransfer(f.ctx, domain.ResolveTreasuryTransferParams{TenantID: f.tenantID, TransferID: tr.TransferID, Resolution: domain.ResolutionResubmit, Note: "retry", ActorPrincipalID: "maker-1"}); err != nil {
		t.Fatal(err)
	}
	if got := tr15b4Get(t, f, tr.TransferID); got.Status != domain.TransferPendingApproval || got.ApprovalRail().Bound() || got.DispatchRail().Bound() ||
		got.ApprovalRailProfileID != "" || got.DispatchRailProfileDigest != "" {
		t.Fatalf("pending again, the last cycle's calendars cleared: %+v", got)
	}
	if _, err := tr15b4Approve(f, tr.TransferID, domain.RailCalendarEvidence{}); !errors.Is(err, domain.ErrRailCalendarNotBound) {
		t.Fatalf("the new approval needs its own calendar check: %v", err)
	}
	if got, err := tr15b4Approve(f, tr.TransferID, railC); err != nil || got.ApprovalRail() != railC || got.DispatchRail().Bound() {
		t.Fatalf("re-approve: %v %+v", err, got)
	}
	if got, err := testStore.MarkTransferSubmitted(f.ctx, f.tenantID, tr.TransferID, "att-2", "executor-1", railD); err != nil || got.DispatchRail() != railD || got.ApprovalRail() != railC {
		t.Fatalf("re-release: %v %+v", err, got)
	}
	ap, su := tr15b4Events(t, f, tr.TransferID, "approved"), tr15b4Events(t, f, tr.TransferID, "submitted")
	if len(ap) != 2 || railOf(ap[0]) != railA || railOf(ap[1]) != railC || len(su) != 2 || railOf(su[0]) != railB || railOf(su[1]) != railD {
		t.Fatalf("every cycle's calendar is on its events: %+v / %+v", ap, su)
	}
}

// Raw SQL cannot approve or release without a calendar, or rewrite one afterwards.
func TestTR15b4b_TheDatabaseHoldsTheRailEvidence(t *testing.T) {
	f := newR5(t)
	pol := r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	tr := f.create(t, "c3", "OUR", "100")
	bg := context.Background()
	var enable string
	if err := testPool.QueryRow(bg, `SELECT enablement_id::text FROM transfer_type_enablements WHERE tenant_id = $1`, f.tenantID).Scan(&enable); err != nil {
		t.Fatal(err)
	}
	id := tr.TransferID
	approve := `UPDATE treasury_transfers SET status = 'APPROVED', checker_principal_id = 'c', source_type_enablement_id = '` + enable + `',
		fee_policy_id = '` + pol.PolicyID + `', fee_method = 'CAPPED', max_fee = 2.5, additional_payer_debit = 2.5, max_payer_debit = 102.5`
	where := ` WHERE transfer_id = '` + id + `'`
	exec := func(q string) error { _, err := testPool.Exec(bg, q); return err }

	for name, q := range map[string]string{
		"approve with no calendar":    approve + where,
		"approve with a blank one":    approve + `, approval_rail_profile_id = ' ', approval_rail_profile_digest = 'd'` + where,
		"approve with half of one":    approve + `, approval_rail_profile_id = 'p'` + where,
		"approve with the other half": approve + `, approval_rail_profile_digest = 'd'` + where,
	} {
		if err := exec(q); tr16cConstraint(err) != "23514 transfer_approved_rail_calendar" {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, c := range map[string]struct{ q, want string }{
		"a calendar before approval": {`UPDATE treasury_transfers SET approval_rail_profile_id = 'p', approval_rail_profile_digest = 'd'` + where, "recorded only at its approval"},
		"a release calendar early":   {`UPDATE treasury_transfers SET dispatch_rail_profile_id = 'p', dispatch_rail_profile_digest = 'd'` + where, "recorded only at its release"},
		"a calendar on insert": {`INSERT INTO treasury_transfers (tenant_id, source_bank_account_id, target_bank_account_id, amount, currency_code, protected_field_hash, maker_principal_id, approval_rail_profile_id)
			SELECT tenant_id, source_bank_account_id, target_bank_account_id, 1, 'USD', 'h', 'm', 'p' FROM treasury_transfers` + where, "recorded only at its approval and its release"},
	} {
		if err := exec(c.q); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	// the valid raw approval is accepted: the refusals above are the rule
	if err := exec(approve + `, approval_rail_profile_id = 'p', approval_rail_profile_digest = 'd'` + where); err != nil {
		t.Fatalf("approval with a calendar (control): %v", err)
	}
	if err := exec(`UPDATE treasury_transfers SET approval_rail_profile_digest = 'other'` + where); err == nil || !strings.Contains(err.Error(), "recorded only at its approval") {
		t.Errorf("rewriting the approval's calendar: %v", err)
	}
	release := `UPDATE treasury_transfers SET status = 'SUBMITTED', payment_attempt_id = 'a', submitted_by_principal_id = 'executor-9'`
	for name, set := range map[string]string{
		"no calendar":    "",
		"a blank one":    `, dispatch_rail_profile_id = 'p2', dispatch_rail_profile_digest = ' '`,
		"only a profile": `, dispatch_rail_profile_id = 'p2'`,
		"only a digest":  `, dispatch_rail_profile_digest = 'd2'`,
	} {
		if err := exec(release + set + where); tr16cConstraint(err) != "23514 transfer_submitted_rail_calendar" {
			t.Errorf("release with %s: %v", name, err)
		}
	}
	if err := exec(release + `, dispatch_rail_profile_id = 'p2', dispatch_rail_profile_digest = 'd2'` + where); err != nil {
		t.Fatalf("release with a calendar (control): %v", err)
	}
	for name, q := range map[string]string{
		"rewriting the release's calendar":           `UPDATE treasury_transfers SET dispatch_rail_profile_id = 'other'` + where,
		"erasing it":                                 `UPDATE treasury_transfers SET dispatch_rail_profile_id = NULL, dispatch_rail_profile_digest = NULL` + where,
		"rewriting the approval's after the release": `UPDATE treasury_transfers SET approval_rail_profile_id = 'other'` + where,
	} {
		if err := exec(q); err == nil || !strings.Contains(err.Error(), "recorded only at its") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := tr15b4Get(t, f, id); got.ApprovalRail() != (domain.RailCalendarEvidence{ProfileID: "p", ProfileDigest: "d"}) ||
		got.DispatchRail() != (domain.RailCalendarEvidence{ProfileID: "p2", ProfileDigest: "d2"}) {
		t.Fatalf("evidence after the refused rewrites: %+v %+v", got.ApprovalRail(), got.DispatchRail())
	}

	// Sent back for approval, a transfer carries neither calendar of its returned cycle.
	if _, err := testStore.MarkTransferReturned(f.ctx, domain.MarkTransferReturnedParams{TenantID: f.tenantID, TransferID: id, Reason: "bank phoned", ActorPrincipalID: "ops-1"}); err != nil {
		t.Fatal(err)
	}
	back := `UPDATE treasury_transfers SET status = 'PENDING_APPROVAL', checker_principal_id = '', payment_attempt_id = ''`
	for name, set := range map[string]string{
		"both kept":           "",
		"the approval's kept": `, dispatch_rail_profile_id = NULL, dispatch_rail_profile_digest = NULL`,
		"the release's kept":  `, approval_rail_profile_id = NULL, approval_rail_profile_digest = NULL`,
		"half of one kept":    `, approval_rail_profile_id = NULL, dispatch_rail_profile_id = NULL, dispatch_rail_profile_digest = NULL`,
		"another put in":      `, approval_rail_profile_id = 'x', approval_rail_profile_digest = 'y', dispatch_rail_profile_id = NULL, dispatch_rail_profile_digest = NULL`,
	} {
		if err := exec(back + set + where); tr16cConstraint(err) != "23514 transfer_pending_rail_calendar_cleared" {
			t.Errorf("back for approval with %s: %v", name, err)
		}
	}
	if err := exec(back + `, approval_rail_profile_id = NULL, approval_rail_profile_digest = NULL, dispatch_rail_profile_id = NULL, dispatch_rail_profile_digest = NULL` + where); err != nil {
		t.Fatalf("back for approval with both cleared (control): %v", err)
	}
}

// 000039 down is refused once a transfer records a calendar; with none it drops the guard and the columns, and up
// restores them (re-runnable), row security kept. Inside a rolled-back transaction as the owner.
func TestTR15b4b_MigrationDownAndUp(t *testing.T) {
	f := newR5(t)
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	tr := f.create(t, "c4", "OUR", "100")
	if _, err := tr15b4Approve(f, tr.TransferID, railA); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile("../../deployments/migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000039_transfer_rail_calendar_evidence.down.sql"), read("000039_transfer_rail_calendar_evidence.up.sql")
	bg := context.Background()
	if err := tr16cInTx(t, func(tx pgx.Tx) error { _, err := tx.Exec(bg, down); return err }); err == nil || !strings.Contains(err.Error(), "000039 down refused: 1 transfer(s)") {
		t.Fatalf("down with a calendar recorded: %v", err)
	}
	columns := func(tx pgx.Tx) int {
		var n int
		if err := tx.QueryRow(bg, `SELECT count(*) FROM information_schema.columns WHERE table_name = 'treasury_transfers' AND column_name LIKE '%rail_profile%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	err := tr16cInTx(t, func(tx pgx.Tx) error {
		for _, q := range []string{
			`ALTER TABLE treasury_transfers DISABLE TRIGGER trg_guard_treasury_transfer_rail`,
			`UPDATE treasury_transfers SET approval_rail_profile_id = NULL, approval_rail_profile_digest = NULL`,
			`ALTER TABLE treasury_transfers ENABLE TRIGGER trg_guard_treasury_transfer_rail`,
		} {
			if _, err := tx.Exec(bg, q); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(bg, down); err != nil {
			t.Fatalf("down with none recorded: %v", err)
		}
		if n := columns(tx); n != 0 {
			t.Fatalf("columns left after down: %d", n)
		}
		for i := 0; i < 2; i++ {
			if _, err := tx.Exec(bg, up); err != nil {
				t.Fatalf("up (run %d): %v", i+1, err)
			}
		}
		if n := columns(tx); n != 4 {
			t.Fatalf("columns after up: %d", n)
		}
		var forced bool
		if err := tx.QueryRow(bg, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'treasury_transfers'`).Scan(&forced); err != nil || !forced {
			t.Fatalf("FORCE row security after down and up: %v %v", forced, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TR-15b4c (B55): the store refuses an approval only once the value date has passed in every time zone, at the instant
// the approval was decided (the calendar refused it in the rail's own zone before this).
func TestTR15b4c_TheStoreHoldsTheZoneBound(t *testing.T) {
	f := newR5(t)
	r5Activate(t, f.ctx, r5Params(f.tenantID, f.entity, f.bank, "OUR", "CAPPED", "2.5"))
	approveAt := func(id string, at time.Time) (*domain.TreasuryTransfer, error) {
		return testStore.ApproveTreasuryTransfer(f.ctx, domain.ApproveTreasuryTransferParams{TenantID: f.tenantID, TransferID: id, CheckerPrincipalID: "checker-1", Rail: railA, At: at})
	}
	// tr15ValueDate is 2099-12-31: past at UTC-12 from 12:00 UTC on 2100-01-01
	late := f.create(t, "c5", "OUR", "100")
	if _, err := approveAt(late.TransferID, time.Date(2100, 1, 1, 12, 0, 0, 0, time.UTC)); !errors.Is(err, domain.ErrValueDatePassed) {
		t.Fatalf("past everywhere: %v", err)
	}
	if got := tr15b4Get(t, f, late.TransferID); got.Status != domain.TransferPendingApproval || got.ApprovalRail().Bound() {
		t.Fatalf("a refused approval changed the transfer: %+v", got)
	}
	if got, err := approveAt(late.TransferID, time.Date(2100, 1, 1, 11, 59, 59, 0, time.UTC)); err != nil || got.Status != domain.TransferApproved {
		t.Fatalf("still the 31st at UTC-12: %v %+v", err, got)
	}
	// no instant given: now
	now := f.create(t, "c6", "OUR", "100")
	if got, err := approveAt(now.TransferID, time.Time{}); err != nil || got.Status != domain.TransferApproved {
		t.Fatalf("at now: %v %+v", err, got)
	}
}
