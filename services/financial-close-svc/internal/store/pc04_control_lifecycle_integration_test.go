//go:build integration

// Tracker PC-04 (SPEC_DEVIATIONS A1, B40; ZS-SVC-B-001 §9 ACC-06 "Exception/Passed → Reperformed → Certified or Failed",
// commands StartControlRun and ReperformControl, events AccountingControlRunStarted and ControlReperformed): a control whose
// latest run broke is not run again on its own; the break is resolved and the control reperformed, the reperformance
// replaces the broken run as the one certified, and every run and reperformance is published once, in its transaction.
package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/handler"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

const (
	pc04Started     = "com.zoikosuite.accounting.control-run.started"
	pc04Reperformed = "com.zoikosuite.accounting.control-run.reperformed"
	pc04Exception   = "com.zoikosuite.accounting.period.subledger-control-exception"
)

// pc04Run is one measurement of the AR control of entity for 2026-10. diff 0 is MATCHED; cents are kept exact.
func pc04Run(entity, book string, diff float64, by string) *domain.SubledgerControlRun {
	status := "MATCHED"
	if diff > 0.01 || diff < -0.01 {
		status = "EXCEPTION"
	}
	subledger := "AR"
	if book != "" {
		subledger = "ASSETS"
	}
	return &domain.SubledgerControlRun{
		ControlRunID: uuid.NewString(), LegalEntityID: entity, FiscalPeriod: "2026-10", Subledger: subledger, BookID: book,
		ControlAccountCode: "1200-AR-CONTROL", SubledgerTotalAmount: 1000.25 + diff, GLControlBalanceAmount: 1000.25,
		DifferenceAmount: diff, Status: status, RunAt: time.Now().UTC(), RunByPrincipalID: by,
	}
}

func pc04Start(ctx context.Context, s *store.PgStore, run *domain.SubledgerControlRun) error {
	_, err := s.CreateControlRunClaimed(ctx, run, "corr-pc04", run.RunByPrincipalID, uuid.NewString(), testRequestHash)
	return err
}

func pc04MustStart(t *testing.T, ctx context.Context, s *store.PgStore, run *domain.SubledgerControlRun) *domain.SubledgerControlRun {
	t.Helper()
	if err := pc04Start(ctx, s, run); err != nil {
		t.Fatalf("start %s: %v", run.Status, err)
	}
	return run
}

