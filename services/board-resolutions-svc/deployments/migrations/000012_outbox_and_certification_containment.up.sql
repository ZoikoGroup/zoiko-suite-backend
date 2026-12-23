-- Transactional outbox and the RESOLUTION_CERTIFICATION containment class (CTO directive ZS-LEG-DEC-055, P6 and L20).
--
-- P6: this service used to publish to Kafka after the commit, so a broker outage (or a crash between the commit and the
-- publish) lost the only notice that a resolution changed. Every event is now INSERTed into outbox_events in the SAME
-- transaction as the state change it describes, and internal/outbox.Relay delivers the rows to Kafka afterwards:
-- at-least-once, retried with a stored backoff schedule under a lease, per-aggregate order kept, permanent failures
-- quarantined with a reason. Delivery may repeat an event: consumers de-duplicate on event_id / X-Event-ID. No
-- exactly-once claim is made. Same shape as contract-lifecycle-svc 000005 + 000031 (the durable-delivery columns are
-- created here directly; this service has no legacy ten-attempt-cap rows to quarantine). There is no governed redrive
-- route here (that is directive S7, built per service): a quarantined row stays in the table, visible in the relay's
-- backlog inventory log, until an operator redrives it.
--
-- L20: certifying a resolution (closing voting under a policy) becomes a stoppable command class.
BEGIN;

CREATE TABLE IF NOT EXISTS outbox_events (
    outbox_event_id   UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    aggregate_type    VARCHAR(64)  NOT NULL,
    aggregate_id      VARCHAR(255) NOT NULL,
    event_type        VARCHAR(128) NOT NULL,
    tenant_id         TEXT         NOT NULL,
    legal_entity_id   TEXT,
    actor_id          VARCHAR(255),
    correlation_id    VARCHAR(255),
    dedupe_key        TEXT,
    payload           JSONB        NOT NULL,
    created_at        TIMESTAMPTZ  NOT NULL DEFAULT now(),
    published_at      TIMESTAMPTZ,
    publish_attempts  INT          NOT NULL DEFAULT 0,
    last_error        TEXT,
    next_attempt_at   TIMESTAMPTZ  NOT NULL DEFAULT now(),
    lease_owner       TEXT,
    lease_until       TIMESTAMPTZ,
    last_error_class  TEXT,
    quarantined_at    TIMESTAMPTZ,
    quarantine_reason TEXT,
    CONSTRAINT ck_outbox_error_class CHECK (last_error_class IS NULL OR last_error_class IN ('TRANSIENT', 'PERMANENT')),
    CONSTRAINT ck_outbox_quarantine_pair CHECK ((quarantined_at IS NULL) = (quarantine_reason IS NULL))
);
CREATE INDEX IF NOT EXISTS idx_outbox_events_tenant ON outbox_events (tenant_id);
CREATE UNIQUE INDEX IF NOT EXISTS uq_outbox_events_dedupe ON outbox_events (tenant_id, event_type, dedupe_key) WHERE dedupe_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_outbox_events_claimable ON outbox_events (next_attempt_at, created_at, outbox_event_id)
    WHERE published_at IS NULL AND quarantined_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_outbox_events_aggregate_open ON outbox_events (tenant_id, aggregate_type, aggregate_id, created_at, outbox_event_id)
    WHERE published_at IS NULL;
CREATE INDEX IF NOT EXISTS idx_outbox_events_quarantined ON outbox_events (tenant_id, legal_entity_id, created_at)
    WHERE published_at IS NULL AND quarantined_at IS NOT NULL;

-- Forced RLS. Request-path inserts run inside the command's tenant transaction and are confined to that tenant; the
-- relay is not a request and drains every tenant's backlog, so it sets app.outbox_relay = 'true' and is admitted by an
-- explicit, auditable disjunct. NULLIF: a pooled connection keeps a custom GUC as '' after a transaction-local reset.
ALTER TABLE outbox_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox_events FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS outbox_events_tenant_isolation ON outbox_events;
CREATE POLICY outbox_events_tenant_isolation ON outbox_events FOR ALL
    USING (
        tenant_id = NULLIF(current_setting('app.tenant_id', true), '')
        OR COALESCE(NULLIF(current_setting('app.outbox_relay', true), ''), 'false') = 'true'
    )
    WITH CHECK (
        tenant_id = NULLIF(current_setting('app.tenant_id', true), '')
        OR COALESCE(NULLIF(current_setting('app.outbox_relay', true), ''), 'false') = 'true'
    );

-- L20: a switch may now also stop RESOLUTION_CERTIFICATION. Nothing else about a switch changes.
ALTER TABLE legal_containment_switches DROP CONSTRAINT IF EXISTS ck_containment_class;
ALTER TABLE legal_containment_switches ADD CONSTRAINT ck_containment_class
    CHECK (command_class IN ('VOTING_INITIATION','VOTE_CAST','RESOLUTION_CERTIFICATION'));

COMMIT;
