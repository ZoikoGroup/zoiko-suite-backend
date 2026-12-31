package store_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/contract-lifecycle-svc/internal/domain"
	"zoiko.io/contract-lifecycle-svc/internal/store"
)

// reviewPools migrates a throwaway database and returns a pool for raw SQL (superuser) and the pool the store should
// use: the ordinary NOBYPASSRLS role when TEST_APP_DATABASE_URL is set, so the sweep's scan policies and the tenant
// isolation really bind, else the superuser pool.
func reviewPools(t *testing.T) (raw, app *pgxpool.Pool) {
	t.Helper()
	raw = openTestPool(t)
	app = raw
	if dsn := os.Getenv("TEST_APP_DATABASE_URL"); dsn != "" {
		p, err := pgxpool.New(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		app = p
	}
	return raw, app
}

func day(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }

// flags returns the review flags on an asset as "event|review_key" strings.
func flags(t *testing.T, s *store.PgStore, ctx context.Context, id string) []string {
	t.Helper()
	evs, err := s.ListIPEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if strings.HasSuffix(e.EventType, "_review_flagged") {
			key, _ := e.Detail["review_key"].(string)
			out = append(out, e.EventType+"|"+key)
		}
	}
	return out
}

func hasFlag(list []string, event, keyPrefix string) bool {
	for _, f := range list {
		if strings.HasPrefix(f, event+"|"+keyPrefix) {
			return true
		}
	}
	return false
}

