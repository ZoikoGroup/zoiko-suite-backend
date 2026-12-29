//go:build integration

// Tracker PC-06 (SPEC_DEVIATIONS A3, B41; R2R §10 ACC-07 AmendFutureSchedule, §11 ACC-08 ModifyFutureSchedule "Material
// manual schedule changes require independent approval", "Schedule version change cannot rewrite recognized history"): a
// schedule's terms change only through an amendment a second person approves, every approved amendment is a schedule
// version, recognition waits while an amendment is pending, and a schedule with recognized periods is amended only for a
// change in estimate (re-spread, PC-06a: pc06a_respread_integration_test.go). The database itself refuses a change of
// terms no approved amendment names.
package store_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

// pc06Approved creates and approves a schedule of the kind (900 over 3 for accruals, 1200 over 12 for prepayments) and
// returns its id and row version.
func pc06Approved(t *testing.T, s *store.PgStore, ctx context.Context, kind string) (string, int64) {
	t.Helper()
	now := time.Now().UTC()
	if kind == domain.ScheduleKindPrepayment {
		sch := pc03bApproved(t, s, ctx, 1200, 12)
		return sch.ScheduleID, sch.Version
	}
	sch := draftAccrual("pc06")
	if _, err := s.CreateAccrualSchedule(ctx, sch, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SubmitAccrualSchedule(ctx, sch, "submitter-1", uuid.NewString(), testRequestHash, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveAccrualSchedule(ctx, sch, "approver-1", uuid.NewString(), testRequestHash, now); err != nil {
		t.Fatal(err)
	}
	return sch.ScheduleID, sch.Version
}

type pc06Terms struct {
	total           float64
	periodCount     int
	scheduleVersion int
	version         int64
}

func pc06TermsOf(t *testing.T, s *store.PgStore, ctx context.Context, kind, id string) pc06Terms {
	t.Helper()
	if kind == domain.ScheduleKindPrepayment {
		p, err := s.GetPrepaymentSchedule(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return pc06Terms{p.TotalAmount, p.PeriodCount, p.ScheduleVersion, p.Version}
	}
	a, err := s.GetAccrualSchedule(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return pc06Terms{a.TotalAmount, a.PeriodCount, a.ScheduleVersion, a.Version}
}

func pc06Request(t *testing.T, s *store.PgStore, ctx context.Context, kind, id string, version int64, total float64, count int, by string) *domain.ScheduleAmendment {
	t.Helper()
	a := pc06NewAmendment(kind, id, total, count, by)
	if _, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, version), a, uuid.NewString(), testRequestHash); err != nil {
		t.Fatalf("request: %v", err)
	}
	return a
}

func pc06Approve(ctx context.Context, s *store.PgStore, kind, id, amendmentID, by string) (*domain.ScheduleAmendment, error) {
	var a domain.ScheduleAmendment
	_, err := s.ApproveScheduleAmendment(ctx, kind, id, amendmentID, by, "", time.Now().UTC(), &a, uuid.NewString(), testRequestHash)
	return &a, err
}

// pc06Recognize records one period's recognition directly, as RunAccrualRecognition / RunPrepaymentRecognition do after the
// journal is posted, computed from schedule version v.
func pc06Recognize(ctx context.Context, s *store.PgStore, kind, id, period string, amount float64, v int) error {
	if kind == domain.ScheduleKindPrepayment {
		_, err := s.CreatePrepaymentRecognition(ctx, &domain.PrepaymentRecognitionInstance{
			RecognitionInstanceID: uuid.NewString(), ScheduleID: id, FiscalPeriod: period, RecognizedAmount: amount,
			JournalID: "journal-" + period, RecognizedAt: time.Now().UTC(), RecognizedByPrincipalID: "runner-1", ScheduleVersion: v,
		})
		return err
	}
	_, err := s.CreateRecognitionInstance(ctx, &domain.RecognitionInstance{
		RecognitionInstanceID: uuid.NewString(), ScheduleID: id, FiscalPeriod: period, RecognizedAmount: amount,
		JournalID: "journal-" + period, RecognizedAt: time.Now().UTC(), RecognizedByPrincipalID: "runner-1", ScheduleVersion: v,
	})
	return err
}

func pc06AmendedEvents(t *testing.T, pool *pgxpool.Pool, tenantID, kind, id string) []map[string]any {
	t.Helper()
	if kind == domain.ScheduleKindPrepayment {
		return pc03bEvents(t, pool, tenantID, id, "future-periods-amended")
	}
	return pc03aEvents(t, pool, tenantID, id, "future-periods-amended")
}

func pc06Kinds() []string { return []string{domain.ScheduleKindAccrual, domain.ScheduleKindPrepayment} }

func TestPC06_AmendmentIsAppliedOnlyByAnIndependentApproval(t *testing.T) {
	for _, kind := range pc06Kinds() {
		t.Run(kind, func(t *testing.T) {
			pool, s, ctx, tenantID := pc03aStore(t)
			id, v := pc06Approved(t, s, ctx, kind)
			before := pc06TermsOf(t, s, ctx, kind, id)

			a := pc06Request(t, s, ctx, kind, id, v, 2400, 24, "preparer-2")
			if a.Status != domain.AmendmentStatusPendingApproval || a.FromScheduleVersion != 1 || a.PreviousTotalAmount != before.total ||
				a.PreviousPeriodCount != before.periodCount || a.LegalEntityID != "le-1" || a.TenantID != tenantID {
				t.Fatalf("pending amendment: %+v", a)
			}
			if got := pc06TermsOf(t, s, ctx, kind, id); got != before {
				t.Fatalf("a request must not change the schedule: %+v -> %+v", before, got)
			}
			if evs := pc06AmendedEvents(t, pool, tenantID, kind, id); len(evs) != 0 {
				t.Fatalf("a request publishes nothing: %d", len(evs))
			}
			// One pending at a time; recognition waits for the decision.
			if _, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, v), pc06NewAmendment(kind, id, 1800, 3, "preparer-3"), uuid.NewString(), testRequestHash); !errors.Is(err, domain.ErrScheduleAmendmentPending) {
				t.Fatalf("second request: %v", err)
			}
			if err := s.ScheduleRecognitionBlocker(ctx, kind, id, "2026-01"); !errors.Is(err, domain.ErrScheduleAmendmentPending) {
				t.Fatalf("recognition while pending: %v", err)
			}
			// The requester cannot approve it.
			if _, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "preparer-2"); !errors.Is(err, domain.ErrSelfApproval) {
				t.Fatalf("self-approval: %v", err)
			}
			approved, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "approver-2")
			if err != nil {
				t.Fatal(err)
			}
			if approved.Status != domain.AmendmentStatusApproved || approved.ResultingScheduleVersion == nil || *approved.ResultingScheduleVersion != 2 ||
				approved.DecidedByPrincipalID == nil || *approved.DecidedByPrincipalID != "approver-2" || approved.DecidedAt == nil {
				t.Fatalf("approved: %+v", approved)
			}
			after := pc06TermsOf(t, s, ctx, kind, id)
			if after.total != 2400 || after.periodCount != 24 || after.scheduleVersion != 2 || after.version != before.version+1 {
				t.Fatalf("approval must apply the terms and step both versions: %+v -> %+v", before, after)
			}
			evs := pc06AmendedEvents(t, pool, tenantID, kind, id)
			if len(evs) != 1 {
				t.Fatalf("future-periods-amended: %d events, want 1", len(evs))
			}
			data := evs[0]["data"].(map[string]any)
			if evs[0]["actor_id"] != "approver-2" || evs[0]["correlation_id"] != "corr-pc03a" || data["amendment_id"] != a.AmendmentID ||
				data["amended_by_principal_id"] != "preparer-2" || data["approved_by_principal_id"] != "approver-2" ||
				data["total_amount"] != "2400.00" || data["period_count"] != float64(24) || data["schedule_version"] != float64(2) ||
				data["previous_schedule_version"] != float64(1) || data["reason"] != "estimate revised" || data["version"] != float64(after.version) {
				t.Fatalf("event: %v", evs[0])
			}
			// Decided once.
			if _, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "approver-3"); !errors.Is(err, domain.ErrScheduleAmendmentNotPending) {
				t.Fatalf("approve twice: %v", err)
			}
			var rej domain.ScheduleAmendment
			if _, err := s.RejectScheduleAmendment(ctx, kind, id, a.AmendmentID, "approver-3", "late", time.Now().UTC(), &rej, uuid.NewString(), testRequestHash); !errors.Is(err, domain.ErrScheduleAmendmentNotPending) {
				t.Fatalf("reject after approval: %v", err)
			}
			// Recognition resumes and records the version its amount came from.
			if err := s.ScheduleRecognitionBlocker(ctx, kind, id, "2026-01"); err != nil {
				t.Fatalf("recognition after approval: %v", err)
			}
			if err := pc06Recognize(ctx, s, kind, id, "2026-01", 100, 2); err != nil {
				t.Fatal(err)
			}
			var recordedVersion int
			table := map[string]string{domain.ScheduleKindAccrual: "accrual_recognition_instances", domain.ScheduleKindPrepayment: "prepayment_recognition_instances"}[kind]
			if err := pool.QueryRow(ctx, `SELECT schedule_version FROM `+table+` WHERE tenant_id = $1 AND schedule_id = $2`, tenantID, id).Scan(&recordedVersion); err != nil || recordedVersion != 2 {
				t.Fatalf("recognition's schedule version: %d %v", recordedVersion, err)
			}
			// Once a period is recognized only a change in estimate is re-spread; an unclassified one goes to the Controller.
			if _, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, after.version), pc06NewAmendment(kind, id, 3000, 24, "preparer-2"), uuid.NewString(), testRequestHash); !errors.Is(err, domain.ErrScheduleChangeRoutedToController) {
				t.Fatalf("amend after recognition: %v", err)
			}
			list, err := s.ListScheduleAmendments(ctx, kind, id)
			if err != nil || len(list) != 1 || list[0].Status != domain.AmendmentStatusApproved || list[0].AmendmentID != a.AmendmentID {
				t.Fatalf("history: %+v %v", list, err)
			}
		})
	}
}

