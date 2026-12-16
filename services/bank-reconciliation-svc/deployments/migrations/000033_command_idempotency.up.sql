-- Migration: 000033_command_idempotency.up.sql
-- BR-13 (part): the durable Idempotency-Key record the original specifications require.
--
-- The requirement: ZS-API-001 §9 "Same key + same semantic request replays original result/operation; changed
-- request returns 409"; §9.1 storage key "tenant_id + principal/client_id + normalized_route_template +
-- idempotency_key -> request_hash + result_reference + status + timestamps", "Do not rely on provider-side
-- idempotency alone; ZoikoSuite keeps its own attempt and command record", "A network timeout after commit is safe to
-- retry using the same key"; §9 retention "30 days online" for material commands; ZS-SVC-E-001 §4 "Duplicate calls
-- return the original stable attempt/result rather than create a second effect"; ZS-CONTROL-001 §25 idempotency
-- mandatory for run creation, execution, reperformance and certification.
--
-- The design is the platform's transactional claim (financial-close-svc command_idempotency, migration 000021),
-- extended to the §9.1 key and a stored result:
--   * the claim row is written in the SAME transaction as the command's own writes, and its result is stored before
--     COMMIT. A crash or rollback leaves neither; a committed command always leaves its claim. There is no
--     "in flight" state to expire, so a crashed first attempt can never make a retry run the command twice.
--   * two concurrent first attempts with one key race on the primary key: the second INSERT waits for the first
--     transaction to end, then replays its committed result (or, if it rolled back, takes the key itself).
--   * the request_hash is over the semantic request (method, route template, path ids, canonical body), so the same
--     key with a different request is a 409, never a replay of something else.
--
-- A claim is evidence of what a key already did: it is append-only. The one allowed UPDATE is the same transaction
-- recording the result on a claim that has none; a row that has a result can never change; DELETE is refused. A claim
-- without a result cannot be committed: the service fails the command and rolls the claim back with it.
--
-- Re-runnable. No existing row is touched.

BEGIN;

SET LOCAL lock_timeout = '10s';

-- Re-applying after a rollback: bring the retained table back instead of creating an empty one beside it.
DO $do$
BEGIN
    IF to_regclass('command_idempotency') IS NULL AND to_regclass('command_idempotency_retained') IS NOT NULL THEN
        DROP TRIGGER IF EXISTS trg_retained_idempotency_immutable ON command_idempotency_retained;
        ALTER TABLE command_idempotency_retained RENAME TO command_idempotency;
    END IF;
END $do$;
DROP FUNCTION IF EXISTS bankrec_reject_retained_idempotency_change();

CREATE TABLE IF NOT EXISTS command_idempotency (
    tenant_id        UUID         NOT NULL,
    principal_id     VARCHAR(255) NOT NULL,
    route_template   VARCHAR(255) NOT NULL,
    idempotency_key  VARCHAR(255) NOT NULL,
    request_hash     CHAR(64)     NOT NULL,
    result_status    INT,
    result_body      TEXT,
    created_at       TIMESTAMPTZ  NOT NULL DEFAULT clock_timestamp(),
    completed_at     TIMESTAMPTZ,
    PRIMARY KEY (tenant_id, principal_id, route_template, idempotency_key),
    CONSTRAINT command_idempotency_hash CHECK (request_hash ~ '^[0-9a-f]{64}$'),
    CONSTRAINT command_idempotency_key CHECK (length(idempotency_key) BETWEEN 1 AND 255 AND idempotency_key !~ '[[:space:][:cntrl:]]'),
    CONSTRAINT command_idempotency_result CHECK ((result_status IS NULL) = (result_body IS NULL)
        AND (result_status IS NULL) = (completed_at IS NULL)
        AND (result_status IS NULL OR result_status BETWEEN 200 AND 299))
);

CREATE INDEX IF NOT EXISTS idx_command_idempotency_created ON command_idempotency (tenant_id, created_at);

ALTER TABLE command_idempotency ENABLE ROW LEVEL SECURITY;
ALTER TABLE command_idempotency FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON command_idempotency;
CREATE POLICY tenant_isolation_policy ON command_idempotency FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

CREATE OR REPLACE FUNCTION guard_command_idempotency() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'command_idempotency is append-only evidence: DELETE is not permitted';
    END IF;
    IF OLD.result_status IS NOT NULL
       OR (NEW.tenant_id, NEW.principal_id, NEW.route_template, NEW.idempotency_key, NEW.request_hash, NEW.created_at)
          IS DISTINCT FROM (OLD.tenant_id, OLD.principal_id, OLD.route_template, OLD.idempotency_key, OLD.request_hash, OLD.created_at) THEN
        RAISE EXCEPTION 'command_idempotency is append-only evidence: a recorded claim can never change';
    END IF;
    NEW.completed_at := clock_timestamp();
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_command_idempotency ON command_idempotency;
CREATE TRIGGER trg_guard_command_idempotency BEFORE UPDATE OR DELETE ON command_idempotency
    FOR EACH ROW EXECUTE FUNCTION guard_command_idempotency();

-- A claim must carry its result by COMMIT: a transaction that claims a key and does not record what the command
-- produced would leave a key that can never be replayed. (The service always records it; this is the backstop for any
-- other writer.)
CREATE OR REPLACE FUNCTION guard_command_idempotency_completed() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM command_idempotency c
                   WHERE c.tenant_id = NEW.tenant_id AND c.principal_id = NEW.principal_id
                     AND c.route_template = NEW.route_template AND c.idempotency_key = NEW.idempotency_key
                     AND c.result_status IS NOT NULL) THEN
        RAISE EXCEPTION 'command_idempotency: a claim must be committed with its result'
            USING ERRCODE = '23514', CONSTRAINT = 'command_idempotency_completed';
    END IF;
    RETURN NULL;
END $$;

DROP TRIGGER IF EXISTS trg_command_idempotency_completed ON command_idempotency;
CREATE CONSTRAINT TRIGGER trg_command_idempotency_completed AFTER INSERT ON command_idempotency
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION guard_command_idempotency_completed();

COMMIT;
