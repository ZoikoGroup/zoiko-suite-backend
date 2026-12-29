//go:build integration

// Tracker PC-03b (SPEC_DEVIATIONS A12/B34, ACC-08 "Events produced: RecognitionScheduleCreated;
// RecognitionPeriodPosted; RecognitionScheduleModified; RecognitionScheduleCompleted"): each prepayment fact is
// written to the outbox in the transaction that makes it true, once however often the command is retried, with
// exact NUMERIC amounts, the running recognized total and remaining balance, the acting principal and the caller's
// correlation id. Termination, which the spec's list leaves out, publishes "terminated".
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/store"
)

const pc03bPrefix = "com.zoikosuite.accounting.prepayment-schedule."

func pc03bEvents(t *testing.T, pool *pgxpool.Pool, tenantID, scheduleID, fact string) []map[string]any {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		 WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3 ORDER BY created_at`,
		tenantID, scheduleID, pc03bPrefix+fact)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(raw), &env); err != nil {
			t.Fatal(err)
		}
		out = append(out, env)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func pc03bOne(t *testing.T, pool *pgxpool.Pool, tenantID, scheduleID, fact string) (env, data map[string]any) {
	t.Helper()
	evs := pc03bEvents(t, pool, tenantID, scheduleID, fact)
	if len(evs) != 1 {
		t.Fatalf("%s: %d events, want exactly 1", fact, len(evs))
	}
	return evs[0], evs[0]["data"].(map[string]any)
}

// pc03bApproved creates and approves a prepayment schedule of total over periods.
func pc03bApproved(t *testing.T, s *store.PgStore, ctx context.Context, total float64, periods int) *domain.PrepaymentSchedule {
	t.Helper()
	sch := draftPrepayment("pc03b")
	sch.TotalAmount, sch.PeriodCount = total, periods
	if _, err := s.CreatePrepaymentSchedule(ctx, sch, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApprovePrepaymentSchedule(ctx, sch, "approver-1", uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	return sch
}

func pc03bRecognize(t *testing.T, s *store.PgStore, ctx context.Context, scheduleID, period string, amount float64) *domain.PrepaymentRecognitionInstance {
	t.Helper()
	inst := &domain.PrepaymentRecognitionInstance{
		RecognitionInstanceID: uuid.NewString(), ScheduleID: scheduleID, FiscalPeriod: period, RecognizedAmount: amount,
		JournalID: "journal-" + period, RecognizedAt: time.Now().UTC(), RecognizedByPrincipalID: "runner-1",
	}
	if created, err := s.CreatePrepaymentRecognition(ctx, inst); err != nil || !created {
		t.Fatalf("recognize %s: %v %v", period, created, err)
	}
	return inst
}

func TestPC03b_PrepaymentLifecycleEmitsEachFactOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	sch := draftPrepayment("insurance prepayment")
	sch.TotalAmount, sch.PeriodCount = 1000.10, 3
	createKey := uuid.NewString()
	if _, err := s.CreatePrepaymentSchedule(ctx, sch, createKey, testRequestHash); err != nil {
		t.Fatal(err)
	}
	retry := draftPrepayment(sch.Description)
	if replay, err := s.CreatePrepaymentSchedule(ctx, retry, createKey, testRequestHash); err != nil || !replay {
		t.Fatalf("create replay: %v %v", replay, err)
	}
	env, data := pc03bOne(t, pool, tenantID, sch.ScheduleID, "created")
	if env["correlation_id"] != "corr-pc03a" || env["actor_id"] != "preparer-1" || env["legal_entity_id"] != "le-1" ||
		env["aggregateid"] != sch.ScheduleID {
		t.Fatalf("created envelope: %v", env)
	}
	if data["total_amount"] != "1000.10" || data["currency_code"] != storeTestCurrency || data["status"] != domain.PrepaymentStatusDraft ||
		data["period_count"] != float64(3) || data["version"] != float64(1) {
		t.Fatalf("created data: %v", data)
	}

	if _, err := s.ApprovePrepaymentSchedule(ctx, sch, "approver-1", uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}

	// Modify the future shape (tracker PC-06: requested by one person, applied when a second approves; only before any
	// period is recognized). The event is published on approval, carries the values before and after, who asked and who
	// approved; the request alone publishes nothing.
	cur, err := s.GetPrepaymentSchedule(ctx, sch.ScheduleID)
	if err != nil {
		t.Fatal(err)
	}
	req := pc06NewAmendment(domain.ScheduleKindPrepayment, sch.ScheduleID, 1000.40, 3, "modifier-1")
	if _, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, cur.Version), req, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if evs := pc03bEvents(t, pool, tenantID, sch.ScheduleID, "future-periods-amended"); len(evs) != 0 {
		t.Fatalf("a request must publish nothing: %d", len(evs))
	}
	approveKey := uuid.NewString()
	var approved domain.ScheduleAmendment
	if _, err := s.ApproveScheduleAmendment(ctx, domain.ScheduleKindPrepayment, sch.ScheduleID, req.AmendmentID, "approver-2", "", time.Now().UTC(), &approved, approveKey, testRequestHash); err != nil {
		t.Fatal(err)
	}
	if replay, err := s.ApproveScheduleAmendment(ctx, domain.ScheduleKindPrepayment, sch.ScheduleID, req.AmendmentID, "approver-2", "", time.Now().UTC(), &approved, approveKey, testRequestHash); err != nil || !replay {
		t.Fatalf("approve replay: %v %v", replay, err)
	}
	env, data = pc03bOne(t, pool, tenantID, sch.ScheduleID, "future-periods-amended")
	if env["actor_id"] != "approver-2" || data["amended_by_principal_id"] != "modifier-1" || data["approved_by_principal_id"] != "approver-2" ||
		data["previous_total_amount"] != "1000.10" || data["total_amount"] != "1000.40" ||
		data["previous_period_count"] != float64(3) || data["period_count"] != float64(3) ||
		data["previous_schedule_version"] != float64(1) || data["schedule_version"] != float64(2) || data["amendment_id"] != req.AmendmentID ||
		data["recognized_total"] != "0.00" || data["remaining_balance"] != "1000.40" || data["version"] != float64(cur.Version+1) {
		t.Fatalf("modified: %v %v", env, data)
	}

	first := pc03bRecognize(t, s, ctx, sch.ScheduleID, "2026-01", 333.37)
	again := *first
	again.RecognitionInstanceID = uuid.NewString()
	if created, err := s.CreatePrepaymentRecognition(ctx, &again); err != nil || created {
		t.Fatalf("recognize replay: %v %v", created, err)
	}
	if err := s.ActivatePrepaymentSchedule(ctx, sch.ScheduleID); err != nil {
		t.Fatal(err)
	}
	env, data = pc03bOne(t, pool, tenantID, sch.ScheduleID, "period-posted")
	if env["actor_id"] != "runner-1" || data["recognized_amount"] != "333.37" || data["recognized_total"] != "333.37" ||
		data["remaining_balance"] != "667.03" || data["recognition_kind"] != "PERIODIC" || data["fiscal_period"] != "2026-01" ||
		data["journal_id"] != "journal-2026-01" || data["recognition_instance_id"] != first.RecognitionInstanceID {
		t.Fatalf("period-posted: %v %v", env, data)
	}

	pc03bRecognize(t, s, ctx, sch.ScheduleID, "2026-02", 333.37)
	pc03bRecognize(t, s, ctx, sch.ScheduleID, "2026-03", 333.66)
	posted := pc03bEvents(t, pool, tenantID, sch.ScheduleID, "period-posted")
	if len(posted) != 3 {
		t.Fatalf("period-posted: %d events, want 3", len(posted))
	}
	if last := posted[2]["data"].(map[string]any); last["recognized_total"] != "1000.40" || last["remaining_balance"] != "0.00" {
		t.Fatalf("last period: %v", last)
	}

	if err := s.CompletePrepaymentSchedule(ctx, sch.ScheduleID, "runner-1"); err != nil {
		t.Fatal(err)
	}
	// Completing again (a retried final recognition) finds it COMPLETED and publishes nothing more.
	if err := s.CompletePrepaymentSchedule(ctx, sch.ScheduleID, "runner-1"); !errors.Is(err, domain.ErrInvalidPrepaymentTransition) {
		t.Fatalf("second complete: %v", err)
	}
	env, data = pc03bOne(t, pool, tenantID, sch.ScheduleID, "completed")
	if env["actor_id"] != "runner-1" || data["total_amount"] != "1000.40" || data["recognized_total"] != "1000.40" ||
		data["remaining_balance"] != "0.00" || data["period_count"] != float64(3) {
		t.Fatalf("completed: %v %v", env, data)
	}

	// Approval and activation are not facts ACC-08 lists; a completed schedule was never terminated.
	for _, fact := range []string{"approved", "activated", "terminated"} {
		if n := len(pc03bEvents(t, pool, tenantID, sch.ScheduleID, fact)); n != 0 {
			t.Fatalf("%s: %d events, want none", fact, n)
		}
	}
	var leaked int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1 AND tenant_id <> $2`,
		sch.ScheduleID, tenantID).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("events under another tenant: %d %v", leaked, err)
	}
}

