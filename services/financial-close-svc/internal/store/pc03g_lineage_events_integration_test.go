//go:build integration

// Tracker PC-03g, ACC-18 (SPEC_DEVIATIONS A12/B39, "Events produced: LineageProjectionRebuilt; LineageGapDetected;
// LineageVerificationFailed"): a failed path verification publishes once; a rebuild publishes what it found and left,
// and each gap is reported once however many rebuilds see it.
package store_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/financial-close-svc/internal/domain"
	svcmiddleware "zoiko.io/financial-close-svc/internal/middleware"
	"zoiko.io/financial-close-svc/internal/store"
)

const (
	pc03gFailed      = "com.zoikosuite.accounting.lineage-verification.failed"
	pc03gGapDetected = "com.zoikosuite.accounting.lineage-projection.gap-detected"
	pc03gRebuilt     = "com.zoikosuite.accounting.lineage-projection.rebuilt"
)

func pc03gVerification(verified bool) *domain.TracePathVerification {
	return &domain.TracePathVerification{
		VerificationID: uuid.NewString(), LegalEntityID: "le-1", FromType: "fx_revaluation_run", FromID: "run-1",
		ToType: "journal", ToID: "journal-1", Verified: verified, VerifiedAt: time.Now().UTC(), VerifiedByPrincipalID: "auditor-1",
	}
}

func pc03gGap(n string) domain.PostedJournalRef {
	return domain.PostedJournalRef{FromType: "allocation_run", FromID: "run-" + n, JournalID: "journal-" + n}
}

func pc03gRebuild(entity string, found, remaining []domain.PostedJournalRef) *domain.LineageRebuildResult {
	res := &domain.LineageRebuildResult{LegalEntityID: entity, Status: domain.LineageProjectionCurrent, CheckedCount: 10,
		QuarantinedCount: 1, Found: found, Remaining: remaining, RebuiltAt: time.Now().UTC()}
	if len(remaining) > 0 {
		reason := "rebuild left gaps"
		res.Status, res.DegradedReason = domain.LineageProjectionDegraded, &reason
	}
	return res
}

