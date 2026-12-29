//go:build integration

package store_test

// Tracker TR-04 (SPEC_DEVIATIONS A16, B39; CTO directive ZS-FIN-CTO-002 R2; migration 000029): a published cash
// position is told it went stale when its oldest bank balance ages, by a durable, version-fenced timer that fires once
// through the outbox. Timers notify; they never authorize.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
	"zoiko.io/treasury-svc/internal/store"
)

// tr04Position calculates a position composed of the given balance ages (each the age of one account's balance).
func tr04Position(t *testing.T, tenantID, entity string, ages ...time.Duration) *domain.CashPositionSnapshot {
	t.Helper()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	now := time.Now().UTC()
	var lines []domain.CashPositionAccountLine
	for i, age := range ages {
		lines = append(lines, domain.CashPositionAccountLine{BankAccountID: fmt.Sprintf("acct-%d", i+1), Balance: "100", AsOfTimestamp: now.Add(-age)})
	}
	snap, err := testStore.CreateCashPositionSnapshot(ctx, domain.CalculateCashPositionParams{
		TenantID: tenantID, LegalEntityID: entity, ReportingCurrency: "USD", ActorPrincipalID: "analyst-1",
	}, domain.CashPositionCalculation{BankBalance: "100", AvailableCash: "100", AsOfTimestamp: now, AccountBreakdown: lines})
	if err != nil {
		t.Fatalf("calculate: %v", err)
	}
	return snap
}

