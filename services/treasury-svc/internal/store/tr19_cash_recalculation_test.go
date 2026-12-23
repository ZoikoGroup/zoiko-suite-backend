//go:build integration

package store_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"zoiko.io/treasury-svc/internal/domain"
	svcmiddleware "zoiko.io/treasury-svc/internal/middleware"
)

// TR-19 (treasury A35): the event-driven cash recompute is one transaction.
// Since TR-09 its restricted amount is the entity's governed restrictions,
// not carried forward from the latest snapshot.

func tr19Calc(balanceAsOf time.Time, stale bool) domain.CashPositionCalculation {
	return domain.CashPositionCalculation{
		BankBalance: "1000", PendingAPCommitments: "100", PayrollObligations: "50", TaxLiabilities: "25",
		AsOfTimestamp: time.Now().UTC(), HasStaleComponent: stale,
		AccountBreakdown: []domain.CashPositionAccountLine{{BankAccountID: "acct-1", Balance: "1000", AsOfTimestamp: balanceAsOf}},
	}
}

func tr19Params(tenantID, entity string) domain.CalculateCashPositionParams {
	return domain.CalculateCashPositionParams{TenantID: tenantID, LegalEntityID: entity, ReportingCurrency: "USD", ActorPrincipalID: "system", CorrelationID: "stmt-1"}
}

