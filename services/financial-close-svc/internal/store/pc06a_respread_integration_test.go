//go:build integration

// Tracker PC-06a (CTO directive ZS-FIN-CTO-003 Q13, "qualified option A"; SPEC_DEVIATIONS B46): a schedule with recognized
// periods is amended only for a change in estimate. The approval preserves the recognized periods as posted and spreads
// the revised total less what was recognized evenly over the remaining eligible periods, the last absorbing the residual.
// Acceptance: recognized + re-spread = revised total to the cent; a recognition in flight is preserved, not lost or
// duplicated; a closed period is never re-spread into; anything else goes to the Controller.
package store_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

func pc06aRequest(ctx context.Context, s *store.PgStore, kind, id string, version int64, total float64, count int, class string) (*domain.ScheduleAmendment, error) {
	a := pc06NewAmendment(kind, id, total, count, "preparer-2")
	a.ChangeClass = class
	_, err := s.RequestScheduleAmendment(domain.WithExpectedVersion(ctx, version), a, uuid.NewString(), testRequestHash)
	return a, err
}

// pc06aHardClose records period of le-1 and walks it to HARD_CLOSED.
func pc06aHardClose(t *testing.T, s *store.PgStore, ctx context.Context, period string) {
	t.Helper()
	start, err := time.Parse("2006-01", period)
	if err != nil {
		t.Fatal(err)
	}
	fp := &domain.FiscalPeriod{FiscalPeriodID: uuid.NewString(), LegalEntityID: "le-1", PeriodName: period,
		PeriodStart: start, PeriodEnd: start.AddDate(0, 1, -1), CloseStatus: domain.PeriodOpen}
	if _, err := s.CreateFiscalPeriod(ctx, fp); err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	for _, step := range [][2]string{{domain.PeriodOpen, domain.PeriodSoftClose}, {domain.PeriodSoftClose, domain.PeriodCloseReview}, {domain.PeriodCloseReview, domain.PeriodHardClosed}} {
		if _, err := s.ApplyPeriodTransition(ctx, fp.FiscalPeriodID, []string{step[0]},
			domain.PeriodUpdate{To: step[1], PrincipalID: "closer-1", At: at, LockedAt: &at}, "", "", "c", "closer-1"); err != nil {
			t.Fatalf("%s -> %s: %v", step[0], step[1], err)
		}
	}
}

