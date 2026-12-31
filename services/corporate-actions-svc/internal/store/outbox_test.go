package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/outbox"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// applyOutbox (re)creates outbox_events on a pool whose other tables are already in place.
func applyOutbox(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS outbox_redrive_decisions, outbox_redrive_requests, outbox_requeues, outbox_events CASCADE; DROP FUNCTION IF EXISTS corp_outbox_requeue_immutable()`)
	_, filename, _, _ := runtime.Caller(0)
	for _, name := range []string{"000010_outbox_events.up.sql", "000012_outbox_requeues.up.sql", "000016_durable_outbox_delivery.up.sql", "000018_outbox_governed_redrive.up.sql"} {
		sql, err := os.ReadFile(filepath.Join(filepath.Dir(filename), "../../deployments/migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
}

type outboxRow struct {
	ID, Type, Aggregate, Entity, Actor string
	Published                          bool
	Attempts                           int
	Payload                            map[string]interface{}
}

func outboxRows(t *testing.T, pool *pgxpool.Pool) []outboxRow {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT outbox_event_id::text, event_type, aggregate_id, COALESCE(legal_entity_id,''),
		COALESCE(actor_id,''), published_at IS NOT NULL, publish_attempts, payload FROM outbox_events ORDER BY created_at, outbox_event_id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		var body []byte
		if err := rows.Scan(&r.ID, &r.Type, &r.Aggregate, &r.Entity, &r.Actor, &r.Published, &r.Attempts, &body); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &r.Payload); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func types(rows []outboxRow) []string {
	var out []string
	for _, r := range rows {
		out = append(out, r.Type)
	}
	return out
}

func outboxShareFixture(t *testing.T) (*shareFixture, *pgxpool.Pool) {
	t.Helper()
	pool := openSharePool(t)
	applyOutbox(t, pool)
	f := &shareFixture{s: store.NewPgStore(pool), ctx: tenantCtx("tenant-a")}
	c := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "ORD", Name: "Ordinary", AuthorizedQuantity: 1000, VotingRights: true, CreatedBy: "secretary"}
	if err := f.s.CreateShareClass(f.ctx, c); err != nil {
		t.Fatal(err)
	}
	f.class = c
	return f, pool
}

func draft(eventType, id string) store.EventDraft {
	return store.EventDraft{EventType: eventType, AggregateID: id, LegalEntityID: "le-1", ActorID: "secretary", CorrelationID: "corr-1",
		Payload: map[string]string{"k": "v"}}
}

// The event is written in the same transaction as the change, with the envelope the direct publish used to send, and
// the outbox id as its stable event_id.
func TestOutbox_TheEventCommitsWithTheChange(t *testing.T) {
	f, pool := outboxShareFixture(t)
	ctx := store.WithEvents(f.ctx, func(c *domain.ShareClass) []store.EventDraft {
		return []store.EventDraft{draft("share_class.created", c.ShareClassID)}
	})
	c := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "PREF", Name: "Preference", AuthorizedQuantity: 10, CreatedBy: "secretary"}
	if err := f.s.CreateShareClass(ctx, c); err != nil {
		t.Fatal(err)
	}
	rows := outboxRows(t, pool)
	if len(rows) != 1 {
		t.Fatalf("want one event, got %v", types(rows))
	}
	r := rows[0]
	if r.Type != "share_class.created" || r.Aggregate != c.ShareClassID || r.Entity != "le-1" || r.Actor != "secretary" || r.Published {
		t.Fatalf("row: %+v", r)
	}
	p := r.Payload
	if p["event_id"] != "evt-"+r.ID || p["event_type"] != "share_class.created" || p["source_service"] != "corporate-actions-svc" ||
		p["event_version"] != "1.0" || p["schema_version"] != "1.0" || p["tenant_id"] != "tenant-a" || p["action_id"] != c.ShareClassID ||
		p["legal_entity_id"] != "le-1" || p["actor_id"] != "secretary" || p["correlation_id"] != "corr-1" || p["occurred_at"] == nil {
		t.Fatalf("envelope: %+v", p)
	}
}

// A change that fails leaves no event behind, and an event inserted in a transaction that rolls back is gone.
func TestOutbox_ARolledBackChangeDropsItsEvent(t *testing.T) {
	f, pool := outboxShareFixture(t)
	ctx := store.WithEvents(f.ctx, func(c *domain.ShareClass) []store.EventDraft {
		return []store.EventDraft{draft("share_class.created", c.ShareClassID)}
	})
	dup := &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "ORD", Name: "Again", AuthorizedQuantity: 10, CreatedBy: "secretary"}
	if err := f.s.CreateShareClass(ctx, dup); !errors.Is(err, domain.ErrShareClassExists) {
		t.Fatalf("want a duplicate-class refusal, got %v", err)
	}
	if rows := outboxRows(t, pool); len(rows) != 0 {
		t.Fatalf("a refused change left events: %v", types(rows))
	}

	// the primitive itself: an insert inside a transaction that rolls back is not kept
	tx, err := pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), "SELECT set_config('app.tenant_id', 'tenant-a', true)"); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.Insert(context.Background(), tx, outbox.Event{AggregateType: "x", AggregateID: "a", EventType: "x.y", TenantID: "tenant-a", Payload: map[string]string{}}); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback(context.Background())
	if rows := outboxRows(t, pool); len(rows) != 0 {
		t.Fatalf("a rolled-back insert was kept: %v", types(rows))
	}
}

type pub struct {
	err   error
	calls []string
}

func (p *pub) PublishOutbox(_ context.Context, id, _ string, _ []byte) error {
	if p.err != nil {
		return p.err
	}
	p.calls = append(p.calls, id)
	return nil
}

// Delivery is at-least-once: a broker failure keeps the row and counts the attempt, a later success delivers it once,
// and a quarantined row is no longer polled but stays in the table.
func TestOutbox_RelayRetriesUntilTheBrokerAcceptsAndQuarantinedRowsStay(t *testing.T) {
	f, pool := outboxShareFixture(t)
	ctx := store.WithDrafts(f.ctx, draft("share_class.created", "shc-1"))
	if err := f.s.CreateShareClass(ctx, &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "PREF", Name: "Preference", AuthorizedQuantity: 10, CreatedBy: "secretary"}); err != nil {
		t.Fatal(err)
	}

	down := &pub{err: errors.New("broker down")}
	relay := outbox.NewRelay(pool, down, time.Second, 10, nil)
	if n := relay.RelayOnce(context.Background()); n != 0 {
		t.Fatalf("delivered %d while the broker was down", n)
	}
	rows := outboxRows(t, pool)
	if len(rows) != 1 || rows[0].Published || rows[0].Attempts != 1 {
		t.Fatalf("the failed attempt must be counted and the event kept: %+v", rows)
	}

	up := &pub{}
	relay = outbox.NewRelay(pool, up, time.Second, 10, nil)
	// the retry is on a stored backoff schedule; bring it forward
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET next_attempt_at = now() - interval '1 second' WHERE published_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if n := relay.RelayOnce(context.Background()); n != 1 || len(up.calls) != 1 {
		t.Fatalf("delivered %d, calls %v", n, up.calls)
	}
	if n := relay.RelayOnce(context.Background()); n != 0 || len(up.calls) != 1 {
		t.Fatalf("a delivered event was sent again: %d %v", n, up.calls)
	}
	if rows := outboxRows(t, pool); len(rows) != 1 || !rows[0].Published {
		t.Fatalf("delivered event not marked: %+v", rows)
	}

	// quarantined: still unpublished, never polled until an operator redrives it
	ctx2 := store.WithDrafts(f.ctx, draft("share_class.created", "shc-2"))
	if err := f.s.CreateShareClass(ctx2, &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "C", Name: "C", AuthorizedQuantity: 1, CreatedBy: "secretary"}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET quarantined_at = now(), quarantine_reason = $1 WHERE published_at IS NULL`, "test"); err != nil {
		t.Fatal(err)
	}
	up2 := &pub{}
	if n := outbox.NewRelay(pool, up2, time.Second, 10, nil).RelayOnce(context.Background()); n != 0 || len(up2.calls) != 0 {
		t.Fatalf("a quarantined event was polled: %d %v", n, up2.calls)
	}
	if rows := outboxRows(t, pool); len(rows) != 2 || rows[1].Published {
		t.Fatalf("the quarantined event must stay in the table, unpublished: %+v", rows)
	}
}