func pc04Resolve(t *testing.T, ctx context.Context, s *store.PgStore, run *domain.SubledgerControlRun, by string) {
	t.Helper()
	exc, err := s.GetControlExceptionByRun(ctx, run.ControlRunID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordResolution(ctx, exc.ControlExceptionID, "timing difference cleared by credit note CN-7", by, "corr-pc04"); err != nil {
		t.Fatal(err)
	}
}

func pc04Reperform(ctx context.Context, s *store.PgStore, prior *domain.SubledgerControlRun, next *domain.SubledgerControlRun, key string) (bool, error) {
	return s.ReperformControlRunClaimed(ctx, prior.ControlRunID, next, "corr-pc04", next.RunByPrincipalID, key, pc04Hash(prior.ControlRunID))
}

// pc04Hash stands in for the handler's fingerprint, which folds in the prior run.
func pc04Hash(priorID string) string {
	sum := sha256.Sum256([]byte(priorID))
	return hex.EncodeToString(sum[:])
}

func pc04Runs(t *testing.T, pool *pgxpool.Pool, tenantID, entity string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM subledger_control_runs WHERE tenant_id = $1 AND legal_entity_id = $2`,
		tenantID, entity).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func pc04Count(t *testing.T, pool *pgxpool.Pool, tenantID, aggregateID, eventType string) int {
	t.Helper()
	return len(pc03dEvents(t, pool, tenantID, aggregateID, eventType))
}

// Every run publishes started, once, with its control and who ran it; a MATCHED run publishes nothing else.
func TestPC04_EveryRunIsPublishedAsStarted(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	run := pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1"))
	env, data := pc03dOne(t, pool, tenantID, run.ControlRunID, pc04Started)
	for k, want := range map[string]any{"control_run_id": run.ControlRunID, "legal_entity_id": entity, "fiscal_period": "2026-10",
		"subledger": "AR", "book_id": "", "control_account_code": "1200-AR-CONTROL", "reperformance_of_run_id": "", "run_by_principal_id": "preparer-1"} {
		if data[k] != want {
			t.Errorf("started.%s = %v, want %v", k, data[k], want)
		}
	}
	if env["correlation_id"] != "corr-pc04" {
		t.Errorf("correlation_id = %v", env["correlation_id"])
	}
	if pc04Count(t, pool, tenantID, run.ControlRunID, pc04Reperformed)+pc04Count(t, pool, tenantID, run.ControlRunID, pc04Exception) != 0 {
		t.Fatal("a MATCHED run started on its own publishes only started")
	}
	// A MATCHED latest run does not block another start (on-demand re-runs of a passing control stay possible).
	pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1"))
}

// The A1 finding this row closes: a break cannot be cleared by running the control again. It is resolved, then reperformed;
// the reperformance is what is certified, by someone who neither ran it nor resolved the break it replaces.
func TestPC04_ABreakIsResolvedAndReperformedNotRunAgain(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	broke := pc04MustStart(t, ctx, s, pc04Run(entity, "", 150.75, "preparer-1"))
	_, exc := pc03dOne(t, pool, tenantID, broke.ControlRunID, pc04Exception)
	if exc["difference_amount"] != 150.75 {
		t.Fatalf("exception amount %v, want 150.75 exactly", exc["difference_amount"])
	}

	if err := pc04Start(ctx, s, pc04Run(entity, "", 0, "preparer-1")); !errors.Is(err, domain.ErrControlHasUnresolvedException) {
		t.Fatalf("a run over an unresolved break: %v, want ErrControlHasUnresolvedException", err)
	}
	if _, err := pc04Reperform(ctx, s, broke, pc04Run(entity, "", 0, "preparer-1"), uuid.NewString()); !errors.Is(err, domain.ErrControlHasUnresolvedException) {
		t.Fatalf("a reperformance before resolution: %v, want ErrControlHasUnresolvedException", err)
	}
	pc04Resolve(t, ctx, s, broke, "resolver-1")
	if err := pc04Start(ctx, s, pc04Run(entity, "", 0, "preparer-1")); !errors.Is(err, domain.ErrControlRequiresReperformance) {
		t.Fatalf("a run over a resolved break: %v, want ErrControlRequiresReperformance", err)
	}
	if n := pc04Runs(t, pool, tenantID, entity); n != 1 {
		t.Fatalf("refused starts recorded runs: %d, want 1", n)
	}

	again := pc04Run(entity, "", 0, "preparer-2")
	again.RunAt = broke.RunAt.Add(-time.Hour) // this instance's clock is behind: the reperformance must still be the latest run
	if replay, err := pc04Reperform(ctx, s, broke, again, uuid.NewString()); err != nil || replay {
		t.Fatalf("reperform: replay=%v err=%v", replay, err)
	}
	if again.ReperformanceOfRunID != broke.ControlRunID || !again.RunAt.After(broke.RunAt) {
		t.Fatalf("reperformance points at %q, run_at %v (prior %v)", again.ReperformanceOfRunID, again.RunAt, broke.RunAt)
	}
	latest, err := s.GetLatestControlRun(ctx, entity, "2026-10", "AR", "")
	if err != nil || latest.ControlRunID != again.ControlRunID || latest.ReperformanceOfRunID != broke.ControlRunID {
		t.Fatalf("latest %+v %v, want the reperformance", latest, err)
	}
	_, started := pc03dOne(t, pool, tenantID, again.ControlRunID, pc04Started)
	if started["reperformance_of_run_id"] != broke.ControlRunID {
		t.Fatalf("started.reperformance_of_run_id = %v", started["reperformance_of_run_id"])
	}
	_, rep := pc03dOne(t, pool, tenantID, again.ControlRunID, pc04Reperformed)
	for k, want := range map[string]any{"reperformance_of_run_id": broke.ControlRunID, "prior_status": "EXCEPTION", "status": "MATCHED",
		"difference_amount": 0.0, "subledger_total_amount": 1000.25, "reperformed_by_principal_id": "preparer-2", "control_account_code": "1200-AR-CONTROL"} {
		if rep[k] != want {
			t.Errorf("reperformed.%s = %v, want %v", k, rep[k], want)
		}
	}
	if pc04Count(t, pool, tenantID, again.ControlRunID, pc04Exception) != 0 {
		t.Fatal("a MATCHED reperformance raised an exception")
	}

	if _, err := s.CertifyControlRun(ctx, broke.ControlRunID, domain.ControlCertificationCertified, "", "certifier-1", "certifier-1", "c"); !errors.Is(err, domain.ErrControlAlreadyReperformed) {
		t.Fatalf("certify the replaced run: %v, want ErrControlAlreadyReperformed", err)
	}
	if _, err := s.CertifyControlRun(ctx, broke.ControlRunID, domain.ControlCertificationFailed, "", "certifier-1", "certifier-1", "c"); !errors.Is(err, domain.ErrControlAlreadyReperformed) {
		t.Fatalf("reject the replaced run: %v, want ErrControlAlreadyReperformed", err)
	}
	if _, err := pc04Reperform(ctx, s, broke, pc04Run(entity, "", 0, "preparer-2"), uuid.NewString()); !errors.Is(err, domain.ErrControlAlreadyReperformed) {
		t.Fatalf("reperform twice: %v, want ErrControlAlreadyReperformed", err)
	}
	if _, err := s.CertifyControlRun(ctx, again.ControlRunID, domain.ControlCertificationCertified, "", "resolver-1", "resolver-1", "c"); !errors.Is(err, domain.ErrControlSelfCertification) {
		t.Fatalf("the break's resolver certifies its reperformance: %v, want ErrControlSelfCertification", err)
	}
	if _, err := s.CertifyControlRun(ctx, again.ControlRunID, domain.ControlCertificationCertified, "", "preparer-2", "preparer-2", "c"); !errors.Is(err, domain.ErrControlSelfCertification) {
		t.Fatalf("the reperformer certifies: %v, want ErrControlSelfCertification", err)
	}
	// PC-05 D3: a totals-only run is a diagnostic (POPULATION_NOT_ASSERTED), so even an independent certifier is refused;
	// the maker-checker refusals above still come first.
	if _, err := s.CertifyControlRun(ctx, again.ControlRunID, domain.ControlCertificationCertified, "", "certifier-1", "certifier-1", "c"); !errors.Is(err, domain.ErrControlPopulationNotAsserted) {
		t.Fatalf("certify the reperformance: %v, want ErrControlPopulationNotAsserted", err)
	}
	if _, err := s.CertifyControlRun(ctx, again.ControlRunID, domain.ControlCertificationFailed, "totals only", "certifier-1", "certifier-1", "c"); err != nil {
		t.Fatalf("reject the reperformance: %v", err)
	}
	if _, err := pc04Reperform(ctx, s, again, pc04Run(entity, "", 0, "preparer-2"), uuid.NewString()); !errors.Is(err, domain.ErrControlAlreadyCertified) {
		t.Fatalf("reperform a decided run: %v, want ErrControlAlreadyCertified", err)
	}
	pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1")) // a passing, decided control may be run again
}

// A reperformance that still breaks is EXCEPTION again (its own workflow, its own exception event); the chain goes on, and
// the maker-checker reaches back through it: neither resolver may certify the final run.
func TestPC04_AChainOfReperformancesKeepsMakerChecker(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	first := pc04MustStart(t, ctx, s, pc04Run(entity, "", 10, "preparer-1"))
	pc04Resolve(t, ctx, s, first, "resolver-1")
	second := pc04Run(entity, "", 4.5, "preparer-1")
	if _, err := pc04Reperform(ctx, s, first, second, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	pc03dOne(t, pool, tenantID, second.ControlRunID, pc04Exception)
	_, rep := pc03dOne(t, pool, tenantID, second.ControlRunID, pc04Reperformed)
	if rep["prior_status"] != "EXCEPTION" || rep["status"] != "EXCEPTION" || rep["difference_amount"] != 4.5 {
		t.Fatalf("reperformed %v", rep)
	}
	if err := pc04Start(ctx, s, pc04Run(entity, "", 0, "preparer-1")); !errors.Is(err, domain.ErrControlHasUnresolvedException) {
		t.Fatalf("start over the reperformance's open break: %v", err)
	}
	pc04Resolve(t, ctx, s, second, "resolver-2")
	third := pc04Run(entity, "", 0, "preparer-1")
	if _, err := pc04Reperform(ctx, s, second, third, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"resolver-1", "resolver-2", "preparer-1"} {
		if _, err := s.CertifyControlRun(ctx, third.ControlRunID, domain.ControlCertificationCertified, "", who, who, "c"); !errors.Is(err, domain.ErrControlSelfCertification) {
			t.Fatalf("%s certifies the end of a chain they took part in: %v", who, err)
		}
	}
	if _, err := s.CertifyControlRun(ctx, third.ControlRunID, domain.ControlCertificationCertified, "", "certifier-1", "certifier-1", "c"); !errors.Is(err, domain.ErrControlPopulationNotAsserted) {
		t.Fatalf("an independent certifier certifies a totals-only run: %v, want ErrControlPopulationNotAsserted", err)
	}
}

// A rejection (FAILED) records that the control failed; it does not explain the break. So a rejected run whose break is
// unresolved still refuses a fresh run (otherwise reject-then-rerun would clear the break unresolved); once the break is
// resolved, a fresh run is a new attempt. A rejected run is terminal, so it is not reperformed.
func TestPC04_ARejectedBreakStillNeedsItsResolution(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	broke := pc04MustStart(t, ctx, s, pc04Run(entity, "", 61.2, "preparer-1"))
	if _, err := s.CertifyControlRun(ctx, broke.ControlRunID, domain.ControlCertificationFailed, "source cannot be reconstructed", "certifier-1", "certifier-1", "c"); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if err := pc04Start(ctx, s, pc04Run(entity, "", 0, "preparer-1")); !errors.Is(err, domain.ErrControlHasUnresolvedException) {
		t.Fatalf("a fresh run after rejecting an unresolved break: %v, want ErrControlHasUnresolvedException", err)
	}
	if _, err := pc04Reperform(ctx, s, broke, pc04Run(entity, "", 0, "preparer-1"), uuid.NewString()); !errors.Is(err, domain.ErrControlAlreadyCertified) {
		t.Fatalf("reperform a rejected run: %v, want ErrControlAlreadyCertified", err)
	}
	if n := pc04Runs(t, pool, tenantID, entity); n != 1 {
		t.Fatalf("refused requests recorded runs: %d", n)
	}
	pc04Resolve(t, ctx, s, broke, "resolver-1")
	pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1"))
}

// What may be reperformed: only the control's latest run, and only once, and only by measuring that same control.
func TestPC04_WhatCannotBeReperformed(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	older := pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1"))
	newer := pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1"))
	if _, err := pc04Reperform(ctx, s, older, pc04Run(entity, "", 0, "preparer-1"), uuid.NewString()); !errors.Is(err, domain.ErrControlRunNotLatest) {
		t.Fatalf("reperform a run that is not the latest: %v", err)
	}
	if _, err := s.ReperformControlRunClaimed(ctx, uuid.NewString(), pc04Run(entity, "", 0, "p"), "c", "p", uuid.NewString(), testRequestHash); !errors.Is(err, domain.ErrNoControlRunForScope) {
		t.Fatalf("reperform an unknown run: %v", err)
	}
	other := pc04Run(entity, "", 0, "preparer-1")
	other.FiscalPeriod = "2026-11"
	if _, err := pc04Reperform(ctx, s, newer, other, uuid.NewString()); err == nil {
		t.Fatal("a reperformance measuring another period was recorded")
	}
	moved := pc04Run(entity, "", 0, "preparer-1")
	moved.ControlAccountCode = "1201-AR-OTHER"
	if _, err := pc04Reperform(ctx, s, newer, moved, uuid.NewString()); err == nil {
		t.Fatal("a reperformance measuring another control account was recorded")
	}
	if n := pc04Runs(t, pool, tenantID, entity); n != 2 {
		t.Fatalf("refused reperformances recorded runs: %d, want 2", n)
	}
	// A passing run may be reperformed before it is certified (the spec's Passed → Reperformed).
	if _, err := pc04Reperform(ctx, s, newer, pc04Run(entity, "", 0, "preparer-1"), uuid.NewString()); err != nil {
		t.Fatalf("reperform the latest passing run: %v", err)
	}
}

// Scope: a break holds only its own control: another book, period, subledger or entity runs freely.
func TestPC04_ABreakBlocksOnlyItsOwnControl(t *testing.T) {
	_, s, ctx, _ := pc03aStore(t)
	entity := uuid.NewString()
	pc04MustStart(t, ctx, s, pc04Run(entity, "BOOK-IFRS", 99, "preparer-1"))
	if err := pc04Start(ctx, s, pc04Run(entity, "BOOK-IFRS", 0, "preparer-1")); !errors.Is(err, domain.ErrControlHasUnresolvedException) {
		t.Fatalf("same book: %v", err)
	}
	pc04MustStart(t, ctx, s, pc04Run(entity, "BOOK-TAX", 0, "preparer-1"))
	pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1")) // AR, not ASSETS
	nextPeriod := pc04Run(entity, "BOOK-IFRS", 0, "preparer-1")
	nextPeriod.FiscalPeriod = "2026-11"
	pc04MustStart(t, ctx, s, nextPeriod)
	pc04MustStart(t, ctx, s, pc04Run(uuid.NewString(), "BOOK-IFRS", 0, "preparer-1"))
}

// Idempotency: a retried reperformance returns the first, appends nothing and publishes nothing; the key cannot be reused
// for another run or another command.
func TestPC04_ARetriedReperformanceReplaysTheFirst(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	broke := pc04MustStart(t, ctx, s, pc04Run(entity, "", 20, "preparer-1"))
	pc04Resolve(t, ctx, s, broke, "resolver-1")
	key := uuid.NewString()
	first := pc04Run(entity, "", 0, "preparer-1")
	if replay, err := pc04Reperform(ctx, s, broke, first, key); err != nil || replay {
		t.Fatalf("first: %v %v", replay, err)
	}
	retry := pc04Run(entity, "", 0, "preparer-1")
	if replay, err := pc04Reperform(ctx, s, broke, retry, key); err != nil || !replay || retry.ControlRunID != first.ControlRunID {
		t.Fatalf("retry: replay=%v err=%v id=%s want %s", replay, err, retry.ControlRunID, first.ControlRunID)
	}
	got, err := s.ReplayControlReperformance(ctx, key, pc04Hash(broke.ControlRunID))
	if err != nil || got == nil || got.ControlRunID != first.ControlRunID {
		t.Fatalf("replay lookup: %+v %v", got, err)
	}
	if n := pc04Runs(t, pool, tenantID, entity); n != 2 {
		t.Fatalf("%d runs, want 2", n)
	}
	pc03dOne(t, pool, tenantID, first.ControlRunID, pc04Reperformed)
	pc03dOne(t, pool, tenantID, first.ControlRunID, pc04Started)

	if _, err := s.ReperformControlRunClaimed(ctx, first.ControlRunID, pc04Run(entity, "", 0, "p"), "c", "p", key, pc04Hash(first.ControlRunID)); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("same key, another run: %v", err)
	}
	if _, err := s.ReplayControlRun(ctx, key, pc04Hash(broke.ControlRunID)); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("a reperform key replayed as RunSubledgerControl: %v", err)
	}
	runKey := uuid.NewString()
	if _, err := s.CreateControlRunClaimed(ctx, pc04Run(entity, "", 0, "p"), "c", "p", runKey, testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReplayControlReperformance(ctx, runKey, testRequestHash); !errors.Is(err, domain.ErrIdempotencyKeyConflict) {
		t.Fatalf("a RunSubledgerControl key replayed as a reperformance: %v", err)
	}
}

// Concurrency: racing starts over one control record one break, not several; racing reperformances record one; the same
// reperformance sent eight times at once answers eight times with the one run.
func TestPC04_RacesRecordOneRun(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	race := func(n int, f func() error) (ok int, errs []error) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				err := f()
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					ok++
				} else {
					errs = append(errs, err)
				}
			}()
		}
		wg.Wait()
		return ok, errs
	}

	// Every insert of this tenant's runs is slowed down, so the eight starts all read "no run yet" before any of them has
	// inserted unless something makes them take turns: without the control's lock all eight would record a break.
	bg := context.Background()
	if _, err := pool.Exec(bg, `
		CREATE OR REPLACE FUNCTION pc04_slow_run() RETURNS trigger AS $$
		BEGIN
			IF NEW.tenant_id = '`+tenantID+`' THEN PERFORM pg_sleep(0.2); END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER pc04_slow_run BEFORE INSERT ON subledger_control_runs FOR EACH ROW EXECUTE FUNCTION pc04_slow_run();`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc04_slow_run ON subledger_control_runs; DROP FUNCTION IF EXISTS pc04_slow_run();`); err != nil {
			t.Fatal(err)
		}
	})

	entity := uuid.NewString()
	ok, errs := race(8, func() error { return pc04Start(ctx, s, pc04Run(entity, "", 5, "preparer-1")) })
	if ok != 1 || pc04Runs(t, pool, tenantID, entity) != 1 {
		t.Fatalf("8 breaking starts: %d recorded (%d rows), want 1", ok, pc04Runs(t, pool, tenantID, entity))
	}
	for _, err := range errs {
		if !errors.Is(err, domain.ErrControlHasUnresolvedException) {
			t.Fatalf("losing start: %v", err)
		}
	}
	broke, err := s.GetLatestControlRun(ctx, entity, "2026-10", "AR", "")
	if err != nil {
		t.Fatal(err)
	}
	pc04Resolve(t, ctx, s, broke, "resolver-1")
	ok, errs = race(8, func() error {
		_, err := pc04Reperform(ctx, s, broke, pc04Run(entity, "", 0, "preparer-1"), uuid.NewString())
		return err
	})
	if ok != 1 || pc04Runs(t, pool, tenantID, entity) != 2 {
		t.Fatalf("8 reperformances: %d recorded (%d rows), want 1", ok, pc04Runs(t, pool, tenantID, entity))
	}
	for _, err := range errs {
		if !errors.Is(err, domain.ErrControlAlreadyReperformed) {
			t.Fatalf("losing reperformance: %v", err)
		}
	}

	latest, err := s.GetLatestControlRun(ctx, entity, "2026-10", "AR", "")
	if err != nil {
		t.Fatal(err)
	}
	key := uuid.NewString()
	var mu sync.Mutex
	answered := map[string]int{}
	ok, errs = race(8, func() error {
		next := pc04Run(entity, "", 0, "preparer-1")
		_, err := pc04Reperform(ctx, s, latest, next, key)
		if err == nil {
			mu.Lock()
			answered[next.ControlRunID]++
			mu.Unlock()
		}
		return err
	})
	if ok != 8 || len(answered) != 1 || pc04Runs(t, pool, tenantID, entity) != 3 {
		t.Fatalf("one key x8: %d ok, answers %v, %d rows; errors %v", ok, answered, pc04Runs(t, pool, tenantID, entity), errs)
	}
	for id := range answered {
		pc03dOne(t, pool, tenantID, id, pc04Reperformed)
	}
}

