package store_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/payroll-exceptions-svc/internal/domain"
	"zoiko.io/payroll-exceptions-svc/internal/middleware"
	"zoiko.io/payroll-exceptions-svc/internal/store"
)

// openTestPool connects to a real Postgres and reapplies the migrations
// from a clean slate. Skips (not fails) if TEST_DATABASE_URL isn't set —
// same convention as every other service in this platform.
func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("Skipping Postgres integration test: TEST_DATABASE_URL not set")
	}

	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("failed to connect to postgres: %v", err)
	}
	t.Cleanup(pool.Close)

	_, filename, _, _ := runtime.Caller(0)
	base := filepath.Dir(filename)

	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS payroll_exceptions CASCADE;`)

	// Every *.up.sql by glob: a named list silently stops applying migrations the
	// moment one is added.
	migrations, err := filepath.Glob(filepath.Join(base, "../../deployments/migrations", "*.up.sql"))
	if err != nil || len(migrations) == 0 {
		t.Fatalf("no migrations found: %v", err)
	}
	sort.Strings(migrations)
	for _, migration := range migrations {
		sql, err := os.ReadFile(migration)
		if err != nil {
			t.Fatalf("failed to read migration %s: %v", filepath.Base(migration), err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("failed to apply migration %s: %v", filepath.Base(migration), err)
		}
	}

	return pool
}

func newTestException(tenantID, correlationID string) *domain.PayrollException {
	return &domain.PayrollException{
		ExceptionID:   uuid.New().String(),
		TenantID:      tenantID,
		PayrollRunID:  uuid.New().String(),
		ExceptionCode: "NEGATIVE_NET_PAY",
		Severity:      "BLOCKER",
		Description:   "Net pay calculated as negative",
		DetailsJSON:   "{}",
		Status:        "OPEN",
		CorrelationID: correlationID,
		CreatedAt:     time.Now().UTC(),
	}
}

// TestPgStore_CreateException_RetriedCorrelationID_IsIdempotent proves a
// retried RaiseException call resolves to the original exception instead
// of creating a duplicate exception and re-flagging an already-open blocker.
func TestPgStore_CreateException_RetriedCorrelationID_IsIdempotent(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool)

	tenantID := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenantID)

	exc1 := newTestException(tenantID, "corr-exc-retry")
	created1, err := s.CreateException(ctx, exc1)
	if err != nil {
		t.Fatalf("first CreateException failed: %v", err)
	}
	if !created1 {
		t.Fatal("expected created=true on the first call")
	}

	exc2 := newTestException(tenantID, "corr-exc-retry")
	created2, err := s.CreateException(ctx, exc2)
	if err != nil {
		t.Fatalf("retried CreateException failed: %v", err)
	}
	if created2 {
		t.Fatal("expected created=false on the retried call")
	}
	if exc2.ExceptionID != exc1.ExceptionID {
		t.Fatalf("retried call resolved to a different exception_id (%s) than the original (%s)", exc2.ExceptionID, exc1.ExceptionID)
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM payroll_exceptions WHERE tenant_id = $1`, tenantID).Scan(&count); err != nil {
		t.Fatalf("count query failed: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 payroll_exceptions row, got %d", count)
	}
}

// TestPgStore_ResolveException_AtomicTransition proves ResolveException's
// conditional UPDATE (WHERE status IN ('OPEN','IN_REVIEW')) rejects a
// resolve/waive call on an already-resolved exception rather than silently
// overwriting the resolution.
func TestPgStore_ResolveException_AtomicTransition(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool)

	tenantID := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenantID)

	exc := newTestException(tenantID, "corr-exc-resolve")
	if _, err := s.CreateException(ctx, exc); err != nil {
		t.Fatalf("CreateException failed: %v", err)
	}

	if err := s.ResolveException(ctx, exc.ExceptionID, "fixed", "payroll-admin", "RESOLVED", nil); err != nil {
		t.Fatalf("first ResolveException failed: %v", err)
	}
	if err := s.ResolveException(ctx, exc.ExceptionID, "fixed again", "payroll-admin", "WAIVED", nil); err != domain.ErrAlreadyResolved {
		t.Fatalf("expected ErrAlreadyResolved on double-resolve, got %v", err)
	}

	fetched, err := s.GetException(ctx, exc.ExceptionID)
	if err != nil {
		t.Fatalf("GetException failed: %v", err)
	}
	if fetched.Status != "RESOLVED" {
		t.Fatalf("expected status to remain RESOLVED after rejected double-resolve, got %q", fetched.Status)
	}
}