func pc06aInstanceCents(t *testing.T, ctx context.Context, s *store.PgStore, kind, id string) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	if kind == domain.ScheduleKindPrepayment {
		list, err := s.ListPrepaymentRecognitions(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, i := range list {
			out[i.FiscalPeriod] = int64(math.Round(i.RecognizedAmount * 100))
		}
		return out
	}
	list, err := s.ListRecognitionInstances(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range list {
		out[i.FiscalPeriod] = int64(math.Round(i.RecognizedAmount * 100))
	}
	return out
}

// Two successive re-spreads on both kinds: each preserves every recognized period, publishes what it preserved, and the
// instances plus the unposted spread always equal the revised total exactly.
func TestPC06a_ReSpreadPreservesRecognizedPeriods(t *testing.T) {
	for _, kind := range pc06Kinds() {
		t.Run(kind, func(t *testing.T) {
			pool, s, ctx, tenantID := pc03aStore(t)
			id, v := pc06Approved(t, s, ctx, kind) // accrual 900 over 3, prepayment 1200 over 12, from 2026-01
			first := pc06TermsOf(t, s, ctx, kind, id)
			perPeriod := first.total / float64(first.periodCount)
			if err := pc06Recognize(ctx, s, kind, id, "2026-01", perPeriod, 1); err != nil {
				t.Fatal(err)
			}

			// 1. 2,000 over 4 periods: 2,000 - perPeriod over 2026-02..2026-04.
			a, err := pc06aRequest(ctx, s, kind, id, v, 2000, 4, domain.ChangeClassEstimate)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			got, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "approver-2")
			if err != nil {
				t.Fatalf("approve: %v", err)
			}
			if got.ChangeClass != domain.ChangeClassEstimate || got.RecognizedAmount != perPeriod ||
				!reflect.DeepEqual(got.RecognizedPeriods, []string{"2026-01"}) || !reflect.DeepEqual(got.EligiblePeriods, []string{"2026-02", "2026-03", "2026-04"}) {
				t.Fatalf("approved re-spread: %+v", got)
			}
			basis, err := s.ScheduleSpreadBasis(ctx, kind, id, 2)
			if err != nil || basis == nil || basis.RemainingCents != 200000-int64(math.Round(perPeriod*100)) {
				t.Fatalf("spread basis: %+v %v", basis, err)
			}
			if old, err := s.ScheduleSpreadBasis(ctx, kind, id, 1); err != nil || old != nil {
				t.Fatalf("version 1 has no re-spread: %+v %v", old, err)
			}
			// The preserved period of version 1 does not block recognition under version 2.
			if err := s.ScheduleRecognitionBlocker(ctx, kind, id, "2026-02"); err != nil {
				t.Fatalf("recognition after the re-spread: %v", err)
			}
			_, c := basis.PeriodState("2026-02")
			if err := pc06Recognize(ctx, s, kind, id, "2026-02", float64(c)/100, 2); err != nil {
				t.Fatal(err)
			}

			// The event says what was preserved and where the rest goes (validated against the 1.1.0/1.2.0 contract).
			evs := pc06AmendedEvents(t, pool, tenantID, kind, id)
			if len(evs) != 1 {
				t.Fatalf("events: %d", len(evs))
			}
			wantSchema := map[string]string{domain.ScheduleKindAccrual: "1.1.0", domain.ScheduleKindPrepayment: "1.2.0"}[kind]
			if evs[0]["schema_version"] != wantSchema {
				t.Fatalf("schema version %v, want %s", evs[0]["schema_version"], wantSchema)
			}
			if d, _ := evs[0]["data"].(map[string]any); d["change_class"] != domain.ChangeClassEstimate || fmt.Sprint(d["eligible_periods"]) != "[2026-02 2026-03 2026-04]" ||
				!strings.HasPrefix(fmt.Sprint(d["recognized_amount"]), fmt.Sprintf("%.2f", perPeriod)) {
				t.Fatalf("event payload: %v", d)
			}

			// 2. A second change in estimate: 2,600 over 6. Both recognized periods are preserved at their posted amounts.
			now := pc06TermsOf(t, s, ctx, kind, id)
			a2, err := pc06aRequest(ctx, s, kind, id, now.version, 2600, 6, domain.ChangeClassEstimate)
			if err != nil {
				t.Fatalf("second request: %v", err)
			}
			got2, err := pc06Approve(ctx, s, kind, id, a2.AmendmentID, "approver-3")
			if err != nil {
				t.Fatalf("second approve: %v", err)
			}
			inst := pc06aInstanceCents(t, ctx, s, kind, id)
			var recognized int64
			for _, cents := range inst {
				recognized += cents
			}
			if !reflect.DeepEqual(got2.RecognizedPeriods, []string{"2026-01", "2026-02"}) || int64(math.Round(got2.RecognizedAmount*100)) != recognized ||
				!reflect.DeepEqual(got2.EligiblePeriods, []string{"2026-03", "2026-04", "2026-05", "2026-06"}) {
				t.Fatalf("second re-spread: %+v (instances %v)", got2, inst)
			}
			basis, err = s.ScheduleSpreadBasis(ctx, kind, id, 3)
			if err != nil || basis == nil {
				t.Fatalf("basis v3: %v", err)
			}
			total := recognized
			for _, p := range basis.EligiblePeriods {
				_, c := basis.PeriodState(p)
				if c <= 0 {
					t.Fatalf("%s carries %d", p, c)
				}
				total += c
			}
			if total != 260000 {
				t.Fatalf("recognized + re-spread = %d cents, want 260000", total)
			}
			// Nothing recognized was touched.
			if after := pc06aInstanceCents(t, ctx, s, kind, id); !reflect.DeepEqual(after, inst) {
				t.Fatalf("instances changed: %v -> %v", inst, after)
			}
		})
	}
}