func tr04Publish(t *testing.T, tenantID string, snap *domain.CashPositionSnapshot) {
	t.Helper()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	if _, err := testStore.PublishCashPositionSnapshot(ctx, domain.PublishCashPositionParams{TenantID: tenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: "publisher-1"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
}

func tr04Timer(t *testing.T, tenantID, snapshotID string) *domain.CashPositionStaleTimer {
	t.Helper()
	timer, err := testStore.GetCashPositionStaleTimer(context.Background(), tenantID, snapshotID)
	if err != nil {
		t.Fatalf("timer of %s: %v", snapshotID, err)
	}
	return timer
}

// tr04AgedEvents counts the became-stale events the timer sent for a snapshot.
func tr04AgedEvents(t *testing.T, snapshotID string) int {
	t.Helper()
	var n int
	if err := testPool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox
		WHERE aggregate_id = $1 AND event_type = 'com.zoikosuite.treasury.cash-position.became-stale'
		  AND convert_from(payload, 'UTF8')::jsonb->'data'->>'trigger' = 'AGED'`, snapshotID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func tr04Sweep(t *testing.T, s *store.PgStore) domain.StaleSweepResult {
	t.Helper()
	res, err := s.SweepCashPositionStaleTimers(context.Background(), 200)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	return res
}

// tr04Same compares a Go time with one Postgres stored (microsecond precision).
func tr04Same(a, b time.Time) bool {
	d := a.Sub(b)
	return d < time.Microsecond && d > -time.Microsecond
}

// nearlyStale is a balance age that goes stale about a second from now.
const nearlyStale = domain.BankBalanceStalenessThreshold - 1500*time.Millisecond

// Publishing schedules one timer, due when the OLDEST composed balance reaches the threshold, under the current
// policy. A position not published, or composed of no balance, has none.
func TestTR04_PublishingSchedulesTheTimerFromTheOldestBalance(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	snap := tr04Position(t, tenantID, uuid.NewString(), 2*time.Hour, 5*time.Hour, time.Hour)
	if _, err := testStore.GetCashPositionStaleTimer(context.Background(), tenantID, snap.SnapshotID); !errors.Is(err, domain.ErrCashPositionSnapshotNotFound) {
		t.Fatalf("a calculated position must have no timer: %v", err)
	}
	tr04Publish(t, tenantID, snap)
	timer := tr04Timer(t, tenantID, snap.SnapshotID)
	oldest := snap.AccountBreakdown[1].AsOfTimestamp
	if timer.Status != domain.StaleTimerScheduled || timer.TimerVersion != 1 || timer.SourceBankAccountID != "acct-2" ||
		!tr04Same(timer.SourceAsOf, oldest) || !tr04Same(timer.DueAt, oldest.Add(domain.BankBalanceStalenessThreshold)) ||
		timer.PolicyVersion != domain.CashPositionStalePolicyVersion || timer.ThresholdSeconds != 86400 {
		t.Fatalf("timer %+v; want due at acct-2's as-of %s + 24h", timer, oldest)
	}

	empty := tr04Position(t, tenantID, uuid.NewString())
	tr04Publish(t, tenantID, empty)
	if _, err := testStore.GetCashPositionStaleTimer(context.Background(), tenantID, empty.SnapshotID); !errors.Is(err, domain.ErrCashPositionSnapshotNotFound) {
		t.Fatalf("a position with no balance has nothing that ages: %v", err)
	}
}

// Due, it fires once: one became-stale (AGED, with the timer's fields, version 1.1.0, by the system actor), the
// timer FIRED; later sweeps send nothing more. Before it is due it does nothing.
func TestTR04_ATimerFiresOnceWhenDue(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	snap := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, snap)
	if res := tr04Sweep(t, testStore); res.Fired != 0 || tr04AgedEvents(t, snap.SnapshotID) != 0 {
		t.Fatalf("fired before due: %+v", res)
	}
	time.Sleep(2 * time.Second)
	if res := tr04Sweep(t, testStore); res.Fired != 1 {
		t.Fatalf("due: %+v, want one fired", res)
	}
	timer := tr04Timer(t, tenantID, snap.SnapshotID)
	if timer.Status != domain.StaleTimerFired || timer.FiredAt == nil || timer.FiredAt.Before(timer.DueAt) {
		t.Fatalf("timer after firing: %+v", timer)
	}
	var trigger, timerID, dueAt, policy, actor, schema, account string
	if err := testPool.QueryRow(context.Background(), `SELECT p->'data'->>'trigger', p->'data'->>'timer_id', p->'data'->>'due_at',
			p->'data'->>'policy_version', p->>'actor_id', p->>'dataschema', p->'data'->>'source_bank_account_id'
		FROM (SELECT convert_from(payload, 'UTF8')::jsonb p FROM eventing_outbox
		      WHERE aggregate_id = $1 AND event_type = 'com.zoikosuite.treasury.cash-position.became-stale') e`, snap.SnapshotID).
		Scan(&trigger, &timerID, &dueAt, &policy, &actor, &schema, &account); err != nil {
		t.Fatal(err)
	}
	if trigger != "AGED" || timerID != timer.TimerID || dueAt != timer.DueAt.UTC().Format(time.RFC3339Nano) ||
		policy != domain.CashPositionStalePolicyVersion || actor != domain.StaleTimerActor || !strings.HasSuffix(schema, ":1.1.0") || account != "acct-1" {
		t.Fatalf("event: trigger %s timer %s due %s policy %s actor %s schema %s account %s", trigger, timerID, dueAt, policy, actor, schema, account)
	}
	tr04Sweep(t, testStore)
	if n := tr04AgedEvents(t, snap.SnapshotID); n != 1 {
		t.Fatalf("a fired timer sent %d events, want 1", n)
	}
	// Notifying never changes what the position is: it is still PUBLISHED, read as STALE.
	read, err := testStore.GetCashPositionSnapshot(context.Background(), tenantID, snap.SnapshotID)
	if err != nil || read.Status != domain.CashPositionPublished || read.EffectiveStatus != "STALE" {
		t.Fatalf("position after the notice: %+v %v", read, err)
	}
}

// A position found stale at calculation says so (trigger CALCULATION) and cannot be published, so it gets no timer.
func TestTR04_StaleAtCalculationIsMarkedAndHasNoTimer(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	snap, err := testStore.CreateCashPositionSnapshot(ctx, domain.CalculateCashPositionParams{
		TenantID: tenantID, LegalEntityID: uuid.NewString(), ReportingCurrency: "USD", ActorPrincipalID: "analyst-1",
	}, domain.CashPositionCalculation{BankBalance: "100", AvailableCash: "100", AsOfTimestamp: time.Now().UTC(), HasStaleComponent: true,
		AccountBreakdown: []domain.CashPositionAccountLine{{BankAccountID: "acct-1", Balance: "100", AsOfTimestamp: time.Now().UTC().Add(-48 * time.Hour)}}})
	if err != nil {
		t.Fatal(err)
	}
	var trigger string
	if err := testPool.QueryRow(context.Background(), `SELECT convert_from(payload, 'UTF8')::jsonb->'data'->>'trigger' FROM eventing_outbox
		WHERE aggregate_id = $1 AND event_type = 'com.zoikosuite.treasury.cash-position.became-stale'`, snap.SnapshotID).Scan(&trigger); err != nil || trigger != "CALCULATION" {
		t.Fatalf("calculation-time became-stale trigger %q (%v)", trigger, err)
	}
	if _, err := testStore.GetCashPositionStaleTimer(ctx, tenantID, snap.SnapshotID); !errors.Is(err, domain.ErrCashPositionSnapshotNotFound) {
		t.Fatalf("an unpublished position has no timer: %v", err)
	}
}

// Superseding a position cancels its timer; a position no longer published when its timer comes due (here moved by a
// raw write that skipped the store) is cancelled by the sweep, never announced.
func TestTR04_ASupersededPositionIsNeverAnnounced(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	entity := uuid.NewString()
	snap := tr04Position(t, tenantID, entity, nearlyStale)
	tr04Publish(t, tenantID, snap)
	next := tr04Position(t, tenantID, entity, time.Hour)
	if _, err := testStore.SupersedeCashPositionSnapshot(ctx, domain.SupersedeCashPositionParams{TenantID: tenantID, SnapshotID: snap.SnapshotID, NewSnapshotID: next.SnapshotID}); err != nil {
		t.Fatal(err)
	}
	if timer := tr04Timer(t, tenantID, snap.SnapshotID); timer.Status != domain.StaleTimerCancelled || timer.CancelReason != domain.StaleTimerCancelSuperseded {
		t.Fatalf("timer of a superseded position: %+v", timer)
	}

	other := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, other)
	if _, err := testPool.Exec(context.Background(), `UPDATE cash_position_snapshots SET status = 'SUPERSEDED', superseded_by = $2 WHERE snapshot_id = $1`,
		other.SnapshotID, next.SnapshotID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	res := tr04Sweep(t, testStore)
	if res.Fired != 0 || res.Cancelled != 1 {
		t.Fatalf("sweep: %+v, want one cancelled", res)
	}
	if timer := tr04Timer(t, tenantID, other.SnapshotID); timer.Status != domain.StaleTimerCancelled || timer.CancelReason != domain.StaleTimerCancelNotPublished {
		t.Fatalf("timer: %+v", timer)
	}
	if tr04AgedEvents(t, snap.SnapshotID)+tr04AgedEvents(t, other.SnapshotID) != 0 {
		t.Fatal("a position no longer published was announced stale")
	}
}

// A timer scheduled under another policy version is recomputed under the current one (version + 1) before anything
// fires under the old rule.
func TestTR04_ATimerUnderAnOlderPolicyIsRecomputed(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	snap := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, snap)
	// As if scheduled under an earlier 48-hour rule.
	if _, err := testPool.Exec(context.Background(), `UPDATE cash_position_stale_timers
		SET policy_version = 'old-48h', threshold_seconds = 172800, due_at = source_as_of + interval '48 hours', timer_version = 2
		WHERE snapshot_id = $1`, snap.SnapshotID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	res := tr04Sweep(t, testStore)
	if res.Rearmed != 1 || res.Fired != 1 {
		t.Fatalf("sweep: %+v, want recomputed and then fired under the current rule", res)
	}
	timer := tr04Timer(t, tenantID, snap.SnapshotID)
	if timer.PolicyVersion != domain.CashPositionStalePolicyVersion || timer.TimerVersion != 3 || timer.ThresholdSeconds != 86400 ||
		!timer.DueAt.Equal(timer.SourceAsOf.Add(domain.BankBalanceStalenessThreshold)) || timer.Status != domain.StaleTimerFired {
		t.Fatalf("recomputed timer: %+v", timer)
	}
}

func tr04Constraint(err error) string {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code + " " + pg.ConstraintName
	}
	if err != nil {
		return err.Error()
	}
	return ""
}

// tr04Raw runs sql in a transaction under tenantID's context that is always rolled back.
func tr04Raw(t *testing.T, tenantID, sql string, args ...any) error {
	t.Helper()
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, sql, args...)
	return err
}

// The database holds the rules for any writer: no early firing, no firing for a position not published, no deleting,
// no changing the source, rescheduling only with a version bump, a timer only for its own snapshot, nothing after it
// fired.
func TestTR04_TheDatabaseHoldsTheTimerRules(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	snap := tr04Position(t, tenantID, uuid.NewString(), time.Hour)
	tr04Publish(t, tenantID, snap)
	timer := tr04Timer(t, tenantID, snap.SnapshotID)
	upd := `UPDATE cash_position_stale_timers SET %s WHERE timer_id = $1`
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"fired before due": {tr04Raw(t, tenantID, fmt.Sprintf(upd, "status = 'FIRED', fired_at = now()"), timer.TimerID), "23514 stale_timer_fires_when_due"},
		"due not from source": {tr04Raw(t, tenantID, fmt.Sprintf(upd, "due_at = due_at + interval '1 hour', timer_version = 2"), timer.TimerID),
			"23514 stale_timer_due_from_source"},
		"fired without time": {tr04Raw(t, tenantID, fmt.Sprintf(upd, "status = 'CANCELLED'"), timer.TimerID), "23514 stale_timer_shape"},
	} {
		if got := tr04Constraint(c.err); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	// A position calculated but not published has no timer yet: inserts are tried against it.
	other := tr04Position(t, tenantID, uuid.NewString(), time.Hour)
	ins := `INSERT INTO cash_position_stale_timers (tenant_id, legal_entity_id, snapshot_id, reporting_currency,
		source_bank_account_id, source_as_of, policy_version, threshold_seconds, due_at, timer_version)
		VALUES ($1, $2, $3, 'USD', 'acct-1', now(), 'p', 60, now() + interval '60 seconds', $4)`
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"deleted":                 {tr04Raw(t, tenantID, `DELETE FROM cash_position_stale_timers WHERE timer_id = $1`, timer.TimerID), "never deleted"},
		"source changed":          {tr04Raw(t, tenantID, fmt.Sprintf(upd, "source_bank_account_id = 'acct-9'"), timer.TimerID), "snapshot and source never change"},
		"rescheduled, no version": {tr04Raw(t, tenantID, fmt.Sprintf(upd, "policy_version = 'v9', threshold_seconds = 3600, due_at = source_as_of + interval '1 hour'"), timer.TimerID), "by raising its version by one"},
		"version, no reschedule":  {tr04Raw(t, tenantID, fmt.Sprintf(upd, "timer_version = 2"), timer.TimerID), "changes only when it is rescheduled"},
		"second timer":            {tr04Raw(t, tenantID, `INSERT INTO cash_position_stale_timers (tenant_id, legal_entity_id, snapshot_id, reporting_currency, source_bank_account_id, source_as_of, policy_version, threshold_seconds, due_at) SELECT tenant_id, legal_entity_id, snapshot_id, reporting_currency, 'x', source_as_of, policy_version, threshold_seconds, due_at FROM cash_position_stale_timers WHERE timer_id = $1`, timer.TimerID), "stale_timer_one_per_snapshot"},
		"another entity":          {tr04Raw(t, tenantID, ins, tenantID, uuid.NewString(), other.SnapshotID, 1), "its snapshot's tenant, entity and currency"},
		"another tenant":          {tr04Raw(t, tenantID, ins, uuid.NewString(), other.LegalEntityID, other.SnapshotID, 1), "its snapshot's tenant, entity and currency"},
		"starts past version 1":   {tr04Raw(t, tenantID, ins, tenantID, other.LegalEntityID, other.SnapshotID, 2), "starts SCHEDULED at version 1"},
	} {
		if c.err == nil || !strings.Contains(tr04Constraint(c.err)+" "+c.err.Error(), c.want) {
			t.Errorf("%s: %v, want an error naming %q", name, c.err, c.want)
		}
	}
	// Valid control for the inserts: the same row for its own snapshot, tenant and entity is accepted.
	if err := tr04Raw(t, tenantID, ins, tenantID, other.LegalEntityID, other.SnapshotID, 1); err != nil {
		t.Fatalf("a valid timer was refused: %v", err)
	}
	// Valid control: a cancellation with its reason is accepted.
	if err := tr04Raw(t, tenantID, fmt.Sprintf(upd, "status = 'CANCELLED', cancelled_at = now(), cancel_reason = 'SUPERSEDED'"), timer.TimerID); err != nil {
		t.Fatalf("a valid cancellation was refused: %v", err)
	}

	// Firing for a position that is not published, and changing a fired timer, are refused too.
	due := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, due)
	time.Sleep(2 * time.Second)
	dueTimer := tr04Timer(t, tenantID, due.SnapshotID)
	ctx := context.Background()
	tx, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE cash_position_snapshots SET status = 'SUPERSEDED', superseded_by = $2 WHERE snapshot_id = $1`, due.SnapshotID, snap.SnapshotID); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(ctx, `UPDATE cash_position_stale_timers SET status = 'FIRED', fired_at = now() WHERE timer_id = $1`, dueTimer.TimerID)
	_ = tx.Rollback(ctx)
	if got := tr04Constraint(err); got != "23514 stale_timer_fires_for_published" {
		t.Fatalf("firing for a superseded position: %s", got)
	}
	tr04Sweep(t, testStore)
	if err := tr04Raw(t, tenantID, fmt.Sprintf(upd, "status = 'CANCELLED', fired_at = NULL, cancelled_at = now(), cancel_reason = 'x'"), dueTimer.TimerID); err == nil {
		t.Fatal("a fired timer was changed")
	}
}

// Concurrent sweeps (two processes) fire a due timer once.
func TestTR04_ConcurrentSweepsFireOnce(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	var snaps []*domain.CashPositionSnapshot
	for i := 0; i < 5; i++ {
		s := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
		tr04Publish(t, tenantID, s)
		snaps = append(snaps, s)
	}
	time.Sleep(2 * time.Second)
	var wg sync.WaitGroup
	var mu sync.Mutex
	fired := 0
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := testStore.SweepCashPositionStaleTimers(context.Background(), 200)
			if err != nil {
				t.Errorf("sweep: %v", err)
			}
			mu.Lock()
			fired += res.Fired
			mu.Unlock()
		}()
	}
	wg.Wait()
	if fired != 5 {
		t.Fatalf("six concurrent sweeps fired %d, want 5", fired)
	}
	for _, s := range snaps {
		if n := tr04AgedEvents(t, s.SnapshotID); n != 1 {
			t.Fatalf("snapshot %s announced %d times", s.SnapshotID, n)
		}
	}
}

