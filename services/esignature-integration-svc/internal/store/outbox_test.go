package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	kafka "github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"zoiko.io/esignature-integration-svc/internal/domain"
	"zoiko.io/esignature-integration-svc/internal/events"
	"zoiko.io/esignature-integration-svc/internal/outbox"
)

// Transactional outbox, against real Postgres as the FORCE-RLS app role.

func init() { events.SetResidencyRegion("local") }

// declare attaches an intent that announces eventType about whatever envelope the store hands back.
func declare(ctx context.Context, eventType, tenant string) context.Context {
	c, _ := events.WithIntent(ctx, func(res any) []events.PublishParams {
		e := res.(*domain.SignatureEnvelope)
		return []events.PublishParams{{EventType: eventType, AggregateID: e.EnvelopeID, TenantID: tenant, LegalEntityID: e.LegalEntityID,
			ActorID: "actor-1", CorrelationID: "corr-1", Payload: e}}
	})
	return c
}

func (g govEnv) outboxTypes(t *testing.T, aggregateID string) []string {
	t.Helper()
	rows, err := g.admin.Query(context.Background(),
		`SELECT event_type FROM outbox_events WHERE aggregate_id = $1 ORDER BY created_at, outbox_event_id`, aggregateID)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		out = append(out, s)
	}
	return out
}

func TestOutbox_WritesEmitTheirEventsInTheSameTransaction(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")

	env := &domain.SignatureEnvelope{LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "t", SignerEmail: "primary@example.com",
		SignerName: "P", Status: domain.EnvelopePending, DocumentHash: sha256Hex("doc-outbox")}
	require.NoError(t, g.es.CreateEnvelope(declare(ctx, "esignature.envelope.created", "tenant-a"), env))
	require.Equal(t, []string{"esignature.envelope.created"}, g.outboxTypes(t, env.EnvelopeID))

	// no intent: a write announces nothing (the handler decides what is material)
	quiet := g.pendingEnvelope(t, ctx, "quiet")
	require.Empty(t, g.outboxTypes(t, quiet.EnvelopeID))

	// governed send: the sent event is written with the attempt result
	g.clearSigners(t, ctx, env)
	plan, err := g.gov.BeginAttempt(ctx, env.EnvelopeID, domain.AttemptActionSend, "operator", nil)
	require.NoError(t, err)
	_, err = g.gov.FinishAttempt(declare(ctx, "esignature.envelope.sent", "tenant-a"), plan,
		domain.AttemptResult{Outcome: domain.AttemptSucceeded, ExternalRef: "ext-1"}, "operator")
	require.NoError(t, err)
	require.Equal(t, []string{"esignature.envelope.created", "esignature.envelope.sent"}, g.outboxTypes(t, env.EnvelopeID))

	// amend: voids the sent envelope and creates its replacement; the event is about the replacement
	newEnv, err := g.orch.AmendEnvelope(declare(ctx, "esignature.envelope.amended", "tenant-a"), env.EnvelopeID,
		&domain.CreateEnvelopeRequest{LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "t2", SignerEmail: "p@example.com"}, "operator")
	require.NoError(t, err)
	require.Equal(t, []string{"esignature.envelope.amended"}, g.outboxTypes(t, newEnv.EnvelopeID))

	// the stored envelope carries the event id the consumers de-duplicate on
	var id, eventID, tenant string
	require.NoError(t, g.admin.QueryRow(context.Background(),
		`SELECT outbox_event_id::text, payload->>'event_id', tenant_id FROM outbox_events WHERE aggregate_id = $1`, newEnv.EnvelopeID).Scan(&id, &eventID, &tenant))
	require.Equal(t, "evt-"+id, eventID)
	require.Equal(t, "tenant-a", tenant)
}

// The state change and its event commit or roll back together: if the event cannot be written, the change is not made;
// if the change is refused, no event exists.
func TestOutbox_RollbackLeavesNeitherTheChangeNorTheEvent(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := g.pendingEnvelope(t, ctx, "atomic")

	// a refused change writes no event
	_, err := g.es.UpdateEnvelopeStatus(declare(ctx, "esignature.envelope.SIGNED", "tenant-a"), env.EnvelopeID, &domain.UpdateStatusRequest{Status: "NOT_A_STATUS"})
	require.Error(t, err)
	require.Empty(t, g.outboxTypes(t, env.EnvelopeID))

	// an event that cannot be written takes the change down with it
	_, err = g.admin.Exec(context.Background(), `ALTER TABLE outbox_events ADD CONSTRAINT test_block CHECK (event_type <> 'esignature.envelope.SENT')`)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = g.admin.Exec(context.Background(), `ALTER TABLE outbox_events DROP CONSTRAINT IF EXISTS test_block`) })
	_, err = g.es.UpdateEnvelopeStatus(declare(ctx, "esignature.envelope.SENT", "tenant-a"), env.EnvelopeID, &domain.UpdateStatusRequest{Status: domain.EnvelopeSent, ExternalRef: "x"})
	require.Error(t, err)
	got, err := g.es.GetEnvelopeByID(ctx, env.EnvelopeID)
	require.NoError(t, err)
	require.Equal(t, domain.EnvelopePending, got.Status, "the status change committed without its event")
	require.Empty(t, g.outboxTypes(t, env.EnvelopeID))
}

