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

type recordFixture struct {
	pool *pgxpool.Pool
	s    *store.PgStore
	ctx  context.Context
}

func newRecordFixture(t *testing.T) *recordFixture {
	t.Helper()
	pool := openTestPool(t)
	ctx := context.Background()
	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS corporate_record_checks, corporate_record_filings, corporate_record_events, corporate_records CASCADE; DROP FUNCTION IF EXISTS corporate_record_guard();`)
	_, filename, _, _ := runtime.Caller(0)
	for _, m := range []string{"000009_corporate_record.up.sql", "000011_corporate_record_checks.up.sql"} {
		sql, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "../../deployments/migrations", m))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply migration %s: %v", m, err)
		}
	}
	return &recordFixture{pool: pool, s: store.NewPgStore(pool), ctx: tenantCtx("tenant-a")}
}

func (f *recordFixture) create(t *testing.T, typ domain.RecordType, series string, filing bool) *domain.CorporateRecord {
	t.Helper()
	c := &domain.CorporateRecord{LegalEntityID: "le-1", RecordType: typ, SeriesKey: series, Title: "t", DocumentRef: "vault://d",
		DigestSHA256: "", FilingRequired: filing, CreatedBy: "maker"}
	if typ == domain.RecordRegistryParticulars {
		c.SeriesKey = "registry-particulars"
		c.Particulars = map[string]interface{}{"registered_name": "Acme Ltd", "registration_number": "123"}
	}
	if err := f.s.CreateRecord(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *recordFixture) approve(t *testing.T, id string) {
	t.Helper()
	if _, err := f.s.ApproveRecord(f.ctx, id, "checker"); err != nil {
		t.Fatal(err)
	}
}

func TestCorporateRecord_LifecycleWithFiling(t *testing.T) {
	f := newRecordFixture(t)
	c := f.create(t, domain.RecordConstitutional, "articles", true)
	if c.Status != domain.RecordDraft || c.EntityIdentity != "UNVERIFIED" || c.DocumentCheck != "NOT_CHECKED" || c.LegalHold != "NOT_CHECKED" {
		t.Fatalf("created: %+v", c)
	}
	if _, err := f.s.ApproveRecord(f.ctx, c.RecordID, "maker"); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("self approval: %v", err)
	}
	// Not filed and not approved: it cannot be filed or made effective yet.
	if _, err := f.s.RecordFilingSubmission(f.ctx, c.RecordID, "sec", domain.FileRecordRequest{Outcome: "SUBMITTED", SubmittedOn: "2026-02-01"}); !errors.Is(err, domain.ErrRecordWrongStatus) {
		t.Fatalf("file before approval: %v", err)
	}
	f.approve(t, c.RecordID)
	// A record that needs a filing cannot take effect on approval alone.
	if _, err := f.s.MakeEffective(f.ctx, c.RecordID, "sec", "2026-03-01"); !errors.Is(err, domain.ErrRecordWrongStatus) {
		t.Fatalf("effective before registry acceptance: %v", err)
	}
	// A timeout is a PENDING attempt, not a failure; the registry answers later.
	pend, err := f.s.RecordFilingSubmission(f.ctx, c.RecordID, "sec", domain.FileRecordRequest{Outcome: "PENDING", SubmittedOn: "2026-02-01", Reason: "registry timed out"})
	if err != nil || pend.Outcome != "PENDING" {
		t.Fatalf("pending: %v %+v", err, pend)
	}
	if _, err := f.s.RecordFilingSubmission(f.ctx, c.RecordID, "sec", domain.FileRecordRequest{Outcome: "SUBMITTED", SubmittedOn: "2026-02-02"}); !errors.Is(err, domain.ErrRecordWrongStatus) {
		t.Fatalf("second submission while one is out: %v", err)
	}
	rej, err := f.s.LinkRegistryAcknowledgement(f.ctx, c.RecordID, "sec", domain.AcknowledgeRecordRequest{Outcome: "REJECTED", RegistryRef: "R-1", DecidedOn: "2026-02-05", Reason: "wrong form"})
	if err != nil || rej.AnswersFilingID != pend.FilingID {
		t.Fatalf("rejection: %v %+v", err, rej)
	}
	// Refiling after a rejection is a new attempt; the earlier ones stay.
	if _, err := f.s.RecordFilingSubmission(f.ctx, c.RecordID, "sec", domain.FileRecordRequest{Outcome: "SUBMITTED", SubmittedOn: "2026-02-10"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.LinkRegistryAcknowledgement(f.ctx, c.RecordID, "sec", domain.AcknowledgeRecordRequest{Outcome: "ACCEPTED", RegistryRef: "R-2", DecidedOn: "2026-02-12"}); err != nil {
		t.Fatal(err)
	}
	got, _ := f.s.GetRecord(f.ctx, c.RecordID)
	if got.Status != domain.RecordAccepted || got.EffectiveFrom != "" {
		t.Fatalf("accepted is not effective: %+v", got)
	}
	// The effective date is supplied; the acceptance date does not set it. A maker cannot put their own constitutional record in force.
	if _, err := f.s.MakeEffective(f.ctx, c.RecordID, "maker", "2026-01-15"); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("maker effecting own constitutional record: %v", err)
	}
	eff, err := f.s.MakeEffective(f.ctx, c.RecordID, "sec", "2026-01-15")
	if err != nil || eff.Status != domain.RecordEffective || eff.EffectiveFrom != "2026-01-15" {
		t.Fatalf("effective: %v %+v", err, eff)
	}
	hist, _ := f.s.ListFilingHistory(f.ctx, c.RecordID)
	if len(hist) != 4 {
		t.Fatalf("filing history keeps every attempt and answer, got %d", len(hist))
	}
	d, _ := f.s.GetRecordDetail(f.ctx, c.RecordID)
	if d.RegistryAdapter != "NOT_CONNECTED" || len(d.Events) < 7 {
		t.Fatalf("detail: %s events=%d", d.RegistryAdapter, len(d.Events))
	}
}

func TestCorporateRecord_SupersedeAndAsOf(t *testing.T) {
	f := newRecordFixture(t)
	v1 := f.create(t, domain.RecordRegistryParticulars, "", false)
	f.approve(t, v1.RecordID)
	if _, err := f.s.MakeEffective(f.ctx, v1.RecordID, "sec", "2020-01-31"); err != nil {
		t.Fatal(err)
	}
	v2 := f.create(t, domain.RecordRegistryParticulars, "", false)
	f.approve(t, v2.RecordID)
	// Only one version of the particulars is in force: the second must supersede the first.
	if _, err := f.s.MakeEffective(f.ctx, v2.RecordID, "sec", "2024-06-01"); !errors.Is(err, domain.ErrRecordSeriesBusy) {
		t.Fatalf("second in force: %v", err)
	}
	if _, err := f.s.SupersedeRecord(f.ctx, v1.RecordID, "maker", domain.SupersedeRecordRequest{SuccessorRecordID: v2.RecordID, EffectiveFrom: "2024-06-01"}); !errors.Is(err, domain.ErrSelfApprovalNotAllowed) {
		t.Fatalf("maker superseding with their own record: %v", err)
	}
	if _, err := f.s.SupersedeRecord(f.ctx, v1.RecordID, "sec", domain.SupersedeRecordRequest{SuccessorRecordID: v2.RecordID, EffectiveFrom: "2020-01-31"}); !errors.Is(err, domain.ErrRecordDate) {
		t.Fatalf("not after the old one: %v", err)
	}
	other := f.create(t, domain.RecordConstitutional, "articles", false)
	f.approve(t, other.RecordID)
	if _, err := f.s.SupersedeRecord(f.ctx, v1.RecordID, "sec", domain.SupersedeRecordRequest{SuccessorRecordID: other.RecordID, EffectiveFrom: "2024-06-01"}); !errors.Is(err, domain.ErrRecordSeries) {
		t.Fatalf("different series: %v", err)
	}
	old, err := f.s.SupersedeRecord(f.ctx, v1.RecordID, "sec", domain.SupersedeRecordRequest{SuccessorRecordID: v2.RecordID, EffectiveFrom: "2024-06-01"})
	if err != nil || old.Status != domain.RecordSuperseded || old.EffectiveTo != "2024-05-31" || old.SupersededBy != v2.RecordID {
		t.Fatalf("superseded: %v %+v", err, old)
	}
	nw, _ := f.s.GetRecord(f.ctx, v2.RecordID)
	if nw.Status != domain.RecordEffective || nw.Supersedes != v1.RecordID || nw.EffectiveFrom != "2024-06-01" {
		t.Fatalf("successor: %+v", nw)
	}
	// As of a legal effective date, the book shows what was in force then.
	for date, want := range map[string]string{"2022-01-01": v1.RecordID, "2024-05-31": v1.RecordID, "2024-06-01": v2.RecordID, "2026-01-01": v2.RecordID} {
		got, err := f.s.GetAsOfRecord(f.ctx, "le-1", "REGISTRY_PARTICULARS", "", date, "effective")
		if err != nil || len(got) != 1 || got[0].RecordID != want {
			t.Fatalf("as of %s: %v %+v", date, err, got)
		}
	}
	if got, _ := f.s.GetAsOfRecord(f.ctx, "le-1", "REGISTRY_PARTICULARS", "", "2019-12-31", "effective"); len(got) != 0 {
		t.Fatalf("before incorporation: %+v", got)
	}
	// By recording date: everything here was recorded today, so the book as of yesterday is empty and as of
	// today shows only what is still in force (the successor).
	if got, _ := f.s.GetAsOfRecord(f.ctx, "le-1", "", "", "2000-01-01", "recorded"); len(got) != 0 {
		t.Fatalf("recorded before it existed: %+v", got)
	}
	got, _ := f.s.GetAsOfRecord(f.ctx, "le-1", "REGISTRY_PARTICULARS", "", "2999-01-01", "recorded")
	if len(got) != 1 || got[0].RecordID != v2.RecordID {
		t.Fatalf("recorded far future: %+v", got)
	}
	// The superseded record is shelved, never deleted.
	if _, err := f.s.ArchiveRecord(f.ctx, v1.RecordID, "sec"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.ArchiveRecord(f.ctx, v2.RecordID, "sec"); !errors.Is(err, domain.ErrRecordWrongStatus) {
		t.Fatalf("archive in-force record: %v", err)
	}
	if got, _ := f.s.GetAsOfRecord(f.ctx, "le-1", "REGISTRY_PARTICULARS", "", "2022-01-01", "effective"); len(got) != 1 {
		t.Fatalf("archived record still reconstructable: %+v", got)
	}
}

func TestCorporateRecord_WithdrawCertificateAndGuards(t *testing.T) {
	f := newRecordFixture(t)
	art := f.create(t, domain.RecordConstitutional, "articles", false)
	cert := &domain.CorporateRecord{LegalEntityID: "le-1", RecordType: domain.RecordCertificate, Title: "cert", DocumentRef: "d",
		ParentRecord: art.RecordID, CreatedBy: "maker"}
	if err := f.s.CreateRecord(f.ctx, cert); err != nil {
		t.Fatal(err)
	}
	orphan := &domain.CorporateRecord{LegalEntityID: "le-1", RecordType: domain.RecordCertificate, Title: "cert", DocumentRef: "d",
		ParentRecord: "crec-missing", CreatedBy: "maker"}
	if err := f.s.CreateRecord(f.ctx, orphan); !errors.Is(err, domain.ErrRecordNotFound) {
		t.Fatalf("certificate of nothing: %v", err)
	}
	if _, err := f.s.RecordFilingSubmission(f.ctx, art.RecordID, "sec", domain.FileRecordRequest{Outcome: "SUBMITTED", SubmittedOn: "2026-01-01"}); !errors.Is(err, domain.ErrRecordFiling) {
		t.Fatalf("file a record that needs none: %v", err)
	}
	w, err := f.s.WithdrawRecord(f.ctx, art.RecordID, "sec", "drafted in error")
	if err != nil || w.Status != domain.RecordWithdrawn || w.WithdrawnReason != "drafted in error" {
		t.Fatalf("withdraw: %v %+v", err, w)
	}
	// A record in force is superseded, never withdrawn.
	e := f.create(t, domain.RecordBookEntry, "", false)
	f.approve(t, e.RecordID)
	if _, err := f.s.MakeEffective(f.ctx, e.RecordID, "maker", "2026-01-01"); err != nil {
		t.Fatalf("a non-constitutional maker may put it in force: %v", err)
	}
	if _, err := f.s.WithdrawRecord(f.ctx, e.RecordID, "sec", "x"); !errors.Is(err, domain.ErrRecordWrongStatus) {
		t.Fatalf("withdraw in force: %v", err)
	}
	// Content is never edited and nothing is deleted.
	if _, err := f.pool.Exec(f.ctx, `UPDATE corporate_records SET title = 'changed' WHERE record_id = $1`, e.RecordID); err == nil {
		t.Fatal("content edit should be rejected by the guard")
	}
}

func TestCorporateRecord_TenantIsolation(t *testing.T) {
	f := newRecordFixture(t)
	c := f.create(t, domain.RecordBookEntry, "", false)
	if _, err := f.s.GetRecord(tenantCtx("tenant-b"), c.RecordID); !errors.Is(err, domain.ErrRecordNotFound) {
		t.Fatalf("other tenant: %v", err)
	}
	if list, _ := f.s.ListRecordBook(tenantCtx("tenant-b"), domain.RecordFilter{LegalEntityID: "le-1"}, 50, 0); len(list) != 0 {
		t.Fatalf("other tenant list: %+v", list)
	}
}

func (f *recordFixture) check(t *testing.T, id, kind, result, reason, trigger string) *domain.RecordCheck {
	t.Helper()
	c := &domain.RecordCheck{RecordID: id, Kind: kind, Result: result, Reason: reason, Trigger: trigger, CheckedBy: "maker",
		Detail: map[string]interface{}{"k": "v"}}
	if err := f.s.RecordCheck(f.ctx, c); err != nil {
		t.Fatalf("record %s %s: %v", kind, result, err)
	}
	return c
}

// A record reads NOT_CHECKED until a check is recorded, then shows the LATEST answer of each kind with its reason and
// time; the earlier answers stay in the history.
func TestCorporateRecord_ChecksReplaceTheMarkersAndStayInTheHistory(t *testing.T) {
	f := newRecordFixture(t)
	rec := f.create(t, domain.RecordConstitutional, "articles", false)
	got, _ := f.s.GetRecord(f.ctx, rec.RecordID)
	if got.DocumentCheck != domain.CheckNotChecked || got.LegalHold != domain.CheckNotChecked || got.EntityIdentity != "UNVERIFIED" ||
		got.DocumentCheckedAt != nil || got.LegalHoldCheckedAt != nil {
		t.Fatalf("before any check: %+v", got)
	}

	f.check(t, rec.RecordID, domain.CheckDocument, domain.CheckNotChecked, domain.ReasonUnavailable, domain.TriggerCreate)
	f.check(t, rec.RecordID, domain.CheckDocument, domain.CheckVerified, "", domain.TriggerCreate)
	f.check(t, rec.RecordID, domain.CheckLegalHold, domain.CheckBlocked, "", domain.TriggerWithdraw)
	f.check(t, rec.RecordID, domain.CheckLegalHold, domain.CheckNotChecked, domain.ReasonNotConfigured, domain.TriggerWithdraw)

	got, _ = f.s.GetRecord(f.ctx, rec.RecordID)
	if got.DocumentCheck != domain.CheckVerified || got.DocumentCheckedAt == nil {
		t.Fatalf("document marker must be the latest answer: %+v", got)
	}
	if got.LegalHold != domain.CheckNotChecked || got.LegalHoldReason != domain.ReasonNotConfigured {
		t.Fatalf("legal-hold marker must be the latest answer, with its reason: %q %q", got.LegalHold, got.LegalHoldReason)
	}
	book, _ := f.s.ListRecordBook(f.ctx, domain.RecordFilter{LegalEntityID: "le-1"}, 10, 0)
	if len(book) != 1 || book[0].DocumentCheck != domain.CheckVerified {
		t.Fatalf("the record book must carry the same markers: %+v", book)
	}
	detail, err := f.s.GetRecordDetail(f.ctx, rec.RecordID)
	if err != nil || len(detail.Checks) != 4 || detail.Checks[0].Result != domain.CheckNotChecked || detail.Checks[0].Reason != domain.ReasonUnavailable ||
		detail.Checks[2].Detail["k"] != "v" {
		t.Fatalf("history: %v %+v", err, detail.Checks)
	}
}

// What a check may say is bounded by the database: a pass cannot be recorded for the wrong kind, an unanswered check
// must say why, history cannot be edited, and another tenant sees none of it.
func TestCorporateRecord_ChecksAreBoundedAppendOnlyAndTenantScoped(t *testing.T) {
	f := newRecordFixture(t)
	rec := f.create(t, domain.RecordConstitutional, "articles", false)
	bad := []domain.RecordCheck{
		{RecordID: rec.RecordID, Kind: domain.CheckLegalHold, Result: domain.CheckVerified, Trigger: domain.TriggerWithdraw, CheckedBy: "m"},
		{RecordID: rec.RecordID, Kind: domain.CheckDocument, Result: domain.CheckClear, Trigger: domain.TriggerCreate, CheckedBy: "m"},
		{RecordID: rec.RecordID, Kind: domain.CheckDocument, Result: domain.CheckNotChecked, Trigger: domain.TriggerCreate, CheckedBy: "m"},
		{RecordID: rec.RecordID, Kind: domain.CheckDocument, Result: domain.CheckVerified, Trigger: "SOMETIME", CheckedBy: "m"},
	}
	for i := range bad {
		if err := f.s.RecordCheck(f.ctx, &bad[i]); err == nil {
			t.Errorf("case %d was accepted: %+v", i, bad[i])
		}
	}
	c := f.check(t, rec.RecordID, domain.CheckDocument, domain.CheckVerified, "", domain.TriggerCreate)
	if _, err := f.pool.Exec(context.Background(), `UPDATE corporate_record_checks SET result = 'MISMATCH' WHERE check_id = $1`, c.CheckID); err == nil {
		t.Error("a recorded check was edited")
	}
	if _, err := f.pool.Exec(context.Background(), `DELETE FROM corporate_record_checks WHERE check_id = $1`, c.CheckID); err == nil {
		t.Error("a recorded check was deleted")
	}
	if list, _ := f.s.ListChecks(tenantCtx("tenant-b"), rec.RecordID); len(list) != 0 {
		t.Errorf("another tenant read the checks: %v", list)
	}
	if err := f.s.RecordCheck(tenantCtx("tenant-b"), &domain.RecordCheck{RecordID: rec.RecordID, Kind: domain.CheckDocument, Result: domain.CheckVerified, Trigger: domain.TriggerCreate, CheckedBy: "m"}); err == nil {
		t.Error("another tenant recorded a check against this record")
	}
}