func TestIPReviewSweep_TerritoryGapsAreFlaggedOnceAndTenantScoped(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctxA, ctxB := tenantCtx("tenant-a"), tenantCtx("tenant-b")
	au := store.Audit{ActorID: "ip-1"}
	sweep := func(d string) int {
		n, err := s.SweepIPReviews(context.Background(), day(d), 100)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	a := newIPAsset(t, s, ctxA, domain.IPRegistered, nil) // no territory on record
	b := newIPAsset(t, s, ctxB, domain.IPRegistered, nil)
	pending := newIPAsset(t, s, ctxA, domain.IPPending, nil)
	copyright := newIPAsset(t, s, ctxA, domain.IPUnregistered, func(x *domain.IPAsset) { x.IPType = "COPYRIGHT" })

	if n := sweep("2026-05-10"); n != 2 {
		t.Fatalf("first sweep wrote %d, want 2 (one per tenant)", n)
	}
	if got := flags(t, s, ctxA, a.AssetID); len(got) != 1 || !hasFlag(got, "ip.territory_review_flagged", "TERRITORY_NOT_RECORDED") {
		t.Fatalf("tenant-a flags: %v", got)
	}
	if got := flags(t, s, ctxB, b.AssetID); len(got) != 1 {
		t.Fatalf("tenant-b flags: %v", got)
	}
	if got := flags(t, s, ctxB, a.AssetID); len(got) != 0 {
		t.Fatalf("tenant-b read tenant-a's flags: %v", got)
	}
	for _, id := range []string{pending.AssetID, copyright.AssetID} {
		if got := flags(t, s, ctxA, id); len(got) != 0 {
			t.Fatalf("asset %s flagged: %v", id, got)
		}
	}
	if n := sweep("2026-05-11"); n != 0 {
		t.Fatalf("a second sweep repeated %d flags", n)
	}

	// Territories on record but none granted: a coverage gap.
	tFR, err := s.AddIPTerritory(ctxA, a.AssetID, domain.AddIPTerritoryRequest{Territory: "FR"}, "2026-05-12", au)
	if err != nil {
		t.Fatal(err)
	}
	if n := sweep("2026-05-12"); n != 1 {
		t.Fatalf("claimed-only territory: wrote %d, want 1", n)
	}
	if got := flags(t, s, ctxA, a.AssetID); !hasFlag(got, "ip.territory_review_flagged", "NO_GRANTED_COVERAGE:") {
		t.Fatalf("no coverage flag: %v", got)
	}

	// Filed then granted: covered, nothing new.
	if _, err := s.RecordIPTerritoryStatus(ctxA, a.AssetID, tFR.TerritoryID, domain.RecordIPTerritoryStatusRequest{Status: "FILED", ReferenceNo: "F-1", EvidenceRef: "d1"}, "2026-05-13", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordIPTerritoryStatus(ctxA, a.AssetID, tFR.TerritoryID, domain.RecordIPTerritoryStatusRequest{Status: "GRANTED", ReferenceNo: "R-1", EvidenceRef: "d2"}, "2026-05-14", au); err != nil {
		t.Fatal(err)
	}
	if n := sweep("2026-05-14"); n != 0 {
		t.Fatalf("granted coverage was flagged: %d", n)
	}

	// A live licence for a territory that is not granted.
	if _, err := s.AddIPLicence(ctxA, a.AssetID, domain.AddLicenceRequest{Direction: "OUT", CounterpartyName: "Acme", Territory: "DE", StartsOn: "2026-01-01", EndsOn: "2027-01-01"}, "2026-05-14", au); err != nil {
		t.Fatal(err)
	}
	if n := sweep("2026-05-15"); n != 1 {
		t.Fatalf("licence territory gap: wrote %d, want 1", n)
	}
	if got := flags(t, s, ctxA, a.AssetID); !hasFlag(got, "ip.territory_review_flagged", "LICENCE_TERRITORY_NOT_GRANTED:") {
		t.Fatalf("licence gap not flagged: %v", got)
	}

	// The office lapses the territory: lapsed flag, plus a new coverage gap (the set of territories changed).
	if _, err := s.RecordIPTerritoryStatus(ctxA, a.AssetID, tFR.TerritoryID, domain.RecordIPTerritoryStatusRequest{Status: "LAPSED", EvidenceRef: "d3"}, "2026-05-16", au); err != nil {
		t.Fatal(err)
	}
	if n := sweep("2026-05-16"); n != 2 {
		t.Fatalf("lapse: wrote %d, want 2", n)
	}
	got := flags(t, s, ctxA, a.AssetID)
	if !hasFlag(got, "ip.territory_review_flagged", "TERRITORY_LAPSED:") {
		t.Fatalf("lapsed not flagged: %v", got)
	}
	if n := sweep("2026-05-17"); n != 0 {
		t.Fatalf("repeat after lapse: %d", n)
	}

	// Flags are announcements: nothing about the asset changed, and the detail says what it rests on.
	if cur, _ := s.GetIPAsset(ctxA, a.AssetID, "2026-05-17"); cur.Status != domain.IPRegistered {
		t.Fatalf("the sweep changed the status to %s", cur.Status)
	}
	evs, _ := s.ListIPEvents(ctxA, a.AssetID)
	for _, e := range evs {
		if strings.HasSuffix(e.EventType, "_review_flagged") {
			if e.ActorID != store.IPReviewSweepActor || e.Detail["basis"] != "REGISTER_DATA_ONLY" || e.Detail["review_required"] != true || e.Detail["office_status_checked"] != false {
				t.Fatalf("flag detail: %+v", e)
			}
		}
	}
}

func TestIPReviewSweep_EncumbrancesAndLicencesAndOutbox(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	sweep := func(d string) int {
		n, err := s.SweepIPReviews(context.Background(), day(d), 100)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	// Territory coverage is in place so only the encumbrance and licence rules speak.
	a := newIPAsset(t, s, ctx, domain.IPRegistered, func(x *domain.IPAsset) { x.ExpiresOn = "2026-09-01" })
	if _, err := s.AddIPTerritory(ctx, a.AssetID, domain.AddIPTerritoryRequest{Territory: "EU", Status: "GRANTED", ReferenceNo: "R-1", EvidenceRef: "d", StatusOn: "2020-01-01"}, "2026-01-01", au); err != nil {
		t.Fatal(err)
	}
	enc, err := s.AddIPEncumbrance(ctx, a.AssetID, domain.AddIPEncumbranceRequest{Kind: "PLEDGE", HolderName: "Bank", GrantedOn: "2024-03-01", EvidenceRef: "deed"}, "2026-01-01", au)
	if err != nil {
		t.Fatal(err)
	}
	lic, err := s.AddIPLicence(ctx, a.AssetID, domain.AddLicenceRequest{Direction: "OUT", CounterpartyName: "Acme", Territory: "EU", StartsOn: "2025-01-01", EndsOn: "2026-06-30"}, "2026-01-01", au)
	if err != nil {
		t.Fatal(err)
	}

	// 2026-06-01: two full years since the grant -> periodic review (year 2). Expiry 2026-09-01 is outside the 90 day lead.
	if n := sweep("2026-06-01"); n != 1 {
		t.Fatalf("periodic: wrote %d, want 1", n)
	}
	if got := flags(t, s, ctx, a.AssetID); !hasFlag(got, "ip.encumbrance_review_flagged", "ENCUMBRANCE_PERIODIC_REVIEW:"+enc.EncumbranceID+":2") {
		t.Fatalf("periodic: %v", got)
	}
	if n := sweep("2026-06-02"); n != 0 {
		t.Fatalf("periodic repeated: %d", n)
	}
	// 2026-07-05: licence is past its end date and unterminated; the expiry (2026-09-01) is now within 90 days.
	if n := sweep("2026-07-05"); n != 2 {
		t.Fatalf("licence + renewal window: wrote %d, want 2", n)
	}
	got := flags(t, s, ctx, a.AssetID)
	if !hasFlag(got, "ip.encumbrance_review_flagged", "LICENCE_PAST_END_DATE:"+lic.LicenceID) || !hasFlag(got, "ip.encumbrance_review_flagged", "ENCUMBRANCE_RENEWAL_WINDOW:"+enc.EncumbranceID) {
		t.Fatalf("flags: %v", got)
	}
	// Terminating the licence ends its flag source; the next anniversary is announced for the encumbrance.
	if _, err := s.TerminateIPLicence(ctx, a.AssetID, lic.LicenceID, domain.TerminateLicenceRequest{TerminatedOn: "2026-07-06", Reason: "ran out"}, "2026-07-06", au); err != nil {
		t.Fatal(err)
	}
	if n := sweep("2027-03-02"); n != 1 { // year 3 of the encumbrance; the asset itself has expired by date -> ENDED_ASSET instead of periodic
		// by date the asset is ended, so the ended-asset rule applies, not the periodic one
		t.Fatalf("after expiry date: wrote %d, want 1", n)
	}
	got = flags(t, s, ctx, a.AssetID)
	if !hasFlag(got, "ip.encumbrance_review_flagged", "ENCUMBRANCE_ON_ENDED_ASSET:"+enc.EncumbranceID) {
		t.Fatalf("ended asset: %v", got)
	}
	// The status was never changed by any of it.
	if cur, _ := s.GetIPAsset(ctx, a.AssetID, "2027-03-02"); cur.Status != domain.IPRegistered {
		t.Fatalf("status %s", cur.Status)
	}
	// Each flag is in the outbox under its canonical type.
	var n int
	if err := raw.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'ip.encumbrance_review_flagged'
		AND payload->>'type' = 'com.zoikosuite.legal.ip-registration.encumbrance-review-flagged'`, a.AssetID).Scan(&n); err != nil || n != 4 {
		t.Fatalf("outbox rows %d (%v), want 4", n, err)
	}
}

func TestIPReviewSweep_ReleasedEncumbranceAndStaleScanAreNotFlagged(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	a := newIPAsset(t, s, ctx, domain.IPPending, nil)
	enc, err := s.AddIPEncumbrance(ctx, a.AssetID, domain.AddIPEncumbranceRequest{Kind: "LIEN", HolderName: "Bank", GrantedOn: "2020-01-01", EvidenceRef: "deed"}, "2026-01-01", au)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReleaseIPEncumbrance(ctx, a.AssetID, enc.EncumbranceID, domain.ReleaseIPEncumbranceRequest{Reason: "repaid", EvidenceRef: "release"}, "2026-01-02", au); err != nil {
		t.Fatal(err)
	}
	if n, err := s.SweepIPReviews(context.Background(), day("2026-05-10"), 100); err != nil || n != 0 {
		t.Fatalf("released encumbrance flagged: %d %v", n, err)
	}
	// a LIMIT smaller than the backlog still makes progress and finishes
	for i := 0; i < 3; i++ {
		newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	}
	total := 0
	for i := 0; i < 5; i++ {
		n, err := s.SweepIPReviews(context.Background(), day("2026-05-10"), 2)
		if err != nil {
			t.Fatal(err)
		}
		total += n
	}
	if total != 3 {
		t.Fatalf("batched sweep wrote %d, want 3", total)
	}
}

func TestIPBackfill_OldAssetsReachTheNewShapeWithoutInventingData(t *testing.T) {
	raw, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctxA, ctxB := tenantCtx("tenant-a"), tenantCtx("tenant-b")
	au := store.Audit{ActorID: "ip-1"}

	reg := newIPAsset(t, s, ctxA, domain.IPRegistered, nil)                                                // EU, registered
	pend := newIPAsset(t, s, ctxA, domain.IPPending, func(x *domain.IPAsset) { x.FiledOn = "2024-02-02" }) // EU, filed
	free := newIPAsset(t, s, ctxA, domain.IPUnregistered, func(x *domain.IPAsset) { x.Jurisdiction = "" })
	text := newIPAsset(t, s, ctxA, domain.IPUnregistered, func(x *domain.IPAsset) { x.Jurisdiction = "United Kingdom"; x.IPType = "COPYRIGHT" })
	ended := newIPAsset(t, s, ctxA, domain.IPUnregistered, nil)
	if _, err := s.AbandonIPAsset(ctxA, ended.AssetID, domain.AbandonIPAssetRequest{AbandonedOn: "2026-01-01", Reason: "dropped"}, "2026-01-01", au); err != nil {
		t.Fatal(err)
	}
	owned := newIPAsset(t, s, ctxA, domain.IPRegistered, func(x *domain.IPAsset) { x.Jurisdiction = "GB" })
	if _, err := s.RecordIPOwnership(ctxA, owned.AssetID, domain.RecordIPOwnershipRequest{OwnerName: "Founder", Basis: "ORIGINAL", EffectiveFrom: "2019-01-01", EvidenceRef: "f"}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddIPTerritory(ctxA, owned.AssetID, domain.AddIPTerritoryRequest{Territory: "GB"}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	other := newIPAsset(t, s, ctxB, domain.IPRegistered, nil) // another tenant, same entity id

	if _, err := s.BackfillIPAssets(ctxA, domain.BackfillIPAssetsRequest{LegalEntityID: "le-1", Reason: "", Limit: 10}, "2026-06-01", au); err == nil {
		// validation is the handler's, but the store must still refuse an empty reason through the mark's CHECK
		t.Log("store accepted an empty reason at the call; the CHECK constraint is the backstop")
	}

	dry, err := s.BackfillIPAssets(ctxA, domain.BackfillIPAssetsRequest{LegalEntityID: "le-1", Reason: "model v2", Limit: 100, DryRun: true}, "2026-06-01", au)
	if err != nil || dry.Processed != 6 || dry.Remaining != 6 {
		t.Fatalf("dry run: %+v %v", dry, err)
	}
	if st, _ := s.IPBackfillStatus(ctxA, "le-1"); st.Backfilled != 0 || st.Pending != 6 {
		t.Fatalf("a dry run wrote: %+v", st)
	}

	// batched: 4 then the rest
	first, err := s.BackfillIPAssets(ctxA, domain.BackfillIPAssetsRequest{LegalEntityID: "le-1", Reason: "model v2", Limit: 4}, "2026-06-01", au)
	if err != nil || first.Processed != 4 || first.Remaining != 2 {
		t.Fatalf("first batch: %+v %v", first, err)
	}
	second, err := s.BackfillIPAssets(ctxA, domain.BackfillIPAssetsRequest{LegalEntityID: "le-1", Reason: "model v2", Limit: 4}, "2026-06-01", au)
	if err != nil || second.Processed != 2 || second.Remaining != 0 {
		t.Fatalf("second batch: %+v %v", second, err)
	}
	// idempotent: nothing left, nothing written
	var before int
	_ = raw.QueryRow(context.Background(), `SELECT count(*) FROM ip_events WHERE tenant_id = 'tenant-a'`).Scan(&before)
	again, err := s.BackfillIPAssets(ctxA, domain.BackfillIPAssetsRequest{LegalEntityID: "le-1", Reason: "model v2", Limit: 100}, "2026-06-02", au)
	var after int
	_ = raw.QueryRow(context.Background(), `SELECT count(*) FROM ip_events WHERE tenant_id = 'tenant-a'`).Scan(&after)
	if err != nil || again.Processed != 0 || before != after {
		t.Fatalf("rerun: %+v %v events %d -> %d", again, err, before, after)
	}

	mark := func(id string) *domain.IPBackfillMark {
		m, err := s.GetIPBackfillMark(ctxA, id)
		if err != nil || m == nil {
			t.Fatalf("mark for %s: %v %v", id, m, err)
		}
		return m
	}
	m := mark(reg.AssetID)
	if m.TerritoryBasis != domain.BackfillTerritoryDerived || m.OwnershipStatus != "UNVERIFIED" || m.ClassesStatus != "UNVERIFIED" ||
		m.TerritoryCodeCheck != "NOT_CHECKED" || m.OfficeRegisterCheck != "NOT_CHECKED" || m.TerritoryID == "" {
		t.Fatalf("registered mark: %+v", m)
	}
	terrs, _ := s.ListIPTerritories(ctxA, reg.AssetID)
	if len(terrs) != 1 || terrs[0].Territory != "EU" || terrs[0].Status != "GRANTED" || terrs[0].ReferenceNo != "R-1" ||
		terrs[0].Origin != "BACKFILL" || terrs[0].CodeCheck != "NOT_CHECKED" || terrs[0].StatusOn != "2020-01-01" {
		t.Fatalf("registered territory: %+v", terrs)
	}
	if pt, _ := s.ListIPTerritories(ctxA, pend.AssetID); len(pt) != 1 || pt[0].Status != "FILED" || pt[0].ReferenceNo != "A-1" || pt[0].StatusOn != "2024-02-02" {
		t.Fatalf("pending territory: %+v", pt)
	}
	// Never invented: no ownership rows, no classes, on any asset that had none.
	if own, _ := s.ListIPOwnership(ctxA, reg.AssetID); len(own) != 0 {
		t.Fatalf("ownership was invented: %+v", own)
	}
	if cl, _ := s.ListIPClasses(ctxA, reg.AssetID); len(cl) != 0 {
		t.Fatalf("classes were invented: %+v", cl)
	}
	if mk := mark(free.AssetID); mk.TerritoryBasis != domain.BackfillTerritoryNoJurisdiction || mk.TerritoryID != "" {
		t.Fatalf("no jurisdiction: %+v", mk)
	}
	if mk := mark(text.AssetID); mk.TerritoryBasis != domain.BackfillTerritoryNotACode || mk.ClassesStatus != "NOT_APPLICABLE" {
		t.Fatalf("free-text jurisdiction: %+v", mk)
	}
	if tt, _ := s.ListIPTerritories(ctxA, text.AssetID); len(tt) != 0 {
		t.Fatalf("a territory was made from free text: %+v", tt)
	}
	if mk := mark(ended.AssetID); mk.TerritoryBasis != domain.BackfillTerritoryAssetFinal {
		t.Fatalf("final asset: %+v", mk)
	}
	if mk := mark(owned.AssetID); mk.TerritoryBasis != domain.BackfillTerritoryAlready || mk.OwnershipStatus != "RECORDED" {
		t.Fatalf("already modelled asset: %+v", mk)
	}
	if tt, _ := s.ListIPTerritories(ctxA, owned.AssetID); len(tt) != 1 || tt[0].Origin != "RECORDED" || tt[0].Status != "CLAIMED" {
		t.Fatalf("an existing territory was touched: %+v", tt)
	}

	// Events and the asset row.
	ev := eventTypes(t, s, ctxA, reg.AssetID)
	if ev["ip.backfilled"] != 1 || ev["ip.territory_added"] != 1 {
		t.Fatalf("events %v", ev)
	}
	var n int
	if err := raw.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events WHERE aggregate_id = $1 AND payload->>'type' = 'com.zoikosuite.legal.ip-registration.backfilled'`, reg.AssetID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("backfilled outbox rows %d (%v)", n, err)
	}
	if cur, _ := s.GetIPAsset(ctxA, reg.AssetID, "2026-06-01"); cur.RowVersion != reg.RowVersion || cur.Status != domain.IPRegistered {
		t.Fatalf("asset row changed: %+v", cur)
	}

	// Tenant scope: tenant-b's asset is untouched and still pending.
	if mk, _ := s.GetIPBackfillMark(ctxB, other.AssetID); mk != nil {
		t.Fatalf("tenant-b asset was backfilled by tenant-a: %+v", mk)
	}
	if st, _ := s.IPBackfillStatus(ctxB, "le-1"); st.Total != 1 || st.Pending != 1 {
		t.Fatalf("tenant-b status: %+v", st)
	}
	if mk, _ := s.GetIPBackfillMark(ctxB, reg.AssetID); mk != nil {
		t.Fatal("tenant-b read tenant-a's mark")
	}
	st, _ := s.IPBackfillStatus(ctxA, "le-1")
	if st.Total != 6 || st.Backfilled != 6 || st.Pending != 0 || st.OwnershipUnverified != 5 {
		t.Fatalf("status: %+v", st)
	}

	// Single-asset command: repeat is a no-op returning the same mark; expected_version is honoured.
	if mk, created, err := s.BackfillIPAsset(ctxA, reg.AssetID, "again", "2026-06-02", au); err != nil || created || mk.MarkID != m.MarkID {
		t.Fatalf("repeat: %+v %v %v", mk, created, err)
	}
	fresh := newIPAsset(t, s, ctxA, domain.IPRegistered, nil)
	if _, _, err := s.BackfillIPAsset(store.WithExpectedVersion(ctxA, fresh.RowVersion+7), fresh.AssetID, "x", "2026-06-02", au); err == nil {
		t.Fatal("a stale expected_version was accepted")
	} else if vc := (*domain.VersionConflict)(nil); !errors.As(err, &vc) {
		t.Fatalf("want a version conflict, got %v", err)
	}
	if _, created, err := s.BackfillIPAsset(store.WithExpectedVersion(ctxA, fresh.RowVersion), fresh.AssetID, "x", "2026-06-02", au); err != nil || !created {
		t.Fatalf("matching expected_version: %v %v", created, err)
	}
	if _, _, err := s.BackfillIPAsset(ctxA, "nope", "x", "2026-06-02", au); !errors.Is(err, domain.ErrIPAssetNotFound) {
		t.Fatalf("unknown asset: %v", err)
	}

	// Database guards.
	if err := mustExec(t, raw, `UPDATE ip_backfill_marks SET reason = 'x'`); err == nil {
		t.Error("a backfill mark was rewritten")
	}
	if err := mustExec(t, raw, `DELETE FROM ip_backfill_marks`); err == nil {
		t.Error("a backfill mark was deleted")
	}
	if err := mustExec(t, raw, `UPDATE ip_asset_territories SET origin = 'RECORDED' WHERE origin = 'BACKFILL'`); err == nil {
		t.Error("a territory's origin was rewritten")
	}
	if err := mustExec(t, raw, `INSERT INTO ip_backfill_marks (mark_id, tenant_id, asset_id, backfill_version, territory_basis, ownership_status, classes_status, territory_code_check, reason, backfilled_by)
		VALUES ('x','tenant-a','a',9,'ALREADY_RECORDED','UNVERIFIED','UNVERIFIED','VERIFIED','r','me')`); err == nil {
		t.Error("a backfill mark claimed a verified code")
	}
}

// After a backfill the territory-not-recorded flag no longer applies to a registered asset with a jurisdiction code.
func TestIPBackfill_ClearsTheNotRecordedFlagOnlyWhereATerritoryWasDerived(t *testing.T) {
	_, app := reviewPools(t)
	s := store.NewPgStore(app)
	ctx := tenantCtx("tenant-a")
	au := store.Audit{ActorID: "ip-1"}
	derived := newIPAsset(t, s, ctx, domain.IPRegistered, nil)
	noCode := newIPAsset(t, s, ctx, domain.IPRegistered, func(x *domain.IPAsset) { x.Jurisdiction = "Europe" })
	if _, err := s.BackfillIPAssets(ctx, domain.BackfillIPAssetsRequest{LegalEntityID: "le-1", Reason: "v2", Limit: 10}, "2026-06-01", au); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SweepIPReviews(context.Background(), day("2026-06-02"), 100); err != nil {
		t.Fatal(err)
	}
	if got := flags(t, s, ctx, derived.AssetID); len(got) != 0 {
		t.Fatalf("derived asset flagged: %v", got)
	}
	if got := flags(t, s, ctx, noCode.AssetID); !hasFlag(got, "ip.territory_review_flagged", "TERRITORY_NOT_RECORDED") {
		t.Fatalf("an asset whose territory could not be derived must stay flagged: %v", got)
	}
}
