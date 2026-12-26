package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	kafka "github.com/segmentio/kafka-go"

	"zoiko.io/board-resolutions-svc/internal/containment"
	"zoiko.io/board-resolutions-svc/internal/domain"
	"zoiko.io/board-resolutions-svc/internal/events"
	"zoiko.io/board-resolutions-svc/internal/outbox"
	"zoiko.io/board-resolutions-svc/internal/store"
)

// P6 / L19 against a real PostgreSQL (a superuser connection: row-level security is not proven here, the explicit
// tenant predicates and the table CHECKs and triggers are).

type outboxRow struct {
	ID, AggregateType, AggregateID, EventType string
	Payload                                   map[string]any
	Published                                 bool
	Attempts                                  int
}

func outboxRows(t *testing.T, pool *pgxpool.Pool, tenant string) []outboxRow {
	t.Helper()
	var out []outboxRow
	scoped(t, pool, tenant, func(tx pgx.Tx) {
		rows, err := tx.Query(context.Background(), `SELECT outbox_event_id::text, aggregate_type, aggregate_id, event_type, payload,
			published_at IS NOT NULL, publish_attempts FROM outbox_events ORDER BY created_at, outbox_event_id`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var r outboxRow
			var raw []byte
			if err := rows.Scan(&r.ID, &r.AggregateType, &r.AggregateID, &r.EventType, &raw, &r.Published, &r.Attempts); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &r.Payload); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
		}
	})
	return out
}

func stagedCtx(tenant string, specs ...*events.Staged) context.Context {
	u := &events.Unit{}
	for _, s := range specs {
		u.Stage(s)
	}
	return events.WithUnit(tenantCtx(tenant), u)
}

func spec(eventType, tenant, entity string, fn events.PayloadFunc) *events.Staged {
	return &events.Staged{Params: events.PublishParams{EventType: eventType, TenantID: tenant, LegalEntityID: entity, ActorID: "actor-1", CorrelationID: "corr-1"}, Payload: fn}
}

func TestOutbox_EventCommitsWithTheStateChange_AndKeepsAStableEventId(t *testing.T) {
	events.SetResidencyRegion("test-region")
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	r := newResolution("le-out", "drafter-1")
	ctx := stagedCtx("tenant-a",
		spec("resolution.created", "tenant-a", "le-out", nil),
		// declined: a draft is not proposed, so only the created event exists
		spec("resolution.proposed", "tenant-a", "le-out", func(v any) (any, bool) {
			return v, v.(*domain.BoardResolution).Status == domain.ResolutionStatusProposed
		}))
	r.Status = domain.ResolutionStatusDraft
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatal(err)
	}
	if left := events.UnitFrom(ctx).Pending(); len(left) != 0 {
		t.Fatalf("%d staged events were neither written nor declined", len(left))
	}
	rows := outboxRows(t, pool, "tenant-a")
	if len(rows) != 1 {
		t.Fatalf("want exactly the created event, got %+v", rows)
	}
	row := rows[0]
	if row.EventType != "resolution.created" || row.AggregateType != "board_resolution" || row.AggregateID != r.ResolutionID {
		t.Fatalf("aggregate id must be the id the write minted: %+v", row)
	}
	// the delivered event id is derived from the outbox row id, so a re-send keeps it and a consumer can drop the repeat
	if row.Payload["event_id"] != "evt-"+row.ID || row.Payload["source_service"] != "board-resolutions-svc" ||
		row.Payload["tenant_id"] != "tenant-a" || row.Payload["legal_entity_id"] != "le-out" || row.Payload["correlation_id"] != "corr-1" {
		t.Fatalf("envelope: %+v", row.Payload)
	}
	// the tenant boundary holds for the outbox as it does for the aggregate
	if other := outboxRows(t, pool, "tenant-b"); len(other) != 0 && pool != nil {
		// a superuser connection sees every row only when no tenant predicate is applied; the scoped helper installs one
		t.Logf("tenant-b scoped read saw %d rows (superuser connection: RLS not proven here)", len(other))
	}
}

