//go:build integration

// Tracker PC-03e, ACC-10 (SPEC_DEVIATIONS A12/B36, "Events produced: RevaluationCalculated; RevaluationApproved;
// RevaluationPosted; RevaluationReversed"): each fact is written to the outbox in the transaction that makes it true,
// once, with every amount and rate as exact NUMERIC text and the net gain the journal books.
package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/financial-close-svc/internal/domain"
	"zoiko.io/financial-close-svc/internal/store"
)

const (
	pc03eCalculated = "com.zoikosuite.accounting.fx-revaluation-run.calculated"
	pc03eApproved   = "com.zoikosuite.accounting.fx-revaluation-run.approved"
	pc03ePosted     = "com.zoikosuite.accounting.fx-revaluation-run.posted"
	pc03eReversed   = "com.zoikosuite.accounting.fx-revaluation-run.reversed"
)

// pc03eRun is a run with an asset gaining 120.50 and a liability growing by 20.25 (a loss): net gain 100.25.
func pc03eRun() *domain.FXRevaluationRun {
	id := uuid.NewString()
	return &domain.FXRevaluationRun{
		CurrencyCode: storeTestCurrency, RunID: id, LegalEntityID: "le-1", FiscalPeriod: "2026-01", FXGainLossAccountCode: "7900-FX",
		Status: domain.FXRevaluationStatusReview, CreatedAt: time.Now().UTC(), CreatedByPrincipalID: "preparer-1",
		Items: []domain.FXRevaluationItem{
			{ItemID: uuid.NewString(), AccountCode: "1200-AR-EUR", AccountType: domain.AccountTypeAsset, CurrencyCode: "EUR",
				ForeignAmount: 1000, BookAmount: 1050, ClosingRate: 1.1705, RevaluedAmount: 1170.50, AdjustmentAmount: 120.50},
			{ItemID: uuid.NewString(), AccountCode: "2100-AP-EUR", AccountType: domain.AccountTypeLiability, CurrencyCode: "EUR",
				ForeignAmount: 500, BookAmount: 565, ClosingRate: 1.1705, RevaluedAmount: 585.25, AdjustmentAmount: 20.25},
		},
	}
}

func pc03eReversal(prior *domain.FXRevaluationRun, by string) *domain.FXRevaluationRun {
	priorID := prior.RunID
	rev := pc03eRun()
	rev.ReversalOfRunID, rev.CreatedByPrincipalID = &priorID, by
	for i := range rev.Items {
		rev.Items[i].AdjustmentAmount = -prior.Items[i].AdjustmentAmount
	}
	return rev
}