// Tenant isolation: another tenant's break over the same entity ids does not block this tenant, its runs cannot be
// reperformed from here, and nothing is published under the wrong tenant.
func TestPC04_AnotherTenantsControlIsInvisible(t *testing.T) {
	pool, s, ctxA, tenantA := pc03aStore(t)
	tenantB := uuid.NewString()
	ctxB := svcmiddleware.WithCorrelationID(svcmiddleware.WithTenant(context.Background(), tenantB), "corr-pc04-b")
	entity := uuid.NewString()
	brokeB := pc04MustStart(t, ctxB, s, pc04Run(entity, "", 7, "preparer-b"))
	runA := pc04MustStart(t, ctxA, s, pc04Run(entity, "", 0, "preparer-a"))
	if _, err := pc04Reperform(ctxA, s, brokeB, pc04Run(entity, "", 0, "preparer-a"), uuid.NewString()); !errors.Is(err, domain.ErrNoControlRunForScope) {
		t.Fatalf("tenant A reperforms tenant B's run: %v", err)
	}
	if err := s.ControlReperformBlocker(ctxA, brokeB.ControlRunID); !errors.Is(err, domain.ErrNoControlRunForScope) {
		t.Fatalf("tenant A pre-checks tenant B's run: %v", err)
	}
	if pc04Count(t, pool, tenantB, runA.ControlRunID, pc04Started) != 0 || pc04Count(t, pool, tenantA, brokeB.ControlRunID, pc04Started) != 0 {
		t.Fatal("an event was published under the other tenant")
	}
	if err := s.ControlStartBlocker(ctxB, entity, "2026-10", "AR", ""); !errors.Is(err, domain.ErrControlHasUnresolvedException) {
		t.Fatalf("tenant B's own break: %v", err)
	}
	if err := s.ControlStartBlocker(ctxA, entity, "2026-10", "AR", ""); err != nil {
		t.Fatalf("tenant A is blocked by tenant B's break: %v", err)
	}
}

