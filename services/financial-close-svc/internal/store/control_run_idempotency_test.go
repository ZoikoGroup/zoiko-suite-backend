package store_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

// Tracker ID-01 (A11), against a real Postgres: RunSubledgerControl's claim. A retry returns the original run and appends nothing
// (no second run, no second exception, no second exception event); a different request under the same key is a conflict; concurrent
// first attempts with one key record exactly one run.
func TestControlRunClaim_RetryReplaysAndAppendsNothing(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"))
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)
	entity := uuid.NewString() // control_exceptions holds legal_entity_id as UUID
	mk := func() *domain.SubledgerControlRun {
		return &domain.SubledgerControlRun{ControlRunID: uuid.NewString(), TenantID: tenant, LegalEntityID: entity, FiscalPeriod: "2026-10",
			Subledger: "AP", ControlAccountCode: "2000", SubledgerTotalAmount: 100, GLControlBalanceAmount: 90, DifferenceAmount: 10,
			Status: "EXCEPTION", RunAt: time.Now().UTC(), RunByPrincipalID: "controller-1"}
	}
	count := func(sql string) int {
		var n int
		if err := pool.QueryRow(ctx, sql, tenant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	h1, h2, hOther := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64) // request_hash is a sha256 hex (CHAR(64))
	if got, err := s.ReplayControlRun(ctx, "k1", h1); err != nil || got != nil {
		t.Fatalf("an unused key replays nothing: %v %v", got, err)
	}
	first := mk()
	replay, err := s.CreateControlRunClaimed(ctx, first, "c1", "controller-1", "k1", h1)
	if err != nil || replay {
		t.Fatalf("first: %v %v", replay, err)
	}
	second := mk() // the retry computes a new id; the stored one must win
	replay, err = s.CreateControlRunClaimed(ctx, second, "c1", "controller-1", "k1", h1)
	if err != nil || !replay || second.ControlRunID != first.ControlRunID {
		t.Fatalf("retry: replay=%v err=%v id=%s want %s", replay, err, second.ControlRunID, first.ControlRunID)
	}
	if got, err := s.ReplayControlRun(ctx, "k1", h1); err != nil || got == nil || got.ControlRunID != first.ControlRunID {
		t.Fatalf("lookup: %+v %v", got, err)
	}
	if n := count(`SELECT count(*) FROM subledger_control_runs WHERE tenant_id = $1`); n != 1 {
		t.Fatalf("one run, got %d", n)
	}
	if n := count(`SELECT count(*) FROM control_exceptions WHERE tenant_id::text = $1`); n != 1 {
		t.Fatalf("one exception, got %d", n)
	}
	if n := count(`SELECT count(*) FROM eventing_outbox WHERE tenant_id::text = $1 AND event_type LIKE '%subledger-control-exception'`); n != 1 {
		t.Fatalf("one exception event, got %d", n)
	}

	if _, err := s.CreateControlRunClaimed(ctx, mk(), "c1", "controller-1", "k1", hOther); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("same key, other request: %v", err)
	}
	if _, err := s.ReplayControlRun(ctx, "k1", hOther); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("lookup with other request: %v", err)
	}
	if _, err := s.CreateControlRunClaimed(ctx, mk(), "c1", "controller-1", "", h1); !errors.Is(err, domain.ErrIdempotencyKeyRequired) {
		t.Fatalf("no key: %v", err)
	}

	// Concurrent first attempts with one fresh key: exactly one run. They measure the next period's control: 2026-10's now
	// has an unresolved break and refuses a fresh run (tracker PC-04).
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run := mk()
			run.FiscalPeriod = "2026-11"
			_, _ = s.CreateControlRunClaimed(ctx, run, "c2", "controller-1", "k2", h2)
		}()
	}
	wg.Wait()
	if n := count(`SELECT count(*) FROM subledger_control_runs WHERE tenant_id = $1`); n != 2 {
		t.Fatalf("concurrent attempts under one key must record one run (2 in total), got %d", n)
	}

	// Another tenant's key with the same text is its own.
	other := svcmiddleware.WithTenant(context.Background(), uuid.NewString())
	if got, err := s.ReplayControlRun(other, "k1", h1); err != nil || got != nil {
		t.Fatalf("another tenant must not see this claim: %v %v", got, err)
	}
}