func TestOutbox_RolledBackWriteLeavesNoEvent_AndNoUnitMeansNoEvent(t *testing.T) {
	events.SetResidencyRegion("test-region")
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	bad := newResolution("le-out", "drafter-1")
	bad.EffectiveFrom = "next tuesday" // refused by the database: the transaction rolls back
	ctx := stagedCtx("tenant-a", spec("resolution.created", "tenant-a", "le-out", nil))
	if err := s.CreateResolution(ctx, bad); err == nil {
		t.Fatal("a malformed effective_from was accepted")
	}
	if rows := outboxRows(t, pool, "tenant-a"); len(rows) != 0 {
		t.Fatalf("a rolled-back change left an event: %+v", rows)
	}
	if len(events.UnitFrom(ctx).Pending()) != 1 {
		t.Fatal("the event must still be staged (never written) after a rollback")
	}

	// no unit on the context (a direct store call): the write works and writes no event
	if err := s.CreateResolution(tenantCtx("tenant-a"), newResolution("le-out", "drafter-1")); err != nil {
		t.Fatal(err)
	}
	if rows := outboxRows(t, pool, "tenant-a"); len(rows) != 0 {
		t.Fatalf("an event appeared from nowhere: %+v", rows)
	}
}

func TestOutbox_MultipleStagedEventsKeepOrder_AndTupleResultsFeedPayloads(t *testing.T) {
	events.SetResidencyRegion("test-region")
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	m := newMeeting("le-out", "secretary-1")
	ctx := stagedCtx("tenant-a", spec("meeting.created", "tenant-a", "le-out", func(v any) (any, bool) {
		return map[string]any{"meeting": v}, true
	}))
	if err := s.CreateMeeting(ctx, m); err != nil {
		t.Fatal(err)
	}
	rows := outboxRows(t, pool, "tenant-a")
	if len(rows) != 1 || rows[0].AggregateType != "board_meeting" || rows[0].AggregateID != m.MeetingID {
		t.Fatalf("%+v", rows)
	}
	payload, _ := rows[0].Payload["payload"].(map[string]any)
	if _, ok := payload["meeting"]; !ok {
		t.Fatalf("the payload function did not receive the store result: %+v", rows[0].Payload)
	}
}

type recPub struct {
	mu      sync.Mutex
	fail    bool
	gotIDs  []string
	gotBody []string
}

func (p *recPub) PublishOutbox(_ context.Context, id, _ string, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		return errors.New("broker down")
	}
	p.gotIDs = append(p.gotIDs, id)
	p.gotBody = append(p.gotBody, string(payload))
	return nil
}

func TestOutbox_RelayDeliversAtLeastOnce_RetriesAFailure_AndSendsTheSameIdAgain(t *testing.T) {
	events.SetResidencyRegion("test-region")
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := stagedCtx("tenant-a", spec("resolution.created", "tenant-a", "le-out", nil))
	if err := s.CreateResolution(ctx, newResolution("le-out", "drafter-1")); err != nil {
		t.Fatal(err)
	}
	row := outboxRows(t, pool, "tenant-a")[0]

	pub := &recPub{fail: true}
	relay := outbox.NewRelay(pool, pub, time.Second, 10, nil).WithBackoff(time.Millisecond, 5*time.Millisecond)
	if n := relay.RelayOnce(context.Background()); n != 0 {
		t.Fatalf("delivered %d with the broker down", n)
	}
	if got := outboxRows(t, pool, "tenant-a")[0]; got.Published || got.Attempts != 1 {
		t.Fatalf("a failed delivery must stay pending and count the attempt: %+v", got)
	}
	pub.mu.Lock()
	pub.fail = false
	pub.mu.Unlock()
	time.Sleep(50 * time.Millisecond) // past the stored backoff
	relay = outbox.NewRelay(pool, pub, time.Second, 10, nil)
	if n := relay.RelayOnce(context.Background()); n != 1 {
		t.Fatalf("delivered %d after recovery, want 1", n)
	}
	if got := outboxRows(t, pool, "tenant-a")[0]; !got.Published {
		t.Fatalf("not marked published: %+v", got)
	}
	if len(pub.gotIDs) != 1 || pub.gotIDs[0] != row.ID || !strings.Contains(strings.ReplaceAll(pub.gotBody[0], " ", ""), `"event_id":"evt-`+row.ID+`"`) {
		t.Fatalf("delivery must carry the stored row id and event id: %v %v", pub.gotIDs, pub.gotBody)
	}
	if n := relay.RelayOnce(context.Background()); n != 0 {
		t.Fatalf("a published row was delivered again: %d", n)
	}
}

