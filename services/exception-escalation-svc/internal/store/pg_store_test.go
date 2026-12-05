package store

import (
	"context"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/exception-escalation-svc/internal/domain"
	"zoiko.io/exception-escalation-svc/internal/middleware"
)

// Needs a database with deployments/migrations applied:
//
//	TEST_DATABASE_URL=postgres://postgres:postgres@127.0.0.1:5432/<scratch> go test ./internal/store/
func testStore(t *testing.T) (*PgStore, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return NewPgStore(pool), middleware.WithTenant(context.Background(), uuid.NewString())
}

// FindExceptionCaseByID scanned into a nil *ExceptionCase, so creating a case
// (which reads it back) and opening one both panicked: every POST
// /v1/exceptions answered 500 (3 Dec 2026, found from the My Work ->
// Exceptions console).
func TestCreateAndReadExceptionCase(t *testing.T) {
	s, ctx := testStore(t)
	created, err := s.CreateExceptionCase(ctx, domain.CreateExceptionCaseParams{
		TenantID:             middleware.GetTenantID(ctx),
		LegalEntityID:        uuid.NewString(),
		ExceptionType:        domain.ExceptionTypeMissedDeadline,
		SeverityLevel:        domain.SeverityHigh,
		LinkedObjectType:     domain.LinkedObjectObligation,
		LinkedObjectID:       uuid.NewString(),
		AssignedToRole:       "COMPLIANCE_OFFICER",
		CreatedByPrincipalID: "p-raiser",
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if created == nil || created.ExceptionCaseID == "" || created.CaseStatus == "" {
		t.Fatalf("create answered %+v, want the stored case", created)
	}
	got, err := s.FindExceptionCaseByID(ctx, created.ExceptionCaseID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got.ExceptionCaseID != created.ExceptionCaseID || got.CreatedByPrincipalID != "p-raiser" {
		t.Fatalf("read %+v, want the created case", got)
	}
	if _, err := s.FindExceptionCaseByID(ctx, uuid.NewString()); err != domain.ErrExceptionCaseNotFound {
		t.Fatalf("unknown case: %v, want ErrExceptionCaseNotFound", err)
	}
}

// FindEscalationRecordByID had the same nil-pointer scan.
func TestCreateAndReadEscalationRecord(t *testing.T) {
	s, ctx := testStore(t)
	c, err := s.CreateExceptionCase(ctx, domain.CreateExceptionCaseParams{
		TenantID:             middleware.GetTenantID(ctx),
		LegalEntityID:        uuid.NewString(),
		ExceptionType:        domain.ExceptionTypeDataQuality,
		SeverityLevel:        domain.SeverityHigh,
		LinkedObjectType:     domain.LinkedObjectObligation,
		LinkedObjectID:       uuid.NewString(),
		CreatedByPrincipalID: "p-raiser",
	})
	if err != nil {
		t.Fatalf("create case: %v", err)
	}
	rec, err := s.CreateEscalationRecord(ctx, domain.CreateEscalationRecordParams{
		ExceptionCaseID:      c.ExceptionCaseID,
		EscalatedToRole:      "COMPLIANCE_OFFICER",
		EscalationReason:     "blocked on evidence",
		CreatedByPrincipalID: "p-raiser",
	})
	if err != nil {
		t.Fatalf("create escalation: %v", err)
	}
	got, err := s.FindEscalationRecordByID(ctx, rec.EscalationRecordID)
	if err != nil {
		t.Fatalf("read escalation: %v", err)
	}
	if got.EscalationRecordID != rec.EscalationRecordID || got.EscalatedToRole != "COMPLIANCE_OFFICER" {
		t.Fatalf("read %+v, want the created record", got)
	}
}
