package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"zoiko.io/filing-tracker-svc/internal/domain"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/store"
)

func linked(runID, period string) *domain.FilingRequirement {
	st, ref := domain.SourceTypePayrollRun, runID
	return &domain.FilingRequirement{LegalEntityID: "le", JurisdictionID: "GB", FilingAuthority: "DEMO-AUTHORITY",
		FilingType: "DEMO_PAYROLL_RETURN", PeriodKey: period, DueDate: "2026-12-19", CreatedBy: "p1",
		SourceType: &st, SourceRef: &ref}
}

// A filing linked to a payroll run is listed by its source, and the authority's
// answer (rejection, resubmission, confirmation) is recorded with who and what
// evidence, by someone other than the submitter.
func TestPgStore_SourceLinkRejectResubmitConfirm(t *testing.T) {
	pool := freshTestDB(t)
	ctx := middleware.WithTenant(context.Background(), "tenant-ft")
	s := store.NewPgStore(pool)

	f := linked("run-1", "2026-11")
	if err := s.Create(ctx, f, meta); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.Create(ctx, linked("run-2", "2026-10"), meta); err != nil {
		t.Fatalf("create other: %v", err)
	}
	if err := s.Create(ctx, newReq("2026Q4", "2027-01-31"), meta); err != nil {
		t.Fatalf("create unlinked: %v", err)
	}

	got, err := s.List(ctx, domain.ListFilter{SourceType: domain.SourceTypePayrollRun, SourceRef: "run-1"})
	if err != nil || len(got) != 1 || got[0].FilingID != f.FilingID {
		t.Fatalf("list by source: %v %+v", err, got)
	}

	rej := &domain.RejectFilingRequest{RejectionReason: "employer reference mismatch", EvidenceRef: "doc://rej-1"}
	if _, err := s.Reject(ctx, f.FilingID, rej, store.EventMeta{ActorID: "p3"}); !errors.Is(err, domain.ErrNotSubmittedForRejection) {
		t.Fatalf("reject SCHEDULED: want ErrNotSubmittedForRejection, got %v", err)
	}
	sub := &domain.SubmitFilingRequest{SubmissionReference: "SUB-1", SubmittedBy: "p2", EvidenceRef: "doc://receipt-1"}
	if _, err := s.Submit(ctx, f.FilingID, sub, store.EventMeta{ActorID: "p2"}); err != nil {
		t.Fatalf("submit: %v", err)
	}
	if _, err := s.Reject(ctx, f.FilingID, rej, store.EventMeta{ActorID: "p2"}); !errors.Is(err, domain.ErrSegregationOfDuties) {
		t.Fatalf("submitter rejects: want ErrSegregationOfDuties, got %v", err)
	}
	r, err := s.Reject(ctx, f.FilingID, rej, store.EventMeta{ActorID: "p3"})
	if err != nil || r.Status != domain.StatusRejected || r.RejectedBy == nil || *r.RejectedBy != "p3" {
		t.Fatalf("reject: %v %+v", err, r)
	}

	// Resubmission clears the previous answer; the rejection stays on its event.
	sub2 := &domain.SubmitFilingRequest{SubmissionReference: "SUB-2", SubmittedBy: "p2"}
	if _, err := s.Submit(ctx, f.FilingID, sub2, store.EventMeta{ActorID: "p2"}); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	again, _ := s.GetByID(ctx, f.FilingID)
	if again.Status != domain.StatusSubmitted || again.RejectedBy != nil || again.RejectionReason != "" || *again.SubmissionReference != "SUB-2" {
		t.Fatalf("resubmitted row: %+v", again)
	}

	c, err := s.Confirm(ctx, f.FilingID, &domain.ConfirmFilingRequest{ConfirmationReference: "ACK-9", EvidenceRef: "doc://ack-9"}, store.EventMeta{ActorID: "p3"})
	if err != nil || c.ConfirmedBy == nil || *c.ConfirmedBy != "p3" {
		t.Fatalf("confirm: %v %+v", err, c)
	}
	final, _ := s.GetByID(ctx, f.FilingID)
	if final.Status != domain.StatusConfirmed || final.ConfirmationEvidenceRef == nil || *final.ConfirmationEvidenceRef != "doc://ack-9" {
		t.Fatalf("confirmed row: %+v", final)
	}

	var events int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'filing.rejected'`, f.FilingID).Scan(&events); err != nil || events != 1 {
		t.Fatalf("filing.rejected events: %d %v", events, err)
	}
}

// The database refuses a half-named source and a confirmation by the submitter,
// whatever path writes the row.
func TestPgStore_ConstraintsHoldWithoutTheService(t *testing.T) {
	pool := freshTestDB(t)
	ctx := context.Background()
	_, err := pool.Exec(ctx, `INSERT INTO filing_requirements (filing_id, tenant_id, legal_entity_id, jurisdiction_id, filing_authority, period_key, due_date, created_by, source_type)
		VALUES ('x1', 't', 'le', 'GB', 'A', '2026-11', '2026-12-01', 'p', 'PAYROLL_RUN')`)
	assertConstraint(t, err, "filing_requirements_source_pair")

	_, err = pool.Exec(ctx, `INSERT INTO filing_requirements (filing_id, tenant_id, legal_entity_id, jurisdiction_id, filing_authority, period_key, due_date, created_by, status, submitted_by, confirmed_by)
		VALUES ('x2', 't', 'le', 'GB', 'A', '2026-11', '2026-12-01', 'p', 'CONFIRMED', 'p2', 'p2')`)
	assertConstraint(t, err, "filing_requirements_response_not_submitter")

	_, err = pool.Exec(ctx, `INSERT INTO filing_requirements (filing_id, tenant_id, legal_entity_id, jurisdiction_id, filing_authority, period_key, due_date, created_by, status)
		VALUES ('x3', 't', 'le', 'GB', 'A', '2026-11', '2026-12-01', 'p', 'SENT')`)
	assertConstraint(t, err, "filing_requirements_status_known")
}

func assertConstraint(t *testing.T, err error, name string) {
	t.Helper()
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != name {
		t.Fatalf("want constraint %s, got %v", name, err)
	}
}
