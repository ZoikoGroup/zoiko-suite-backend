-- Transactional outbox (platform pattern: clause-template-svc 000005 + 000008, consolidated; this service had no
-- outbox before, so there are no legacy rows to quarantine).
--
-- Every material event is INSERTed here in the SAME transaction as the state change it describes and drained to Kafka
-- by internal/outbox.Relay. Before this, events were published after the commit and a failure was discarded, so a
-- broker outage silently lost the only notice that an envelope had been sent, signed, declined or voided.
--
-- Delivery is at-least-once, never exactly-once: the stable outbox_event_id is the consumer de-duplication key
-- (event_id = 'evt-' || outbox_event_id, header X-Event-ID).
--
-- Relay behaviour: rows are claimed under a lease (lease_owner / lease_until) that expires if the relay dies;
-- transient failures retry on a stored schedule (next_attempt_at, exponential backoff with jitter); only a permanent
-- failure quarantines a row (quarantined_at / quarantine_reason). Nothing is deleted or rewritten.
--
-- tenant_id is TEXT. The table is under ENABLE + FORCE ROW LEVEL SECURITY: request-path inserts run inside the
-- command's tenant transaction and are confined to that tenant; the relay drains every tenant's backlog, so it sets
-- app.outbox_relay = 'true' and is admitted by an explicit disjunct. NULLIF: a pooled connection keeps a custom GUC as
-- '' after a transaction-local set_config resets, so '' must mean "not set".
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
