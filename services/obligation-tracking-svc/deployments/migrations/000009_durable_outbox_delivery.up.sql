-- Durable outbox delivery (Round 2 directive Q16, options A + B).
--
-- The relay used to stop polling a row after ten failed deliveries (about fifteen seconds), so a broker outage
-- longer than that stranded committed events with no recovery path. The relay now retries recoverable failures for
-- as long as it takes, on a stored schedule (next_attempt_at: exponential backoff with jitter), claims rows under a
-- lease (lease_owner, lease_until) that expires if the relay dies, and quarantines only rows that can never be
-- delivered, with a reason, until an operator redrives them through the audited requeue.
--
-- Nothing is deleted and no event field is rewritten. Rows the old ten-attempt cap had already stranded are
-- QUARANTINED with the reason LEGACY_ATTEMPT_CAP_STRANDED rather than being made eligible again: the directive
-- forbids resetting stranded rows indiscriminately, so each one is redriven deliberately, after the broker is
-- confirmed healthy and the original event ids are compared with the broker and the consumer ledger.
ALTER TABLE outbox_events
    ADD COLUMN IF NOT EXISTS next_attempt_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    ADD COLUMN IF NOT EXISTS lease_owner       TEXT,
    ADD COLUMN IF NOT EXISTS lease_until       TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS last_error_class  TEXT,
    ADD COLUMN IF NOT EXISTS quarantined_at    TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS quarantine_reason TEXT;

ALTER TABLE outbox_events DROP CONSTRAINT IF EXISTS ck_outbox_error_class;
ALTER TABLE outbox_events ADD CONSTRAINT ck_outbox_error_class
    CHECK (last_error_class IS NULL OR last_error_class IN ('TRANSIENT', 'PERMANENT'));
ALTER TABLE outbox_events DROP CONSTRAINT IF EXISTS ck_outbox_quarantine_pair;
ALTER TABLE outbox_events ADD CONSTRAINT ck_outbox_quarantine_pair
    CHECK ((quarantined_at IS NULL) = (quarantine_reason IS NULL));

-- The backfill is a relay-scope operation: the table is under FORCE ROW LEVEL SECURITY.
SELECT set_config('app.outbox_relay', 'true', false);
UPDATE outbox_events
   SET quarantined_at = clock_timestamp(),
       quarantine_reason = 'LEGACY_ATTEMPT_CAP_STRANDED',
       last_error_class = COALESCE(last_error_class, 'TRANSIENT')
 WHERE published_at IS NULL AND publish_attempts >= 10 AND quarantined_at IS NULL;
SELECT set_config('app.outbox_relay', '', false);

-- What the relay claims: due, unpublished, not quarantined.
CREATE INDEX IF NOT EXISTS idx_outbox_events_claimable ON outbox_events (next_attempt_at, created_at, outbox_event_id)
    WHERE published_at IS NULL AND quarantined_at IS NULL;
-- Per-aggregate order: "is there an earlier unpublished row of this aggregate?"
CREATE INDEX IF NOT EXISTS idx_outbox_events_aggregate_open ON outbox_events (tenant_id, aggregate_type, aggregate_id, created_at, outbox_event_id)
    WHERE published_at IS NULL;
-- The quarantine list.
CREATE INDEX IF NOT EXISTS idx_outbox_events_quarantined ON outbox_events (tenant_id, legal_entity_id, created_at)
    WHERE published_at IS NULL AND quarantined_at IS NOT NULL;

-- Append-only record of every requeue (redrive) of a quarantined event: who, why, on what evidence, and what the
-- event had failed with. Same shape as corporate-actions-svc outbox_requeues.
CREATE TABLE IF NOT EXISTS outbox_requeues (
    requeue_id       UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        TEXT         NOT NULL,
    outbox_event_id  UUID         NOT NULL REFERENCES outbox_events (outbox_event_id),
    legal_entity_id  TEXT         NOT NULL,
    event_type       VARCHAR(128) NOT NULL,
    attempts_before  INT          NOT NULL,
    last_error       TEXT,
    parked_at        TIMESTAMPTZ,
    reason           TEXT         NOT NULL CHECK (length(btrim(reason)) > 0),
    evidence_ref     TEXT,
    requested_by     TEXT         NOT NULL,
    requested_at     TIMESTAMPTZ  NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS idx_outbox_requeues_event ON outbox_requeues (outbox_event_id, requested_at);
CREATE INDEX IF NOT EXISTS idx_outbox_requeues_tenant ON outbox_requeues (tenant_id, requested_at);

CREATE OR REPLACE FUNCTION outbox_requeue_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'outbox_requeues is append-only: % refused', TG_OP USING ERRCODE = 'check_violation';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_outbox_requeues_append_only ON outbox_requeues;
CREATE TRIGGER trg_outbox_requeues_append_only BEFORE UPDATE OR DELETE ON outbox_requeues
    FOR EACH ROW EXECUTE FUNCTION outbox_requeue_immutable();

ALTER TABLE outbox_requeues ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox_requeues FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS outbox_requeues_tenant_isolation ON outbox_requeues;
CREATE POLICY outbox_requeues_tenant_isolation ON outbox_requeues FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));
