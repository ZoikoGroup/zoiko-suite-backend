package store_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"zoiko.io/filing-tracker-svc/internal/containment"
	"zoiko.io/filing-tracker-svc/internal/events"
	"zoiko.io/filing-tracker-svc/internal/middleware"
	"zoiko.io/filing-tracker-svc/internal/outbox"
	"zoiko.io/filing-tracker-svc/internal/store"
)

// A system-run sweep has no caller, so each RUN generates one correlation id (marked system:run:), shared by every event the
// run emits and used as the causation id. Two runs differ; EVENT_STRICT_PAYLOAD=true no longer quarantines sweep events;
// human-triggered events keep the caller's correlation.
func TestSweepRun_SystemCorrelation_SharedPerRun_AndStrictModeAccepts(t *testing.T) {
	events.SetResidencyRegion("test-region")
	admin := freshTestDB(t)
	pool := storePool(t, admin)
	ps := store.NewPgStore(pool)
	cs := containment.NewStore(pool)
	bg := context.Background()
	ctxA := middleware.WithTenant(bg, "tenant-a")
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }

	p1 := newPermit(t, ps, ctxA, true, "2026-07-01")
	p2 := newPermit(t, ps, ctxA, true, "2026-07-01")
	cls := containment.ClassPermitEvidenceVerification
	sw1 := ctEngage(t, cs, ctxTenant("tenant-a"), "le-1", cls)
	sw2 := ctEngage(t, cs, ctxTenant("tenant-b"), "le-9", cls)
	tw := tengage(t, cs, "tenant-a")

	type ev struct{ corr, cause, actor string }
	read := func(eventType, aggregateID string) ev {
		t.Helper()
		var b []byte
		if err := admin.QueryRow(bg, `SELECT payload FROM outbox_events WHERE event_type=$1 AND aggregate_id=$2`, eventType, aggregateID).Scan(&b); err != nil {
			t.Fatalf("%s %s: %v", eventType, aggregateID, err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		s := func(k string) string { v, _ := m[k].(string); return v }
		return ev{s("correlationid"), s("causationid"), s("actor_id")}
	}
	mustSystem := func(e ev, actor string) {
		t.Helper()
		if !strings.HasPrefix(e.corr, events.SystemRunPrefix) || len(e.corr) != len(events.SystemRunPrefix)+36 {
			t.Fatalf("correlation %q is not a system run id", e.corr)
		}
		if e.cause != e.corr {
			t.Fatalf("causation %q, want the run id %q", e.cause, e.corr)
		}
		if actor != "" && e.actor != actor {
			t.Fatalf("actor %q, want the existing system marker %q", e.actor, actor)
		}
	}

	// run 1 and run 2 of the permit date sweep
	if n, err := ps.SweepPermitDates(bg, day("2026-05-10"), 100); err != nil || n != 2 {
		t.Fatalf("run 1 = %d, %v", n, err)
	}
	if n, err := ps.SweepPermitDates(bg, day("2026-07-05"), 100); err != nil || n != 2 {
		t.Fatalf("run 2 = %d, %v", n, err)
	}
	r1a, r1b := read("permit.renewal_due", p1.PermitID), read("permit.renewal_due", p2.PermitID)
	r2a, r2b := read("permit.expired", p1.PermitID), read("permit.expired", p2.PermitID)
	for _, e := range []ev{r1a, r1b, r2a, r2b} {
		mustSystem(e, store.PermitSweepActor)
	}
	if r1a.corr != r1b.corr || r2a.corr != r2b.corr {
		t.Fatalf("events of one run carry different ids: %v %v / %v %v", r1a, r1b, r2a, r2b)
	}
	if r1a.corr == r2a.corr {
		t.Fatal("two runs share a correlation id")
	}

	// containment: one due-soon run (two entity switches + one tenant-wide), then one overdue run
	if n, err := cs.SweepDueSoonReviews(bg, time.Now(), 25*time.Hour, 100); err != nil || n != 3 {
		t.Fatalf("due-soon = %d, %v", n, err)
	}
	if n, err := cs.SweepOverdueReviews(bg, time.Now().Add(48*time.Hour), 100); err != nil || n != 3 {
		t.Fatalf("overdue = %d, %v", n, err)
	}
	d1, d2 := read(containment.EventReviewDueSoon, sw1.SwitchID), read(containment.EventReviewDueSoon, sw2.SwitchID)
	o1, o2 := read(containment.EventReviewOverdue, sw1.SwitchID), read(containment.EventReviewOverdue, sw2.SwitchID)
	for _, e := range []ev{d1, d2, o1, o2} {
		mustSystem(e, containment.ReviewSweepActor)
	}
	if d1.corr != d2.corr || o1.corr != o2.corr || d1.corr == o1.corr {
		t.Fatalf("per-run ids wrong: due-soon %v %v overdue %v %v", d1, d2, o1, o2)
	}
	if td := read(containment.EventTenantReviewDueSoon, tw.TenantSwitchID); td.corr != d1.corr || td.actor != containment.ReviewSweepActor {
		t.Fatalf("tenant-wide event of the same run: %v, want id %s", td, d1.corr)
	}
	// the audit row records the same run id
	var auditCorr string
	if err := admin.QueryRow(bg, `SELECT correlation_id FROM legal_containment_audit WHERE switch_id=$1 AND action='REVIEW_DUE_SOON'`, sw1.SwitchID).Scan(&auditCorr); err != nil || auditCorr != d1.corr {
		t.Fatalf("audit correlation %q (%v), want %q", auditCorr, err, d1.corr)
	}

	// human-triggered events are untouched
	h := read("permit.issued", p1.PermitID)
	if h.corr != "corr-1" || h.cause != "corr-1" || h.actor != "legal-1" {
		t.Fatalf("human event changed: %+v", h)
	}
	he := read("containment.switch.engaged", sw1.SwitchID)
	if he.corr != "corr-appr-1" || strings.HasPrefix(he.corr, events.SystemRunPrefix) {
		t.Fatalf("human containment event changed: %+v", he)
	}

	// strict mode: no sweep event is quarantined
	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	pub := events.NewKafkaPublisherWithWriter(&captureWriter{}, zap.NewNop())
	relay := outbox.NewRelay(pool, pub, 0, 0, zap.NewNop())
	for i := 0; i < 20 && relay.RelayOnce(bg) > 0; i++ {
	}
	var quarantined, published int
	if err := admin.QueryRow(bg, `SELECT count(*) FILTER (WHERE quarantined_at IS NOT NULL), count(*) FILTER (WHERE published_at IS NOT NULL)
		FROM outbox_events WHERE actor_id LIKE 'system:%'`).Scan(&quarantined, &published); err != nil {
		t.Fatal(err)
	}
	if quarantined != 0 || published != 4+3+3+0 {
		t.Fatalf("sweep events under strict mode: quarantined=%d published=%d", quarantined, published)
	}
}