// A terminated schedule says how its balance was treated and what it left unrecognized.
func TestPC03b_TerminationPublishesTheTreatmentAndTheBalanceLeft(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)

	t.Run("write off", func(t *testing.T) {
		sch := pc03bApproved(t, s, ctx, 1200, 12)
		pc03bRecognize(t, s, ctx, sch.ScheduleID, "2026-01", 100)
		cur, err := s.GetPrepaymentSchedule(ctx, sch.ScheduleID)
		if err != nil {
			t.Fatal(err)
		}
		key := uuid.NewString()
		at := time.Now().UTC()
		if _, err := s.TerminatePrepaymentSchedule(domain.WithExpectedVersion(ctx, cur.Version), cur, "terminator-1", "contract ended",
			domain.TerminationTreatmentWriteOff, key, testRequestHash, at); err != nil {
			t.Fatal(err)
		}
		if replay, err := s.TerminatePrepaymentSchedule(domain.WithExpectedVersion(ctx, cur.Version), &domain.PrepaymentSchedule{ScheduleID: sch.ScheduleID},
			"terminator-1", "contract ended", domain.TerminationTreatmentWriteOff, key, testRequestHash, at); err != nil || !replay {
			t.Fatalf("terminate replay: %v %v", replay, err)
		}
		env, data := pc03bOne(t, pool, tenantID, sch.ScheduleID, "terminated")
		if env["actor_id"] != "terminator-1" || data["final_balance_treatment"] != domain.TerminationTreatmentWriteOff ||
			data["reason"] != "contract ended" || data["total_amount"] != "1200.00" || data["recognized_total"] != "100.00" ||
			data["remaining_balance"] != "1100.00" {
			t.Fatalf("terminated: %v %v", env, data)
		}
		if n := len(pc03bEvents(t, pool, tenantID, sch.ScheduleID, "completed")); n != 0 {
			t.Fatalf("a terminated schedule published %d completed events", n)
		}
	})

	t.Run("recognize remaining", func(t *testing.T) {
		sch := pc03bApproved(t, s, ctx, 1200, 12)
		pc03bRecognize(t, s, ctx, sch.ScheduleID, "2026-01", 100)
		settlement := &domain.PrepaymentRecognitionInstance{
			RecognitionInstanceID: uuid.NewString(), ScheduleID: sch.ScheduleID, FiscalPeriod: domain.TerminationPseudoPeriod,
			RecognizedAmount: 1100, JournalID: "journal-settle", RecognizedAt: time.Now().UTC(), RecognizedByPrincipalID: "terminator-1",
		}
		if created, err := s.CreatePrepaymentRecognition(ctx, settlement); err != nil || !created {
			t.Fatalf("settlement: %v %v", created, err)
		}
		cur, err := s.GetPrepaymentSchedule(ctx, sch.ScheduleID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.TerminatePrepaymentSchedule(domain.WithExpectedVersion(ctx, cur.Version), cur, "terminator-1", "contract ended",
			domain.TerminationTreatmentRecognizeRemaining, uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		posted := pc03bEvents(t, pool, tenantID, sch.ScheduleID, "period-posted")
		if len(posted) != 2 {
			t.Fatalf("period-posted: %d, want the period and the settlement", len(posted))
		}
		if d := posted[1]["data"].(map[string]any); d["recognition_kind"] != "TERMINATION_SETTLEMENT" || d["recognized_amount"] != "1100.00" ||
			d["fiscal_period"] != domain.TerminationPseudoPeriod || d["remaining_balance"] != "0.00" {
			t.Fatalf("settlement event: %v", d)
		}
		_, data := pc03bOne(t, pool, tenantID, sch.ScheduleID, "terminated")
		if data["final_balance_treatment"] != domain.TerminationTreatmentRecognizeRemaining || data["recognized_total"] != "1200.00" ||
			data["remaining_balance"] != "0.00" {
			t.Fatalf("terminated: %v", data)
		}
	})
}

// Concurrency: eight runs completing the same schedule at once complete it once and publish once; eight runs
// recognizing the same period publish one period-posted.
func TestPC03b_ConcurrentWritesPublishOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	sch := pc03bApproved(t, s, ctx, 300, 1)

	var wg sync.WaitGroup
	var mu sync.Mutex
	created := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst := &domain.PrepaymentRecognitionInstance{RecognitionInstanceID: uuid.NewString(), ScheduleID: sch.ScheduleID, FiscalPeriod: "2026-01",
				RecognizedAmount: 300, JournalID: "journal-c", RecognizedAt: time.Now().UTC(), RecognizedByPrincipalID: "runner-1"}
			ok, err := s.CreatePrepaymentRecognition(ctx, inst)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("recognize: %v", err)
			}
			if ok {
				created++
			}
		}()
	}
	wg.Wait()
	if created != 1 {
		t.Fatalf("recognized %d times, want 1", created)
	}
	pc03bOne(t, pool, tenantID, sch.ScheduleID, "period-posted")

	if err := s.ActivatePrepaymentSchedule(ctx, sch.ScheduleID); err != nil {
		t.Fatal(err)
	}
	completed := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.CompletePrepaymentSchedule(ctx, sch.ScheduleID, "runner-1")
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				completed++
			case !errors.Is(err, domain.ErrInvalidPrepaymentTransition):
				t.Errorf("complete: %v", err)
			}
		}()
	}
	wg.Wait()
	if completed != 1 {
		t.Fatalf("completed %d times, want 1", completed)
	}
	pc03bOne(t, pool, tenantID, sch.ScheduleID, "completed")
}