// Only a declared change in estimate is re-spread; the rest is the Controller's. Nothing is recorded for a refused request.
func TestPC06a_EverythingElseGoesToTheController(t *testing.T) {
	_, s, ctx, _ := pc03aStore(t)
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual) // 900 over 3
	if err := pc06Recognize(ctx, s, domain.ScheduleKindAccrual, id, "2026-01", 300, 1); err != nil {
		t.Fatal(err)
	}
	if err := pc06Recognize(ctx, s, domain.ScheduleKindAccrual, id, "2026-02", 300, 1); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		total float64
		count int
		class string
		want  error
	}{
		{"unclassified", 1200, 3, domain.ChangeClassUnspecified, domain.ErrScheduleChangeRoutedToController},
		{"error correction", 1200, 3, domain.ChangeClassError, domain.ErrScheduleChangeRoutedToController},
		{"policy change", 1200, 3, domain.ChangeClassPolicy, domain.ErrScheduleChangeRoutedToController},
		{"total below recognized", 500, 3, domain.ChangeClassEstimate, domain.ErrRespreadBalanceNotSpreadable},
		{"total equal to recognized", 600, 3, domain.ChangeClassEstimate, domain.ErrRespreadBalanceNotSpreadable},
		{"no period left", 1200, 2, domain.ChangeClassEstimate, domain.ErrRespreadNoEligiblePeriods},
		{"recognized period dropped", 1200, 1, domain.ChangeClassEstimate, domain.ErrRespreadRecognizedOutsideHorizon},
	} {
		if _, err := pc06aRequest(ctx, s, domain.ScheduleKindAccrual, id, v, c.total, c.count, c.class); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if list, err := s.ListScheduleAmendments(ctx, domain.ScheduleKindAccrual, id); err != nil || len(list) != 0 {
		t.Fatalf("refused requests recorded something: %+v %v", list, err)
	}
	// A schedule with nothing recognized may still be amended for any reason (PC-06 behaviour).
	id2, v2 := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	if _, err := pc06aRequest(ctx, s, domain.ScheduleKindAccrual, id2, v2, 1200, 3, domain.ChangeClassError); err != nil {
		t.Fatalf("amend before recognition: %v", err)
	}
}

// A hard-closed period that was never recognized carries nothing; the approval re-checks what is closed then.
func TestPC06a_ClosedPeriodsAreNotEligible(t *testing.T) {
	_, s, ctx, _ := pc03aStore(t)
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindPrepayment) // 1200 over 12
	if err := pc06Recognize(ctx, s, domain.ScheduleKindPrepayment, id, "2026-01", 100, 1); err != nil {
		t.Fatal(err)
	}
	a, err := pc06aRequest(ctx, s, domain.ScheduleKindPrepayment, id, v, 1300, 4, domain.ChangeClassEstimate)
	if err != nil {
		t.Fatal(err)
	}
	pc06aHardClose(t, s, ctx, "2026-02") // closed after the request, before the approval
	// Another tenant's le-1 closing 2026-04 is not this tenant's period.
	pc06aHardClose(t, s, svcmiddleware.WithTenant(ctx, uuid.NewString()), "2026-04")
	got, err := pc06Approve(ctx, s, domain.ScheduleKindPrepayment, id, a.AmendmentID, "approver-2")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.EligiblePeriods, []string{"2026-03", "2026-04"}) {
		t.Fatalf("eligible: %v", got.EligiblePeriods)
	}
	b, _ := s.ScheduleSpreadBasis(ctx, domain.ScheduleKindPrepayment, id, 2)
	if st, _ := b.PeriodState("2026-02"); st != domain.SpreadPeriodNotEligible || b.PeriodsToComplete() != 3 {
		t.Fatalf("closed period state %v, complete at %d", st, b.PeriodsToComplete())
	}

	// Every remaining period closed: the approval is refused and the amendment stays pending.
	id2, v2 := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual) // 900 over 3
	if err := pc06Recognize(ctx, s, domain.ScheduleKindAccrual, id2, "2026-01", 300, 1); err != nil {
		t.Fatal(err)
	}
	a2, err := pc06aRequest(ctx, s, domain.ScheduleKindAccrual, id2, v2, 1000, 3, domain.ChangeClassEstimate)
	if err != nil {
		t.Fatal(err)
	}
	// 2026-02 of le-1 is already closed (above): 2026-03 alone carries 700.
	if got, err := pc06Approve(ctx, s, domain.ScheduleKindAccrual, id2, a2.AmendmentID, "approver-2"); err != nil || !reflect.DeepEqual(got.EligiblePeriods, []string{"2026-03"}) {
		t.Fatalf("one period still open: %+v %v", got, err)
	}
	now := pc06TermsOf(t, s, ctx, domain.ScheduleKindAccrual, id2)
	a3, err := pc06aRequest(ctx, s, domain.ScheduleKindAccrual, id2, now.version, 1100, 3, domain.ChangeClassEstimate)
	if err != nil {
		t.Fatal(err)
	}
	// 2026-03 now closes too: nothing is left to carry the balance.
	pc06aHardClose(t, s, ctx, "2026-03")
	if _, err := pc06Approve(ctx, s, domain.ScheduleKindAccrual, id2, a3.AmendmentID, "approver-2"); !errors.Is(err, domain.ErrRespreadNoEligiblePeriods) {
		t.Fatalf("every period closed: %v", err)
	}
	if list, _ := s.ListScheduleAmendments(ctx, domain.ScheduleKindAccrual, id2); list[len(list)-1].Status != domain.AmendmentStatusPendingApproval {
		t.Fatalf("refused approval must leave it pending: %+v", list[len(list)-1])
	}
}