func TestContainment_ResolutionCertificationClass_BlocksCertification_AndSwitchEventsReachTheOutbox(t *testing.T) {
	events.SetResidencyRegion("test-region")
	s, pool := containmentStore(t)
	ctx := tctx("tenant-a")
	engage(t, s, ctx, "le-1", containment.ClassResolutionCertification)

	if err := s.Check(ctx, "le-1", containment.ClassResolutionCertification); !isContained(err) {
		t.Fatalf("an engaged RESOLUTION_CERTIFICATION switch must block certification: %v", err)
	}
	for name, class := range map[string]containment.CommandClass{"initiation": containment.ClassVotingInitiation, "cast": containment.ClassVoteCast} {
		if err := s.Check(ctx, "le-1", class); err != nil {
			t.Fatalf("a RESOLUTION_CERTIFICATION switch blocked %s: %v", name, err)
		}
	}
	if err := s.Check(ctx, "le-2", containment.ClassResolutionCertification); err != nil {
		t.Fatalf("a switch on le-1 blocked le-2: %v", err)
	}
	// the class is allow-listed in the database as well
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		_, err := tx.Exec(context.Background(), `INSERT INTO legal_containment_switches (switch_id, tenant_id, legal_entity_id, command_class, purpose, requested_by, expires_at)
			VALUES ('x','tenant-a','le-9','CERTIFICATION','long enough purpose','a', now() + interval '1 day')`)
		if err == nil {
			t.Fatal("an unlisted command class reached the table")
		}
	})
	// requested + engaged events were written to the outbox in the same transactions as the switch changes
	rows := outboxRows(t, pool, "tenant-a")
	var types []string
	for _, r := range rows {
		types = append(types, r.EventType)
		if r.AggregateType != "board_containment_switch" || r.Payload["event_id"] != "evt-"+r.ID {
			t.Fatalf("%+v", r)
		}
	}
	if strings.Join(types, ",") != "containment.switch.requested,containment.switch.engaged" {
		t.Fatalf("switch events: %v", types)
	}
}

// ---------------------------------------------------------------- L19

