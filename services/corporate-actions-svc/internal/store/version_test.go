package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

func expect(ctx context.Context, v int64) context.Context { return store.WithExpectedVersion(ctx, v) }

// wantConflict checks the error is a version_conflict that carries the row's current row_version.
func wantConflict(t *testing.T, err error, current int64) {
	t.Helper()
	var vc *domain.VersionConflict
	if !errors.Is(err, domain.ErrVersionConflict) || !errors.As(err, &vc) || vc.Current != current {
		t.Fatalf("want version_conflict with current %d, got %v", current, err)
	}
}

func TestRowVersion_CorporateRecord(t *testing.T) {
	f := newRecordFixture(t)
	c := f.create(t, domain.RecordConstitutional, "articles", false)
	if c.RowVersion != 1 {
		t.Fatalf("a new record starts at row_version 1, got %d", c.RowVersion)
	}
	// Mismatch: refused, nothing changed.
	_, err := f.s.ApproveRecord(expect(f.ctx, 2), c.RecordID, "checker")
	wantConflict(t, err, 1)
	got, _ := f.s.GetRecord(f.ctx, c.RecordID)
	if got.Status != domain.RecordDraft || got.RowVersion != 1 || got.ApprovedBy != "" {
		t.Fatalf("a refused approve changed the record: %+v", got)
	}
	// Match: goes through and the response carries the new version.
	ok, err := f.s.ApproveRecord(expect(f.ctx, 1), c.RecordID, "checker")
	if err != nil || ok.Status != domain.RecordApproved || ok.RowVersion != 2 {
		t.Fatalf("approve with the right version: %+v %v", ok, err)
	}
	// A stale caller (still holding 1) is now refused.
	_, err = f.s.WithdrawRecord(expect(f.ctx, 1), c.RecordID, "maker", "no longer needed")
	wantConflict(t, err, 2)
	// Absent: as before.
	w, err := f.s.WithdrawRecord(f.ctx, c.RecordID, "maker", "no longer needed")
	if err != nil || w.Status != domain.RecordWithdrawn || w.RowVersion != 3 {
		t.Fatalf("withdraw without expected_version: %+v %v", w, err)
	}
	// The check comes before the status rules, so a stale caller learns the row moved.
	_, err = f.s.ArchiveRecord(expect(f.ctx, 1), c.RecordID, "maker")
	wantConflict(t, err, 3)
}

func TestRowVersion_CorporateRecord_SupersedeChecksThePredecessor(t *testing.T) {
	f := newRecordFixture(t)
	old := f.create(t, domain.RecordRegistryParticulars, "", false)
	f.approve(t, old.RecordID)
	if _, err := f.s.MakeEffective(expect(f.ctx, 2), old.RecordID, "other", "2026-01-01"); err != nil {
		t.Fatal(err)
	}
	next := f.create(t, domain.RecordRegistryParticulars, "", false)
	f.approve(t, next.RecordID)
	_, err := f.s.SupersedeRecord(expect(f.ctx, 2), old.RecordID, "other", domain.SupersedeRecordRequest{SuccessorRecordID: next.RecordID, EffectiveFrom: "2026-06-01"})
	wantConflict(t, err, 3)
	got, _ := f.s.GetRecord(f.ctx, old.RecordID)
	nx, _ := f.s.GetRecord(f.ctx, next.RecordID)
	if got.Status != domain.RecordEffective || nx.Status != domain.RecordApproved {
		t.Fatalf("a refused supersede changed something: %s %s", got.Status, nx.Status)
	}
	out, err := f.s.SupersedeRecord(expect(f.ctx, 3), old.RecordID, "other", domain.SupersedeRecordRequest{SuccessorRecordID: next.RecordID, EffectiveFrom: "2026-06-01"})
	if err != nil || out.RowVersion != 4 {
		t.Fatalf("supersede with the right version: %+v %v", out, err)
	}
}