type recPub struct {
	mu   sync.Mutex
	fail bool
	sent []string // outbox event ids, in send order
}

func (p *recPub) PublishOutbox(_ context.Context, id, _ string, _ []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.fail {
		return errors.New("broker down")
	}
	p.sent = append(p.sent, id)
	return nil
}

func (g govEnv) oneEvent(t *testing.T) (id string) {
	t.Helper()
	env := &domain.SignatureEnvelope{LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "relay", SignerEmail: "primary@example.com",
		SignerName: "P", Status: domain.EnvelopePending, DocumentHash: sha256Hex("doc-relay")}
	require.NoError(t, g.es.CreateEnvelope(declare(tctx("tenant-a"), "esignature.envelope.created", "tenant-a"), env))
	require.NoError(t, g.admin.QueryRow(context.Background(), `SELECT outbox_event_id::text FROM outbox_events WHERE aggregate_id = $1`, env.EnvelopeID).Scan(&id))
	return id
}

// Delivery is retried while the broker is down and never gives up; a relay that dies leaves a lease that expires, and
// the replacement delivers the SAME event id. An acknowledgement lost after delivery means a re-send with the same id
// (at-least-once): consumers de-duplicate on it. No exactly-once claim is made.
func TestOutboxRelay_RetriesSurvivesCrashAndKeepsTheEventID(t *testing.T) {
	g := newGov(t)
	id := g.oneEvent(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := g.admin.Exec(ctx, q, args...)
		require.NoError(t, err)
	}

	pub := &recPub{fail: true}
	relay := outbox.NewRelay(g.admin, pub, time.Second, 50, zap.NewNop()).WithBackoff(time.Millisecond, time.Millisecond)
	require.Equal(t, 0, relay.RelayOnce(ctx), "broker down: nothing delivered")
	var attempts int
	var unpublished bool
	require.NoError(t, g.admin.QueryRow(ctx, `SELECT publish_attempts, published_at IS NULL FROM outbox_events WHERE outbox_event_id = $1::uuid`, id).Scan(&attempts, &unpublished))
	require.Equal(t, 1, attempts)
	require.True(t, unpublished, "a failed delivery must keep the event")

	// a relay that claimed the row and died: the lease blocks others until it expires
	exec(`UPDATE outbox_events SET lease_owner = 'dead-relay', lease_until = now() + interval '1 hour', next_attempt_at = now() - interval '1 second' WHERE outbox_event_id = $1::uuid`, id)
	pub.fail = false
	restarted := outbox.NewRelay(g.admin, pub, time.Second, 50, zap.NewNop())
	require.Equal(t, 0, restarted.RelayOnce(ctx), "a live lease must not be taken over")
	exec(`UPDATE outbox_events SET lease_until = now() - interval '1 second' WHERE outbox_event_id = $1::uuid`, id)
	require.Equal(t, 1, restarted.RelayOnce(ctx), "an expired lease must be taken over")
	require.Equal(t, 0, restarted.RelayOnce(ctx), "a published row is not re-sent")
	require.Equal(t, []string{id}, pub.sent)

	// the broker acknowledged but the mark was lost (crash): the row is sent again with the same id
	exec(`UPDATE outbox_events SET published_at = NULL, next_attempt_at = now() - interval '1 second' WHERE outbox_event_id = $1::uuid`, id)
	require.Equal(t, 1, outbox.NewRelay(g.admin, pub, time.Second, 50, zap.NewNop()).RelayOnce(ctx))
	require.Equal(t, []string{id, id}, pub.sent, "a re-send carries the original event id")
}

// As the NOSUPERUSER NOBYPASSRLS app role: an unscoped session sees no outbox row, the relay drains every tenant,
// and a cross-tenant insert is refused.
func TestOutboxRLS_AsAppRole(t *testing.T) {
	g := newGov(t)
	app := appRolePool(t, g.admin)
	for _, tenant := range []string{"tenant-a", "tenant-b"} {
		env := &domain.SignatureEnvelope{LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "rls-" + tenant, SignerEmail: "p@example.com",
			SignerName: "P", Status: domain.EnvelopePending, DocumentHash: sha256Hex("doc-" + tenant)}
		require.NoError(t, g.es.CreateEnvelope(declare(tctx(tenant), "esignature.envelope.created", tenant), env))
	}
	var visible int
	require.NoError(t, app.QueryRow(context.Background(), `SELECT count(*) FROM outbox_events`).Scan(&visible))
	require.Equal(t, 0, visible, "an unscoped app session must see no outbox row")
	require.Equal(t, 2, outbox.NewRelay(app, &recPub{}, time.Second, 50, zap.NewNop()).RelayOnce(context.Background()))

	tx, err := app.Begin(context.Background())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.Background()) }()
	_, err = tx.Exec(context.Background(), `SELECT set_config('app.tenant_id', 'tenant-a', true)`)
	require.NoError(t, err)
	_, err = outbox.Insert(context.Background(), tx, outbox.Event{AggregateType: "esignature", AggregateID: "x", EventType: "Forged", TenantID: "tenant-b", Payload: map[string]string{}})
	require.Error(t, err, "a cross-tenant outbox insert was accepted")
}