func TestPC06_RejectedAmendmentChangesNothing(t *testing.T) {
	for _, kind := range pc06Kinds() {
		t.Run(kind, func(t *testing.T) {
			pool, s, ctx, tenantID := pc03aStore(t)
			id, v := pc06Approved(t, s, ctx, kind)
			before := pc06TermsOf(t, s, ctx, kind, id)
			a := pc06Request(t, s, ctx, kind, id, v, 2400, 24, "preparer-2")
			key := uuid.NewString()
			var rej domain.ScheduleAmendment
			// The requester may withdraw it.
			if _, err := s.RejectScheduleAmendment(ctx, kind, id, a.AmendmentID, "preparer-2", "raised in error", time.Now().UTC(), &rej, key, testRequestHash); err != nil {
				t.Fatal(err)
			}
			if rej.Status != domain.AmendmentStatusRejected || rej.DecisionReason == nil || *rej.DecisionReason != "raised in error" || rej.ResultingScheduleVersion != nil {
				t.Fatalf("rejected: %+v", rej)
			}
			var again domain.ScheduleAmendment
			if replay, err := s.RejectScheduleAmendment(ctx, kind, id, a.AmendmentID, "preparer-2", "raised in error", time.Now().UTC(), &again, key, testRequestHash); err != nil || !replay {
				t.Fatalf("reject retry: %v %v", replay, err)
			}
			if got := pc06TermsOf(t, s, ctx, kind, id); got != before {
				t.Fatalf("a rejection must not change the schedule: %+v -> %+v", before, got)
			}
			if evs := pc06AmendedEvents(t, pool, tenantID, kind, id); len(evs) != 0 {
				t.Fatalf("a rejection publishes nothing: %d", len(evs))
			}
			if _, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "approver-2"); !errors.Is(err, domain.ErrScheduleAmendmentNotPending) {
				t.Fatalf("approve a rejected amendment: %v", err)
			}
			// A new request is possible once the first is decided.
			b := pc06Request(t, s, ctx, kind, id, v, 1500, 6, "preparer-2")
			if _, err := pc06Approve(ctx, s, kind, id, b.AmendmentID, "approver-2"); err != nil {
				t.Fatal(err)
			}
			if got := pc06TermsOf(t, s, ctx, kind, id); got.total != 1500 || got.periodCount != 6 || got.scheduleVersion != 2 {
				t.Fatalf("second amendment: %+v", got)
			}
		})
	}
}