// tr19Published is an operator's published position for an entity with a
// governed restriction of 500.
func tr19Published(t *testing.T, ctx context.Context, tenantID, entity string) *domain.CashPositionSnapshot {
	t.Helper()
	seedGovernedRestriction(t, ctx, tenantID, entity, "500")
	p := tr19Params(tenantID, entity)
	calc := tr19Calc(time.Now().UTC(), false)
	calc.AvailableCash = "325"
	snap, err := testStore.CreateCashPositionSnapshot(ctx, p, calc)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := testStore.PublishCashPositionSnapshot(ctx, domain.PublishCashPositionParams{TenantID: tenantID, SnapshotID: snap.SnapshotID, ActorPrincipalID: "approver"})
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func tr19Events(t *testing.T, ctx context.Context, tenantID, snapshotID string) []string {
	t.Helper()
	rows, err := testPool.Query(ctx, `SELECT event_type FROM eventing_outbox WHERE tenant_id = $1 AND aggregate_id = $2 ORDER BY created_at, event_id`, tenantID, snapshotID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestTR19_RecalculationDeductsRestrictedCashAndPublishes(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	prior := tr19Published(t, ctx, tenantID, entity)

	snap, err := testStore.RecalculateCashPosition(ctx, tr19Params(tenantID, entity), tr19Calc(time.Now().UTC(), false))
	if err != nil {
		t.Fatal(err)
	}
	// 1000 - 500 restricted - 100 - 50 - 25
	if snap.Status != domain.CashPositionPublished || snap.RestrictedAmount != "500" || snap.AvailableCash != "325" {
		t.Fatalf("recalculated: status %s restricted %s available %s; want PUBLISHED, 500, 325", snap.Status, snap.RestrictedAmount, snap.AvailableCash)
	}
	old, _ := testStore.GetCashPositionSnapshot(ctx, tenantID, prior.SnapshotID)
	if old.Status != domain.CashPositionSuperseded || old.SupersededBy == nil || *old.SupersededBy != snap.SnapshotID {
		t.Fatalf("prior: status %s superseded_by %v", old.Status, old.SupersededBy)
	}
	latest, _ := testStore.GetLatestCashPosition(ctx, tenantID, entity, "USD")
	if latest.SnapshotID != snap.SnapshotID {
		t.Fatalf("latest is %s, want the recalculated %s", latest.SnapshotID, snap.SnapshotID)
	}
	ev := strings.Join(tr19Events(t, ctx, tenantID, snap.SnapshotID), ",")
	if !strings.Contains(ev, "cash-position.calculated") || !strings.Contains(ev, "cash-position.published") {
		t.Fatalf("events %s, want calculated and published", ev)
	}
}

// An entity with no restrictions on record (here, no accounts) restricts
// nothing, prior snapshot or not.
func TestTR19_FirstRecalculationRestrictsNothing(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	snap, err := testStore.RecalculateCashPosition(ctx, tr19Params(tenantID, entity), tr19Calc(time.Now().UTC(), false))
	if err != nil || snap.RestrictedAmount != "0" || snap.AvailableCash != "825" || snap.Status != domain.CashPositionPublished {
		t.Fatalf("first recalculation: %+v %v", snap, err)
	}
}

// A stale recalculation supersedes the prior but is not published.
func TestTR19_StaleRecalculationIsNotPublished(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	prior := tr19Published(t, ctx, tenantID, entity)
	for name, calc := range map[string]domain.CashPositionCalculation{
		"flagged at calculation": tr19Calc(time.Now().UTC(), true),
		"old balance":            tr19Calc(time.Now().UTC().Add(-domain.BankBalanceStalenessThreshold-time.Hour), false),
	} {
		snap, err := testStore.RecalculateCashPosition(ctx, tr19Params(tenantID, entity), calc)
		if err != nil || snap.Status != domain.CashPositionCalculated || !snap.HasStaleComponent {
			t.Fatalf("%s: %+v %v, want a CALCULATED stale snapshot", name, snap, err)
		}
		if snap.RestrictedAmount != "500" {
			t.Fatalf("%s: restricted %s, want the governed 500", name, snap.RestrictedAmount)
		}
		for _, e := range tr19Events(t, ctx, tenantID, snap.SnapshotID) {
			if strings.Contains(e, "published") {
				t.Fatalf("%s: a stale recalculation emitted %s", name, e)
			}
		}
	}
	if old, _ := testStore.GetCashPositionSnapshot(ctx, tenantID, prior.SnapshotID); old.Status != domain.CashPositionSuperseded {
		t.Fatalf("prior status %s", old.Status)
	}
}

// One transaction: if publishing fails, nothing is recorded. The prior stays
// PUBLISHED and current, with no new snapshot and no event.
func TestTR19_AFailedPublishLeavesThePositionAsItWas(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	prior := tr19Published(t, ctx, tenantID, entity)

	fn := "tr19_fail_publish_" + strings.ReplaceAll(tenantID, "-", "")
	if _, err := testPool.Exec(context.Background(), fmt.Sprintf(`
		CREATE FUNCTION %[1]s() RETURNS TRIGGER AS $$
		BEGIN
			IF NEW.status = 'PUBLISHED' AND OLD.status = 'CALCULATED' AND NEW.tenant_id = '%[2]s' THEN
				RAISE EXCEPTION 'injected publish failure';
			END IF;
			RETURN NEW;
		END; $$ LANGUAGE plpgsql;
		CREATE TRIGGER %[1]s BEFORE UPDATE ON cash_position_snapshots FOR EACH ROW EXECUTE FUNCTION %[1]s();`, fn, tenantID)); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = testPool.Exec(context.Background(), fmt.Sprintf(`DROP TRIGGER IF EXISTS %[1]s ON cash_position_snapshots; DROP FUNCTION IF EXISTS %[1]s();`, fn))
	}()

	if _, err := testStore.RecalculateCashPosition(ctx, tr19Params(tenantID, entity), tr19Calc(time.Now().UTC(), false)); err == nil {
		t.Fatal("the injected publish failure was not reported")
	}
	latest, _ := testStore.GetLatestCashPosition(ctx, tenantID, entity, "USD")
	if latest.SnapshotID != prior.SnapshotID || latest.Status != domain.CashPositionPublished || latest.SupersededBy != nil {
		t.Fatalf("after a failed publish the latest is %s (%s); want the prior, still PUBLISHED", latest.SnapshotID, latest.Status)
	}
	var snapshots, events int
	_ = testPool.QueryRow(ctx, `SELECT count(*) FROM cash_position_snapshots WHERE tenant_id = $1`, tenantID).Scan(&snapshots)
	_ = testPool.QueryRow(ctx, `SELECT count(*) FROM eventing_outbox WHERE tenant_id = $1 AND event_type LIKE '%.cash-position.%' AND aggregate_id <> $2`, tenantID, prior.SnapshotID).Scan(&events)
	if snapshots != 1 || events != 0 {
		t.Fatalf("a failed recalculation left %d snapshots and %d events behind", snapshots, events)
	}
}

// Recalculations for one entity run one after another: each supersedes the
// one before, and exactly one snapshot is left current.
func TestTR19_ConcurrentRecalculationsChain(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	tr19Published(t, ctx, tenantID, entity)
	var wg sync.WaitGroup
	errs := make([]error, 6)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = testStore.RecalculateCashPosition(ctx, tr19Params(tenantID, entity), tr19Calc(time.Now().UTC(), false))
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("recalculation %d: %v", i, err)
		}
	}
	var current, restrictedOther int
	_ = testPool.QueryRow(ctx, `SELECT count(*) FROM cash_position_snapshots WHERE tenant_id = $1 AND status <> 'SUPERSEDED'`, tenantID).Scan(&current)
	_ = testPool.QueryRow(ctx, `SELECT count(*) FROM cash_position_snapshots WHERE tenant_id = $1 AND restricted_amount <> 500`, tenantID).Scan(&restrictedOther)
	if current != 1 || restrictedOther != 0 {
		t.Fatalf("%d snapshots left current (want 1); %d lost the restricted amount", current, restrictedOther)
	}
	// The read serves that one, not a superseded snapshot whose
	// transaction started later.
	latest, err := testStore.GetLatestCashPosition(ctx, tenantID, entity, "USD")
	if err != nil || latest.Status == domain.CashPositionSuperseded {
		t.Fatalf("GetLatestCashPosition returned %+v %v, want the current snapshot", latest, err)
	}
}