type a10Writer struct{ n []string }

func (w *a10Writer) WriteMessages(_ context.Context, m ...kafka.Message) error {
	for _, x := range m {
		w.n = append(w.n, string(x.Value))
	}
	return nil
}

// A10: a stored event carries the envelope's row_version after the write, the command correlation as its cause and
// explicit typed values where the service has no source; and in enforce mode a malformed row is quarantined by the relay
// (kept in the outbox with a reason) instead of being delivered.
func TestA10_StoredEventCarriesLegalContext_AndEnforceModeQuarantinesAMalformedRow(t *testing.T) {
	g := newGov(t)
	ctx := tctx("tenant-a")
	env := &domain.SignatureEnvelope{LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "a10", SignerEmail: "primary@example.com",
		SignerName: "P", Status: domain.EnvelopePending, DocumentHash: sha256Hex("doc-a10")}
	require.NoError(t, g.es.CreateEnvelope(declare(ctx, "esignature.envelope.created", "tenant-a"), env))

	var p map[string]any
	var raw []byte
	require.NoError(t, g.admin.QueryRow(context.Background(), `SELECT payload FROM outbox_events WHERE aggregate_id = $1`, env.EnvelopeID).Scan(&raw))
	require.NoError(t, json.Unmarshal(raw, &p))
	require.Equal(t, float64(1), p["aggregaterowversion"])
	require.Equal(t, "UNKNOWN", p["effectiveatstate"])
	require.Equal(t, "NOT_CONFIGURED", p["jurisdictionstate"])
	require.Equal(t, "NOT_CONFIGURED", p["profilestate"])
	require.Equal(t, "NOT_CHECKED", p["evidencestate"])
	require.Equal(t, "corr-1", p["causationid"])
	for _, k := range []string{"aggregateid", "aggregateversion", "effectiveat", "jurisdiction"} {
		require.NotContains(t, p, k)
	}

	// an update bumps the row version, and the next event says so
	upd, err := g.es.UpdateEnvelopeStatus(declare(ctx, "esignature.envelope.SENT", "tenant-a"), env.EnvelopeID, &domain.UpdateStatusRequest{Status: domain.EnvelopeSent, ExternalRef: "x"})
	require.NoError(t, err)
	var v2 float64
	require.NoError(t, g.admin.QueryRow(context.Background(), `SELECT (payload->>'aggregaterowversion')::float FROM outbox_events WHERE aggregate_id = $1 AND event_type = 'esignature.envelope.SENT'`, env.EnvelopeID).Scan(&v2))
	require.Equal(t, float64(upd.RowVersion), v2)
	require.Greater(t, v2, float64(1))

	// one event with no correlation (so no cause): malformed
	bare, _ := events.WithIntent(ctx, func(res any) []events.PublishParams {
		e := res.(*domain.SignatureEnvelope)
		return []events.PublishParams{{EventType: "esignature.envelope.amended", AggregateID: e.EnvelopeID, TenantID: "tenant-a", LegalEntityID: e.LegalEntityID, ActorID: "actor-1", Payload: e}}
	})
	env2 := &domain.SignatureEnvelope{LegalEntityID: "le-a", Provider: "DOCUSIGN", DocumentTitle: "a10b", SignerEmail: "primary@example.com",
		SignerName: "P", Status: domain.EnvelopePending, DocumentHash: sha256Hex("doc-a10b")}
	require.NoError(t, g.es.CreateEnvelope(bare, env2))

	events.SetStrictPayload(true)
	t.Cleanup(func() { events.SetStrictPayload(false) })
	w := &a10Writer{}
	relay := outbox.NewRelay(g.admin, events.NewKafkaPublisherWithWriter(w, "topic", nil), time.Second, 50, zap.NewNop())
	// one pass takes one row per aggregate: the first envelope event is delivered and the malformed row is quarantined
	require.Equal(t, 1, relay.RelayOnce(context.Background()))
	require.Equal(t, 1, relay.RelayOnce(context.Background()), "the next well-formed event of the first envelope is delivered")
	require.Len(t, w.n, 2)

	var reason string
	var quarantined, published bool
	require.NoError(t, g.admin.QueryRow(context.Background(), `SELECT quarantined_at IS NOT NULL, coalesce(quarantine_reason,''), published_at IS NOT NULL
		FROM outbox_events WHERE aggregate_id = $1`, env2.EnvelopeID).Scan(&quarantined, &reason, &published))
	require.True(t, quarantined)
	require.Equal(t, events.QuarantineMalformedEvent, reason)
	require.False(t, published, "a malformed row must be kept for replay")
}