// pc03gEdge records the lineage edge that closes gap g, as RebuildLineageProjection does when it repairs it.
func pc03gEdge(ctx context.Context, t *testing.T, s *store.PgStore, entity string, g domain.PostedJournalRef) {
	t.Helper()
	if err := s.RecordLineageEdge(ctx, &domain.LineageEdge{EdgeID: uuid.NewString(), LegalEntityID: entity, FromType: g.FromType,
		FromID: g.FromID, ToType: "journal", ToID: g.JournalID, RecordedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
}

// pc03gGapEvents returns the gap-detected payloads of entity in tenantID, keyed by journal id.
func pc03gGapEvents(t *testing.T, pool *pgxpool.Pool, tenantID, entity string) map[string]map[string]any {
	t.Helper()
	out := map[string]map[string]any{}
	for _, env := range pc03dEvents(t, pool, tenantID, entity, pc03gGapDetected) {
		data := env["data"].(map[string]any)
		if _, dup := out[data["journal_id"].(string)]; dup {
			t.Fatalf("gap %v reported twice", data["journal_id"])
		}
		out[data["journal_id"].(string)] = data
	}
	return out
}

func TestPC03g_AFailedVerificationPublishesOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	v := pc03gVerification(false)
	key := uuid.NewString()
	if replay, err := s.CreateTracePathVerificationClaimed(ctx, v, key, testRequestHash); err != nil || replay {
		t.Fatalf("verify: %v %v", replay, err)
	}
	if replay, err := s.CreateTracePathVerificationClaimed(ctx, pc03gVerification(false), key, testRequestHash); err != nil || !replay {
		t.Fatalf("replay: %v %v", replay, err)
	}
	env, data := pc03dOne(t, pool, tenantID, v.VerificationID, pc03gFailed)
	if env["correlation_id"] != "corr-pc03a" || env["actor_id"] != "auditor-1" || env["legal_entity_id"] != "le-1" ||
		data["from_type"] != "fx_revaluation_run" || data["from_id"] != "run-1" || data["to_type"] != "journal" || data["to_id"] != "journal-1" {
		t.Fatalf("failed: %v %v", env, data)
	}
	ok := pc03gVerification(true)
	if _, err := s.CreateTracePathVerificationClaimed(ctx, ok, uuid.NewString(), testRequestHash); err != nil {
		t.Fatal(err)
	}
	if n := pc03fCount(t, pool, ok.VerificationID, pc03gFailed); n != 0 {
		t.Fatalf("a verified path published %d failures", n)
	}
}

func TestPC03g_ARebuildReportsEachGapOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	g1, g2, g3, g4 := pc03gGap("1"), pc03gGap("2"), pc03gGap("3"), pc03gGap("4")

	// g1 repaired, g2 could not be, g4 appeared during the rebuild and is still open.
	pc03gEdge(ctx, t, s, entity, g1)
	if err := s.CompleteLineageRebuild(ctx, pc03gRebuild(entity, []domain.PostedJournalRef{g1, g2}, []domain.PostedJournalRef{g2, g4}), "admin-1"); err != nil {
		t.Fatal(err)
	}
	env, data := pc03dOne(t, pool, tenantID, entity, pc03gRebuilt)
	if env["correlation_id"] != "corr-pc03a" || env["actor_id"] != "admin-1" || data["status"] != domain.LineageProjectionDegraded ||
		data["degraded_reason"] != "rebuild left gaps" || data["gaps_found"] != 2.0 || data["edges_recorded"] != 1.0 ||
		data["remaining_gaps"] != 2.0 || data["checked_count"] != 10.0 || data["quarantined_count"] != 1.0 {
		t.Fatalf("rebuilt: %v %v", env, data)
	}
	gaps := pc03gGapEvents(t, pool, tenantID, entity)
	if len(gaps) != 3 || gaps["journal-1"]["repaired"] != true || gaps["journal-2"]["repaired"] != false || gaps["journal-4"]["repaired"] != false ||
		gaps["journal-1"]["from_type"] != "allocation_run" || gaps["journal-1"]["from_id"] != "run-1" {
		t.Fatalf("gap-detected: %v", gaps)
	}
	st, err := s.GetLineageProjectionStatus(ctx, entity)
	if err != nil || st.Status != domain.LineageProjectionDegraded || st.LastRebuiltAt == nil {
		t.Fatalf("status: %+v %v", st, err)
	}

	// The next rebuild repairs g2 and g4 and finds g3: only g3 is new.
	for _, g := range []domain.PostedJournalRef{g2, g3, g4} {
		pc03gEdge(ctx, t, s, entity, g)
	}
	if err := s.CompleteLineageRebuild(ctx, pc03gRebuild(entity, []domain.PostedJournalRef{g2, g3, g4}, nil), "admin-1"); err != nil {
		t.Fatal(err)
	}
	gaps = pc03gGapEvents(t, pool, tenantID, entity)
	if len(gaps) != 4 || gaps["journal-3"]["repaired"] != true {
		t.Fatalf("second rebuild gap-detected: %v", gaps)
	}
	if n := len(pc03dEvents(t, pool, tenantID, entity, pc03gRebuilt)); n != 2 {
		t.Fatalf("rebuilt events %d, want one per rebuild", n)
	}
	if st, err := s.GetLineageProjectionStatus(ctx, entity); err != nil || st.Status != domain.LineageProjectionCurrent || st.DegradedReason != nil {
		t.Fatalf("status after a clean rebuild: %+v %v", st, err)
	}
	// A rebuild with nothing to find publishes only that it ran.
	if err := s.CompleteLineageRebuild(ctx, pc03gRebuild(entity, nil, nil), "admin-1"); err != nil {
		t.Fatal(err)
	}
	if n := len(pc03gGapEvents(t, pool, tenantID, entity)); n != 4 {
		t.Fatalf("an empty rebuild changed the gaps: %d", n)
	}
}