// The approval waits for a recognition in flight and preserves it: no period is lost or spread twice.
func TestPC06a_ApprovalPreservesARecognitionThatWasInFlight(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	kind := domain.ScheduleKindAccrual
	id, v := pc06Approved(t, s, ctx, kind) // 900 over 3
	if err := pc06Recognize(ctx, s, kind, id, "2026-01", 300, 1); err != nil {
		t.Fatal(err)
	}
	a, err := pc06aRequest(ctx, s, kind, id, v, 1200, 4, domain.ChangeClassEstimate)
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	if _, err := pool.Exec(bg, `
		CREATE OR REPLACE FUNCTION pc06a_slow_recognition() RETURNS trigger AS $$
		BEGIN
			IF NEW.tenant_id = '`+tenantID+`' THEN PERFORM pg_sleep(0.4); END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER pc06a_slow_recognition BEFORE INSERT ON accrual_recognition_instances FOR EACH ROW EXECUTE FUNCTION pc06a_slow_recognition();`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc06a_slow_recognition ON accrual_recognition_instances; DROP FUNCTION IF EXISTS pc06a_slow_recognition();`); err != nil {
			t.Fatal(err)
		}
	})
	recognized := make(chan error, 1)
	go func() { recognized <- pc06Recognize(ctx, s, kind, id, "2026-02", 300, 1) }()
	time.Sleep(150 * time.Millisecond)
	got, err := pc06Approve(ctx, s, kind, id, a.AmendmentID, "approver-2")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if err := <-recognized; err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.RecognizedPeriods, []string{"2026-01", "2026-02"}) || got.RecognizedAmount != 600 ||
		!reflect.DeepEqual(got.EligiblePeriods, []string{"2026-03", "2026-04"}) {
		t.Fatalf("the in-flight period must be preserved: %+v", got)
	}
	if err := s.ScheduleRecognitionBlocker(ctx, kind, id, "2026-03"); err != nil {
		t.Fatalf("recognition continues: %v", err)
	}
}

// The database refuses a re-spread that is not one: preserved periods without an approved change in estimate, a balance
// that is not positive, a period both preserved and eligible, and a change of class after the request.
func TestPC06a_DatabaseGuards(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	a, err := pc06aRequest(ctx, s, domain.ScheduleKindAccrual, id, v, 1200, 4, domain.ChangeClassUnspecified)
	if err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	refused := func(name, wantCode, sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(bg, sql, args...); pc04Code(err) != wantCode {
			t.Errorf("%s: want SQLSTATE %s, got %v", name, wantCode, err)
		}
	}
	refused("preserved periods on a pending amendment", "23514",
		`UPDATE schedule_amendments SET recognized_periods = '{2026-01}', recognized_amount = 300, eligible_periods = '{2026-02}' WHERE amendment_id = $1`, a.AmendmentID)
	refused("change of class after the request", "P0001",
		`UPDATE schedule_amendments SET change_class = 'ESTIMATE_CHANGE' WHERE amendment_id = $1`, a.AmendmentID)
	// The class CHECK, below the trigger (which refuses any change of class first).
	if err := func() error {
		tx, err := pool.Begin(bg)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(bg) }()
		if _, err := tx.Exec(bg, `SET LOCAL session_replication_role = replica`); err != nil {
			return err
		}
		_, err = tx.Exec(bg, `UPDATE schedule_amendments SET change_class = 'WHIM' WHERE amendment_id = $1`, a.AmendmentID)
		return err
	}(); pc04Code(err) != "23514" {
		t.Errorf("unknown class: %v", err)
	}
	refused("approved re-spread of an unclassified change", "23514",
		`UPDATE schedule_amendments SET status = 'APPROVED', decided_by_principal_id = 'x', decided_at = now(), resulting_schedule_version = 2,
			recognized_periods = '{2026-01}', recognized_amount = 300, eligible_periods = '{2026-02}' WHERE amendment_id = $1`, a.AmendmentID)

	id2, v2 := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	b, err := pc06aRequest(ctx, s, domain.ScheduleKindAccrual, id2, v2, 1200, 4, domain.ChangeClassEstimate)
	if err != nil {
		t.Fatal(err)
	}
	approve := `UPDATE schedule_amendments SET status = 'APPROVED', decided_by_principal_id = 'x', decided_at = now(), resulting_schedule_version = 2,
		recognized_periods = $2, recognized_amount = $3, eligible_periods = $4 WHERE amendment_id = $1`
	refused("balance not positive", "23514", approve, b.AmendmentID, []string{"2026-01"}, 1200, []string{"2026-02"})
	refused("period both preserved and eligible", "23514", approve, b.AmendmentID, []string{"2026-01"}, 300, []string{"2026-01", "2026-02"})
	refused("preserved periods but none eligible", "23514", approve, b.AmendmentID, []string{"2026-01"}, 300, []string{})
	refused("negative recognized amount", "23514", approve, b.AmendmentID, []string{}, -1, []string{})
}

// 000038 down is refused once a re-spread is recorded; without one, down and up apply.
func TestPC06a_MigrationDownAndUp(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	dir := filepath.Join("..", "..", "deployments", "migrations")
	read := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	down, up := read("000038_schedule_respread.down.sql"), read("000038_schedule_respread.up.sql")
	bg := context.Background()
	run := func(stmts ...string) error {
		tx, err := pool.Begin(bg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(bg) }()
		for _, q := range stmts {
			if _, err := tx.Exec(bg, q); err != nil {
				return err
			}
		}
		return nil
	}
	if err := run(`SET LOCAL session_replication_role = replica`, `DELETE FROM schedule_amendments WHERE cardinality(recognized_periods) > 0`, down, up); err != nil {
		t.Fatalf("down/up without a re-spread: %v", err)
	}
	id, v := pc06Approved(t, s, ctx, domain.ScheduleKindAccrual)
	if err := pc06Recognize(ctx, s, domain.ScheduleKindAccrual, id, "2026-01", 300, 1); err != nil {
		t.Fatal(err)
	}
	a, err := pc06aRequest(ctx, s, domain.ScheduleKindAccrual, id, v, 1200, 4, domain.ChangeClassEstimate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pc06Approve(ctx, s, domain.ScheduleKindAccrual, id, a.AmendmentID, "approver-2"); err != nil {
		t.Fatal(err)
	}
	if err := run(down); err == nil || !strings.Contains(err.Error(), "cannot roll back 000038") {
		t.Fatalf("down with a re-spread: %v", err)
	}
}