// Failure and recovery: when the event cannot be written the change is not made either; once the outbox is back the
// same command succeeds and publishes once.
func TestPC03b_AFailedEventWriteChangesNothing(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	sch := pc03bApproved(t, s, ctx, 1200, 12)
	bg := context.Background()
	failOn := func(fact string) func() {
		if _, err := pool.Exec(bg, `
			CREATE OR REPLACE FUNCTION pc03b_fail_outbox() RETURNS trigger AS $$
			BEGIN
				IF NEW.aggregate_id = '`+sch.ScheduleID+`' AND NEW.event_type = '`+pc03bPrefix+fact+`' THEN
					RAISE EXCEPTION 'pc03b: outbox unavailable';
				END IF;
				RETURN NEW;
			END $$ LANGUAGE plpgsql;
			CREATE TRIGGER pc03b_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION pc03b_fail_outbox();`); err != nil {
			t.Fatal(err)
		}
		dropped := false
		drop := func() {
			if !dropped {
				if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc03b_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS pc03b_fail_outbox();`); err != nil {
					t.Fatal(err)
				}
				dropped = true
			}
		}
		t.Cleanup(drop)
		return drop
	}

	// Modify (tracker PC-06: the event is written by the approval): refused event, schedule unchanged and the amendment still
	// pending, then the same key succeeds (its claim rolled back too).
	cur, err := s.GetPrepaymentSchedule(ctx, sch.ScheduleID)
	if err != nil {
		t.Fatal(err)
	}
	req := pc06NewAmendment(domain.ScheduleKindPrepayment, sch.ScheduleID, 2400, 24, "modifier-1")
	if _, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, cur.Version), req, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	drop := failOn("future-periods-amended")
	key := uuid.NewString()
	var a domain.ScheduleAmendment
	if _, err := s.ApproveScheduleAmendment(ctx, domain.ScheduleKindPrepayment, sch.ScheduleID, req.AmendmentID, "approver-2", "", time.Now().UTC(), &a, key, testRequestHash); err == nil {
		t.Fatal("want an error when the event cannot be written")
	}
	after, err := s.GetPrepaymentSchedule(ctx, sch.ScheduleID)
	if err != nil {
		t.Fatal(err)
	}
	if after.TotalAmount != 1200 || after.PeriodCount != 12 || after.Version != cur.Version || after.ScheduleVersion != 1 {
		t.Fatalf("the change must not be made without its event: %+v", after)
	}
	if list, err := s.ListScheduleAmendments(ctx, domain.ScheduleKindPrepayment, sch.ScheduleID); err != nil || len(list) != 1 || list[0].Status != domain.AmendmentStatusPendingApproval {
		t.Fatalf("the amendment must still be pending: %+v %v", list, err)
	}
	drop()
	if replay, err := s.ApproveScheduleAmendment(ctx, domain.ScheduleKindPrepayment, sch.ScheduleID, req.AmendmentID, "approver-2", "", time.Now().UTC(), &a, key, testRequestHash); err != nil || replay {
		t.Fatalf("retry: %v %v", replay, err)
	}
	pc03bOne(t, pool, tenantID, sch.ScheduleID, "future-periods-amended")

	// Complete: refused event, schedule stays ACTIVE, then completing again succeeds.
	pc03bRecognize(t, s, ctx, sch.ScheduleID, "2026-01", 100)
	if err := s.ActivatePrepaymentSchedule(ctx, sch.ScheduleID); err != nil {
		t.Fatal(err)
	}
	drop = failOn("completed")
	if err := s.CompletePrepaymentSchedule(ctx, sch.ScheduleID, "runner-1"); err == nil {
		t.Fatal("want an error when the event cannot be written")
	}
	if got, err := s.GetPrepaymentSchedule(ctx, sch.ScheduleID); err != nil || got.Status != domain.PrepaymentStatusActive {
		t.Fatalf("the schedule must stay ACTIVE: %v %v", got, err)
	}
	drop()
	if err := s.CompletePrepaymentSchedule(ctx, sch.ScheduleID, "runner-1"); err != nil {
		t.Fatal(err)
	}
	pc03bOne(t, pool, tenantID, sch.ScheduleID, "completed")
}