// A found gap counts as repaired only when its edge is recorded and the rebuild's second scan saw it closed. One that
// closed because it was quarantined while the rebuild ran was accepted, not repaired; one the second scan still saw
// open is not repaired by this rebuild even if another writer records its edge before the rebuild commits.
func TestPC03g_OnlyARecordedEdgeCountsAsRepaired(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	edged, quarantined, late := pc03gGap("e"), pc03gGap("q"), pc03gGap("l")
	pc03gEdge(ctx, t, s, entity, edged)
	if err := s.CreateQuarantinedLineageGap(ctx, &domain.QuarantinedLineageGap{
		QuarantineID: uuid.NewString(), LegalEntityID: entity, FromType: quarantined.FromType, FromID: quarantined.FromID,
		ToType: "journal", ToID: quarantined.JournalID, Reason: "source record purged", QuarantinedAt: time.Now().UTC(),
		QuarantinedByPrincipalID: "controller-1",
	}); err != nil {
		t.Fatal(err)
	}
	pc03gEdge(ctx, t, s, entity, late)
	res := pc03gRebuild(entity, []domain.PostedJournalRef{edged, quarantined, late}, []domain.PostedJournalRef{late})
	if err := s.CompleteLineageRebuild(ctx, res, "admin-1"); err != nil {
		t.Fatal(err)
	}
	gaps := pc03gGapEvents(t, pool, tenantID, entity)
	if len(gaps) != 3 || gaps["journal-e"]["repaired"] != true || gaps["journal-q"]["repaired"] != false || gaps["journal-l"]["repaired"] != false {
		t.Fatalf("gap-detected: %v", gaps)
	}
	if _, data := pc03dOne(t, pool, tenantID, entity, pc03gRebuilt); data["gaps_found"] != 3.0 || data["edges_recorded"] != 1.0 || data["remaining_gaps"] != 1.0 {
		t.Fatalf("rebuilt: %v", data)
	}
}