func TestRowVersion_ShareTransaction(t *testing.T) {
	f := newShareFixture(t, 1000)
	txn := f.propose(t, domain.ShareTxnIssue, 100, "", "alice", "2026-01-10")
	if txn.RowVersion != 1 {
		t.Fatalf("row_version starts at 1, got %d", txn.RowVersion)
	}
	_, err := f.s.ApproveShareTransaction(expect(f.ctx, 7), txn.TxnID, "approver")
	wantConflict(t, err, 1)
	if got, _ := f.s.GetShareTransaction(f.ctx, txn.TxnID); got.Status != domain.ShareTxnProposed || got.RowVersion != 1 {
		t.Fatalf("a refused approve changed the transaction: %+v", got)
	}
	ap, err := f.s.ApproveShareTransaction(expect(f.ctx, 1), txn.TxnID, "approver")
	if err != nil || ap.RowVersion != 2 {
		t.Fatalf("approve: %+v %v", ap, err)
	}
	_, err = f.s.EffectShareTransaction(expect(f.ctx, 1), txn.TxnID, "secretary")
	wantConflict(t, err, 2)
	ef, err := f.s.EffectShareTransaction(expect(f.ctx, 2), txn.TxnID, "secretary")
	if err != nil || ef.RowVersion != 3 {
		t.Fatalf("effect: %+v %v", ef, err)
	}
	rg, err := f.s.RegisterShareTransaction(f.ctx, txn.TxnID, "secretary", "REG-1")
	if err != nil || rg.RowVersion != 4 {
		t.Fatalf("register without expected_version: %+v %v", rg, err)
	}
	// A reversal is filed against the original, so it is the original's version that is checked.
	_, err = f.s.ReverseShareTransaction(expect(f.ctx, 3), txn.TxnID, "secretary", "wrong holder")
	wantConflict(t, err, 4)
	if _, err = f.s.ReverseShareTransaction(expect(f.ctx, 4), txn.TxnID, "secretary", "wrong holder"); err != nil {
		t.Fatalf("reverse with the right version: %v", err)
	}
}

func TestRowVersion_OfficerAppointment(t *testing.T) {
	f := newOfficerFixture(t)
	a := f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", "")
	if a.RowVersion != 1 {
		t.Fatalf("row_version starts at 1, got %d", a.RowVersion)
	}
	_, err := f.s.ApproveAppointment(expect(f.ctx, 5), a.AppointmentID, "approver", "")
	wantConflict(t, err, 1)
	if got, _ := f.s.GetAppointment(f.ctx, a.AppointmentID); got.Status != domain.OfficerProposed || got.RowVersion != 1 {
		t.Fatalf("a refused approve changed the appointment: %+v", got)
	}
	ap, err := f.s.ApproveAppointment(expect(f.ctx, 1), a.AppointmentID, "approver", "")
	if err != nil || ap.RowVersion != 2 {
		t.Fatalf("approve: %+v %v", ap, err)
	}
	rec, err := f.s.RecordAppointment(f.ctx, a.AppointmentID, "secretary", "consent-1")
	if err != nil || rec.RowVersion != 3 {
		t.Fatalf("record without expected_version: %+v %v", rec, err)
	}
	_, err = f.s.RecordResignation(expect(f.ctx, 2), a.AppointmentID, "secretary", domain.RecordResignationRequest{ResignedOn: "2026-03-01", Reason: "moved"})
	wantConflict(t, err, 3)
	out, err := f.s.RecordResignation(expect(f.ctx, 3), a.AppointmentID, "secretary", domain.RecordResignationRequest{ResignedOn: "2026-03-01", Reason: "moved"})
	if err != nil || out.RowVersion != 4 {
		t.Fatalf("resign: %+v %v", out, err)
	}
	// A filing does not change the appointment, but it is still a command on it.
	_, err = f.s.RecordFiling(expect(f.ctx, 1), a.AppointmentID, "secretary", domain.RecordFilingRequest{FilingType: "APPOINTMENT", ReceiptRef: "r1", FiledOn: "2026-01-05"})
	wantConflict(t, err, 4)
	if _, err = f.s.RecordFiling(expect(f.ctx, 4), a.AppointmentID, "secretary", domain.RecordFilingRequest{FilingType: "APPOINTMENT", ReceiptRef: "r1", FiledOn: "2026-01-05"}); err != nil {
		t.Fatalf("filing with the right version: %v", err)
	}
}

func TestRowVersion_BeneficialOwner(t *testing.T) {
	f, ctx := newBOFixture(t)
	b := declare(t, f.s, ctx, "alice", 60)
	if b.RowVersion != 1 {
		t.Fatalf("row_version starts at 1, got %d", b.RowVersion)
	}
	_, err := f.s.ConfirmBeneficialOwner(expect(ctx, 2), b.UboID, "approver", "doc-1")
	wantConflict(t, err, 1)
	if got, _ := f.s.GetBeneficialOwner(ctx, b.UboID); got.Status != domain.BODeclared || got.RowVersion != 1 {
		t.Fatalf("a refused confirm changed the declaration: %+v", got)
	}
	c, err := f.s.ConfirmBeneficialOwner(expect(ctx, 1), b.UboID, "approver", "doc-1")
	if err != nil || c.RowVersion != 2 {
		t.Fatalf("confirm: %+v %v", c, err)
	}
	_, err = f.s.CeaseBeneficialOwner(expect(ctx, 1), b.UboID, "approver", "2026-02-01", "sold")
	wantConflict(t, err, 2)
	ce, err := f.s.CeaseBeneficialOwner(ctx, b.UboID, "approver", "2026-02-01", "sold")
	if err != nil || ce.RowVersion != 3 {
		t.Fatalf("cease without expected_version: %+v %v", ce, err)
	}
}