// As the application role (no superuser, no RLS bypass): the sweep finds due timers across tenants through its named
// scan policy and fires each under its own tenant; a tenant reads only its own timers.
func TestTR04_TheSweepWorksUnderRLSAsTheApplicationRole(t *testing.T) {
	cleanTables(t)
	ctx := context.Background()
	role := "tr04_app"
	for _, stmt := range []string{
		`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'tr04_app') THEN
			CREATE ROLE tr04_app LOGIN PASSWORD 'tr04' NOSUPERUSER NOBYPASSRLS; END IF; END $$`,
		`GRANT USAGE ON SCHEMA public TO tr04_app`,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO tr04_app`,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA public TO tr04_app`,
	} {
		if _, err := testPool.Exec(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	cfg := testPool.Config().Copy()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = role, "tr04"
	appPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer appPool.Close()
	app := store.New(appPool, zap.NewNop(), store.WithEventRegion("uk"))

	a, b := uuid.NewString(), uuid.NewString()
	sa := tr04Position(t, a, uuid.NewString(), nearlyStale)
	tr04Publish(t, a, sa)
	sb := tr04Position(t, b, uuid.NewString(), nearlyStale)
	tr04Publish(t, b, sb)
	time.Sleep(2 * time.Second)
	if overdue, err := app.OldestOverdueStaleTimer(ctx); err != nil || overdue <= 0 {
		t.Fatalf("overdue before the sweep: %s %v", overdue, err)
	}
	if res := tr04Sweep(t, app); res.Fired != 2 {
		t.Fatalf("the application role's sweep fired %d of 2", res.Fired)
	}
	if overdue, err := app.OldestOverdueStaleTimer(ctx); err != nil || overdue != 0 {
		t.Fatalf("overdue after the sweep: %s %v", overdue, err)
	}
	if _, err := app.GetCashPositionStaleTimer(ctx, a, sb.SnapshotID); !errors.Is(err, domain.ErrCashPositionSnapshotNotFound) {
		t.Fatalf("tenant a read tenant b's timer: %v", err)
	}
	if timer, err := app.GetCashPositionStaleTimer(ctx, b, sb.SnapshotID); err != nil || timer.Status != domain.StaleTimerFired {
		t.Fatalf("tenant b's own timer: %+v %v", timer, err)
	}
	// Outside a tenant and outside the sweep, the application role sees no timer at all.
	var n int
	if err := appPool.QueryRow(ctx, `SELECT count(*) FROM cash_position_stale_timers`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("an unscoped read saw %d timers (%v)", n, err)
	}
}

// Recovery: the timer and its event are one transaction. If the event cannot be written, the timer stays SCHEDULED
// and the sweep reports the error; once the outbox accepts it, the next sweep fires it, once.
func TestTR04_AFailedEventWriteLeavesTheTimerToFireLater(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	snap := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, snap)
	time.Sleep(2 * time.Second)
	ctx := context.Background()
	if _, err := testPool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION tr04_fail_outbox() RETURNS trigger AS $$
		BEGIN
			IF NEW.aggregate_id = '`+snap.SnapshotID+`' THEN RAISE EXCEPTION 'tr04: outbox unavailable'; END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER tr04_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION tr04_fail_outbox();`); err != nil {
		t.Fatal(err)
	}
	dropped := false
	drop := func() {
		if !dropped {
			if _, err := testPool.Exec(ctx, `DROP TRIGGER IF EXISTS tr04_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS tr04_fail_outbox();`); err != nil {
				t.Fatal(err)
			}
			dropped = true
		}
	}
	t.Cleanup(drop)
	if _, err := testStore.SweepCashPositionStaleTimers(ctx, 200); err == nil {
		t.Fatal("a sweep whose event write failed reported success")
	}
	if timer := tr04Timer(t, tenantID, snap.SnapshotID); timer.Status != domain.StaleTimerScheduled {
		t.Fatalf("timer after a failed write: %+v", timer)
	}
	drop()
	if res := tr04Sweep(t, testStore); res.Fired != 1 || tr04AgedEvents(t, snap.SnapshotID) != 1 {
		t.Fatalf("recovery: %+v, events %d", res, tr04AgedEvents(t, snap.SnapshotID))
	}
}

// Migration 000029: up backfills a timer for every position already published (from its oldest balance); down is
// refused once a timer has fired. Inside rolled-back transactions.
func TestTR04_Migration000029BackfillsAndGuardsItsDown(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	snap := tr04Position(t, tenantID, uuid.NewString(), 3*time.Hour, time.Hour)
	tr04Publish(t, tenantID, snap)
	calculated := tr04Position(t, tenantID, uuid.NewString(), time.Hour)
	up, err := os.ReadFile("../../deployments/migrations/000029_cash_position_stale_timers.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	down, err := os.ReadFile("../../deployments/migrations/000029_cash_position_stale_timers.down.sql")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	inTx := func(fn func(tx pgx.Tx)) {
		tx, err := testPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		fn(tx)
	}
	inTx(func(tx pgx.Tx) {
		if _, err := tx.Exec(ctx, string(down)); err != nil {
			t.Fatalf("down with nothing fired: %v", err)
		}
		if _, err := tx.Exec(ctx, string(up)); err != nil {
			t.Fatalf("up: %v", err)
		}
		var account string
		var asOf, due time.Time
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM cash_position_stale_timers WHERE snapshot_id = $1`, calculated.SnapshotID).Scan(&n); err != nil || n != 0 {
			t.Fatalf("a calculated position was backfilled: %d %v", n, err)
		}
		if err := tx.QueryRow(ctx, `SELECT source_bank_account_id, source_as_of, due_at FROM cash_position_stale_timers WHERE snapshot_id = $1`,
			snap.SnapshotID).Scan(&account, &asOf, &due); err != nil {
			t.Fatal(err)
		}
		oldest := snap.AccountBreakdown[0].AsOfTimestamp
		if account != "acct-1" || !tr04Same(asOf, oldest) || !tr04Same(due, oldest.Add(domain.BankBalanceStalenessThreshold)) {
			t.Fatalf("backfilled timer: %s %s %s; want acct-1 %s", account, asOf, due, oldest)
		}
	})

	fired := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, fired)
	time.Sleep(2 * time.Second)
	tr04Sweep(t, testStore)
	inTx(func(tx pgx.Tx) {
		_, err := tx.Exec(ctx, string(down))
		if err == nil || !strings.Contains(err.Error(), "000029 down refused") {
			t.Fatalf("down after a timer fired: %v", err)
		}
	})
}