// Tracker ID-01 (A11): VerifyTracePath's claim against a real Postgres. A retry returns the FIRST verification (its id and verdict),
// records nothing new, and another request under the same key is a conflict.
func TestTraceVerificationClaim_RetryReturnsTheFirstVerdict(t *testing.T) {
	pool := openTestPool(t)
	s := store.New(pool, zap.NewNop(), store.WithEventRegion("uk"))
	tenant := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenant)
	h, other := strings.Repeat("d", 64), strings.Repeat("e", 64)
	mk := func(verified bool) *domain.TracePathVerification {
		return &domain.TracePathVerification{VerificationID: uuid.NewString(), LegalEntityID: "le-1", FromType: "invoice", FromID: "inv-1",
			ToType: "journal", ToID: "j-1", Verified: verified, VerifiedAt: time.Now().UTC(), VerifiedByPrincipalID: "auditor-1"}
	}
	first := mk(false)
	if replay, err := s.CreateTracePathVerificationClaimed(ctx, first, "k-t", h); err != nil || replay {
		t.Fatalf("first: %v %v", replay, err)
	}
	retry := mk(true) // a retry that would now find a path must still answer with what was recorded
	replay, err := s.CreateTracePathVerificationClaimed(ctx, retry, "k-t", h)
	if err != nil || !replay || retry.VerificationID != first.VerificationID || retry.Verified {
		t.Fatalf("retry: replay=%v err=%v %+v", replay, err, retry)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM lineage_trace_verifications WHERE tenant_id = $1`, tenant).Scan(&n); err != nil || n != 1 {
		t.Fatalf("one verification, got %d %v", n, err)
	}
	if _, err := s.CreateTracePathVerificationClaimed(ctx, mk(false), "k-t", other); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("other request: %v", err)
	}
}

// Tracker ID-01 (A11): RequestReopen's claim against a real Postgres. A retry returns the request the first attempt created, even after
// it was approved, instead of 409 reopen_request_pending; the reopen-requested event is enqueued once.
func TestReopenRequestClaim_RetryReturnsTheOriginalRequest(t *testing.T) {
	pool, s, ctx, tenantID := newHardeningStore(t)
	fp := &domain.FiscalPeriod{FiscalPeriodID: uuid.New().String(), LegalEntityID: "le-1", PeriodName: "2026-02",
		PeriodStart: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), PeriodEnd: time.Date(2026, 2, 28, 0, 0, 0, 0, time.UTC), CloseStatus: domain.PeriodOpen}
	if _, err := s.CreateFiscalPeriod(ctx, fp); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	for _, step := range [][2]string{{domain.PeriodOpen, domain.PeriodSoftClose}, {domain.PeriodSoftClose, domain.PeriodCloseReview}, {domain.PeriodCloseReview, domain.PeriodHardClosed}} {
		if _, err := s.ApplyPeriodTransition(ctx, fp.FiscalPeriodID, []string{step[0]}, domain.PeriodUpdate{To: step[1], PrincipalID: "closer-1", At: at, LockedAt: &at}, "", "", "c", "closer-1"); err != nil {
			t.Fatal(err)
		}
	}
	mk := func() *domain.ReopenRequest {
		return &domain.ReopenRequest{RequestID: uuid.New().String(), TenantID: tenantID, FiscalPeriodID: fp.FiscalPeriodID, RequestedByPrincipalID: "requester-1",
			Reason: "late invoice", ReopenUntil: time.Now().UTC().Add(48 * time.Hour), Status: domain.ReopenPending, CreatedAt: time.Now().UTC()}
	}
	h, other := strings.Repeat("1", 64), strings.Repeat("2", 64)
	first := mk()
	if replay, err := s.CreateReopenRequestClaimed(ctx, first, "c", "requester-1", "k-ro", h); err != nil || replay {
		t.Fatalf("first: %v %v", replay, err)
	}
	retry := mk()
	if replay, err := s.CreateReopenRequestClaimed(ctx, retry, "c", "requester-1", "k-ro", h); err != nil || !replay || retry.RequestID != first.RequestID {
		t.Fatalf("retry: %v %v %s vs %s", replay, err, retry.RequestID, first.RequestID)
	}
	// Approved in between: the replay still returns it (now APPROVED), never 409.
	if _, _, err := s.ApproveReopenRequest(ctx, first.RequestID, "cfo-1", "ok", time.Now().UTC(), "c", "cfo-1"); err != nil {
		t.Fatal(err)
	}
	got, err := s.ReplayReopenRequest(ctx, "k-ro", h)
	if err != nil || got == nil || got.RequestID != first.RequestID || got.Status != domain.ReopenApproved {
		t.Fatalf("replay after approval: %+v %v", got, err)
	}
	if _, err := s.ReplayReopenRequest(ctx, "k-ro", other); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("other request: %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM period_reopen_requests WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("one request, got %d %v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM eventing_outbox WHERE tenant_id::text = $1 AND event_type LIKE '%reopen-requested'`, tenantID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("one reopen-requested event, got %d %v", n, err)
	}
}