func TestRowVersion_CorporateAction(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := tenantCtx("tenant-a")
	a := &domain.CorporateAction{LegalEntityID: "le-1", Title: "Issue", ActionType: domain.ActionTypeShareIssuance,
		EffectiveDate: "2026-05-01", CreatedBy: "maker"}
	if err := s.CreateAction(ctx, a); err != nil {
		t.Fatal(err)
	}
	if a.RowVersion != 1 {
		t.Fatalf("row_version starts at 1, got %d", a.RowVersion)
	}
	// PUT: a mismatch changes nothing.
	upd := *a
	upd.Title = "Changed"
	wantConflict(t, s.UpdateAction(expect(ctx, 4), &upd), 1)
	if got, _ := s.GetAction(ctx, a.ActionID); got.Title != "Issue" || got.RowVersion != 1 {
		t.Fatalf("a refused update changed the action: %+v", got)
	}
	if err := s.UpdateAction(expect(ctx, 1), &upd); err != nil || upd.RowVersion != 2 {
		t.Fatalf("update with the right version: %d %v", upd.RowVersion, err)
	}
	upd2 := upd
	upd2.Title = "Changed again"
	if err := s.UpdateAction(ctx, &upd2); err != nil || upd2.RowVersion != 3 {
		t.Fatalf("update without expected_version: %d %v", upd2.RowVersion, err)
	}
	// Execute.
	_, err := s.ExecuteAction(expect(ctx, 2), a.ActionID, &domain.ExecuteCorporateActionRequest{ExecutedBy: "checker"})
	wantConflict(t, err, 3)
	if got, _ := s.GetAction(ctx, a.ActionID); got.Status != domain.ActionStatusProposed {
		t.Fatalf("a refused execute changed the action: %+v", got)
	}
	ex, err := s.ExecuteAction(expect(ctx, 3), a.ActionID, &domain.ExecuteCorporateActionRequest{ExecutedBy: "checker"})
	if err != nil || ex.Status != domain.ActionStatusExecuted || ex.RowVersion != 4 {
		t.Fatalf("execute: %+v %v", ex, err)
	}
	// The version is part of every read.
	list, _ := s.ListActions(ctx, "le-1", "", "")
	if len(list) != 1 || list[0].RowVersion != 4 {
		t.Fatalf("list: %+v", list)
	}
}

func TestRowVersion_RejectedUpdatesDoNotBump(t *testing.T) {
	f := newRecordFixture(t)
	c := f.create(t, domain.RecordConstitutional, "articles", false)
	// The maker cannot approve their own record: refused, so no UPDATE ran and the version is unchanged.
	if _, err := f.s.ApproveRecord(f.ctx, c.RecordID, "maker"); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatal(err)
	}
	if got, _ := f.s.GetRecord(f.ctx, c.RecordID); got.RowVersion != 1 {
		t.Fatalf("row_version moved without a change: %d", got.RowVersion)
	}
}