// Failure and recovery: if the reperformed event cannot be written, nothing is recorded (no run, no started event, no
// claim, the prior still reperformable); the same request succeeds once the outbox is back.
func TestPC04_AFailedReperformedEventRecordsNothing(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	broke := pc04MustStart(t, ctx, s, pc04Run(entity, "", 3, "preparer-1"))
	pc04Resolve(t, ctx, s, broke, "resolver-1")
	bg := context.Background()
	if _, err := pool.Exec(bg, `
		CREATE OR REPLACE FUNCTION pc04_fail_outbox() RETURNS trigger AS $$
		BEGIN
			IF NEW.event_type = '`+pc04Reperformed+`' AND NEW.tenant_id = '`+tenantID+`' THEN
				RAISE EXCEPTION 'pc04: outbox unavailable';
			END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER pc04_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION pc04_fail_outbox();`); err != nil {
		t.Fatal(err)
	}
	dropped := false
	drop := func() {
		if !dropped {
			if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc04_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS pc04_fail_outbox();`); err != nil {
				t.Fatal(err)
			}
			dropped = true
		}
	}
	t.Cleanup(drop)

	key := uuid.NewString()
	next := pc04Run(entity, "", 0, "preparer-1")
	if _, err := pc04Reperform(ctx, s, broke, next, key); err == nil {
		t.Fatal("want an error when the reperformed event cannot be written")
	}
	if n := pc04Runs(t, pool, tenantID, entity); n != 1 {
		t.Fatalf("%d runs after a failed reperformance, want 1", n)
	}
	if pc04Count(t, pool, tenantID, next.ControlRunID, pc04Started) != 0 {
		t.Fatal("the failed reperformance's started event survived")
	}
	if got, err := s.ReplayControlReperformance(ctx, key, pc04Hash(broke.ControlRunID)); err != nil || got != nil {
		t.Fatalf("the key was consumed: %+v %v", got, err)
	}

	drop()
	if replay, err := pc04Reperform(ctx, s, broke, next, key); err != nil || replay {
		t.Fatalf("recovery: replay=%v err=%v", replay, err)
	}
	pc03dOne(t, pool, tenantID, next.ControlRunID, pc04Reperformed)
}

// The database keeps the chain honest even against a direct write: the pointer is append-only, a run is reperformed at
// most once, and it can only point at a run that exists.
func TestPC04_TheDatabaseGuardsTheChain(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	a := pc04MustStart(t, ctx, s, pc04Run(entity, "", 0, "preparer-1"))
	b := pc04Run(entity, "", 0, "preparer-1")
	if _, err := pc04Reperform(ctx, s, a, b, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	if _, err := pool.Exec(bg, `UPDATE subledger_control_runs SET reperformance_of_run_id = NULL WHERE tenant_id = $1 AND control_run_id = $2`,
		tenantID, b.ControlRunID); pc04Code(err) != "P0001" {
		t.Fatalf("the reperformance pointer was rewritten: %v", err)
	}
	insert := func(of string) error {
		_, err := pool.Exec(bg, `
			INSERT INTO subledger_control_runs (control_run_id, tenant_id, legal_entity_id, fiscal_period, subledger, control_account_code,
				subledger_total_amount, gl_control_balance_amount, difference_amount, status, run_at, run_by_principal_id, reperformance_of_run_id)
			VALUES ($1, $2, $3, '2026-10', 'AR', 'X', 0, 0, 0, 'MATCHED', now(), 'p', $4)`, uuid.NewString(), tenantID, entity, of)
		return err
	}
	if err := insert(a.ControlRunID); pc04Code(err) != "23505" {
		t.Fatalf("a run was reperformed twice: %v", err)
	}
	if err := insert(uuid.NewString()); pc04Code(err) != "23503" {
		t.Fatalf("a reperformance of a run that does not exist was recorded: %v", err)
	}
}

func pc04Code(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// pc04Clients answers the AR measurement; every other upstream call panics (nil embedded interface), so the test proves
// which services a request reached.
type pc04Clients struct {
	handler.Clients
	mu       sync.Mutex
	ar       float64
	gl       float64
	mappings int
	ledger   int
}

func (c *pc04Clients) GetControlAccountCode(context.Context, string, string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mappings++
	return "1200-AR-CONTROL", nil
}

func (c *pc04Clients) GetARSubledgerTotal(context.Context, string, string) (float64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ar, nil
}

func (c *pc04Clients) CompileTrialBalance(context.Context, string, string, string, string) (map[string]float64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ledger++
	return map[string]float64{"1200-AR-CONTROL": c.gl}, nil
}

// End to end over HTTP against the real store: break, refused re-run (no ledger call), resolution, reperformance, events
// carrying the caller's correlation id, and a retried reperformance answered from the claim.
func TestPC04_TheLifecycleOverHTTP(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	cl := &pc04Clients{ar: 1100.10, gl: 1000.10}
	rt := chi.NewRouter()
	rt.Use(svcmiddleware.TenantContext())
	handler.RegisterRoutes(rt, handler.New(s, governanceAuthZ{}, cl, []byte("test-signing-key"), zap.NewNop()))
	post := func(path, key, principal string, body any) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Tenant-Id", tenantID)
		req.Header.Set("X-Principal-Id", principal)
		req.Header.Set("X-Correlation-ID", "corr-http-"+key)
		req.Header.Set("Idempotency-Key", key)
		rr := httptest.NewRecorder()
		rt.ServeHTTP(rr, req)
		out := map[string]any{}
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}
	entity := uuid.NewString()
	start := domain.RunSubledgerControlRequest{LegalEntityID: entity, FiscalPeriod: "2026-10", Subledger: "AR", ControlAccountMappingKey: "AR_CONTROL", Source: domain.ControlSourceTotalsDiagnostic}

	code, broke := post("/v1/subledger-control/runs/", "k-1", "preparer-1", start)
	if code != http.StatusCreated || broke["status"] != "EXCEPTION" {
		t.Fatalf("first run: %d %v", code, broke)
	}
	brokeID := broke["control_run_id"].(string)
	ledgerCalls := cl.ledger
	if code, body := post("/v1/subledger-control/runs/", "k-2", "preparer-1", start); code != http.StatusUnprocessableEntity || body["error_code"] != "control_has_unresolved_exception" {
		t.Fatalf("re-run over the break: %d %v", code, body)
	}
	if cl.ledger != ledgerCalls {
		t.Fatal("a refused run compiled a trial balance")
	}
	exc, err := s.GetControlExceptionByRun(ctx, brokeID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordResolution(ctx, exc.ControlExceptionID, "late credit note posted", "resolver-1", "c"); err != nil {
		t.Fatal(err)
	}
	cl.mu.Lock()
	cl.ar, cl.mappings = 1000.10, 0
	cl.mu.Unlock()
	code, again := post("/v1/subledger-control/runs/"+brokeID+"/reperform", "k-3", "preparer-2", nil)
	if code != http.StatusCreated || again["status"] != "MATCHED" || again["reperformance_of_run_id"] != brokeID {
		t.Fatalf("reperform: %d %v", code, again)
	}
	if cl.mappings != 0 {
		t.Fatal("the reperformance resolved the control account again instead of measuring the prior run's")
	}
	againID := again["control_run_id"].(string)
	env, _ := pc03dOne(t, pool, tenantID, againID, pc04Reperformed)
	if env["correlation_id"] != "corr-http-k-3" {
		t.Fatalf("reperformed correlation_id = %v", env["correlation_id"])
	}
	if code, replay := post("/v1/subledger-control/runs/"+brokeID+"/reperform", "k-3", "preparer-2", nil); code != http.StatusOK || replay["control_run_id"] != againID {
		t.Fatalf("retry: %d %v", code, replay)
	}
	if code, body := post("/v1/subledger-control/runs/"+brokeID+"/certify", "k-4", "certifier-1", domain.CertifyControlRequest{}); code != http.StatusConflict || body["error_code"] != "control_already_reperformed" {
		t.Fatalf("certify the replaced run: %d %v", code, body)
	}
	if code, body := post("/v1/subledger-control/runs/"+againID+"/certify", "k-5", "certifier-1", domain.CertifyControlRequest{}); code != http.StatusConflict || body["error_code"] != "population_not_asserted" {
		t.Fatalf("certify a totals-only reperformance: %d %v, want 409 population_not_asserted", code, body)
	}
}