func pc03ePostedRun(t *testing.T, s *store.PgStore, ctx context.Context) *domain.FXRevaluationRun {
	t.Helper()
	run := pc03eRun()
	if _, err := s.CreateFXRevaluationRun(ctx, run, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveFXRevaluationRun(ctx, run, "approver-1", uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkFXRevaluationPosted(ctx, run.RunID, "le-1", "journal-"+run.RunID[:8], "poster-1", time.Now().UTC(), "corr-post"); err != nil {
		t.Fatal(err)
	}
	return run
}

func TestPC03e_RevaluationLifecycleEmitsEachFactOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	run := pc03eRun()
	key := uuid.NewString()
	if _, err := s.CreateFXRevaluationRun(ctx, run, key, testRequestHash); err != nil {
		t.Fatal(err)
	}
	if replay, err := s.CreateFXRevaluationRun(ctx, pc03eRun(), key, testRequestHash); err != nil || !replay {
		t.Fatalf("start replay: %v %v", replay, err)
	}
	env, data := pc03dOne(t, pool, tenantID, run.RunID, pc03eCalculated)
	items, _ := data["items"].([]any)
	if env["correlation_id"] != "corr-pc03a" || env["actor_id"] != "preparer-1" || env["legal_entity_id"] != "le-1" ||
		data["net_gain"] != "100.25" || data["reversal_of_run_id"] != "" || data["status"] != domain.FXRevaluationStatusReview || len(items) != 2 {
		t.Fatalf("calculated: %v %v", env, data)
	}
	asset := items[0].(map[string]any)
	if asset["closing_rate"] != "1.170500" || asset["adjustment_amount"] != "120.50" || asset["book_amount"] != "1050.00" {
		t.Fatalf("calculated item: %v", asset)
	}

	approveKey := uuid.NewString()
	if _, err := s.ApproveFXRevaluationRun(ctx, run, "approver-1", approveKey, testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if replay, err := s.ApproveFXRevaluationRun(ctx, &domain.FXRevaluationRun{RunID: run.RunID}, "approver-1", approveKey, testRequestHash, time.Now().UTC()); err != nil || !replay {
		t.Fatalf("approve replay: %v %v", replay, err)
	}
	// A second approval under a new key finds the run past REVIEW and publishes nothing.
	if _, err := s.ApproveFXRevaluationRun(ctx, &domain.FXRevaluationRun{RunID: run.RunID}, "approver-2", uuid.NewString(), testRequestHash, time.Now().UTC()); !errors.Is(err, domain.ErrInvalidFXRevaluationTransition) {
		t.Fatalf("second approval: %v", err)
	}
	env, data = pc03dOne(t, pool, tenantID, run.RunID, pc03eApproved)
	if env["actor_id"] != "approver-1" || data["approved_by_principal_id"] != "approver-1" || data["net_gain"] != "100.25" {
		t.Fatalf("approved: %v %v", env, data)
	}

	if err := s.MarkFXRevaluationPosted(ctx, run.RunID, "le-1", "journal-1", "poster-1", time.Now().UTC(), "corr-post"); err != nil {
		t.Fatal(err)
	}
	pc03dOne(t, pool, tenantID, run.RunID, pc03ePosted)
	// Posting an ordinary (non-reversal) run reverses nothing.
	if n := len(pc03dEvents(t, pool, tenantID, run.RunID, pc03eReversed)); n != 0 {
		t.Fatalf("an ordinary post published %d reversed events", n)
	}
}

func TestPC03e_AReversalIsReversedWhenItPostsNotBefore(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	prior := pc03ePostedRun(t, s, ctx)

	rev := pc03eReversal(prior, "preparer-2")
	if replay, err := s.CreateFXReversalRun(ctx, rev); err != nil || replay {
		t.Fatalf("reversal: %v %v", replay, err)
	}
	// Asking to reverse the same run again returns that reversal: still one calculated event for it.
	if replay, err := s.CreateFXReversalRun(ctx, pc03eReversal(prior, "preparer-2")); err != nil || !replay {
		t.Fatalf("second reversal: %v %v", replay, err)
	}
	_, data := pc03dOne(t, pool, tenantID, rev.RunID, pc03eCalculated)
	if data["reversal_of_run_id"] != prior.RunID || data["net_gain"] != "-100.25" {
		t.Fatalf("reversal calculated: %v", data)
	}
	if _, err := s.ApproveFXRevaluationRun(ctx, rev, "approver-1", uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if n := len(pc03dEvents(t, pool, tenantID, prior.RunID, pc03eReversed)); n != 0 {
		t.Fatalf("reversed before the reversal posted: %d events", n)
	}

	if err := s.MarkFXRevaluationPosted(ctx, rev.RunID, "le-1", "journal-rev", "poster-2", time.Now().UTC(), "corr-rev"); err != nil {
		t.Fatal(err)
	}
	// Posting it again is refused (the run is POSTED) and publishes nothing more.
	if err := s.MarkFXRevaluationPosted(ctx, rev.RunID, "le-1", "journal-rev", "poster-2", time.Now().UTC(), "corr-rev"); !errors.Is(err, domain.ErrInvalidFXRevaluationTransition) {
		t.Fatalf("second post: %v", err)
	}
	env, data := pc03dOne(t, pool, tenantID, prior.RunID, pc03eReversed)
	if env["actor_id"] != "poster-2" || env["correlation_id"] != "corr-rev" || data["reversal_run_id"] != rev.RunID ||
		data["reversing_journal_id"] != "journal-rev" || data["reversal_net_gain"] != "-100.25" || data["run_id"] != prior.RunID {
		t.Fatalf("reversed: %v %v", env, data)
	}
	var leaked int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id IN ($1, $2) AND tenant_id <> $3`,
		prior.RunID, rev.RunID, tenantID).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("events under another tenant: %d %v", leaked, err)
	}
}

// Concurrency: eight requests reversing one posted run at once create one reversal and publish one calculated event;
// eight racing posts of it publish one reversed event.
func TestPC03e_RacingReversalsPublishOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	prior := pc03ePostedRun(t, s, ctx)
	var wg sync.WaitGroup
	var mu sync.Mutex
	created := map[string]bool{}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rev := pc03eReversal(prior, "preparer-2")
			_, err := s.CreateFXReversalRun(ctx, rev)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("reverse: %v", err)
				return
			}
			created[rev.RunID] = true
		}()
	}
	wg.Wait()
	if len(created) != 1 {
		t.Fatalf("racing reversals answered %d different runs, want 1", len(created))
	}
	var revID string
	for id := range created {
		revID = id
	}
	pc03dOne(t, pool, tenantID, revID, pc03eCalculated)
	if _, err := s.ApproveFXRevaluationRun(ctx, &domain.FXRevaluationRun{RunID: revID}, "approver-1", uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := s.MarkFXRevaluationPosted(ctx, revID, "le-1", "journal-rev", "poster-2", time.Now().UTC(), "c")
			if err != nil && !errors.Is(err, domain.ErrInvalidFXRevaluationTransition) {
				t.Errorf("post: %v", err)
			}
		}()
	}
	wg.Wait()
	pc03dOne(t, pool, tenantID, prior.RunID, pc03eReversed)
}

// Failure and recovery: if the reversed event cannot be written, the reversal run is not marked POSTED either; once
// the outbox is back the same post succeeds and publishes once.
func TestPC03e_AFailedReversedEventLeavesTheReversalUnposted(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	prior := pc03ePostedRun(t, s, ctx)
	rev := pc03eReversal(prior, "preparer-2")
	if _, err := s.CreateFXReversalRun(ctx, rev); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApproveFXRevaluationRun(ctx, rev, "approver-1", uuid.NewString(), testRequestHash, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	if _, err := pool.Exec(bg, `
		CREATE OR REPLACE FUNCTION pc03e_fail_outbox() RETURNS trigger AS $$
		BEGIN
			IF NEW.aggregate_id = '`+prior.RunID+`' AND NEW.event_type = '`+pc03eReversed+`' THEN
				RAISE EXCEPTION 'pc03e: outbox unavailable';
			END IF;
			RETURN NEW;
		END $$ LANGUAGE plpgsql;
		CREATE TRIGGER pc03e_fail_outbox BEFORE INSERT ON eventing_outbox FOR EACH ROW EXECUTE FUNCTION pc03e_fail_outbox();`); err != nil {
		t.Fatal(err)
	}
	dropped := false
	drop := func() {
		if !dropped {
			if _, err := pool.Exec(bg, `DROP TRIGGER IF EXISTS pc03e_fail_outbox ON eventing_outbox; DROP FUNCTION IF EXISTS pc03e_fail_outbox();`); err != nil {
				t.Fatal(err)
			}
			dropped = true
		}
	}
	t.Cleanup(drop)

	if err := s.MarkFXRevaluationPosted(ctx, rev.RunID, "le-1", "journal-rev", "poster-2", time.Now().UTC(), "c"); err == nil {
		t.Fatal("want an error when the reversed event cannot be written")
	}
	if got, err := s.GetFXRevaluationRun(ctx, rev.RunID); err != nil || got.Status != domain.FXRevaluationStatusApproved {
		t.Fatalf("the reversal must stay APPROVED: %v %v", got, err)
	}
	if n := len(pc03dEvents(t, pool, tenantID, rev.RunID, pc03ePosted)); n != 0 {
		t.Fatalf("posted published without the reversal: %d", n)
	}
	drop()
	if err := s.MarkFXRevaluationPosted(ctx, rev.RunID, "le-1", "journal-rev", "poster-2", time.Now().UTC(), "c"); err != nil {
		t.Fatal(err)
	}
	pc03dOne(t, pool, tenantID, prior.RunID, pc03eReversed)
	pc03dOne(t, pool, tenantID, rev.RunID, pc03ePosted)
}
