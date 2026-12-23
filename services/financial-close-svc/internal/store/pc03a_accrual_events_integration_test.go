//go:build integration

// Tracker PC-03a (SPEC_DEVIATIONS A12, ZS-SVC-B-001 §23 "ACC-07 | AccrualCreated; AccrualApproved;
// AccrualRecognitionDue; AccrualRecognized; AccrualReversed"): each accrual fact is written to the outbox in the
// transaction that makes it true, exactly once however often the command is retried, with the schedule's legal
// entity, the exact amount (NUMERIC text, never a float) and the caller's correlation id.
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
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

const pc03aPrefix = "com.zoikosuite.accounting.accrual-schedule."

// pc03aEvents returns the data of every outbox event of that fact for the schedule, and their envelopes.
func pc03aEvents(t *testing.T, pool *pgxpool.Pool, tenantID, scheduleID, fact string) []map[string]any {
	t.Helper()
	rows, err := pool.Query(context.Background(), `
		SELECT convert_from(payload, 'UTF8') FROM eventing_outbox
		 WHERE tenant_id = $1 AND aggregate_id = $2 AND event_type = $3 ORDER BY created_at`,
		tenantID, scheduleID, pc03aPrefix+fact)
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
	return out
}

func pc03aOne(t *testing.T, pool *pgxpool.Pool, tenantID, scheduleID, fact string) (env, data map[string]any) {
	t.Helper()
	evs := pc03aEvents(t, pool, tenantID, scheduleID, fact)
	if len(evs) != 1 {
		t.Fatalf("%s: %d events, want exactly 1", fact, len(evs))
	}
	return evs[0], evs[0]["data"].(map[string]any)
}

func pc03aStore(t *testing.T) (*pgxpool.Pool, *store.PgStore, context.Context, string) {
	t.Helper()
	pool, s, ctx, tenantID := newHardeningStore(t)
	verifyEventContracts(t, pool)
	return pool, s, svcmiddleware.WithCorrelationID(ctx, "corr-pc03a"), tenantID
}