// Taking a transaction into effect announces it, and exactly the certified snapshots it made stale, in the same
// transaction (spec T08). A snapshot that is still current, or dated before the transaction, is not announced.
func TestOutbox_EffectAnnouncesTheTransactionAndTheSnapshotsItMadeStale(t *testing.T) {
	f, pool := outboxShareFixture(t)
	f.run(t, domain.ShareTxnIssue, 300, "", "alice", "2026-01-10")
	stale, err := f.s.CertifySnapshot(f.ctx, "le-1", "2026-06-30", "certifier")
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.s.CertifySnapshot(f.ctx, "le-1", "2026-02-01", "certifier")
	if err != nil {
		t.Fatal(err)
	}
	txn := f.propose(t, domain.ShareTxnIssue, 50, "", "carol", "2026-03-01")
	if _, err := f.s.ApproveShareTransaction(f.ctx, txn.TxnID, "approver"); err != nil {
		t.Fatal(err)
	}
	ctx := store.WithEvents(f.ctx, func(x *domain.ShareTransaction) []store.EventDraft {
		return []store.EventDraft{draft("shares.issued", x.TxnID)}
	})
	ctx = store.WithEvents(ctx, func(st store.StaleSnapshots) []store.EventDraft {
		var out []store.EventDraft
		for _, sn := range st.Snapshots {
			out = append(out, draft("ownership_snapshot.invalidated", sn.SnapshotID))
		}
		return out
	})
	if _, err := f.s.EffectShareTransaction(ctx, txn.TxnID, "secretary"); err != nil {
		t.Fatal(err)
	}
	rows := outboxRows(t, pool)
	if len(rows) != 2 || rows[0].Type != "shares.issued" || rows[1].Type != "ownership_snapshot.invalidated" || rows[1].Aggregate != stale.SnapshotID {
		t.Fatalf("want the transaction then only the 30 June snapshot (not %s dated before it): %+v", before.SnapshotID, rows)
	}
}

