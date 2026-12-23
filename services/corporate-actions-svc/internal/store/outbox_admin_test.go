package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"zoiko.io/corporate-actions-svc/internal/domain"
	"zoiko.io/corporate-actions-svc/internal/outbox"
	"zoiko.io/corporate-actions-svc/internal/store"
)

// parkOne writes one event and fails its delivery with a permanent error, so the test also proves the relay is
// what quarantines it.
func parkOne(t *testing.T, f *shareFixture, pool *pgxpool.Pool, code string) string {
	t.Helper()
	ctx := store.WithDrafts(f.ctx, draft("share_class.created", "shc-"+code))
	if err := f.s.CreateShareClass(ctx, &domain.ShareClass{LegalEntityID: "le-1", ClassCode: code, Name: code, AuthorizedQuantity: 10, CreatedBy: "secretary"}); err != nil {
		t.Fatal(err)
	}
	outbox.NewRelay(pool, &pub{err: outbox.Permanent(errors.New("broker down"))}, time.Second, 10, nil).RelayOnce(context.Background())
	rows := outboxRows(t, pool)
	return rows[len(rows)-1].ID
}

func TestOutboxAdmin_ListShowsParkedEventsOfTheTenantAndEntityOnly(t *testing.T) {
	f, pool := outboxShareFixture(t)
	id := parkOne(t, f, pool, "PREF")

	got, err := f.s.ListParkedOutboxEvents(f.ctx, "le-1", "", 50, 0)
	if err != nil || len(got) != 1 {
		t.Fatalf("list: %v %v", got, err)
	}
	p := got[0]
	if p.OutboxEventID != id || p.EventType != "share_class.created" || p.Attempts != 1 || p.QuarantineReason != "PERMANENT_DELIVERY_ERROR" ||
		p.LastError == nil || *p.LastError != "broker down" || p.ParkedAt == nil || p.LegalEntityID != "le-1" || p.Requeues != 0 {
		t.Fatalf("parked event: %+v", p)
	}
	if p.AgeSeconds < 0 {
		t.Fatalf("age: %d", p.AgeSeconds)
	}
	if other, _ := f.s.ListParkedOutboxEvents(f.ctx, "le-2", "", 50, 0); len(other) != 0 {
		t.Fatalf("another legal entity's list showed it: %v", other)
	}
	if other, _ := f.s.ListParkedOutboxEvents(tenantCtx("tenant-b"), "le-1", "", 50, 0); len(other) != 0 {
		t.Fatalf("another tenant saw it: %v", other)
	}
	// an event still being retried, or already delivered, is not parked
	ctx := store.WithDrafts(f.ctx, draft("share_class.created", "shc-live"))
	if err := f.s.CreateShareClass(ctx, &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "LIVE", Name: "L", AuthorizedQuantity: 1, CreatedBy: "secretary"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.s.ListParkedOutboxEvents(f.ctx, "le-1", "", 50, 0); len(got) != 1 {
		t.Fatalf("an unparked event was listed: %v", got)
	}
}

func TestOutboxAdmin_RequeueResetsTheEventRecordsTheAuditAndDeliveryResumes(t *testing.T) {
	f, pool := outboxShareFixture(t)
	id := parkOne(t, f, pool, "PREF")

	x, err := f.s.RequeueOutboxEvent(f.ctx, id, " broker fixed ", " INC-42 ", "ops-1", "", rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if x.OutboxEventID != id || x.AttemptsBefore != 1 || x.Reason != "broker fixed" || x.EvidenceRef == nil ||
		*x.EvidenceRef != "INC-42" || x.RequestedBy != "ops-1" || x.LegalEntityID != "le-1" || x.LastError == nil || *x.LastError != "broker down" || x.ParkedAt == nil {
		t.Fatalf("requeue record: %+v", x)
	}
	var attempts int
	var lastErr, parked interface{}
	if err := pool.QueryRow(context.Background(), `SELECT publish_attempts, last_error, parked_at FROM outbox_events WHERE outbox_event_id::text = $1`, id).Scan(&attempts, &lastErr, &parked); err != nil {
		t.Fatal(err)
	}
	var q interface{}
	if err := pool.QueryRow(context.Background(), `SELECT quarantined_at FROM outbox_events WHERE outbox_event_id::text = $1`, id).Scan(&q); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || lastErr != nil || parked != nil || q != nil {
		t.Fatalf("the event was not reset: %d %v %v", attempts, lastErr, parked)
	}
	if got, _ := f.s.ListParkedOutboxEvents(f.ctx, "le-1", "", 50, 0); len(got) != 0 {
		t.Fatalf("still listed as parked: %v", got)
	}

	// the relay picks it up again and delivers it, with the redrive's own audit event behind it
	up := &pub{}
	if n := outbox.NewRelay(pool, up, time.Second, 10, nil).RelayOnce(context.Background()); n != 2 || len(up.calls) != 2 || up.calls[0] != id {
		t.Fatalf("delivery did not resume: %d %v", n, up.calls)
	}

	// it is delivered now, so it cannot be requeued again, and the audit row is still there
	if _, err := f.s.RequeueOutboxEvent(f.ctx, id, "again", "", "ops-1", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotParked) {
		t.Fatalf("want not parked, got %v", err)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_requeues`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit rows: %d %v", n, err)
	}
}

func TestOutboxAdmin_RequeueRefusals(t *testing.T) {
	f, pool := outboxShareFixture(t)
	id := parkOne(t, f, pool, "PREF")

	if _, err := f.s.RequeueOutboxEvent(f.ctx, "00000000-0000-0000-0000-000000000000", "r", "", "ops", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("unknown id: %v", err)
	}
	if _, err := f.s.RequeueOutboxEvent(f.ctx, "not-a-uuid", "r", "", "ops", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("malformed id: %v", err)
	}
	// another tenant cannot see, resolve or requeue it
	if _, err := f.s.RequeueOutboxEvent(tenantCtx("tenant-b"), id, "r", "", "ops", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("other tenant requeue: %v", err)
	}
	if _, err := f.s.OutboxEventEntity(tenantCtx("tenant-b"), id); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("other tenant entity lookup: %v", err)
	}
	if e, err := f.s.OutboxEventEntity(f.ctx, id); err != nil || e != "le-1" {
		t.Fatalf("entity lookup: %q %v", e, err)
	}
	if _, err := f.s.RequeueOutboxEvent(f.ctx, id, "  ", "", "ops", "", rdPolicy); err == nil {
		t.Fatal("a blank reason was accepted")
	}

	// an event still being retried is not parked
	ctx := store.WithDrafts(f.ctx, draft("share_class.created", "shc-live"))
	if err := f.s.CreateShareClass(ctx, &domain.ShareClass{LegalEntityID: "le-1", ClassCode: "LIVE", Name: "L", AuthorizedQuantity: 1, CreatedBy: "secretary"}); err != nil {
		t.Fatal(err)
	}
	rows := outboxRows(t, pool)
	live := rows[len(rows)-1].ID
	if _, err := f.s.RequeueOutboxEvent(f.ctx, live, "r", "", "ops", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotParked) {
		t.Fatalf("a live event: %v", err)
	}

	// an event that names no legal entity cannot be authorized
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
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows = outboxRows(t, pool)
	orphan := rows[len(rows)-1].ID
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_events SET quarantined_at = now(), quarantine_reason = $1 WHERE outbox_event_id::text = $2`, "test", orphan); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.OutboxEventEntity(f.ctx, orphan); !errors.Is(err, store.ErrOutboxEventNoEntity) {
		t.Fatalf("no-entity lookup: %v", err)
	}
	if _, err := f.s.RequeueOutboxEvent(f.ctx, orphan, "r", "", "ops", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNoEntity) {
		t.Fatalf("no-entity requeue: %v", err)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox_requeues`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a refused requeue left audit rows: %d %v", n, err)
	}
}

func TestOutboxAdmin_TheRequeueAuditIsAppendOnly(t *testing.T) {
	f, pool := outboxShareFixture(t)
	id := parkOne(t, f, pool, "PREF")
	if _, err := f.s.RequeueOutboxEvent(f.ctx, id, "fixed", "", "ops", "", rdPolicy); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE outbox_requeues SET reason = 'x'`); err == nil {
		t.Fatal("an audit row was updated")
	}
	if _, err := pool.Exec(context.Background(), `DELETE FROM outbox_requeues`); err == nil {
		t.Fatal("an audit row was deleted")
	}
	if _, err := pool.Exec(context.Background(), `INSERT INTO outbox_requeues (tenant_id, outbox_event_id, legal_entity_id, event_type, attempts_before, reason, requested_by)
		VALUES ('tenant-a', $1::uuid, 'le-1', 'x', 10, '   ', 'ops')`, id); err == nil {
		t.Fatal("a blank reason was stored")
	}
}