func TestPC03a_AccrualLifecycleEmitsEachFactOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	sch := draftAccrual("audit fee accrual")
	sch.TotalAmount = 900.10
	key := uuid.NewString()

	if _, err := s.CreateAccrualSchedule(ctx, sch, key, testRequestHash); err != nil {
		t.Fatal(err)
	}
	// A retry of the same create replays; it is not a second fact.
	if replay, err := s.CreateAccrualSchedule(ctx, draftAccrualWithID(sch), key, testRequestHash); err != nil || !replay {
		t.Fatalf("create replay: %v %v", replay, err)
	}
	env, data := pc03aOne(t, pool, tenantID, sch.ScheduleID, "created")
	if env["correlation_id"] != "corr-pc03a" || env["actor_id"] != "preparer-1" || env["legal_entity_id"] != "le-1" {
		t.Fatalf("created envelope: %v", env)
	}
	if data["total_amount"] != "900.10" || data["currency_code"] != storeTestCurrency || data["status"] != domain.AccrualStatusDraft {
		t.Fatalf("created data: %v", data)
	}

	now := time.Now().UTC()
	if _, err := s.SubmitAccrualSchedule(ctx, sch, "preparer-1", uuid.NewString(), testRequestHash, now); err != nil {
		t.Fatal(err)
	}
	approveKey := uuid.NewString()
	if _, err := s.ApproveAccrualSchedule(ctx, sch, "approver-1", approveKey, testRequestHash, now); err != nil {
		t.Fatal(err)
	}
	if replay, err := s.ApproveAccrualSchedule(ctx, sch, "approver-1", approveKey, testRequestHash, now); err != nil || !replay {
		t.Fatalf("approve replay: %v %v", replay, err)
	}
	env, data = pc03aOne(t, pool, tenantID, sch.ScheduleID, "approved")
	if env["actor_id"] != "approver-1" || data["approved_by_principal_id"] != "approver-1" || data["total_amount"] != "900.10" {
		t.Fatalf("approved: %v %v", env, data)
	}

	inst := &domain.RecognitionInstance{
		RecognitionInstanceID: uuid.NewString(), ScheduleID: sch.ScheduleID, FiscalPeriod: "2026-01",
		RecognizedAmount: 300.03, JournalID: "journal-1", RecognizedAt: now, RecognizedByPrincipalID: "runner-1",
	}
	if created, err := s.CreateRecognitionInstance(ctx, inst); err != nil || !created {
		t.Fatalf("recognize: %v %v", created, err)
	}
	// The same period again (a retried run) is the recorded instance, not a second recognition.
	again := *inst
	again.RecognitionInstanceID = uuid.NewString()
	if created, err := s.CreateRecognitionInstance(ctx, &again); err != nil || created {
		t.Fatalf("recognize replay: %v %v", created, err)
	}
	env, data = pc03aOne(t, pool, tenantID, sch.ScheduleID, "recognized")
	if env["actor_id"] != "runner-1" || env["legal_entity_id"] != "le-1" || data["recognized_amount"] != "300.03" ||
		data["fiscal_period"] != "2026-01" || data["journal_id"] != "journal-1" || data["currency_code"] != storeTestCurrency {
		t.Fatalf("recognized: %v %v", env, data)
	}

	rev := &domain.RecognitionReversal{
		RecognitionReversalID: uuid.NewString(), ScheduleID: sch.ScheduleID, RecognitionInstanceID: inst.RecognitionInstanceID,
		ReversingJournalID: "journal-rev-1", Reason: "estimate corrected", ReversedAt: now, ReversedByPrincipalID: "reverser-1",
	}
	if created, err := s.CreateRecognitionReversal(ctx, rev); err != nil || !created {
		t.Fatalf("reverse: %v %v", created, err)
	}
	againRev := *rev
	againRev.RecognitionReversalID = uuid.NewString()
	if created, err := s.CreateRecognitionReversal(ctx, &againRev); err != nil || created {
		t.Fatalf("reverse replay: %v %v", created, err)
	}
	env, data = pc03aOne(t, pool, tenantID, sch.ScheduleID, "reversed")
	if env["actor_id"] != "reverser-1" || data["reversed_amount"] != "300.03" || data["fiscal_period"] != "2026-01" ||
		data["reversing_journal_id"] != "journal-rev-1" || data["recognition_instance_id"] != inst.RecognitionInstanceID {
		t.Fatalf("reversed: %v %v", env, data)
	}

	// Submitting is not a fact the spec lists, and no "due" event exists (there is no due state).
	for _, fact := range []string{"submitted", "recognition-due"} {
		if n := len(pc03aEvents(t, pool, tenantID, sch.ScheduleID, fact)); n != 0 {
			t.Fatalf("%s: %d events, want none", fact, n)
		}
	}

	// Another tenant's outbox has none of this schedule's events.
	var leaked int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1 AND tenant_id <> $2`,
		sch.ScheduleID, tenantID).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("events under another tenant: %d %v", leaked, err)
	}
}

func draftAccrualWithID(sch *domain.AccrualSchedule) *domain.AccrualSchedule {
	cp := *draftAccrual(sch.Description)
	cp.ScheduleID = uuid.NewString()
	cp.TotalAmount = sch.TotalAmount
	return &cp
}

// Concurrency: eight runs recognizing the same period at once record one instance and publish one event.
func TestPC03a_ConcurrentRecognitionsPublishOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	sch := draftAccrual("concurrent recognition")
	if _, err := s.CreateAccrualSchedule(ctx, sch, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	createdCount := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inst := &domain.RecognitionInstance{RecognitionInstanceID: uuid.NewString(), ScheduleID: sch.ScheduleID, FiscalPeriod: "2026-02",
				RecognizedAmount: 300, JournalID: "journal-c", RecognizedAt: time.Now().UTC(), RecognizedByPrincipalID: "runner-1"}
			created, err := s.CreateRecognitionInstance(ctx, inst)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("recognize: %v", err)
			}
			if created {
				createdCount++
			}
		}()
	}
	wg.Wait()
	if createdCount != 1 {
		t.Fatalf("created %d times, want 1", createdCount)
	}
	pc03aOne(t, pool, tenantID, sch.ScheduleID, "recognized")
}

// Recovery: if the event cannot be written, the recognition is not recorded either (one transaction); the retried
// run then records it and publishes once.
func TestPC03a_AFailedEventWriteRecordsNothing(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	sch := draftAccrual("outbox outage")
	if _, err := s.CreateAccrualSchedule(ctx, sch, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	if _, err := pool.Exec(bg, `
		CREATE OR REPLACE FUNCTION pc03a_fail_outbox() RETURNS trigger AS $$
		BEGIN
			IF NEW.aggregate_id = '`+sch.ScheduleID+`' AND NEW.event_type = '`+pc03aPrefix+`recognized' THEN
				RAISE EXCEPTION 'pc03a: outbox unavailable';
			END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER pc03a_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION pc03a_fail_outbox();`); err != nil {
		t.Fatal(err)
	}
	dropped := false
	drop := func() {
		if !dropped {
			if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc03a_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS pc03a_fail_outbox();`); err != nil {
				t.Fatal(err)
			}
			dropped = true
		}
	}
	t.Cleanup(drop)

	inst := &domain.RecognitionInstance{RecognitionInstanceID: uuid.NewString(), ScheduleID: sch.ScheduleID, FiscalPeriod: "2026-03",
		RecognizedAmount: 300, JournalID: "journal-r", RecognizedAt: time.Now().UTC(), RecognizedByPrincipalID: "runner-1"}
	if _, err := s.CreateRecognitionInstance(ctx, inst); err == nil {
		t.Fatal("want an error when the event cannot be written")
	}
	if _, err := s.GetRecognitionInstanceByPeriod(ctx, sch.ScheduleID, "2026-03"); !errors.Is(err, domain.ErrRecognitionInstanceNotFound) {
		t.Fatalf("the recognition must not be recorded without its event: %v", err)
	}

	drop()
	if created, err := s.CreateRecognitionInstance(ctx, inst); err != nil || !created {
		t.Fatalf("retry: %v %v", created, err)
	}
	pc03aOne(t, pool, tenantID, sch.ScheduleID, "recognized")
}