// Tracker ID-01 (A11): the snapshot creates' claim against a real Postgres, and GetFinancialSnapshot's explicit tenant filter.
func TestFinancialSnapshotClaim_RetryReturnsTheFirstDraft(t *testing.T) {
	pool, s, ctx, tenantID := newHardeningStore(t)
	h := strings.Repeat("3", 64)
	mk := func() *domain.FinancialSnapshot {
		return &domain.FinancialSnapshot{SnapshotID: uuid.New().String(), TenantID: tenantID, LegalEntityID: "le-1", Purpose: "board_pack",
			Content: `{"x":1}`, Status: domain.SnapshotStatusDraft, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1"}
	}
	first := mk()
	if replay, err := s.CreateFinancialSnapshotClaimed(ctx, first, false, "k-s", h); err != nil || replay {
		t.Fatalf("first: %v %v", replay, err)
	}
	retry := mk()
	if replay, err := s.CreateFinancialSnapshotClaimed(ctx, retry, false, "k-s", h); err != nil || !replay || retry.SnapshotID != first.SnapshotID {
		t.Fatalf("retry: %v %v", replay, err)
	}
	if _, err := s.CreateFinancialSnapshotClaimed(ctx, mk(), true, "k-s", h); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("the same key for the other create: %v", err)
	}
	if got, err := s.ReplayFinancialSnapshot(ctx, false, "k-s", h); err != nil || got == nil || got.SnapshotID != first.SnapshotID {
		t.Fatalf("lookup: %+v %v", got, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM financial_snapshots WHERE tenant_id = $1`, tenantID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("one snapshot, got %d %v", n, err)
	}
	// Another tenant cannot read it by id, even through a pool that bypasses row-level security.
	other := svcmiddleware.WithTenant(context.Background(), uuid.NewString())
	if _, err := s.GetFinancialSnapshot(other, first.SnapshotID); !errors.Is(err, domain.ErrFinancialSnapshotNotFound) {
		t.Fatalf("cross-tenant read by id: %v", err)
	}
}

// Tracker ID-01 (A11), real Postgres: expected_version on Amend. The database advances the version on every update (a caller cannot
// set it), a stale version is refused and changes nothing, no version is refused, and two amenders who read the same version race:
// exactly one is recorded (since tracker PC-06 an amend is a request awaiting approval; the other is told one is pending).
func TestScheduleExpectedVersion_StaleRefusedAndRacesHaveOneWinner(t *testing.T) {
	pool, s, ctx, _ := newHardeningStore(t)
	now := time.Now().UTC()
	sch := draftAccrual("audit fee")
	if _, err := s.CreateAccrualSchedule(ctx, sch, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitAccrualSchedule(ctx, sch, "submitter-1", uuid.NewString(), testRequestHash, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveAccrualSchedule(ctx, sch, "approver-1", uuid.NewString(), testRequestHash, now); err != nil {
		t.Fatal(err)
	}
	if sch.Version != 3 {
		t.Fatalf("create, submit and approve leave version 3, got %d", sch.Version)
	}
	read := sch.Version

	if _, err := s.RequestScheduleAmendment(ctx, pc06NewAmendment(domain.ScheduleKindAccrual, sch.ScheduleID, 1200, 3, "preparer-2"), uuid.NewString(), testRequestHash); !errors.Is(err, domain.ErrExpectedVersionRequired) {
		t.Fatalf("no version: %v", err)
	}
	if _, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, read-1), pc06NewAmendment(domain.ScheduleKindAccrual, sch.ScheduleID, 1200, 3, "preparer-2"), uuid.NewString(), testRequestHash); !errors.Is(err, domain.ErrStaleVersion) {
		t.Fatalf("stale version: %v", err)
	}

	// Two amenders read version 3 and amend at once.
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, stale := 0, 0
	for _, total := range []float64{1500, 1800} {
		wg.Add(1)
		go func(total float64) {
			defer wg.Done()
			_, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, read), pc06NewAmendment(domain.ScheduleKindAccrual, sch.ScheduleID, total, 3, "preparer-2"), uuid.NewString(), testRequestHash)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, domain.ErrScheduleAmendmentPending):
				stale++
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(total)
	}
	wg.Wait()
	if won != 1 || stale != 1 {
		t.Fatalf("one amender must be recorded and the other told one is pending: won=%d stale=%d", won, stale)
	}

	// The counter belongs to the database.
	if _, err := pool.Exec(ctx, `UPDATE accrual_schedules SET version = 99 WHERE schedule_id = $1`, sch.ScheduleID); err != nil {
		t.Fatal(err)
	}
	var v int64
	if err := pool.QueryRow(ctx, `SELECT version FROM accrual_schedules WHERE schedule_id = $1`, sch.ScheduleID).Scan(&v); err != nil || v != read+1 {
		t.Fatalf("a caller cannot set the version: got %d %v, want %d", v, err, read+1)
	}
}