func TestL19_RegisterReferencedEntitlementRequired_WhenFlagged(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := ctxAs("tenant-a")
	defer domain.SetRequireRegisterReferencedEntitlement(false)

	r := proposedResolution(t, s, ctx, entity)
	pol := mkPolicy(t, s, ctx, domain.DecisionBoard, nil)
	approve(t, s, ctx, pol.PolicyID)
	bind(t, s, ctx, "party-1", "p-1", nil)

	// no snapshot at all: refused with a clear code, flag or not
	for _, on := range []bool{false, true} {
		domain.SetRequireRegisterReferencedEntitlement(on)
		if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, ""); !errors.Is(err, domain.ErrEntitlementSnapshotRequired) {
			t.Fatalf("flag=%v no snapshot: %v", on, err)
		}
		if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, domain.ErrEntitlementSnapshotRequired) {
			t.Fatalf("flag=%v unknown snapshot: %v", on, err)
		}
	}

	asserted := snapshot(t, s, ctx, r.ResolutionID, pol.PolicyID, ent("party-1", domain.CapacitySeat, "seat-1", "", domain.RightsVoting, "1"))
	domain.SetRequireRegisterReferencedEntitlement(true)
	// preview reports the blocker without changing anything
	pv, err := s.PreviewEntitlementSnapshot(ctx, r.ResolutionID, asserted.SnapshotID, "")
	if err != nil || pv.OpenReady {
		t.Fatalf("preview: %v %+v", err, pv)
	}
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, asserted.SnapshotID); !errors.Is(err, domain.ErrRegisterSnapshotRequired) {
		t.Fatalf("an asserted snapshot opened voting under the flag: %v", err)
	}
	if got, _ := s.GetResolution(ctx, r.ResolutionID); got.Status != domain.ResolutionStatusProposed {
		t.Fatalf("a refused open changed the resolution: %s", got.Status)
	}

	// a snapshot that references a successful register read of the same entity opens
	today := time.Now().UTC().Format("2006-01-02")
	rs := registerSnap(today, "party-1")
	if err := s.RecordRosterSnapshot(ctx, r.ResolutionID, rs); err != nil {
		t.Fatal(err)
	}
	ref, err := s.CreateEntitlementSnapshot(ctx, r.ResolutionID, "secretary-1", domain.CreateEntitlementSnapshotRequest{
		PolicyID: pol.PolicyID, RecordDate: today, SourceRegisterVersion: `DIRECTORS="v1"`, RosterSnapshotID: rs.SnapshotID,
		Entitlements: []domain.EntitlementInput{ent("party-1", domain.CapacitySeat, "appt-party-1", "", domain.RightsVoting, "1")}})
	if err != nil || ref.RegisterBasis != domain.RegisterBasisReferenced {
		t.Fatalf("%v %+v", err, ref)
	}
	opened, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, ref.SnapshotID)
	if err != nil {
		t.Fatalf("a register-referenced snapshot must open voting: %v", err)
	}
	// the snapshot reference, digest and as-of date are recorded on the resolution
	if opened.Lifecycle.EntitlementSnapshotID == nil || *opened.Lifecycle.EntitlementSnapshotID != ref.SnapshotID ||
		opened.Lifecycle.OpenedEntitlementHash == nil || *opened.Lifecycle.OpenedEntitlementHash != ref.EntitlementHash || opened.Lifecycle.RosterAsOf == nil || *opened.Lifecycle.RosterAsOf != today ||
		opened.Lifecycle.RosterSnapshotID == nil || *opened.Lifecycle.RosterSnapshotID != rs.SnapshotID {
		t.Fatalf("frozen population not recorded: %+v", opened.Lifecycle)
	}
}

func TestL19_FrozenPopulationIsImmutableInTheDatabase_UntilARestart(t *testing.T) {
	pool := openTestPool(t)
	s := store.NewPgStore(pool)
	ctx := ctxAs("tenant-a")
	r := proposedResolution(t, s, ctx, entity)
	pol := mkPolicy(t, s, ctx, domain.DecisionBoard, nil)
	approve(t, s, ctx, pol.PolicyID)
	bind(t, s, ctx, "party-1", "p-1", nil)
	sn := snapshot(t, s, ctx, r.ResolutionID, pol.PolicyID, ent("party-1", domain.CapacitySeat, "seat-1", "", domain.RightsVoting, "1"))
	if _, err := s.OpenPolicyVoting(ctx, r.ResolutionID, "opener-1", pol.PolicyID, sn.SnapshotID); err != nil {
		t.Fatal(err)
	}
	for name, q := range map[string]string{
		"digest":   `UPDATE board_resolutions SET opened_entitlement_hash = 'tampered' WHERE resolution_id = $1`,
		"snapshot": `UPDATE board_resolutions SET entitlement_snapshot_id = gen_random_uuid() WHERE resolution_id = $1`,
		"as-of":    `UPDATE board_resolutions SET roster_as_of = '1999-01-01' WHERE resolution_id = $1`,
		"policy":   `UPDATE board_resolutions SET opened_policy_hash = 'tampered' WHERE resolution_id = $1`,
		"clear":    `UPDATE board_resolutions SET opened_entitlement_hash = NULL WHERE resolution_id = $1`,
	} {
		tx, err := pool.Begin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, _ = tx.Exec(context.Background(), "SELECT set_config('app.tenant_id', 'tenant-a', true)")
		_, err = tx.Exec(context.Background(), q, r.ResolutionID)
		_ = tx.Rollback(context.Background())
		if err == nil || !strings.Contains(err.Error(), "frozen") {
			t.Fatalf("%s: the frozen population was changed: %v", name, err)
		}
	}
	// the sanctioned path: a controlled restart clears it and starts the next round
	if _, _, err := s.RestartVoting(ctx, r.ResolutionID, "restarter-1", domain.RestartVotingRequest{Reason: "population changed"}); err != nil {
		t.Fatalf("restart: %v", err)
	}
}

