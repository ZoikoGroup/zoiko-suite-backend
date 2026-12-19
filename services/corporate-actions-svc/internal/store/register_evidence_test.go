package store_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/store"
)

var evDigest = strings.Repeat("ab", 32)

func evidence(subject domain.EvidenceSubject, id, ref string) *domain.RegisterEvidence {
	return &domain.RegisterEvidence{SubjectType: subject, SubjectID: id, EvidenceType: "TRANSFER_INSTRUMENT", DocumentRef: ref,
		DigestSHA256: evDigest, DocumentCheck: domain.CheckNotChecked, DocumentCheckReason: domain.ReasonNotConfigured, RecordedBy: "secretary"}
}

func TestRegisterEvidence_AttachListGuardsAndTenantIsolation(t *testing.T) {
	f := newShareFixture(t, 1000)
	pool := rawPool(t)
	issue := f.run(t, domain.ShareTxnIssue, 100, "", "alice", "2026-01-10")
	bo := declare(t, f.s, f.ctx, "alice", 100)
	appt := &domain.OfficerAppointment{LegalEntityID: "le-1", PersonID: "p1", OfficeCategory: domain.OfficeOfficer, OfficeTitle: "Secretary",
		TermStart: "2026-01-01", CreatedBy: "secretary"}
	if err := f.s.ProposeAppointment(f.ctx, appt); err != nil {
		t.Fatal(err)
	}

	subjects := map[domain.EvidenceSubject]string{domain.EvidenceSubjectShareClass: f.class.ShareClassID,
		domain.EvidenceSubjectShareTxn: issue.TxnID, domain.EvidenceSubjectOfficer: appt.AppointmentID, domain.EvidenceSubjectBeneficial: bo.UboID}
	for subject, id := range subjects {
		ref, err := f.s.ResolveSubject(f.ctx, subject, id)
		if err != nil || ref.LegalEntityID != "le-1" {
			t.Fatalf("%s resolve: %+v %v", subject, ref, err)
		}
		if subject == domain.EvidenceSubjectShareClass && ref.RowVersion != 0 {
			t.Fatalf("a class has no row_version: %d", ref.RowVersion)
		}
		if subject != domain.EvidenceSubjectShareClass && ref.RowVersion < 1 {
			t.Fatalf("%s row_version: %d", subject, ref.RowVersion)
		}
		e := evidence(subject, id, "vault://doc/"+string(subject))
		if err := f.s.AttachEvidence(f.ctx, e); err != nil {
			t.Fatalf("%s attach: %v", subject, err)
		}
		if e.EvidenceID == "" || e.LegalEntityID != "le-1" || e.RecordedAt.IsZero() {
			t.Fatalf("%s attached: %+v", subject, e)
		}
		if err := f.s.AttachEvidence(f.ctx, evidence(subject, id, "vault://doc/"+string(subject))); !errors.Is(err, domain.ErrEvidenceDuplicate) {
			t.Fatalf("%s same document twice: %v", subject, err)
		}
		list, err := f.s.ListEvidence(f.ctx, subject, id)
		if err != nil || len(list) != 1 || list[0].EvidenceID != e.EvidenceID {
			t.Fatalf("%s list: %+v %v", subject, list, err)
		}
		if _, err := f.s.ListEvidence(tenantCtx("tenant-b"), subject, id); err == nil {
			t.Fatalf("%s: another tenant can see the record", subject)
		}
		if err := f.s.AttachEvidence(tenantCtx("tenant-b"), evidence(subject, id, "vault://doc/x")); err == nil {
			t.Fatalf("%s: another tenant attached evidence", subject)
		}
	}
	if err := f.s.AttachEvidence(f.ctx, evidence(domain.EvidenceSubjectOfficer, "ofc-missing", "d")); !errors.Is(err, domain.ErrOfficerNotFound) {
		t.Fatalf("missing officer: %v", err)
	}
	if err := f.s.AttachEvidence(f.ctx, evidence(domain.EvidenceSubjectShareClass, "shc-missing", "d")); !errors.Is(err, domain.ErrShareClassNotFound) {
		t.Fatalf("missing class: %v", err)
	}

	// Attaching evidence does not move the record it supports.
	after, _ := f.s.GetShareTransaction(f.ctx, issue.TxnID)
	if after.RowVersion != issue.RowVersion || after.Status != issue.Status {
		t.Fatalf("evidence changed the transaction: %+v -> %+v", issue, after)
	}

	// expected_version is compared with the locked row of an aggregate; a stale one attaches nothing.
	stale := store.WithExpectedVersion(f.ctx, issue.RowVersion+5)
	if err := f.s.AttachEvidence(stale, evidence(domain.EvidenceSubjectShareTxn, issue.TxnID, "vault://doc/stale")); err == nil {
		t.Fatal("stale expected_version accepted")
	} else {
		var vc *domain.VersionConflict
		if !errors.As(err, &vc) || vc.Current != issue.RowVersion {
			t.Fatalf("version conflict: %v", err)
		}
	}
	current := store.WithExpectedVersion(f.ctx, issue.RowVersion)
	if err := f.s.AttachEvidence(current, evidence(domain.EvidenceSubjectShareTxn, issue.TxnID, "vault://doc/current")); err != nil {
		t.Fatalf("current expected_version: %v", err)
	}

	// Append-only, and rows that break the table's rules are refused at the database.
	for _, q := range []string{
		`UPDATE register_evidence SET description = 'edited'`,
		`DELETE FROM register_evidence`,
		`INSERT INTO register_evidence (evidence_id, tenant_id, legal_entity_id, subject_type, subject_id, evidence_type, document_ref, digest_sha256, document_check, recorded_by)
		 VALUES ('x','tenant-a','le-1','SHARE_CLASS','s','CONSENT','d','nothex','VERIFIED','u')`,
		`INSERT INTO register_evidence (evidence_id, tenant_id, legal_entity_id, subject_type, subject_id, evidence_type, document_ref, digest_sha256, document_check, recorded_by)
		 VALUES ('y','tenant-a','le-1','SHARE_CLASS','s','CONSENT','d','` + evDigest + `','MISMATCH','u')`,
	} {
		if _, err := pool.Exec(context.Background(), q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
	// Four subjects, plus the one attached with the current expected_version.
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM register_evidence`).Scan(&n); err != nil || n != 5 {
		t.Fatalf("rows: %d %v", n, err)
	}
}

func TestShareFilings_LifecycleGuardsAndDerivedCapital(t *testing.T) {
	f := newShareFixture(t, 1000)
	pool := rawPool(t)
	issue := f.run(t, domain.ShareTxnIssue, 600, "", "alice", "2026-01-10")
	pending := f.propose(t, domain.ShareTxnIssue, 50, "", "bob", "2026-02-01")
	sub := domain.SubmitShareFilingRequest{Outcome: domain.FilingSubmitted, RegistryRef: "REG-1", SubmittedOn: "2026-01-20"}

	// A change that has not taken effect cannot be filed.
	if _, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, pending.TxnID, "secretary", sub); !errors.Is(err, domain.ErrShareFilingStatus) {
		t.Fatalf("filing a proposal: %v", err)
	}
	if _, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, "stx-missing", "secretary", sub); !errors.Is(err, domain.ErrShareTxnNotFound) {
		t.Fatalf("missing txn: %v", err)
	}
	first, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "secretary", sub)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if first.FilingType != domain.ShareFilingIssue || first.Kind != "SUBMISSION" || first.LegalEntityID != "le-1" || first.OccurredOn != "2026-01-20" {
		t.Fatalf("submission: %+v", first)
	}
	// Filing never changes the transaction.
	after, _ := f.s.GetShareTransaction(f.ctx, issue.TxnID)
	if after.RowVersion != issue.RowVersion || after.Status != issue.Status || after.EffectiveDate != issue.EffectiveDate {
		t.Fatalf("filing changed the transaction: %+v", after)
	}
	// While a submission awaits the registry's answer, another is refused.
	if _, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "secretary", sub); !errors.Is(err, domain.ErrShareFilingOpen) {
		t.Fatalf("second open submission: %v", err)
	}
	// The answer must belong to this change, be to a submission, and is given once. It is a manual attestation: a
	// second person's review of the source artifact comes first, and the attestor is a third person.
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "sfl-missing", "clerk",
		attestation("srv-x", "sfl-missing", domain.FilingRejected, "A")); !errors.Is(err, domain.ErrShareFilingNotFound) {
		t.Fatalf("unknown submission: %v", err)
	}
	rv := f.review(t, issue.TxnID, first.FilingID, "reviewer")
	rej, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk",
		attestation(rv.ReviewID, first.FilingID, domain.FilingRejected, "ACK-1"))
	if err != nil || rej.Kind != "ACKNOWLEDGEMENT" || rej.AnswersFilingID != first.FilingID || rej.Outcome != domain.FilingRejected ||
		rej.ReviewID != rv.ReviewID || rej.ReviewedBy != "reviewer" || rej.DocumentHash != evDigest || rej.ReceivedAt == nil {
		t.Fatalf("rejection: %+v %v", rej, err)
	}
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk",
		attestation(rv.ReviewID, first.FilingID, domain.FilingAccepted, "ACK-2")); !errors.Is(err, domain.ErrShareFilingAnswered) {
		t.Fatalf("answered twice: %v", err)
	}
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, rej.FilingID, "clerk",
		attestation(rv.ReviewID, rej.FilingID, domain.FilingAccepted, "ACK-3")); !errors.Is(err, domain.ErrShareFilingNotASubmit) {
		t.Fatalf("answering an answer: %v", err)
	}
	// After a rejection the change is filed again. A timeout leaves the outcome unknown (PENDING): the original attempt
	// has to be resolved before another is made, and an acceptance closes the change to further filings.
	pend, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "secretary",
		domain.SubmitShareFilingRequest{Outcome: domain.FilingPending, SubmittedOn: "2026-01-27", Reason: "registry timed out"})
	if err != nil || pend.Outcome != domain.FilingPending {
		t.Fatalf("resubmit after rejection: %+v %v", pend, err)
	}
	if _, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "secretary", sub); !errors.Is(err, domain.ErrShareFilingOpen) {
		t.Fatalf("retry before the unknown outcome is resolved: %v", err)
	}
	res := domain.ResolveShareFilingRequest{Outcome: domain.FilingNotReceived, Reason: "registry confirms it holds nothing", ResolvedOn: "2026-01-28"}
	if _, err := f.s.ResolveShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, pend.FilingID, "secretary", res); !errors.Is(err, domain.ErrAttestationNotIndependent) {
		t.Fatalf("the person who recorded the timeout resolving it: %v", err)
	}
	if _, err := f.s.ResolveShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, first.FilingID, "clerk", res); !errors.Is(err, domain.ErrShareFilingNotPending) {
		t.Fatalf("resolving a submission that is not PENDING: %v", err)
	}
	resolved, err := f.s.ResolveShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, pend.FilingID, "clerk", res)
	if err != nil || resolved.Kind != domain.FilingKindResolution || resolved.Outcome != domain.FilingNotReceived {
		t.Fatalf("resolve: %+v %v", resolved, err)
	}
	third, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "secretary", sub)
	if err != nil {
		t.Fatalf("retry once the original attempt is resolved: %v", err)
	}
	rv3 := f.review(t, issue.TxnID, third.FilingID, "reviewer")
	if _, err := f.s.AcknowledgeShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, third.FilingID, "clerk",
		attestation(rv3.ReviewID, third.FilingID, domain.FilingAccepted, "ACK-4")); err != nil {
		t.Fatalf("accept: %v", err)
	}
	if _, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID, "secretary", sub); !errors.Is(err, domain.ErrShareFilingOpen) {
		t.Fatalf("submit after acceptance: %v", err)
	}
	list, err := f.s.ListShareFilings(f.ctx, domain.ShareFilingSubjectTxn, issue.TxnID)
	if err != nil || len(list) != 6 {
		t.Fatalf("history keeps every fact: %d %v", len(list), err)
	}
	if got, err := f.s.GetShareFiling(f.ctx, first.FilingID); err != nil || got.FilingID != first.FilingID {
		t.Fatalf("get filing: %v", err)
	}
	// A filing is not visible to another tenant, and the stale expected_version is compared with the transaction.
	if _, err := f.s.GetShareFiling(tenantCtx("tenant-b"), first.FilingID); !errors.Is(err, domain.ErrShareFilingNotFound) {
		t.Fatalf("other tenant: %v", err)
	}
	if _, err := f.s.SubmitShareFiling(store.WithExpectedVersion(f.ctx, issue.RowVersion+9), domain.ShareFilingSubjectTxn, issue.TxnID, "secretary", sub); err == nil {
		t.Fatal("stale expected_version accepted")
	}

	// The class is filed against too (its creation), and the filing type follows the subject.
	cf, err := f.s.SubmitShareFiling(f.ctx, domain.ShareFilingSubjectClass, f.class.ShareClassID, "secretary", sub)
	if err != nil || cf.FilingType != domain.ShareFilingClassCreation {
		t.Fatalf("class filing: %+v %v", cf, err)
	}

	// Capital detail is derived from the ledger: only the effective issue counts, the proposal is pending.
	if err := f.s.AttachEvidence(f.ctx, evidence(domain.EvidenceSubjectShareClass, f.class.ShareClassID, "vault://doc/c")); err != nil {
		t.Fatal(err)
	}
	capital, err := f.s.ShareClassCapital(f.ctx, f.class.ShareClassID, "2026-03-01")
	if err != nil {
		t.Fatal(err)
	}
	if capital.IssuedQuantity != 600 || capital.UnissuedAuthorized != 400 || capital.HolderCount != 1 || !capital.Reconciled ||
		capital.PendingTransactions != 1 || capital.PendingQuantity != 50 || capital.EvidenceCount != 1 || capital.FilingCount != 1 ||
		capital.Class.ClassCode != "ORD" || capital.HolderIdentity != "UNVERIFIED" {
		t.Fatalf("capital: %+v", capital)
	}
	if before, _ := f.s.ShareClassCapital(f.ctx, f.class.ShareClassID, "2026-01-01"); before.IssuedQuantity != 0 || before.UnissuedAuthorized != 1000 {
		t.Fatalf("capital before the issue: %+v", before)
	}
	if _, err := f.s.ShareClassCapital(tenantCtx("tenant-b"), f.class.ShareClassID, "2026-03-01"); !errors.Is(err, domain.ErrShareClassNotFound) {
		t.Fatalf("other tenant capital: %v", err)
	}

	for _, q := range []string{
		`UPDATE share_register_filings SET reason = 'edited'`,
		`DELETE FROM share_register_filings`,
		// A submission cannot claim to answer, an answer must name its submission and carry the registry's reference.
		`INSERT INTO share_register_filings (filing_id, tenant_id, legal_entity_id, subject_type, subject_id, filing_type, kind, outcome, occurred_on, answers_filing_id, recorded_by)
		 VALUES ('z1','tenant-a','le-1','SHARE_CLASS','s','SHARE_ISSUE','SUBMISSION','SUBMITTED','2026-01-01','` + first.FilingID + `','u')`,
		`INSERT INTO share_register_filings (filing_id, tenant_id, legal_entity_id, subject_type, subject_id, filing_type, kind, outcome, occurred_on, recorded_by)
		 VALUES ('z2','tenant-a','le-1','SHARE_CLASS','s','SHARE_ISSUE','ACKNOWLEDGEMENT','ACCEPTED','2026-01-01','u')`,
		`INSERT INTO share_register_filings (filing_id, tenant_id, legal_entity_id, subject_type, subject_id, filing_type, kind, outcome, occurred_on, answers_filing_id, recorded_by)
		 VALUES ('z3','tenant-a','le-1','SHARE_CLASS','s','SHARE_ISSUE','ACKNOWLEDGEMENT','ACCEPTED','2026-01-01','sfl-nope','u')`,
	} {
		if _, err := pool.Exec(context.Background(), q); err == nil {
			t.Errorf("accepted: %s", q)
		}
	}
}

func TestOfficerFilings_ListIsPerAppointmentAndTenant(t *testing.T) {
	f := newOfficerFixture(t)
	a := f.appoint(t, f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", ""))
	if _, err := f.s.RecordFiling(f.ctx, a.AppointmentID, "secretary",
		domain.RecordFilingRequest{FilingType: "APPOINTMENT", ReceiptRef: "RCPT-1", FiledOn: "2026-01-05"}); err != nil {
		t.Fatal(err)
	}
	list, err := f.s.ListOfficerFilings(f.ctx, a.AppointmentID)
	if err != nil || len(list) != 1 || list[0].ReceiptRef != "RCPT-1" {
		t.Fatalf("officer filings: %+v %v", list, err)
	}
	if _, err := f.s.ListOfficerFilings(tenantCtx("tenant-b"), a.AppointmentID); !errors.Is(err, domain.ErrOfficerNotFound) {
		t.Fatalf("other tenant: %v", err)
	}
	if _, err := f.s.ListOfficerFilings(f.ctx, "ofc-missing"); !errors.Is(err, domain.ErrOfficerNotFound) {
		t.Fatalf("missing: %v", err)
	}
}

// rawPool is a second connection to the already-reset test database, for statements that go around the store.
func rawPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), os.Getenv("TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