func scalarInt(t *testing.T, f *recordFixture, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// The migration reverses cleanly and applies again, and neither direction disturbs the immutability triggers.
func TestRowVersion_MigrationRoundTrip(t *testing.T) {
	f := newRecordFixture(t)
	ctx := context.Background()
	c := f.create(t, domain.RecordConstitutional, "articles", false)
	f.approve(t, c.RecordID)

	hasColumn := func() int64 {
		return scalarInt(t, f, `SELECT count(*) FROM information_schema.columns WHERE column_name = 'row_version'
			AND table_name IN ('corporate_actions','corporate_records','share_transactions','officer_appointments','beneficial_owner_declarations')`)
	}
	hasTrigger := func() int64 {
		return scalarInt(t, f, `SELECT count(*) FROM pg_trigger WHERE tgname LIKE 'trg_%_row_version' AND NOT tgisinternal`)
	}
	guards := func() int64 {
		return scalarInt(t, f, `SELECT count(*) FROM pg_trigger WHERE NOT tgisinternal AND tgname IN
			('trg_corporate_records_guard','trg_share_transactions_append_only','trg_officer_appointments_guard','trg_beneficial_owner_append_only',
			 'trg_corporate_record_events_guard','trg_corporate_record_filings_guard','trg_corporate_record_checks_guard',
			 'trg_officer_events_guard','trg_officer_filings_guard','trg_ownership_snapshots_append_only','trg_outbox_requeues_append_only')`)
	}
	if hasColumn() != 5 || hasTrigger() != 5 {
		t.Fatalf("up: columns=%d triggers=%d", hasColumn(), hasTrigger())
	}
	wantGuards := guards()

	var down, up string
	for _, p := range migrationFiles(t, "000013_row_version.down.sql") {
		down = p
	}
	for _, p := range migrationFiles(t, "000013_row_version.up.sql") {
		up = p
	}
	applyMigrationFile(t, f.pool, down)
	if hasColumn() != 0 || hasTrigger() != 0 || guards() != wantGuards {
		t.Fatalf("down: columns=%d triggers=%d guards=%d (want %d)", hasColumn(), hasTrigger(), guards(), wantGuards)
	}
	applyMigrationFile(t, f.pool, up)
	if hasColumn() != 5 || hasTrigger() != 5 || guards() != wantGuards {
		t.Fatalf("up again: columns=%d triggers=%d guards=%d", hasColumn(), hasTrigger(), guards())
	}
	// Existing rows come back at 1 and the trigger counts from there.
	if v := scalarInt(t, f, `SELECT row_version FROM corporate_records WHERE record_id = $1`, c.RecordID); v != 1 {
		t.Fatalf("after up, an existing row reads row_version %d, want 1", v)
	}
	// The trigger bumps on any UPDATE, and does not let a caller set the value.
	if _, err := f.pool.Exec(ctx, `UPDATE corporate_records SET updated_at = now(), row_version = 99 WHERE record_id = $1`, c.RecordID); err != nil {
		t.Fatal(err)
	}
	if v := scalarInt(t, f, `SELECT row_version FROM corporate_records WHERE record_id = $1`, c.RecordID); v != 2 {
		t.Fatalf("row_version after one UPDATE is %d, want 2 (it is not caller-settable)", v)
	}
	// The immutability triggers still refuse what they always refused.
	_, err := f.pool.Exec(ctx, `UPDATE corporate_records SET title = 'edited' WHERE record_id = $1`, c.RecordID)
	if err == nil || !strings.Contains(err.Error(), "cannot be edited") {
		t.Fatalf("the content guard no longer fires: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM corporate_records WHERE record_id = $1`, c.RecordID); err == nil {
		t.Fatal("the delete guard no longer fires")
	}
}

// Row-level security is unchanged: a different tenant sees and changes none of these rows, and does not get to read
// or bump their row_version. Run as a role that is not a superuser, because a superuser bypasses RLS.
func TestRowVersion_RLSStillIsolatesTenants(t *testing.T) {
	f := newRecordFixture(t)
	ctx := context.Background()
	c := f.create(t, domain.RecordConstitutional, "articles", false)

	if _, err := f.pool.Exec(ctx, `DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'rv_app') THEN CREATE ROLE rv_app NOLOGIN; END IF; END $$;
		GRANT USAGE ON SCHEMA public TO rv_app;
		GRANT SELECT, UPDATE ON corporate_records TO rv_app;`); err != nil {
		t.Fatal(err)
	}
	conn, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	run := func(tenant string) (rows int64, version int64) {
		tx, err := conn.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE rv_app`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
			t.Fatal(err)
		}
		_ = tx.QueryRow(ctx, `SELECT count(*) FROM corporate_records WHERE record_id = $1`, c.RecordID).Scan(&rows)
		tag, err := tx.Exec(ctx, `UPDATE corporate_records SET updated_at = now() WHERE record_id = $1`, c.RecordID)
		if err != nil {
			t.Fatal(err)
		}
		if tag.RowsAffected() > 0 {
			_ = tx.QueryRow(ctx, `SELECT row_version FROM corporate_records WHERE record_id = $1`, c.RecordID).Scan(&version)
		}
		return rows, version
	}
	if rows, v := run("tenant-b"); rows != 0 || v != 0 {
		t.Fatalf("another tenant reached the row: rows=%d version=%d", rows, v)
	}
	if rows, v := run("tenant-a"); rows != 1 || v != 2 {
		t.Fatalf("the owning tenant: rows=%d version=%d", rows, v)
	}
	// Rolled back, so the real row is untouched by either probe.
	if v := scalarInt(t, f, `SELECT row_version FROM corporate_records WHERE record_id = $1`, c.RecordID); v != 1 {
		t.Fatalf("row_version moved: %d", v)
	}
}
