-- 000024: governed redrive of parked (FAILED) event_outbox rows (Round 2 directive Q16, "controlled redrive ...
-- authorize separately, scope, maker-checker for bulk redrive, preserve original IDs and immutable log; never re-run
-- business command").
--
-- The relay parks a row (status FAILED, failed_at set) after OutboxMaxAttempts consecutive failed publishes. A redrive
-- only puts such a row back in the relay's queue: status PENDING, attempts 0, last_error and failed_at cleared,
-- next_attempt_at now. It never touches outbox_id, event_type, event_payload, correlation_id, destination or
-- created_at, and it never re-runs the business command: the relay publishes the original row.
--
-- event_outbox has no legal_entity_id column. Authorization is per legal entity, so the entity of a row is the
-- legal_entity_id member of its envelope (event_payload->>'legal_entity_id', written by insertOutboxEventTx). A row
-- whose envelope names none cannot be authorized and is refused. No column is added to event_outbox (no table rewrite);
-- the partial expression index below serves the parked list.
--
-- Three append-only records say who did what and why:
--   outbox_redrive_requests   one row per redrive: tenant, legal entity, scope, the FROZEN list of outbox ids, reason,
--                             evidence, requester, expiry.
--   outbox_redrive_decisions  at most one per request: EXECUTED (counts requeued and skipped) or REJECTED, and by whom.
--   outbox_requeues           one row per event put back, naming the redrive and, for a bulk redrive, the approver.
--
-- DIRECT: at most direct_limit rows (service config, default 25, never above 100): one authorized actor, executed in
-- the request's own transaction. BULK: more rows: a DIFFERENT actor must approve before expires_at; the trigger below
-- refuses a same-actor or late approval whatever the application does.
--
-- This migration does not touch decision_log_outbox or its relay.

BEGIN;

CREATE INDEX IF NOT EXISTS idx_event_outbox_failed_entity
    ON event_outbox (tenant_id, (event_payload->>'legal_entity_id'), created_at, outbox_id)
    WHERE status = 'FAILED';

CREATE TABLE IF NOT EXISTS outbox_redrive_requests (
    redrive_id      UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       UUID         NOT NULL,
    legal_entity_id TEXT         NOT NULL CHECK (length(btrim(legal_entity_id)) > 0),
    mode            TEXT         NOT NULL CHECK (mode IN ('DIRECT', 'BULK')),
    scope           JSONB        NOT NULL,
    event_ids       UUID[]       NOT NULL,
    requested_count INT          NOT NULL CHECK (requested_count > 0),
    direct_limit    INT          NOT NULL CHECK (direct_limit BETWEEN 1 AND 100),
    reason          TEXT         NOT NULL CHECK (length(btrim(reason)) > 0),
    evidence_ref    TEXT,
    requested_by    TEXT         NOT NULL CHECK (length(btrim(requested_by)) > 0),
    requested_at    TIMESTAMPTZ  NOT NULL DEFAULT clock_timestamp(),
    expires_at      TIMESTAMPTZ  NOT NULL,
    CONSTRAINT ck_redrive_count CHECK (cardinality(event_ids) = requested_count),
    CONSTRAINT ck_redrive_mode  CHECK ((mode = 'DIRECT' AND requested_count <= direct_limit)
                                    OR (mode = 'BULK'   AND requested_count >  direct_limit)),
    CONSTRAINT ck_redrive_expiry CHECK (expires_at > requested_at)
);
CREATE INDEX IF NOT EXISTS idx_outbox_redrive_requests_tenant ON outbox_redrive_requests (tenant_id, legal_entity_id, requested_at);

CREATE TABLE IF NOT EXISTS outbox_redrive_decisions (
    redrive_id      UUID         PRIMARY KEY REFERENCES outbox_redrive_requests (redrive_id),
    tenant_id       UUID         NOT NULL,
    outcome         TEXT         NOT NULL CHECK (outcome IN ('EXECUTED', 'REJECTED')),
    decided_by      TEXT         NOT NULL CHECK (length(btrim(decided_by)) > 0),
    decision_note   TEXT,
    requeued_count  INT          NOT NULL CHECK (requeued_count >= 0),
    skipped_count   INT          NOT NULL CHECK (skipped_count >= 0),
    decided_at      TIMESTAMPTZ  NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT ck_redrive_rejected_counts CHECK (outcome = 'EXECUTED' OR (requeued_count = 0 AND skipped_count = 0)),
    CONSTRAINT ck_redrive_rejected_note   CHECK (outcome = 'EXECUTED' OR length(btrim(COALESCE(decision_note, ''))) > 0)
);

CREATE TABLE IF NOT EXISTS outbox_requeues (
    requeue_id      UUID         PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id       UUID         NOT NULL,
    outbox_id       UUID         NOT NULL REFERENCES event_outbox (outbox_id),
    legal_entity_id TEXT         NOT NULL,
    event_type      VARCHAR(128) NOT NULL,
    destination     TEXT         NOT NULL,
    attempts_before INT          NOT NULL,
    last_error      TEXT,
    failed_at       TIMESTAMPTZ,
    reason          TEXT         NOT NULL CHECK (length(btrim(reason)) > 0),
    evidence_ref    TEXT,
    requested_by    TEXT         NOT NULL CHECK (length(btrim(requested_by)) > 0),
    redrive_id      UUID         REFERENCES outbox_redrive_requests (redrive_id),
    approved_by     TEXT,
    requested_at    TIMESTAMPTZ  NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS idx_outbox_requeues_event   ON outbox_requeues (outbox_id, requested_at);
CREATE INDEX IF NOT EXISTS idx_outbox_requeues_tenant  ON outbox_requeues (tenant_id, requested_at);
CREATE INDEX IF NOT EXISTS idx_outbox_requeues_redrive ON outbox_requeues (redrive_id) WHERE redrive_id IS NOT NULL;

-- Maker-checker, in the database.
CREATE OR REPLACE FUNCTION outbox_redrive_decision_guard() RETURNS trigger AS $$
DECLARE r outbox_redrive_requests%ROWTYPE;
BEGIN
    SELECT * INTO r FROM outbox_redrive_requests WHERE redrive_id = NEW.redrive_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'outbox redrive % does not exist', NEW.redrive_id USING ERRCODE = 'foreign_key_violation';
    END IF;
    IF r.tenant_id <> NEW.tenant_id THEN
        RAISE EXCEPTION 'outbox redrive decision tenant differs from the request' USING ERRCODE = 'check_violation';
    END IF;
    IF r.mode = 'DIRECT' THEN
        IF NEW.outcome <> 'EXECUTED' OR NEW.decided_by <> r.requested_by THEN
            RAISE EXCEPTION 'a DIRECT outbox redrive is executed by its own requester' USING ERRCODE = 'check_violation';
        END IF;
    ELSE
        IF NEW.decided_by = r.requested_by THEN
            RAISE EXCEPTION 'maker-checker: the requester of a bulk outbox redrive cannot decide it' USING ERRCODE = 'check_violation';
        END IF;
        IF NEW.outcome = 'EXECUTED' AND clock_timestamp() > r.expires_at THEN
            RAISE EXCEPTION 'the bulk outbox redrive request expired at %', r.expires_at USING ERRCODE = 'check_violation';
        END IF;
    END IF;
    IF NEW.outcome = 'EXECUTED' AND NEW.requeued_count + NEW.skipped_count <> r.requested_count THEN
        RAISE EXCEPTION 'requeued + skipped must equal the % rows the request names', r.requested_count USING ERRCODE = 'check_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_outbox_redrive_decision_guard ON outbox_redrive_decisions;
CREATE TRIGGER trg_outbox_redrive_decision_guard BEFORE INSERT ON outbox_redrive_decisions
    FOR EACH ROW EXECUTE FUNCTION outbox_redrive_decision_guard();

CREATE OR REPLACE FUNCTION outbox_redrive_immutable() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION '% is append-only: % refused', TG_TABLE_NAME, TG_OP USING ERRCODE = 'check_violation';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_outbox_redrive_requests_append_only ON outbox_redrive_requests;
CREATE TRIGGER trg_outbox_redrive_requests_append_only BEFORE UPDATE OR DELETE ON outbox_redrive_requests
    FOR EACH ROW EXECUTE FUNCTION outbox_redrive_immutable();
DROP TRIGGER IF EXISTS trg_outbox_redrive_decisions_append_only ON outbox_redrive_decisions;
CREATE TRIGGER trg_outbox_redrive_decisions_append_only BEFORE UPDATE OR DELETE ON outbox_redrive_decisions
    FOR EACH ROW EXECUTE FUNCTION outbox_redrive_immutable();
DROP TRIGGER IF EXISTS trg_outbox_requeues_append_only ON outbox_requeues;
CREATE TRIGGER trg_outbox_requeues_append_only BEFORE UPDATE OR DELETE ON outbox_requeues
    FOR EACH ROW EXECUTE FUNCTION outbox_redrive_immutable();

ALTER TABLE outbox_redrive_requests ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox_redrive_requests FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS outbox_redrive_requests_tenant_isolation ON outbox_redrive_requests;
CREATE POLICY outbox_redrive_requests_tenant_isolation ON outbox_redrive_requests FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
ALTER TABLE outbox_redrive_decisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox_redrive_decisions FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS outbox_redrive_decisions_tenant_isolation ON outbox_redrive_decisions;
CREATE POLICY outbox_redrive_decisions_tenant_isolation ON outbox_redrive_decisions FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);
ALTER TABLE outbox_requeues ENABLE ROW LEVEL SECURITY;
ALTER TABLE outbox_requeues FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS outbox_requeues_tenant_isolation ON outbox_requeues;
CREATE POLICY outbox_requeues_tenant_isolation ON outbox_requeues FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid);

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'app_obligations') THEN
        GRANT SELECT, INSERT ON outbox_redrive_requests, outbox_redrive_decisions, outbox_requeues TO app_obligations;
    END IF;
END $$;

COMMIT;