// Another entity's or currency's position is neither the prior nor touched.
func TestTR19_RecalculationIsScoped(t *testing.T) {
	cleanTables(t)
	tenantID, entity, other := uuid.New().String(), uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	otherPrior := tr19Published(t, ctx, tenantID, other)
	snap, err := testStore.RecalculateCashPosition(ctx, tr19Params(tenantID, entity), tr19Calc(time.Now().UTC(), false))
	if err != nil || snap.RestrictedAmount != "0" {
		t.Fatalf("recalculation took another entity's restricted amount: %+v %v", snap, err)
	}
	if o, _ := testStore.GetCashPositionSnapshot(ctx, tenantID, otherPrior.SnapshotID); o.Status != domain.CashPositionPublished {
		t.Fatalf("another entity's position became %s", o.Status)
	}
}

// The latest read serves the current snapshot even when a superseded one is
// newer by created_at: here a newer snapshot is superseded by an older one.
func TestTR19_LatestReadServesTheCurrentSnapshot(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)

	older := createCashPosition(t, ctx, tenantID, entity, time.Now().UTC())
	newer := createCashPosition(t, ctx, tenantID, entity, time.Now().UTC())
	if _, err := testStore.SupersedeCashPositionSnapshot(ctx, domain.SupersedeCashPositionParams{TenantID: tenantID, SnapshotID: newer.SnapshotID, NewSnapshotID: older.SnapshotID}); err != nil {
		t.Fatal(err)
	}
	if got, _ := testStore.GetLatestCashPosition(ctx, tenantID, entity, "USD"); got == nil || got.SnapshotID != older.SnapshotID {
		t.Fatalf("cash: latest %+v, want the current %s", got, older.SnapshotID)
	}

	fxOlder := createFXExposure(t, ctx, tenantID, entity, "", time.Now().UTC())
	fxNewer := createFXExposure(t, ctx, tenantID, entity, "", time.Now().UTC())
	if _, err := testStore.SupersedeFXExposureSnapshot(ctx, domain.SupersedeFXExposureParams{TenantID: tenantID, SnapshotID: fxNewer.SnapshotID, NewSnapshotID: fxOlder.SnapshotID}); err != nil {
		t.Fatal(err)
	}
	if got, _ := testStore.GetLatestFXExposure(ctx, tenantID, entity, "EUR", "USD"); got == nil || got.SnapshotID != fxOlder.SnapshotID {
		t.Fatalf("fx: latest %+v, want the current %s", got, fxOlder.SnapshotID)
	}
}

// The prior is the current snapshot, not the newest by created_at: here the
// newest is superseded by an older one, and the recalculation supersedes the
// older (current) one. The restricted amount is the governed one, whatever
// either snapshot recorded.
func TestTR19_RecalculationFollowsTheCurrentSnapshot(t *testing.T) {
	cleanTables(t)
	tenantID, entity := uuid.New().String(), uuid.New().String()
	ctx := svcmiddleware.WithTenant(context.Background(), tenantID)
	mk := func(declared domain.Decimal) *domain.CashPositionSnapshot {
		p := tr19Params(tenantID, entity)
		p.DeclaredRestrictedAmount = declared
		snap, err := testStore.CreateCashPositionSnapshot(ctx, p, tr19Calc(time.Now().UTC(), false))
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}
	current := mk("700")
	newer := mk("500")
	seedGovernedRestriction(t, ctx, tenantID, entity, "300")
	if _, err := testStore.SupersedeCashPositionSnapshot(ctx, domain.SupersedeCashPositionParams{TenantID: tenantID, SnapshotID: newer.SnapshotID, NewSnapshotID: current.SnapshotID}); err != nil {
		t.Fatal(err)
	}
	snap, err := testStore.RecalculateCashPosition(ctx, tr19Params(tenantID, entity), tr19Calc(time.Now().UTC(), false))
	if err != nil || snap.RestrictedAmount != "300" || snap.DeclaredRestrictedAmount != "" {
		t.Fatalf("recalculated: %+v %v, want the governed 300 and nothing declared", snap, err)
	}
	if c, _ := testStore.GetCashPositionSnapshot(ctx, tenantID, current.SnapshotID); c.Status != domain.CashPositionSuperseded {
		t.Fatalf("the current snapshot is %s, want SUPERSEDED by the recalculation", c.Status)
	}
}
