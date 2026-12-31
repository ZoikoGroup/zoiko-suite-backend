package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"zoiko.io/esignature-integration-svc/internal/middleware"
	"zoiko.io/esignature-integration-svc/internal/outbox"
	"zoiko.io/esignature-integration-svc/internal/provider"
	"zoiko.io/esignature-integration-svc/internal/store"
)

// Q16 governed redrive, against a real Postgres. The test database role is a superuser, so row-level security is NOT
// exercised here: tenant isolation below rests on the explicit tenant_id predicates of the queries, not on RLS.

type rdEnv struct {
	pool   *pgxpool.Pool
	st     *store.PgStore
	tenant string
	entity string
}

func newRDEnv(t *testing.T) *rdEnv {
	t.Helper()
	pool := openAdminPool(t)
	return &rdEnv{pool: pool, st: store.NewPgStore(pool), tenant: "t-" + uuid.NewString()[:8], entity: "le-" + uuid.NewString()[:8]}
}

func (e *rdEnv) ctx() context.Context { return middleware.WithTenant(context.Background(), e.tenant) }
func (e *rdEnv) ctxOf(tenant string) context.Context {
	return middleware.WithTenant(context.Background(), tenant)
}

var rdPolicy = store.RedrivePolicy{DirectLimit: 3, ApprovalTTL: time.Hour, MaxRows: 50, ConsumerInboxConfirmed: true}

// seed inserts one outbox row; state is "quarantined", "stranded" (the old cap's rows), "retrying" or "published".
func (e *rdEnv) seed(t *testing.T, tenant, entity, eventType, state string) string {
	t.Helper()
	id := uuid.NewString()
	var q, reason, class any
	var attempts int
	var pub any
	switch state {
	case "quarantined":
		q, reason, class, attempts = time.Now().Add(-time.Hour), "PERMANENT_DELIVERY_ERROR", "PERMANENT", 1
	case "stranded":
		q, reason, class, attempts = time.Now().Add(-time.Hour), "LEGACY_ATTEMPT_CAP_STRANDED", "TRANSIENT", 10
	case "retrying":
		class, attempts = "TRANSIENT", 4
	case "published":
		pub = time.Now()
	}
	if _, err := e.pool.Exec(context.Background(), `
		INSERT INTO outbox_events (outbox_event_id, aggregate_type, aggregate_id, event_type, tenant_id, legal_entity_id, payload,
		                           publish_attempts, last_error, last_error_class, quarantined_at, quarantine_reason, published_at, next_attempt_at)
		VALUES ($1,'agg',$2,$3,$4,$5,$6::jsonb,$7,'boom',$8,$9,$10,$11, now() + interval '1 day')`,
		id, "agg-"+id[:8], eventType, tenant, entity, `{"k":"`+id+`"}`, attempts, class, q, reason, pub); err != nil {
		t.Fatalf("seed: %v", err)
	}
	time.Sleep(2 * time.Millisecond) // distinct created_at
	return id
}

type rowState struct {
	Published, Quarantined bool
	Attempts               int
	Reason, Lease          string
	DueNow                 bool
	Payload                string
	CreatedAt              time.Time
	EventType, Aggregate   string
}

func (e *rdEnv) state(t *testing.T, id string) rowState {
	t.Helper()
	var s rowState
	if err := e.pool.QueryRow(context.Background(), `
		SELECT published_at IS NOT NULL, quarantined_at IS NOT NULL, publish_attempts, COALESCE(quarantine_reason,''), COALESCE(lease_owner,''),
		       next_attempt_at <= clock_timestamp(), payload::text, created_at, event_type, aggregate_id
		  FROM outbox_events WHERE outbox_event_id = $1::uuid`, id).
		Scan(&s.Published, &s.Quarantined, &s.Attempts, &s.Reason, &s.Lease, &s.DueNow, &s.Payload, &s.CreatedAt, &s.EventType, &s.Aggregate); err != nil {
		t.Fatal(err)
	}
	return s
}