// The officer term sweep writes its event with the notice it records, only when it records one.
func TestOutbox_TheSweepNoticeAndItsEventAreRecordedTogetherOnce(t *testing.T) {
	f := newOfficerFixture(t)
	applyOutbox(t, f.pool)
	day := func(v string) time.Time { d, _ := time.Parse("2006-01-02", v); return d }
	a := f.appoint(t, f.propose(t, "alice", domain.OfficeDirector, "Director", "2026-01-01", "2026-06-30"))
	due, err := f.s.ListTermsDue(context.Background(), day("2026-07-05"), 10)
	if err != nil || len(due) != 1 {
		t.Fatalf("due: %v %v", due, err)
	}
	ctx := store.WithDrafts(context.Background(), store.EventDraft{EventType: "office_appointment.term_expired", AggregateID: a.AppointmentID,
		LegalEntityID: "le-1", ActorID: store.OfficerSweepActor, Payload: map[string]string{"basis": "SCHEDULED_TERM_END"}})
	if ok, err := f.s.RecordTermNotice(ctx, due[0], day("2026-07-05")); err != nil || !ok {
		t.Fatalf("record: %v %v", ok, err)
	}
	if ok, _ := f.s.RecordTermNotice(ctx, due[0], day("2026-07-05")); ok {
		t.Fatal("recorded twice")
	}
	rows := outboxRows(t, f.pool)
	if len(rows) != 1 || rows[0].Type != "office_appointment.term_expired" || rows[0].Actor != store.OfficerSweepActor {
		t.Fatalf("want exactly one sweep event: %+v", rows)
	}
}