func TestPgStore_RLS_TenantIsolation(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool)

	tenantA := uuid.New().String()
	tenantB := uuid.New().String()
	ctxA := middleware.WithTenant(context.Background(), tenantA)
	ctxB := middleware.WithTenant(context.Background(), tenantB)

	excA := newTestException(tenantA, "corr-tenant-a")
	if _, err := s.CreateException(ctxA, excA); err != nil {
		t.Fatalf("CreateException (tenant A) failed: %v", err)
	}

	listB, err := s.ListExceptions(ctxB, "", "", "", "")
	if err != nil {
		t.Fatalf("ListExceptions under tenant B's context failed: %v", err)
	}
	for _, e := range listB {
		if e.ExceptionID == excA.ExceptionID {
			t.Fatal("ISOLATION FAILURE: tenant B was able to see tenant A's payroll exception")
		}
	}

	if _, err := s.GetException(ctxB, excA.ExceptionID); err != domain.ErrExceptionNotFound {
		t.Fatalf("expected ErrExceptionNotFound when tenant B looks up tenant A's exception, got %v", err)
	}
}

// Assignee, deadline and evidence round-trip through Create, Assign, Resolve, Get and List.
func TestPgStore_Triage_RoundTrips(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool)
	tenantID := uuid.New().String()
	ctx := middleware.WithTenant(context.Background(), tenantID)

	bare := newTestException(tenantID, "corr-triage-bare")
	if _, err := s.CreateException(ctx, bare); err != nil {
		t.Fatalf("create bare: %v", err)
	}
	got, err := s.GetException(ctx, bare.ExceptionID)
	if err != nil || got.Assignee != nil || got.DueAt != nil || got.EvidenceRef != nil {
		t.Fatalf("absent triage must read back nil: %+v %v", got, err)
	}

	due := time.Date(2026, 12, 10, 23, 59, 59, 0, time.UTC)
	who := "payroll-lead"
	withTriage := newTestException(tenantID, "corr-triage-set")
	withTriage.Assignee, withTriage.DueAt = &who, &due
	if _, err := s.CreateException(ctx, withTriage); err != nil {
		t.Fatalf("create with triage: %v", err)
	}
	got, _ = s.GetException(ctx, withTriage.ExceptionID)
	if got.Assignee == nil || *got.Assignee != who || got.DueAt == nil || !got.DueAt.Equal(due) {
		t.Fatalf("triage at creation did not round-trip: %+v", got)
	}

	newDue := due.Add(48 * time.Hour)
	if err := s.AssignException(ctx, bare.ExceptionID, "alice", &newDue); err != nil {
		t.Fatalf("assign: %v", err)
	}
	got, _ = s.GetException(ctx, bare.ExceptionID)
	if got.Status != "IN_REVIEW" || got.Assignee == nil || *got.Assignee != "alice" {
		t.Fatalf("assign: %+v", got)
	}

	ev := "TICKET-9"
	if err := s.ResolveException(ctx, bare.ExceptionID, "done", "admin", "RESOLVED", &ev); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if err := s.AssignException(ctx, bare.ExceptionID, "bob", nil); err != domain.ErrAlreadyResolved {
		t.Fatalf("assigning a resolved exception must fail, got %v", err)
	}

	list, err := s.ListExceptions(ctx, "", "", "RESOLVED", "")
	if err != nil || len(list) != 1 || list[0].EvidenceRef == nil || *list[0].EvidenceRef != ev {
		t.Fatalf("list must return evidence: %+v %v", list, err)
	}

	replay := newTestException(tenantID, "corr-triage-set")
	created, err := s.CreateException(ctx, replay)
	if err != nil || created || replay.Assignee == nil || *replay.Assignee != who {
		t.Fatalf("replay must return the original triage: created=%v err=%v %+v", created, err, replay.Assignee)
	}
}