func TestPC06_RefusedWhenNotAmendableAndAcrossTenants(t *testing.T) {
	_, s, ctx, _ := pc03aStore(t)
	// A draft accrual is not amended (it is not approved yet).
	draft := draftAccrual("draft")
	if _, err := s.CreateAccrualSchedule(ctx, draft, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, draft.Version), pc06NewAmendment(domain.ScheduleKindAccrual, draft.ScheduleID, 1, 1, "p"), uuid.NewString(), testRequestHash); !errors.Is(err, domain.ErrInvalidAccrualTransition) {
		t.Fatalf("draft: %v", err)
	}
	// An approval after the schedule was cancelled is refused, and the amendment stays pending (it can be rejected).
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	a := pc06Request(t, s, ctx, domain.ScheduleKindAccrual, id, v, 2400, 12, "preparer-2")
	sch, err := s.GetAccrualSchedule(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CancelAccrualSchedule(domain.WithExpectedVersion(ctx, sch.Version), sch, "canceller-1", uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := pc06Approve(ctx, s, domain.ScheduleKindAccrual, id, a.AmendmentID, "approver-2"); !errors.Is(err, domain.ErrInvalidAccrualTransition) {
		t.Fatalf("approve on a cancelled schedule: %v", err)
	}
	// Unknown schedule, unknown amendment, and an amendment addressed through the wrong schedule or kind.
	if _, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, 1), pc06NewAmendment(domain.ScheduleKindAccrual, uuid.NewString(), 1, 1, "p"), uuid.NewString(), testRequestHash); !errors.Is(err, domain.ErrAccrualNotFound) {
		t.Fatalf("unknown schedule: %v", err)
	}
	other, ov := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	b := pc06Request(t, s, ctx, domain.ScheduleKindAccrual, other, ov, 100, 1, "preparer-2")
	if _, err := pc06Approve(ctx, s, domain.ScheduleKindAccrual, id, b.AmendmentID, "approver-2"); !errors.Is(err, domain.ErrScheduleAmendmentNotFound) {
		t.Fatalf("wrong schedule: %v", err)
	}
	if _, err := pc06Approve(ctx, s, domain.ScheduleKindAccrual, other, uuid.NewString(), "approver-2"); !errors.Is(err, domain.ErrScheduleAmendmentNotFound) {
		t.Fatalf("unknown amendment: %v", err)
	}
	if _, err := pc06Approve(ctx, s, domain.ScheduleKindPrepayment, other, b.AmendmentID, "approver-2"); !errors.Is(err, domain.ErrPrepaymentNotFound) {
		t.Fatalf("wrong kind: %v", err)
	}
	// Another tenant sees nothing and decides nothing.
	stranger := svcmiddleware.WithTenant(context.Background(), uuid.NewString())
	if list, err := s.ListScheduleAmendments(stranger, domain.ScheduleKindAccrual, other); err != nil || len(list) != 0 {
		t.Fatalf("cross-tenant list: %d %v", len(list), err)
	}
	if _, err := pc06Approve(stranger, s, domain.ScheduleKindAccrual, other, b.AmendmentID, "approver-2"); !errors.Is(err, domain.ErrAccrualNotFound) {
		t.Fatalf("cross-tenant approve: %v", err)
	}
	if got := pc06TermsOf(t, s, ctx, domain.ScheduleKindAccrual, other); got.total != 900 {
		t.Fatalf("cross-tenant approval changed the schedule: %+v", got)
	}
}