// tr04Events counts every became-stale event the timer sent for a snapshot, and how many carry correlation.
func tr04EventsWith(t *testing.T, snapshotID, correlation string) (all, correlated int) {
	t.Helper()
	if err := testPool.QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE convert_from(payload, 'UTF8') LIKE '%' || $2 || '%')
		FROM eventing_outbox WHERE aggregate_id = $1 AND event_type = 'com.zoikosuite.treasury.cash-position.became-stale'
		  AND convert_from(payload, 'UTF8')::jsonb->'data'->>'trigger' = 'AGED'`, snapshotID, `"`+correlation+`"`).Scan(&all, &correlated); err != nil {
		t.Fatal(err)
	}
	return all, correlated
}

// The fence, deterministically: a sweep that read a timer which has since fired, or been rescheduled, does nothing
// with it: no second event and no error. Concurrent sweeps reach this only when they happen to interleave.
func TestTR04_TheFenceIgnoresAReadThatIsNoLongerCurrent(t *testing.T) {
	cleanTables(t)
	ctx := context.Background()
	tenantID := uuid.NewString()
	// Published fresh (a stale position cannot be published), stale two seconds later.
	fired := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, fired)
	moved := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, moved)
	early := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
	tr04Publish(t, tenantID, early)
	time.Sleep(2 * time.Second)

	// Already fired.
	ft := tr04Timer(t, tenantID, fired.SnapshotID)
	if out, err := testStore.FireStaleTimerForTest(ctx, tenantID, ft.TimerID, 1); err != nil || out != domain.StaleTimerFired {
		t.Fatalf("first fire: %q %v", out, err)
	}
	if out, err := testStore.FireStaleTimerForTest(ctx, tenantID, ft.TimerID, 1); err != nil || out != "" {
		t.Fatalf("a stale read of a fired timer: %q %v, want nothing done", out, err)
	}
	if all, correlated := tr04EventsWith(t, fired.SnapshotID, "stale-timer:"+ft.TimerID); all != 1 || correlated != 1 {
		t.Fatalf("events %d (correlated %d), want one, correlated to its timer", all, correlated)
	}

	// Rescheduled after the read (same policy, version 2): the version-1 read does nothing; a version-2 read fires.
	mt := tr04Timer(t, tenantID, moved.SnapshotID)
	if _, err := testPool.Exec(ctx, `UPDATE cash_position_stale_timers SET threshold_seconds = 86399,
		due_at = source_as_of + interval '86399 seconds', timer_version = 2 WHERE timer_id = $1`, mt.TimerID); err != nil {
		t.Fatal(err)
	}
	if out, err := testStore.FireStaleTimerForTest(ctx, tenantID, mt.TimerID, 1); err != nil || out != "" {
		t.Fatalf("a read from before the reschedule: %q %v, want nothing done", out, err)
	}
	if all, _ := tr04EventsWith(t, moved.SnapshotID, ""); all != 0 || tr04Timer(t, tenantID, moved.SnapshotID).Status != domain.StaleTimerScheduled {
		t.Fatalf("an obsolete read fired: %d events", all)
	}
	if out, err := testStore.FireStaleTimerForTest(ctx, tenantID, mt.TimerID, 2); err != nil || out != domain.StaleTimerFired {
		t.Fatalf("the current read: %q %v", out, err)
	}

	// Not yet due by its own schedule, although the position is already stale: not fired early, no error.
	et := tr04Timer(t, tenantID, early.SnapshotID)
	if _, err := testPool.Exec(ctx, `UPDATE cash_position_stale_timers SET threshold_seconds = 172800,
		due_at = source_as_of + interval '172800 seconds', timer_version = 2 WHERE timer_id = $1`, et.TimerID); err != nil {
		t.Fatal(err)
	}
	if out, err := testStore.FireStaleTimerForTest(ctx, tenantID, et.TimerID, 2); err != nil || out != "" {
		t.Fatalf("a timer not yet due: %q %v, want nothing done", out, err)
	}
}

// A timer that says a position is stale when the position's own balances say it is not (written by hand, or by a
// defect) is not announced: the notice repeats the rule, it does not trust the schedule alone.
func TestTR04_ATimerThatDisagreesWithItsPositionDoesNotFire(t *testing.T) {
	cleanTables(t)
	tenantID := uuid.NewString()
	snap := tr04Position(t, tenantID, uuid.NewString(), time.Hour)
	tr04Publish(t, tenantID, snap)
	// Claim the source balance was observed 25 hours ago; the position's balance is an hour old.
	if _, err := testPool.Exec(context.Background(), `UPDATE cash_position_stale_timers SET threshold_seconds = 3600,
		due_at = source_as_of + interval '3600 seconds', timer_version = 2 WHERE snapshot_id = $1`, snap.SnapshotID); err != nil {
		t.Fatal(err)
	}
	if res := tr04Sweep(t, testStore); res.Fired != 0 {
		t.Fatalf("sweep: %+v", res)
	}
	if n := tr04AgedEvents(t, snap.SnapshotID); n != 0 || tr04Timer(t, tenantID, snap.SnapshotID).Status != domain.StaleTimerScheduled {
		t.Fatalf("a fresh position was announced stale: %d events", n)
	}
}

// When there are more timers under an old policy than one pass recomputes, the rest wait: nothing fires under the
// old policy, and the next pass recomputes and fires them under the current one.
func TestTR04_NothingFiresUnderAnOldPolicyWhenTheRecomputeIsShort(t *testing.T) {
	cleanTables(t)
	ctx := context.Background()
	tenantID := uuid.NewString()
	var snaps []*domain.CashPositionSnapshot
	for i := 0; i < 2; i++ {
		s := tr04Position(t, tenantID, uuid.NewString(), nearlyStale)
		tr04Publish(t, tenantID, s)
		snaps = append(snaps, s)
	}
	time.Sleep(2 * time.Second)
	if _, err := testPool.Exec(ctx, `UPDATE cash_position_stale_timers SET policy_version = 'old-1h', threshold_seconds = 3600,
		due_at = source_as_of + interval '3600 seconds', timer_version = 2 WHERE tenant_id = $1`, tenantID); err != nil {
		t.Fatal(err)
	}
	res, err := testStore.SweepCashPositionStaleTimers(ctx, 1)
	if err != nil || res.Rearmed != 1 || res.Fired != 1 {
		t.Fatalf("short pass: %+v %v, want one recomputed and fired", res, err)
	}
	var oldPolicyEvents int
	if err := testPool.QueryRow(ctx, `SELECT count(*) FROM eventing_outbox WHERE event_type = 'com.zoikosuite.treasury.cash-position.became-stale'
		AND convert_from(payload, 'UTF8')::jsonb->'data'->>'tenant_id' = $2
		AND convert_from(payload, 'UTF8')::jsonb->'data'->>'policy_version' IS DISTINCT FROM $1`, domain.CashPositionStalePolicyVersion, tenantID).Scan(&oldPolicyEvents); err != nil {
		t.Fatal(err)
	}
	if oldPolicyEvents != 0 {
		t.Fatalf("%d events under an old policy", oldPolicyEvents)
	}
	res = tr04Sweep(t, testStore)
	if res.Rearmed != 1 || res.Fired != 1 {
		t.Fatalf("next pass: %+v", res)
	}
	for _, s := range snaps {
		if n := tr04AgedEvents(t, s.SnapshotID); n != 1 {
			t.Fatalf("position %s: %d events", s.SnapshotID, n)
		}
	}
}