func (e *rdEnv) count(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestRedrive_SingleRowRequeue_PreservesOriginalAndAudits(t *testing.T) {
	e := newRDEnv(t)
	id := e.seed(t, e.tenant, e.entity, "thing.created", "stranded")
	before := e.state(t, id)

	x, err := e.st.RequeueOutboxEvent(e.ctx(), id, "broker fixed", "INC-7", "op-1", "corr-1", rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if x.OutboxEventID != id || x.RequestedBy != "op-1" || x.AttemptsBefore != 10 || x.RedriveID == nil || x.ApprovedBy != nil || x.Reason != "broker fixed" {
		t.Fatalf("audit record: %+v", x)
	}
	after := e.state(t, id)
	if after.Published || after.Quarantined || after.Attempts != 0 || after.Lease != "" || !after.DueNow {
		t.Fatalf("not back in the queue: %+v", after)
	}
	// original id (the key), payload, creation time, type and aggregate are untouched
	if after.Payload != before.Payload || !after.CreatedAt.Equal(before.CreatedAt) || after.EventType != before.EventType || after.Aggregate != before.Aggregate {
		t.Fatalf("event content changed:\nbefore %+v\nafter  %+v", before, after)
	}
	// who / why / how many, append-only
	var by, reason string
	var requested, requeued, skipped int
	var mode string
	if err := e.pool.QueryRow(context.Background(), `SELECT r.requested_by, r.reason, r.requested_count, r.mode, d.requeued_count, d.skipped_count
		FROM outbox_redrive_requests r JOIN outbox_redrive_decisions d USING (redrive_id) WHERE r.redrive_id = $1::uuid`, *x.RedriveID).
		Scan(&by, &reason, &requested, &mode, &requeued, &skipped); err != nil {
		t.Fatal(err)
	}
	if by != "op-1" || reason != "broker fixed" || requested != 1 || requeued != 1 || skipped != 0 || mode != "DIRECT" {
		t.Fatalf("redrive record: %s %s %d %d %d %s", by, reason, requested, requeued, skipped, mode)
	}
	// the audit event went to the outbox with a canonical type
	var typ string
	if err := e.pool.QueryRow(context.Background(), `SELECT payload->>'type' FROM outbox_events WHERE tenant_id = $1 AND event_type = 'outbox.redrive_executed'`, e.tenant).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	if typ != "com.zoikosuite.legal.esignature-outbox-redrive.executed" {
		t.Fatalf("canonical type %q", typ)
	}
}

func TestRedrive_RefusesPublishedRetryingAndUnknownRows(t *testing.T) {
	e := newRDEnv(t)
	for _, state := range []string{"published", "retrying"} {
		id := e.seed(t, e.tenant, e.entity, "thing.created", state)
		before := e.state(t, id)
		if _, err := e.st.RequeueOutboxEvent(e.ctx(), id, "why", "", "op-1", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotParked) {
			t.Fatalf("%s: want ErrOutboxEventNotParked, got %v", state, err)
		}
		if after := e.state(t, id); after != before {
			t.Fatalf("%s row changed: %+v -> %+v", state, before, after)
		}
	}
	if _, err := e.st.RequeueOutboxEvent(e.ctx(), uuid.NewString(), "why", "", "op-1", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("unknown: %v", err)
	}
	if _, err := e.st.RequeueOutboxEvent(e.ctx(), "not-a-uuid", "why", "", "op-1", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("bad id: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_requeues WHERE tenant_id = $1`, e.tenant); n != 0 {
		t.Fatalf("a refused redrive left %d audit rows", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_redrive_requests WHERE tenant_id = $1`, e.tenant); n != 0 {
		t.Fatalf("a refused redrive left %d request rows", n)
	}
}

func TestRedrive_WrongTenantAndWrongEntity(t *testing.T) {
	e := newRDEnv(t)
	id := e.seed(t, e.tenant, e.entity, "thing.created", "quarantined")
	other := "t-" + uuid.NewString()[:8]

	if _, err := e.st.OutboxEventEntity(e.ctxOf(other), id); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("entity lookup across tenants: %v", err)
	}
	if _, err := e.st.RequeueOutboxEvent(e.ctxOf(other), id, "why", "", "op-1", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("requeue across tenants: %v", err)
	}
	// a scoped request in the other tenant, or for another entity of this tenant, finds nothing
	req := store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "why", Actor: "op-1"}
	if _, err := e.st.RequestRedrive(e.ctxOf(other), req, rdPolicy); !errors.Is(err, store.ErrRedriveNothingEligible) {
		t.Fatalf("scoped request across tenants: %v", err)
	}
	req.Scope.LegalEntityID = "le-other"
	if _, err := e.st.RequestRedrive(e.ctx(), req, rdPolicy); !errors.Is(err, store.ErrRedriveNothingEligible) {
		t.Fatalf("scoped request for another entity: %v", err)
	}
	// an explicit id of another tenant is reported as ineligible, never redriven
	req = store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, EventIDs: []string{id}}, Reason: "why", Actor: "op-1"}
	if _, err := e.st.RequestRedrive(e.ctxOf(other), req, rdPolicy); !errors.Is(err, store.ErrRedriveNothingEligible) {
		t.Fatalf("explicit id across tenants: %v", err)
	}
	if st := e.state(t, id); !st.Quarantined {
		t.Fatal("the row was touched")
	}
	if _, err := e.st.GetRedrive(e.ctxOf(other), uuid.NewString()); !errors.Is(err, store.ErrRedriveNotFound) {
		t.Fatalf("get unknown: %v", err)
	}
	// a row that names no legal entity cannot be authorized
	var noEntity string = uuid.NewString()
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO outbox_events (outbox_event_id, aggregate_type, aggregate_id, event_type, tenant_id, legal_entity_id, payload, quarantined_at, quarantine_reason)
		VALUES ($1,'agg','a','x.y',$2,NULL,'{}'::jsonb, now(), 'PERMANENT_DELIVERY_ERROR')`, noEntity, e.tenant); err == nil {
		if _, err := e.st.OutboxEventEntity(e.ctx(), noEntity); !errors.Is(err, store.ErrOutboxEventNoEntity) {
			t.Fatalf("no-entity row: %v", err)
		}
	} // a service whose column is NOT NULL cannot hold such a row at all
}

func TestRedrive_DirectScopedByTypeAgeAndIDs(t *testing.T) {
	e := newRDEnv(t)
	a1 := e.seed(t, e.tenant, e.entity, "thing.created", "quarantined")
	a2 := e.seed(t, e.tenant, e.entity, "thing.created", "stranded")
	b1 := e.seed(t, e.tenant, e.entity, "thing.closed", "quarantined")
	pub := e.seed(t, e.tenant, e.entity, "thing.created", "published")

	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{
		Scope: store.RedriveScope{LegalEntityID: e.entity, EventType: "thing.created"}, Reason: "fixed", EvidenceRef: "INC-1", Actor: "op-1", CorrelationID: "c-1",
	}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Mode != "DIRECT" || rd.Status != "EXECUTED" || rd.RequestedCount != 2 || rd.RequeuedCount == nil || *rd.RequeuedCount != 2 || *rd.SkippedCount != 0 {
		t.Fatalf("direct redrive: %+v", rd)
	}
	if len(rd.EventIDs) != 2 || rd.EventIDs[0] != a1 || rd.EventIDs[1] != a2 {
		t.Fatalf("frozen ids in relay order: %v (want %s, %s)", rd.EventIDs, a1, a2)
	}
	if e.state(t, a1).Quarantined || e.state(t, a2).Quarantined || !e.state(t, b1).Quarantined || e.state(t, pub).Quarantined {
		t.Fatal("scope leaked: only the thing.created quarantined rows may have moved")
	}
	if !e.state(t, pub).Published {
		t.Fatal("published row changed")
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_requeues WHERE redrive_id = $1::uuid AND requested_by = 'op-1' AND approved_by IS NULL`, rd.RedriveID); n != 2 {
		t.Fatalf("per-event audit rows: %d", n)
	}
	// an explicit id list: the eligible id is redriven, the published one is reported as ineligible, not touched
	rd2, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{
		Scope: store.RedriveScope{LegalEntityID: e.entity, EventIDs: []string{b1, pub}}, Reason: "again", Actor: "op-2",
	}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if rd2.RequestedCount != 1 || len(rd2.IneligibleEventIDs) != 1 || rd2.IneligibleEventIDs[0] != pub || e.state(t, b1).Quarantined {
		t.Fatalf("id-list redrive: %+v", rd2)
	}
	// a minimum age that no row reaches matches nothing; a malformed id is invalid
	if _, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, OlderThanSeconds: 1}, Reason: "x", Actor: "op-1"}, rdPolicy); !errors.Is(err, store.ErrRedriveNothingEligible) {
		t.Fatalf("nothing quarantined is left: %v", err)
	}
	if _, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, EventIDs: []string{"nope"}}, Reason: "x", Actor: "op-1"}, rdPolicy); !errors.Is(err, store.ErrRedriveInvalid) {
		t.Fatalf("malformed id: %v", err)
	}
	if _, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "  ", Actor: "op-1"}, rdPolicy); !errors.Is(err, store.ErrRedriveInvalid) {
		t.Fatalf("blank reason: %v", err)
	}
}

func TestRedrive_OlderThanUsesRowAge(t *testing.T) {
	e := newRDEnv(t)
	old := e.seed(t, e.tenant, e.entity, "thing.created", "quarantined")
	fresh := e.seed(t, e.tenant, e.entity, "thing.created", "quarantined")
	if _, err := e.pool.Exec(context.Background(), `UPDATE outbox_events SET created_at = now() - interval '2 hours' WHERE outbox_event_id = $1::uuid`, old); err != nil {
		t.Fatal(err)
	}
	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, OlderThanSeconds: 3600}, Reason: "old only", Actor: "op-1"}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if rd.RequestedCount != 1 || e.state(t, old).Quarantined || !e.state(t, fresh).Quarantined {
		t.Fatalf("age scope: %+v", rd)
	}
}

func (e *rdEnv) seedMany(t *testing.T, n int) []string {
	var ids []string
	for i := 0; i < n; i++ {
		ids = append(ids, e.seed(t, e.tenant, e.entity, "thing.created", "stranded"))
	}
	return ids
}

func TestRedrive_BulkNeedsASecondActor(t *testing.T) {
	e := newRDEnv(t)
	ids := e.seedMany(t, 5) // direct limit is 3
	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk fix", Actor: "maker"}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if rd.Mode != "BULK" || rd.Status != "PENDING_APPROVAL" || rd.RequestedCount != 5 || rd.RequeuedCount != nil {
		t.Fatalf("bulk request: %+v", rd)
	}
	for _, id := range ids {
		if !e.state(t, id).Quarantined {
			t.Fatal("a bulk request moved a row before approval")
		}
	}
	// the requester cannot approve or reject
	if _, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "maker", "", "", rdPolicy); !errors.Is(err, store.ErrRedriveSameActor) {
		t.Fatalf("same-actor approval: %v", err)
	}
	if _, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, false, "maker", "no", "", rdPolicy); !errors.Is(err, store.ErrRedriveSameActor) {
		t.Fatalf("same-actor rejection: %v", err)
	}
	if !e.state(t, ids[0]).Quarantined || e.count(t, `SELECT count(*) FROM outbox_redrive_decisions WHERE tenant_id = $1`, e.tenant) != 0 {
		t.Fatal("a refused approval changed state")
	}
	// the database refuses it too, whatever the application does
	_, err = e.pool.Exec(context.Background(), `INSERT INTO outbox_redrive_decisions (redrive_id, tenant_id, outcome, decided_by, requeued_count, skipped_count)
		VALUES ($1::uuid, $2, 'EXECUTED', 'maker', 5, 0)`, rd.RedriveID, e.tenant)
	if err == nil {
		t.Fatal("the trigger let the requester decide a bulk redrive")
	}

	got, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker", "approved", "corr-9", rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "EXECUTED" || got.DecidedBy == nil || *got.DecidedBy != "checker" || *got.RequeuedCount != 5 || *got.SkippedCount != 0 {
		t.Fatalf("approved: %+v", got)
	}
	for _, id := range ids {
		if s := e.state(t, id); s.Quarantined || s.Published || !s.DueNow {
			t.Fatalf("row not requeued: %+v", s)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_requeues WHERE redrive_id = $1::uuid AND requested_by = 'maker' AND approved_by = 'checker'`, rd.RedriveID); n != 5 {
		t.Fatalf("per-event audit rows name maker and checker: %d", n)
	}
	// once decided, never again
	if _, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker2", "", "", rdPolicy); !errors.Is(err, store.ErrRedriveAlreadyDecided) {
		t.Fatalf("second approval: %v", err)
	}
	if _, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, false, "checker2", "late", "", rdPolicy); !errors.Is(err, store.ErrRedriveAlreadyDecided) {
		t.Fatalf("rejection after approval: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_requeues WHERE redrive_id = $1::uuid`, rd.RedriveID); n != 5 {
		t.Fatalf("a second approval wrote audit rows: %d", n)
	}
	for _, typ := range []string{"outbox.redrive_requested", "outbox.redrive_executed"} {
		if e.count(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type = $2`, e.tenant, typ) != 1 {
			t.Fatalf("expected exactly one %s event", typ)
		}
	}
}

func TestRedrive_BulkRejectKeepsRowsQuarantined(t *testing.T) {
	e := newRDEnv(t)
	ids := e.seedMany(t, 4)
	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk", Actor: "maker"}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, false, "checker", "", "", rdPolicy); !errors.Is(err, store.ErrRedriveInvalid) {
		t.Fatalf("a rejection needs a note: %v", err)
	}
	got, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, false, "checker", "evidence is thin", "", rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "REJECTED" || *got.RequeuedCount != 0 {
		t.Fatalf("rejected: %+v", got)
	}
	for _, id := range ids {
		if !e.state(t, id).Quarantined {
			t.Fatal("a rejected redrive moved a row")
		}
	}
	if _, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker2", "", "", rdPolicy); !errors.Is(err, store.ErrRedriveAlreadyDecided) {
		t.Fatalf("approval after rejection: %v", err)
	}
	// another tenant cannot see or decide it
	other := "t-" + uuid.NewString()[:8]
	if _, err := e.st.DecideRedrive(e.ctxOf(other), rd.RedriveID, true, "checker", "", "", rdPolicy); !errors.Is(err, store.ErrRedriveNotFound) {
		t.Fatalf("decide across tenants: %v", err)
	}
}

func TestRedrive_BulkExpiryIsEnforcedByStoreAndDatabase(t *testing.T) {
	e := newRDEnv(t)
	e.seedMany(t, 4)
	p := rdPolicy
	p.ApprovalTTL = 700 * time.Millisecond
	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk", Actor: "maker"}, p)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(900 * time.Millisecond)
	got, err := e.st.GetRedrive(e.ctx(), rd.RedriveID)
	if err != nil || got.Status != "EXPIRED" {
		t.Fatalf("status after the window: %+v %v", got, err)
	}
	if _, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker", "", "", rdPolicy); !errors.Is(err, store.ErrRedriveExpired) {
		t.Fatalf("approval after expiry: %v", err)
	}
	if _, err := e.pool.Exec(context.Background(), `INSERT INTO outbox_redrive_decisions (redrive_id, tenant_id, outcome, decided_by, requeued_count, skipped_count)
		VALUES ($1::uuid, $2, 'EXECUTED', 'checker', 4, 0)`, rd.RedriveID, e.tenant); err == nil {
		t.Fatal("the trigger let an expired bulk redrive execute")
	}
	if e.count(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND quarantined_at IS NULL AND event_type = 'thing.created'`, e.tenant) != 0 {
		t.Fatal("rows moved after expiry")
	}
}

// A row the relay published between the request and the approval is skipped and counted, never reset.
func TestRedrive_ApprovalSkipsRowsPublishedOrRequeuedMeanwhile(t *testing.T) {
	e := newRDEnv(t)
	ids := e.seedMany(t, 5)
	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk", Actor: "maker"}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	// ids[0]: published by someone else; ids[1]: requeued by a single-row redrive
	if _, err := e.pool.Exec(context.Background(), `UPDATE outbox_events SET published_at = now() WHERE outbox_event_id = $1::uuid`, ids[0]); err != nil {
		t.Fatal(err)
	}
	pubBefore := e.state(t, ids[0])
	if _, err := e.st.RequeueOutboxEvent(e.ctx(), ids[1], "single", "", "op-3", "", rdPolicy); err != nil {
		t.Fatal(err)
	}
	got, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker", "", "", rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if *got.RequeuedCount != 3 || *got.SkippedCount != 2 {
		t.Fatalf("requeued/skipped: %d/%d", *got.RequeuedCount, *got.SkippedCount)
	}
	if after := e.state(t, ids[0]); after != pubBefore || !after.Published {
		t.Fatalf("the published row was reset: %+v", after)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_requeues WHERE outbox_event_id = $1::uuid`, ids[1]); n != 1 {
		t.Fatalf("the already-requeued row was requeued twice: %d", n)
	}
}

func TestRedrive_TooLargeAndPolicyGuards(t *testing.T) {
	e := newRDEnv(t)
	e.seedMany(t, 4)
	p := rdPolicy
	p.MaxRows = 3
	if _, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "x", Actor: "op"}, p); !errors.Is(err, store.ErrRedriveTooLarge) {
		t.Fatalf("scope above MaxRows: %v", err)
	}
	if _, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "x", Actor: "op"}, store.RedrivePolicy{}); !errors.Is(err, store.ErrRedriveInvalid) {
		t.Fatalf("no policy: %v", err)
	}
	// the database caps a direct redrive at its stored limit whatever the application says
	_, err := e.pool.Exec(context.Background(), `INSERT INTO outbox_redrive_requests (tenant_id, legal_entity_id, mode, scope, event_ids, requested_count, direct_limit, reason, requested_by, expires_at)
		VALUES ($1,$2,'DIRECT','{}'::jsonb, ARRAY[gen_random_uuid(),gen_random_uuid()], 2, 1, 'r', 'op', now() + interval '1 hour')`, e.tenant, e.entity)
	if err == nil {
		t.Fatal("a DIRECT redrive above its limit was accepted")
	}
}

func TestRedrive_AuditTablesAreAppendOnly(t *testing.T) {
	e := newRDEnv(t)
	id := e.seed(t, e.tenant, e.entity, "thing.created", "quarantined")
	x, err := e.st.RequeueOutboxEvent(e.ctx(), id, "why", "", "op-1", "", rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE outbox_redrive_requests SET reason = 'edited' WHERE redrive_id = $1::uuid`,
		`DELETE FROM outbox_redrive_requests WHERE redrive_id = $1::uuid`,
		`UPDATE outbox_redrive_decisions SET decided_by = 'someone' WHERE redrive_id = $1::uuid`,
		`DELETE FROM outbox_redrive_decisions WHERE redrive_id = $1::uuid`,
		`UPDATE outbox_requeues SET reason = 'edited' WHERE redrive_id = $1::uuid`,
		`DELETE FROM outbox_requeues WHERE redrive_id = $1::uuid`,
	} {
		if _, err := e.pool.Exec(context.Background(), q, *x.RedriveID); err == nil {
			t.Fatalf("append-only table accepted: %s", q)
		}
	}
}

// Only one of many concurrent requeues of the same row wins; the rest see it is no longer quarantined.
func TestRedrive_ConcurrentRequeuesOfOneRow(t *testing.T) {
	e := newRDEnv(t)
	id := e.seed(t, e.tenant, e.entity, "thing.created", "stranded")
	var ok, refused, other int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.st.RequeueOutboxEvent(e.ctx(), id, "race", "", "op-"+uuid.NewString()[:4], "", rdPolicy)
			switch {
			case err == nil:
				atomic.AddInt32(&ok, 1)
			case errors.Is(err, store.ErrOutboxEventNotParked):
				atomic.AddInt32(&refused, 1)
			default:
				atomic.AddInt32(&other, 1)
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 1 || refused != 7 || other != 0 {
		t.Fatalf("ok=%d refused=%d other=%d", ok, refused, other)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_requeues WHERE outbox_event_id = $1::uuid`, id); n != 1 {
		t.Fatalf("audit rows: %d", n)
	}
}

// Two checkers approving one bulk request at the same moment: one executes it, the other is told it is decided.
func TestRedrive_ConcurrentApprovalsExecuteOnce(t *testing.T) {
	e := newRDEnv(t)
	e.seedMany(t, 6)
	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk", Actor: "maker"}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	var ok, decided int32
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker-"+uuid.NewString()[:4], "", "", rdPolicy)
			switch {
			case err == nil:
				atomic.AddInt32(&ok, 1)
			case errors.Is(err, store.ErrRedriveAlreadyDecided):
				atomic.AddInt32(&decided, 1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 1 || decided != 5 {
		t.Fatalf("ok=%d decided=%d", ok, decided)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_requeues WHERE redrive_id = $1::uuid`, rd.RedriveID); n != 6 {
		t.Fatalf("audit rows: %d", n)
	}
}

type rdPub struct {
	mu   sync.Mutex
	seen []string
}

func (p *rdPub) PublishOutbox(_ context.Context, id, _ string, _ []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seen = append(p.seen, id)
	return nil
}

// The relay and a redrive running together: a redriven row is published once, under its ORIGINAL event id, and a
// redrive of a row the relay has already published is refused.
func TestRedrive_ConcurrentWithRelay_PublishesOriginalIDsOnce(t *testing.T) {
	e := newRDEnv(t)
	ids := e.seedMany(t, 6)
	live := e.seed(t, e.tenant, e.entity, "thing.live", "retrying") // keeps the relay busy meanwhile
	if _, err := e.pool.Exec(context.Background(), `UPDATE outbox_events SET next_attempt_at = now() - interval '1 second' WHERE outbox_event_id = $1::uuid`, live); err != nil {
		t.Fatal(err)
	}
	pub := &rdPub{}
	relay := outbox.NewRelay(e.pool, pub, time.Second, 50, zap.NewNop())

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				relay.RelayOnce(context.Background())
			}
		}
	}()
	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk", Actor: "maker"}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker", "", "", rdPolicy); err != nil {
		t.Fatal(err)
	}
	// wait until the relay has delivered every requeued row
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if e.count(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND published_at IS NULL AND event_type = 'thing.created'`, e.tenant) == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	close(stop)
	wg.Wait()

	pub.mu.Lock()
	defer pub.mu.Unlock()
	count := map[string]int{}
	for _, id := range pub.seen {
		count[id]++
	}
	for _, id := range ids {
		if count[id] != 1 {
			t.Fatalf("event %s published %d times (want exactly once under its original id)", id, count[id])
		}
		if !e.state(t, id).Published {
			t.Fatalf("event %s not marked published", id)
		}
	}
	// the relay has published them: a redrive now is refused and changes nothing
	before := e.state(t, ids[0])
	if _, err := e.st.RequeueOutboxEvent(e.ctx(), ids[0], "again", "", "op-1", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotParked) {
		t.Fatalf("redrive of a published row: %v", err)
	}
	if after := e.state(t, ids[0]); after != before {
		t.Fatalf("published row changed: %+v -> %+v", before, after)
	}
}

func TestRedrive_ListsAreTenantAndEntityScoped(t *testing.T) {
	e := newRDEnv(t)
	q := e.seed(t, e.tenant, e.entity, "thing.created", "quarantined")
	e.seed(t, e.tenant, e.entity, "thing.created", "retrying")
	e.seed(t, e.tenant, "le-other", "thing.created", "quarantined")
	e.seed(t, "t-"+uuid.NewString()[:8], e.entity, "thing.created", "quarantined")
	list, err := e.st.ListParkedOutboxEvents(e.ctx(), e.entity, "", 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].OutboxEventID != q || list[0].QuarantineReason == "" {
		t.Fatalf("parked list: %+v", list)
	}
	if l, _ := e.st.ListParkedOutboxEvents(e.ctx(), e.entity, "no.such.type", 50, 0); len(l) != 0 {
		t.Fatalf("event type filter: %+v", l)
	}
	if _, err := e.st.RequeueOutboxEvent(e.ctx(), q, "why", "", "op", "", rdPolicy); err != nil {
		t.Fatal(err)
	}
	rds, err := e.st.ListRedrives(e.ctx(), e.entity, "EXECUTED", 50, 0)
	if err != nil || len(rds) != 1 {
		t.Fatalf("redrives: %+v %v", rds, err)
	}
	if rds, _ := e.st.ListRedrives(e.ctx(), e.entity, "PENDING_APPROVAL", 50, 0); len(rds) != 0 {
		t.Fatalf("status filter: %+v", rds)
	}
	if rds, _ := e.st.ListRedrives(e.ctxOf("t-nobody"), e.entity, "", 50, 0); len(rds) != 0 {
		t.Fatalf("another tenant sees redrives: %+v", rds)
	}
}

// As the NOSUPERUSER NOBYPASSRLS app role, through the real store: the redrive tables are tenant-isolated by RLS (the
// other tests here run as the superuser, which bypasses RLS), a requeue by the app role really works, and an unscoped
// session or a cross-tenant insert is refused.
func TestRedrive_RLS_AsAppRole_TablesAreTenantIsolated(t *testing.T) {
	e := newRDEnv(t)
	app := appRolePool(t, e.pool)
	ast := store.NewPgStore(app)
	other := "t-other-" + uuid.NewString()[:8]
	ids := e.seedMany(t, 5) // 5 > DirectLimit 3: BULK
	oid := e.seed(t, other, e.entity, "thing.created", "quarantined")

	rd, err := ast.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk", Actor: "maker"}, rdPolicy)
	if err != nil || rd.Mode != store.RedriveModeBulk || len(rd.EventIDs) != len(ids) {
		t.Fatalf("bulk request as app role: %+v %v", rd, err)
	}
	// another tenant cannot see, list, get or decide it
	if _, err := ast.GetRedrive(e.ctxOf(other), rd.RedriveID); !errors.Is(err, store.ErrRedriveNotFound) {
		t.Fatalf("other tenant GetRedrive: %v", err)
	}
	if l, err := ast.ListRedrives(e.ctxOf(other), e.entity, "", 50, 0); err != nil || len(l) != 0 {
		t.Fatalf("other tenant ListRedrives: %v %v", l, err)
	}
	if _, err := ast.DecideRedrive(e.ctxOf(other), rd.RedriveID, true, "checker", "", "", rdPolicy); !errors.Is(err, store.ErrRedriveNotFound) {
		t.Fatalf("other tenant DecideRedrive: %v", err)
	}
	// the other tenant's row is untouched by the owner's redrive; a requeue of it by the owner is a 404
	if _, err := ast.RequeueOutboxEvent(e.ctx(), oid, "x", "", "op", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotFound) {
		t.Fatalf("cross-tenant requeue: %v", err)
	}
	// the checker, same tenant, executes it through RLS
	out, err := ast.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker", "ok", "", rdPolicy)
	if err != nil || out.Status != store.RedriveStatusExecuted || out.RequeuedCount == nil || *out.RequeuedCount != len(ids) {
		t.Fatalf("approve as app role: %+v %v", out, err)
	}

	// raw access as the app role: unscoped sees nothing in any of the three tables, scoped sees only its tenant
	for _, tbl := range []string{"outbox_redrive_requests", "outbox_redrive_decisions", "outbox_requeues"} {
		var n int
		if err := app.QueryRow(context.Background(), `SELECT count(*) FROM `+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: unscoped app session sees %d rows (err %v)", tbl, n, err)
		}
		for tenant, want := range map[string]bool{e.tenant: true, other: false} {
			tx, err := app.Begin(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(context.Background(), `SELECT set_config('app.tenant_id', $1, true)`, tenant); err != nil {
				t.Fatal(err)
			}
			var own, foreign int
			if err := tx.QueryRow(context.Background(), `SELECT count(*) FILTER (WHERE tenant_id = $1), count(*) FILTER (WHERE tenant_id <> $1) FROM `+tbl, tenant).Scan(&own, &foreign); err != nil {
				t.Fatal(err)
			}
			_ = tx.Rollback(context.Background())
			if foreign != 0 || (own > 0) != want {
				t.Fatalf("%s as %s: own=%d foreign=%d", tbl, tenant, own, foreign)
			}
		}
	}
	// a cross-tenant insert is refused by RLS WITH CHECK (42501), and the audit tables stay append-only for the role
	tx, err := app.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(context.Background(), `SELECT set_config('app.tenant_id', $1, true)`, e.tenant); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `SAVEPOINT s1`); err != nil {
		t.Fatal(err)
	}
	_, err = tx.Exec(context.Background(), `INSERT INTO outbox_redrive_requests (tenant_id, legal_entity_id, mode, scope, event_ids, requested_count, direct_limit, reason, requested_by, expires_at)
		VALUES ($1,'le','DIRECT','{}',ARRAY[gen_random_uuid()],1,3,'r','x', now() + interval '1 hour')`, other)
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Fatalf("cross-tenant insert into outbox_redrive_requests: %v", err)
	}
	if _, err := tx.Exec(context.Background(), `ROLLBACK TO SAVEPOINT s1`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(context.Background(), `DELETE FROM outbox_requeues`); err == nil {
		t.Fatal("outbox_requeues accepted a DELETE from the app role")
	}
}

// ZS-LEG-DEC-083 G4: dry run, rate limit, ceilings, frozen scope, idempotent requeue.

func TestRedrive_DryRunIsReadOnly(t *testing.T) {
	e := newRDEnv(t)
	ids := e.seedMany(t, 5) // direct limit is 3: a real request would be BULK
	pub := e.seed(t, e.tenant, e.entity, "thing.created", "published")
	eventsBefore := e.count(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1`, e.tenant)
	pv, err := e.st.PreviewRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, EventIDs: append(append([]string{}, ids...), pub)}, Actor: "maker"}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if !pv.DryRun || pv.Mode != "BULK" || !pv.RequiresApproval || pv.WouldRequeueCount != 5 || len(pv.EventIDs) != 5 ||
		len(pv.IneligibleEventIDs) != 1 || pv.IneligibleEventIDs[0] != pub || pv.DirectLimit != 3 || pv.ApprovalTTLSeconds != 3600 {
		t.Fatalf("preview: %+v", pv)
	}
	if e.count(t, `SELECT count(*) FROM outbox_redrive_requests WHERE tenant_id = $1`, e.tenant) != 0 ||
		e.count(t, `SELECT count(*) FROM outbox_requeues WHERE tenant_id = $1`, e.tenant) != 0 ||
		e.count(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1`, e.tenant) != eventsBefore {
		t.Fatal("a dry run recorded something")
	}
	for _, id := range ids {
		if s := e.state(t, id); !s.Quarantined || s.Attempts == 0 {
			t.Fatalf("a dry run changed a row: %+v", s)
		}
	}
	// a preview of a direct-sized scope says so, and nothing eligible is the same refusal as a real request
	if pv, err = e.st.PreviewRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, EventIDs: ids[:2]}}, rdPolicy); err != nil || pv.Mode != "DIRECT" || pv.RequiresApproval {
		t.Fatalf("direct preview: %+v %v", pv, err)
	}
	if _, err := e.st.PreviewRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, EventIDs: []string{pub}}}, rdPolicy); !errors.Is(err, store.ErrRedriveNothingEligible) {
		t.Fatalf("nothing eligible: %v", err)
	}
}

func TestRedrive_RateLimitPerActor(t *testing.T) {
	e := newRDEnv(t)
	p := rdPolicy
	p.RateLimit, p.RateWindow = 2, time.Hour
	req := func(actor string) error {
		e.seed(t, e.tenant, e.entity, "thing.created", "stranded")
		_, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "fix", Actor: actor}, p)
		return err
	}
	for i := 0; i < 2; i++ {
		if err := req("op"); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if err := req("op"); !errors.Is(err, store.ErrRedriveRateLimited) {
		t.Fatalf("third request: %v", err)
	}
	// a dry run takes no slot and is not limited; another actor has its own allowance
	if _, err := e.st.PreviewRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Actor: "op"}, p); err != nil {
		t.Fatalf("preview while limited: %v", err)
	}
	if _, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "fix", Actor: "other"}, p); err != nil {
		t.Fatalf("other actor: %v", err)
	}
	// the single-event requeue shares the limit
	id := e.seed(t, e.tenant, e.entity, "thing.created", "stranded")
	if _, err := e.st.RequeueOutboxEvent(e.ctx(), id, "fix", "", "op", "", p); !errors.Is(err, store.ErrRedriveRateLimited) {
		t.Fatalf("requeue while limited: %v", err)
	}
	if !e.state(t, id).Quarantined {
		t.Fatal("a rate-limited requeue moved the row")
	}
}

func TestRedrive_PolicyCeilings(t *testing.T) {
	e := newRDEnv(t)
	e.seedMany(t, 1)
	for name, mut := range map[string]func(*store.RedrivePolicy){
		"direct limit above 25": func(p *store.RedrivePolicy) { p.DirectLimit = 26 },
		"bulk above 500":        func(p *store.RedrivePolicy) { p.DirectLimit, p.MaxRows = 25, 501 },
		"approval above 24h":    func(p *store.RedrivePolicy) { p.ApprovalTTL = 24*time.Hour + time.Second },
	} {
		p := rdPolicy
		mut(&p)
		if _, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "x", Actor: "op"}, p); !errors.Is(err, store.ErrRedriveInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	ok := store.RedrivePolicy{DirectLimit: 25, ApprovalTTL: 24 * time.Hour, MaxRows: 500}
	if _, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "x", Actor: "op"}, ok); err != nil {
		t.Fatalf("the directive's own limits were refused: %v", err)
	}
}

func TestRedrive_ApprovalIsFrozenToTheRequestedRows(t *testing.T) {
	e := newRDEnv(t)
	frozen := e.seedMany(t, 5)
	rd, err := e.st.RequestRedrive(e.ctx(), store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity}, Reason: "bulk", Actor: "maker"}, rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	late := e.seedMany(t, 2) // quarantined after the request: not part of what the checker is asked to approve
	got, err := e.st.DecideRedrive(e.ctx(), rd.RedriveID, true, "checker", "ok", "", rdPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if *got.RequeuedCount != 5 || len(got.EventIDs) != 5 {
		t.Fatalf("approval: %+v", got)
	}
	for _, id := range frozen {
		if e.state(t, id).Quarantined {
			t.Fatal("a frozen row was not requeued")
		}
	}
	for _, id := range late {
		if !e.state(t, id).Quarantined {
			t.Fatal("approval reached a row outside the frozen scope")
		}
	}
}

func TestRedrive_SameRequestTwiceRequeuesOnce(t *testing.T) {
	e := newRDEnv(t)
	ids := e.seedMany(t, 2)
	req := store.RedriveRequest{Scope: store.RedriveScope{LegalEntityID: e.entity, EventIDs: ids}, Reason: "fix", Actor: "op"}
	if _, err := e.st.RequestRedrive(e.ctx(), req, rdPolicy); err != nil {
		t.Fatal(err)
	}
	if _, err := e.st.RequestRedrive(e.ctx(), req, rdPolicy); !errors.Is(err, store.ErrRedriveNothingEligible) {
		t.Fatalf("repeat: %v", err)
	}
	if _, err := e.st.RequeueOutboxEvent(e.ctx(), ids[0], "again", "", "op", "", rdPolicy); !errors.Is(err, store.ErrOutboxEventNotParked) {
		t.Fatalf("repeat single requeue: %v", err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_requeues WHERE tenant_id = $1`, e.tenant); n != 2 {
		t.Fatalf("requeue audit rows: %d", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type = 'outbox.redrive_executed'`, e.tenant); n != 1 {
		t.Fatalf("executed events: %d", n)
	}
}

// ZS-LEG-DEC-083 G4: a redrive never re-performs an external legal act. It republishes the stored event row, byte for
// byte, under its original id; it never calls a provider adapter (no new envelope send), never builds a new event
// and never re-runs a business command.

type rdSendCounter struct{ sends atomic.Int32 }

func (c *rdSendCounter) Name() string { return "DOCUSIGN" }
func (c *rdSendCounter) Send(context.Context, provider.SendRequest) (provider.SendResult, error) {
	c.sends.Add(1)
	return provider.SendResult{ExternalRef: "must-not-happen"}, nil
}

type rdCapture struct {
	mu       sync.Mutex
	ids      []string
	payloads map[string]string
}

func (p *rdCapture) PublishOutbox(_ context.Context, id, _ string, payload []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.payloads == nil {
		p.payloads = map[string]string{}
	}
	p.ids = append(p.ids, id)
	p.payloads[id] = string(payload)
	return nil
}

func TestRedrive_RepublishesStoredEventOnly_NeverSendsToProvider(t *testing.T) {
	e := newRDEnv(t)
	adapter := &rdSendCounter{}
	_ = provider.NewRegistry(adapter) // a configured provider exists; nothing in a redrive may reach it

	// a quarantined envelope.sent event, the kind whose redrive must not cause a second send
	id := e.seed(t, e.tenant, e.entity, "esignature.envelope.sent", "quarantined")
	var storedPayload, storedType, storedAgg string
	var storedCreated time.Time
	if err := e.pool.QueryRow(context.Background(), `SELECT payload::text, event_type, aggregate_id, created_at FROM outbox_events WHERE outbox_event_id = $1::uuid`, id).
		Scan(&storedPayload, &storedType, &storedAgg, &storedCreated); err != nil {
		t.Fatal(err)
	}
	eventsBefore := e.count(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type NOT LIKE 'outbox.redrive_%'`, e.tenant)

	if _, err := e.st.RequeueOutboxEvent(e.ctx(), id, "broker schema fixed", "INC-1", "op", "", rdPolicy); err != nil {
		t.Fatal(err)
	}
	pub := &rdCapture{}
	outbox.NewRelay(e.pool, pub, time.Second, 50, zap.NewNop()).RelayOnce(context.Background())

	pub.mu.Lock()
	defer pub.mu.Unlock()
	if adapter.sends.Load() != 0 {
		t.Fatalf("a redrive called the provider adapter %d time(s)", adapter.sends.Load())
	}
	if got, ok := pub.payloads[id]; !ok || len(pub.ids) < 1 {
		t.Fatalf("the stored event was not republished: %v", pub.ids)
	} else {
		var a, b any
		if json.Unmarshal([]byte(got), &a) != nil || json.Unmarshal([]byte(storedPayload), &b) != nil || !reflect.DeepEqual(a, b) {
			t.Fatalf("republished payload differs from the stored payload:\n got  %s\n want %s", got, storedPayload)
		}
	}
	for _, other := range pub.ids {
		if other != id && e.count(t, `SELECT count(*) FROM outbox_events WHERE outbox_event_id = $1::uuid AND event_type LIKE 'outbox.redrive_%'`, other) == 0 {
			t.Fatalf("the relay published an event that is neither the redriven row nor a redrive audit event: %s", other)
		}
	}
	// no new business event was created, and the row is the same row
	if n := e.count(t, `SELECT count(*) FROM outbox_events WHERE tenant_id = $1 AND event_type NOT LIKE 'outbox.redrive_%'`, e.tenant); n != eventsBefore {
		t.Fatalf("a redrive created business events: %d -> %d", eventsBefore, n)
	}
	var typ, agg string
	var created time.Time
	var published bool
	if err := e.pool.QueryRow(context.Background(), `SELECT event_type, aggregate_id, created_at, published_at IS NOT NULL FROM outbox_events WHERE outbox_event_id = $1::uuid`, id).
		Scan(&typ, &agg, &created, &published); err != nil {
		t.Fatal(err)
	}
	if typ != storedType || agg != storedAgg || !created.Equal(storedCreated) || !published {
		t.Fatalf("row changed beyond its delivery state: %s %s %v published=%v", typ, agg, created, published)
	}
}

// Structural half of the same guarantee: the packages that carry out a redrive and the relay do not import the
// provider package, so no code path from a redrive can reach an adapter.
func TestRedrivePath_DoesNotImportProvider(t *testing.T) {
	for _, dir := range []string{".", "../outbox"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("no sources in %s: %v", dir, err)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(src), "esignature-integration-svc/internal/provider") {
				t.Errorf("%s imports the provider package", f)
			}
		}
	}
}