// An approval and a recognition of the same schedule never interleave. A recognition recorded while the approval waits
// for the schedule's lock is seen by the approval: an unclassified change is then refused (it goes to the Controller) and
// the amendment stays pending. (A change in estimate preserves it instead: pc06a_respread_integration_test.go.)
func TestPC06_ApprovalSeesARecognitionThatWasInFlight(t *testing.T) {
	for _, kind := range pc06Kinds() {
		t.Run(kind, func(t *testing.T) {
			pool, s, ctx, tenantID := pc03aStore(t)
			id, v := pc06Approved(t, s, ctx, kind)
			a := pc06Request(t, s, ctx, kind, id, v, 2400, 24, "preparer-2")

			table := map[string]string{domain.ScheduleKindAccrual: "accrual_recognition_instances", domain.ScheduleKindPrepayment: "prepayment_recognition_instances"}[kind]
			bg := context.Background()
			if _, err := pool.Exec(bg, `
				CREATE OR REPLACE FUNCTION pc06_slow_recognition() RETURNS trigger AS $$
				BEGIN
					IF NEW.tenant_id = '`+tenantID+`' THEN PERFORM pg_sleep(0.4); END IF;
					RETURN NEW;
				END $$ LANGUAGE plpgsql;
				CREATE TRIGGER pc06_slow_recognition BEFORE INSERT ON `+table+` FOR EACH ROW EXECUTE FUNCTION pc06_slow_recognition();`); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc06_slow_recognition ON `+table+`; DROP FUNCTION IF EXISTS pc06_slow_recognition();`); err != nil {
					t.Fatal(err)
				}
			})

			recognized := make(chan error, 1)
			go func() { recognized <- pc06Recognize(ctx, s, kind, id, "2026-01", 300, 1) }()
			time.Sleep(150 * time.Millisecond) // the recognition holds the schedule FOR SHARE and sleeps in its insert
			started := time.Now()
			_, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "approver-2")
			if !errors.Is(err, domain.ErrScheduleChangeRoutedToController) {
				t.Fatalf("approval racing a recognition: %v", err)
			}
			if waited := time.Since(started); waited < 100*time.Millisecond {
				t.Fatalf("the approval did not wait for the recognition (%v)", waited)
			}
			if err := <-recognized; err != nil {
				t.Fatal(err)
			}
			if got := pc06TermsOf(t, s, ctx, kind, id); got.scheduleVersion != 1 {
				t.Fatalf("the refused approval must change nothing: %+v", got)
			}
			if list, _ := s.ListScheduleAmendments(ctx, kind, id); len(list) != 1 || list[0].Status != domain.AmendmentStatusPendingApproval {
				t.Fatalf("the amendment stays pending: %+v", list)
			}
		})
	}
}

// A recognition computed from the old terms that commits after the approval (its journal was being posted while the
// approval ran) is recorded as it happened, under the version it used, and then blocks the schedule's further recognition.
func TestPC06_RecognitionFromReplacedTermsBlocksTheRest(t *testing.T) {
	for _, kind := range pc06Kinds() {
		t.Run(kind, func(t *testing.T) {
			pool, s, ctx, tenantID := pc03aStore(t)
			id, v := pc06Approved(t, s, ctx, kind)
			a := pc06Request(t, s, ctx, kind, id, v, 2400, 24, "preparer-2")
			if _, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "approver-2"); err != nil {
				t.Fatal(err)
			}
			if err := pc06Recognize(ctx, s, kind, id, "2026-01", 300, 1); err != nil {
				t.Fatalf("the late recognition must still be recorded: %v", err)
			}
			table := map[string]string{domain.ScheduleKindAccrual: "accrual_recognition_instances", domain.ScheduleKindPrepayment: "prepayment_recognition_instances"}[kind]
			var recorded int
			if err := pool.QueryRow(ctx, `SELECT schedule_version FROM `+table+` WHERE tenant_id = $1 AND schedule_id = $2`, tenantID, id).Scan(&recorded); err != nil || recorded != 1 {
				t.Fatalf("recorded under the version it used: %d %v", recorded, err)
			}
			if err := s.ScheduleRecognitionBlocker(ctx, kind, id, "2026-02"); !errors.Is(err, domain.ErrScheduleSpreadUndecided) {
				t.Fatalf("further recognition: %v", err)
			}
			if err := s.ScheduleRecognitionBlocker(ctx, kind, id, "2026-01"); err != nil {
				t.Fatalf("a replay of the recorded period: %v", err)
			}
		})
	}
}

func TestPC06_ConcurrentApprovalsApplyOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindPrepayment)
	a := pc06Request(t, s, ctx, domain.ScheduleKindPrepayment, id, v, 2400, 24, "preparer-2")
	var wg sync.WaitGroup
	var mu sync.Mutex
	won, lost := 0, 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := pc06Approve(ctx, s, domain.ScheduleKindPrepayment, id, a.AmendmentID, "approver-"+string(rune('a'+i)))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won++
			case errors.Is(err, domain.ErrScheduleAmendmentNotPending):
				lost++
			default:
				t.Errorf("approve: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if won != 1 || lost != 5 {
		t.Fatalf("won %d lost %d, want 1 and 5", won, lost)
	}
	if got := pc06TermsOf(t, s, ctx, domain.ScheduleKindPrepayment, id); got.scheduleVersion != 2 || got.total != 2400 {
		t.Fatalf("applied once: %+v", got)
	}
	if evs := pc03bEvents(t, pool, tenantID, id, "future-periods-amended"); len(evs) != 1 {
		t.Fatalf("published once: %d", len(evs))
	}
}

// The database refuses what the service would never do: a change of terms no approved amendment names, rewriting or
// deleting an amendment, a self-approval, two pending amendments, a rejection without a reason. Run through a pool that
// bypasses row-level security, as a careless script would.
func TestPC06_DatabaseGuards(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	pid, _ := pc06Approved(t, s, ctx, domain.ScheduleKindPrepayment)
	bg := context.Background()
	refused := func(name, wantCode, sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(bg, sql, args...)
		if code := pc04Code(err); code != wantCode {
			t.Errorf("%s: want SQLSTATE %s, got %v", name, wantCode, err)
		}
	}
	refused("accrual total without amendment", "P0001", `UPDATE accrual_schedules SET total_amount = 5 WHERE schedule_id = $1`, id)
	refused("prepayment period count without amendment", "P0001", `UPDATE prepayment_schedules SET period_count = 99 WHERE schedule_id = $1`, pid)
	refused("version step without amendment", "P0001", `UPDATE accrual_schedules SET schedule_version = schedule_version + 1 WHERE schedule_id = $1`, id)
	refused("version jump", "P0001", `UPDATE accrual_schedules SET schedule_version = 5 WHERE schedule_id = $1`, id)

	a := pc06Request(t, s, ctx, domain.ScheduleKindAccrual, id, v, 2400, 12, "preparer-2")
	refused("rewrite a pending amendment", "P0001", `UPDATE schedule_amendments SET total_amount = 1 WHERE amendment_id = $1`, a.AmendmentID)
	refused("delete an amendment", "P0001", `DELETE FROM schedule_amendments WHERE amendment_id = $1`, a.AmendmentID)
	refused("self-approval", "23514", `UPDATE schedule_amendments SET status = 'APPROVED', decided_by_principal_id = proposed_by_principal_id,
		decided_at = now(), resulting_schedule_version = 2 WHERE amendment_id = $1`, a.AmendmentID)
	refused("approval without its version", "23514", `UPDATE schedule_amendments SET status = 'APPROVED', decided_by_principal_id = 'x',
		decided_at = now() WHERE amendment_id = $1`, a.AmendmentID)
	refused("rejection without a reason", "23514", `UPDATE schedule_amendments SET status = 'REJECTED', decided_by_principal_id = 'x',
		decided_at = now() WHERE amendment_id = $1`, a.AmendmentID)
	insert := `INSERT INTO schedule_amendments (amendment_id, tenant_id, legal_entity_id, schedule_kind, accrual_schedule_id, prepayment_schedule_id,
		status, reason, from_schedule_version, previous_total_amount, previous_period_count, total_amount, period_count,
		proposed_by_principal_id, proposed_at) VALUES ($1, $2, 'le-1', $3, $4, $5, 'PENDING_APPROVAL', 'r', 1, 900, 3, 100, 1, 'p', now())`
	refused("second pending amendment", "23505", insert, uuid.NewString(), tenantID, "ACCRUAL", id, nil)
	refused("kind and schedule disagree", "23514", insert, uuid.NewString(), tenantID, "ACCRUAL", nil, pid)
	refused("blank reason", "23514", strings.Replace(insert, "'r'", "'  '", 1), uuid.NewString(), tenantID, "PREPAYMENT", nil, pid)

	// A term change matching an approved amendment, made through the service, is accepted; one that differs from it is not.
	if _, err := pc06Approve(ctx, s, domain.ScheduleKindAccrual, id, a.AmendmentID, "approver-2"); err != nil {
		t.Fatal(err)
	}
	refused("rewrite an approved amendment", "P0001", `UPDATE schedule_amendments SET decision_reason = 'x' WHERE amendment_id = $1`, a.AmendmentID)
	refused("different terms under the approved version", "P0001", `UPDATE accrual_schedules SET total_amount = 2500 WHERE schedule_id = $1`, id)
	refused("next version without its amendment", "P0001", `UPDATE accrual_schedules SET total_amount = 2500, schedule_version = 3 WHERE schedule_id = $1`, id)
	if _, err := pool.Exec(bg, `UPDATE accrual_schedules SET description = 'renamed' WHERE schedule_id = $1`, id); err != nil {
		t.Fatalf("a change that leaves the terms alone is not the guard's business: %v", err)
	}
}

// An amendment is approved only against the schedule version it was requested from. The service cannot move the version
// while an amendment is pending (one pending per schedule, and the trigger), so the drift is made the way a restore or a
// repair script could: with triggers off. The approval must refuse it as stale, not apply terms meant for another version.
func TestPC06_ApprovalRefusesAnAmendmentFromAnotherVersion(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	a := pc06Request(t, s, ctx, domain.ScheduleKindAccrual, id, v, 2400, 12, "preparer-2")

	bg := context.Background()
	tx, err := pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(bg) //nolint:errcheck // committed below; rollback after commit is a no-op
	if _, err := tx.Exec(bg, `SET LOCAL session_replication_role = replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(bg, `UPDATE accrual_schedules SET schedule_version = 2 WHERE schedule_id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(bg); err != nil {
		t.Fatal(err)
	}

	if _, err := pc06Approve(ctx, s, domain.ScheduleKindAccrual, id, a.AmendmentID, "approver-2"); !errors.Is(err, domain.ErrScheduleAmendmentStale) {
		t.Fatalf("approve an amendment requested from version 1 of a version-2 schedule: want ErrScheduleAmendmentStale, got %v", err)
	}
	if got := pc06TermsOf(t, s, ctx, domain.ScheduleKindAccrual, id); got.total != 900 || got.periodCount != 3 || got.scheduleVersion != 2 {
		t.Fatalf("a stale approval changed the schedule: %+v", got)
	}
	list, err := s.ListScheduleAmendments(ctx, domain.ScheduleKindAccrual, id)
	if err != nil || len(list) != 1 || list[0].Status != domain.AmendmentStatusPendingApproval {
		t.Fatalf("the stale amendment must stay pending (to be rejected): %+v, %v", list, err)
	}
}

// Migration 000035 down is refused while any amendment exists, and down then up applies cleanly. Run inside one transaction
// that is rolled back (Postgres DDL is transactional), so the shared test database is left as it was.
func TestPC06_MigrationDownAndUp(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	pc06Request(t, s, ctx, domain.ScheduleKindAccrual, id, v, 2400, 12, "preparer-2")
	dir := filepath.Join("..", "..", "deployments", "migrations")
	down, err := os.ReadFile(filepath.Join(dir, "000035_schedule_amendments.down.sql"))
	if err != nil {
		t.Fatal(err)
	}
	up, err := os.ReadFile(filepath.Join(dir, "000035_schedule_amendments.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	if _, err := pool.Exec(bg, string(down)); err == nil || !strings.Contains(err.Error(), "000035 down refused") {
		t.Fatalf("down with amendments recorded: %v", err)
	}

	tx, err := pool.Begin(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(bg) }()
	if _, err := tx.Exec(bg, `
		ALTER TABLE command_idempotency DISABLE TRIGGER USER;
		ALTER TABLE schedule_amendments DISABLE TRIGGER USER;
		DELETE FROM command_idempotency WHERE schedule_amendment_id IS NOT NULL;
		DELETE FROM schedule_amendments;
		ALTER TABLE command_idempotency ENABLE TRIGGER USER;`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(bg, string(down)); err != nil {
		t.Fatalf("down: %v", err)
	}
	var cols int
	if err := tx.QueryRow(bg, `SELECT count(*) FROM information_schema.columns WHERE column_name = 'schedule_version'
		AND table_name IN ('accrual_schedules','prepayment_schedules','accrual_recognition_instances','prepayment_recognition_instances')`).Scan(&cols); err != nil || cols != 0 {
		t.Fatalf("down left %d schedule_version columns (%v)", cols, err)
	}
	if _, err := tx.Exec(bg, string(up)); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if err := tx.QueryRow(bg, `SELECT count(*) FROM information_schema.columns WHERE column_name = 'schedule_version'
		AND table_name IN ('accrual_schedules','prepayment_schedules','accrual_recognition_instances','prepayment_recognition_instances')`).Scan(&cols); err != nil || cols != 4 {
		t.Fatalf("up restored %d schedule_version columns (%v)", cols, err)
	}
}