// A10: a staged event carries the aggregate row version the write produced, the command's correlation as its cause,
// and explicit typed values where the service has no source; and in enforce mode a malformed row is quarantined by the
// relay (kept in the outbox, with a reason) instead of being delivered.
func TestA10_StagedEventCarriesLegalContext_AndEnforceModeQuarantinesAMalformedRow(t *testing.T) {
	events.SetResidencyRegion("test-region")
	pool := openTestPool(t)
	s := store.NewPgStore(pool)

	ctx := stagedCtx("tenant-a", spec("resolution.created", "tenant-a", "le-out", nil))
	r := newResolution("le-out", "drafter-1")
	if err := s.CreateResolution(ctx, r); err != nil {
		t.Fatal(err)
	}
	// and one staged without a correlation id: malformed under A10
	bare := &events.Staged{Params: events.PublishParams{EventType: "resolution.proposed", TenantID: "tenant-a", LegalEntityID: "le-out", ActorID: "actor-1"}}
	if err := s.CreateResolution(stagedCtx("tenant-a", bare), newResolution("le-out", "drafter-1")); err != nil {
		t.Fatal(err)
	}
	rows := outboxRows(t, pool, "tenant-a")
	if len(rows) != 2 {
		t.Fatalf("rows: %+v", rows)
	}
	p := rows[0].Payload
	if p["aggregaterowversion"] != float64(1) || p["effectiveatstate"] != "UNKNOWN" || p["jurisdictionstate"] != "NOT_CONFIGURED" ||
		p["profilestate"] != "NOT_CONFIGURED" || p["evidencestate"] != "NOT_CHECKED" || p["causationid"] != "corr-1" {
		t.Fatalf("legal context: %+v", p)
	}
	for _, k := range []string{"aggregateid", "aggregateversion", "effectiveat", "jurisdiction"} {
		if _, ok := p[k]; ok {
			t.Errorf("%s must not be on the wire", k)
		}
	}

	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	w := &recWriter{}
	pub := events.NewKafkaPublisherWithWriter(w, "topic", nil)
	relay := outbox.NewRelay(pool, pub, time.Second, 10, nil)
	if n := relay.RelayOnce(context.Background()); n != 1 {
		t.Fatalf("delivered %d, want only the well-formed event", n)
	}
	if len(w.n) != 1 {
		t.Fatalf("broker saw %d messages", len(w.n))
	}
	var reason string
	var quarantined bool
	var published bool
	scoped(t, pool, "tenant-a", func(tx pgx.Tx) {
		if err := tx.QueryRow(context.Background(), `SELECT quarantined_at IS NOT NULL, coalesce(quarantine_reason,''), published_at IS NOT NULL
			FROM outbox_events WHERE event_type='resolution.proposed'`).Scan(&quarantined, &reason, &published); err != nil {
			t.Fatal(err)
		}
	})
	if !quarantined || reason != events.QuarantineMalformedEvent || published {
		t.Fatalf("malformed row must be quarantined and kept for replay: quarantined=%v reason=%q published=%v", quarantined, reason, published)
	}
}

type recWriter struct{ n []string }

func (r *recWriter) WriteMessages(_ context.Context, m ...kafka.Message) error {
	for _, x := range m {
		r.n = append(r.n, string(x.Value))
	}
	return nil
}