// Tenant isolation: the same refs in another tenant are that tenant's own gaps; neither tenant's detections suppress
// or reveal the other's, and one tenant's edge does not repair the other's gap.
func TestPC03g_GapDetectionsAreTenantScoped(t *testing.T) {
	pool, s, ctxA, tenantA := pc03aStore(t)
	entity := uuid.NewString()
	g := pc03gGap("x")
	pc03gEdge(ctxA, t, s, entity, g)
	if err := s.CompleteLineageRebuild(ctxA, pc03gRebuild(entity, []domain.PostedJournalRef{g}, nil), "admin-a"); err != nil {
		t.Fatal(err)
	}
	ctxB, _, _ := tenantPair(t)
	tenantB := svcmiddleware.TenantFromContext(ctxB)
	if err := s.CompleteLineageRebuild(ctxB, pc03gRebuild(entity, []domain.PostedJournalRef{g}, nil), "admin-b"); err != nil {
		t.Fatal(err)
	}
	gapsA, gapsB := pc03gGapEvents(t, pool, tenantA, entity), pc03gGapEvents(t, pool, tenantB, entity)
	if len(gapsA) != 1 || len(gapsB) != 1 {
		t.Fatal("each tenant must report its own gap once")
	}
	if gapsA["journal-x"]["repaired"] != true || gapsB["journal-x"]["repaired"] != false {
		t.Fatalf("tenant A's edge repaired only A's gap: A=%v B=%v", gapsA, gapsB)
	}
	var leaked int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM eventing_outbox WHERE aggregate_id = $1 AND tenant_id NOT IN ($2, $3)`,
		entity, tenantA, tenantB).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("events under a third tenant: %d %v", leaked, err)
	}
}

// Concurrency: eight rebuilds that see the same gaps at once report each gap once and publish eight rebuilt events;
// eight verifications under one key publish one failure.
func TestPC03g_RacingRebuildsReportEachGapOnce(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	found := []domain.PostedJournalRef{pc03gGap("1"), pc03gGap("2"), pc03gGap("3")}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			// Each rebuild lists the gaps in its own order; the store must still lock them in one order.
			mine := []domain.PostedJournalRef{found[i%3], found[(i+1)%3], found[(i+2)%3]}
			if err := s.CompleteLineageRebuild(ctx, pc03gRebuild(entity, mine, nil), "admin-1"); err != nil {
				t.Errorf("rebuild: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if n := len(pc03gGapEvents(t, pool, tenantID, entity)); n != 3 {
		t.Fatalf("gap-detected %d, want 3", n)
	}
	if n := len(pc03dEvents(t, pool, tenantID, entity, pc03gRebuilt)); n != 8 {
		t.Fatalf("rebuilt %d, want 8", n)
	}

	key := uuid.NewString()
	ids := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v := pc03gVerification(false)
			if _, err := s.CreateTracePathVerificationClaimed(ctx, v, key, testRequestHash); err != nil {
				t.Errorf("verify: %v", err)
			}
			ids <- v.VerificationID
		}()
	}
	wg.Wait()
	close(ids)
	var winner string
	for id := range ids {
		winner = id // every answer names the stored verification
	}
	pc03dOne(t, pool, tenantID, winner, pc03gFailed)
}

// Failure and recovery: if a gap-detected event cannot be written, the rebuild's status and detections are not recorded
// either, so the retry reports the gap.
func TestPC03g_AFailedGapEventRecordsNothing(t *testing.T) {
	pool, s, ctx, tenantID := pc03aStore(t)
	entity := uuid.NewString()
	drop := pc03fFailOutbox(t, pool, pc03gGapDetected)
	res := pc03gRebuild(entity, []domain.PostedJournalRef{pc03gGap("1")}, nil)
	if err := s.CompleteLineageRebuild(ctx, res, "admin-1"); err == nil {
		t.Fatal("want an error when the gap-detected event cannot be written")
	}
	if st, err := s.GetLineageProjectionStatus(ctx, entity); err != nil || st.LastRebuiltAt != nil {
		t.Fatalf("the rebuild must not be recorded: %+v %v", st, err)
	}
	if n := len(pc03dEvents(t, pool, tenantID, entity, pc03gRebuilt)); n != 0 {
		t.Fatalf("rebuilt published without its gap: %d", n)
	}
	drop()
	if err := s.CompleteLineageRebuild(ctx, res, "admin-1"); err != nil {
		t.Fatal(err)
	}
	if n := len(pc03gGapEvents(t, pool, tenantID, entity)); n != 1 {
		t.Fatalf("the retry must report the gap: %d", n)
	}
	pc03dOne(t, pool, tenantID, entity, pc03gRebuilt)
}

// The detections are append-only evidence.
func TestPC03g_GapDetectionsAreAppendOnly(t *testing.T) {
	pool, s, ctx, _ := pc03aStore(t)
	entity := uuid.NewString()
	if err := s.CompleteLineageRebuild(ctx, pc03gRebuild(entity, []domain.PostedJournalRef{pc03gGap("1")}, nil), "admin-1"); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	if _, err := pool.Exec(bg, `UPDATE lineage_gap_detections SET detected_by_principal_id = 'x' WHERE legal_entity_id = $1`, entity); err == nil {
		t.Fatal("an update of a gap detection must be refused")
	}
	if _, err := pool.Exec(bg, `DELETE FROM lineage_gap_detections WHERE legal_entity_id = $1`, entity); err == nil {
		t.Fatal("a delete of a gap detection must be refused")
	}
}
