-- Parked outbox events: when they were parked, and an append-only record of every requeue.
--
-- A row that fails MaxPublishAttempts (10) deliveries is parked: it stays in outbox_events, unpublished, with
-- last_error, and the relay stops polling it so the events behind it keep flowing. Until now nothing could put it
-- back except a hand-written UPDATE. POST /v1/admin/outbox/{id}/requeue resets its attempts, and every requeue is
-- kept here: who, why, on what evidence, and what the event had failed with. Pattern: jurisdiction-rules-svc 000033.
--
-- parked_at is set by the relay at the moment the ceiling is reached. Rows parked before this migration have no
-- parked_at; they read as NULL ("not recorded") and are never given an invented time.
ALTER TABLE outbox_events ADD COLUMN IF NOT EXISTS parked_at TIMESTAMPTZ;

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

CREATE OR REPLACE FUNCTION corp_outbox_requeue_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'outbox_requeues is append-only: % refused', TG_OP USING ERRCODE = 'check_violation';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_outbox_requeues_append_only ON outbox_requeues;
CREATE TRIGGER trg_outbox_requeues_append_only BEFORE UPDATE OR DELETE ON outbox_requeues
    FOR EACH ROW EXECUTE FUNCTION corp_outbox_requeue_immutable();

ALTER TABLE outbox_requeues ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox_requeues FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS outbox_requeues_tenant_isolation ON outbox_requeues;
CREATE POLICY outbox_requeues_tenant_isolation ON outbox_requeues FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

-- The parked list reads unpublished rows at or above the attempt limit.
CREATE INDEX IF NOT EXISTS idx_outbox_events_parked ON outbox_events (tenant_id, legal_entity_id, created_at)
    WHERE published_at IS NULL AND publish_attempts >= 10;
