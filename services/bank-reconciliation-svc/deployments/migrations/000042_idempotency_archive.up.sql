-- Migration: 000042_idempotency_archive.up.sql
-- CTO directive D7 ("Archival and deletion design"; decision: NO PURGE NOW). The hot command_idempotency table is the
-- replay cache and is never deleted from. This migration adds the archive the directive requires BEFORE any purge could be
-- approved, and the legal hold that must stop archival:
--   * command_idempotency_archive: a durable, append-only copy of a COMPLETED claim (tenant scope, command identity, request
--     digest, terminal outcome, SHA-256 of the stored result, timestamps, the authorization checks), so an old-key retry can
--     be answered without re-executing even after the hot row is gone. result_body may later be expired lawfully (NULL) while
--     the tombstone stays.
--   * command_idempotency_legal_holds: while a hold is active a matching claim is never archived (and, by policy, never purged).
-- Nothing here deletes anything; the hot table's DELETE guard (000033) is untouched. Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE TABLE IF NOT EXISTS command_idempotency_archive (
    tenant_id       UUID         NOT NULL,
    principal_id    VARCHAR(255) NOT NULL,
    route_template  VARCHAR(255) NOT NULL,
    idempotency_key VARCHAR(255) NOT NULL,
    request_hash    CHAR(64)     NOT NULL,
    result_status   INT          NOT NULL,
    result_digest   CHAR(64)     NOT NULL,
    result_body     TEXT,
    authz_checks    JSONB,
    created_at      TIMESTAMPTZ  NOT NULL,
    completed_at    TIMESTAMPTZ  NOT NULL,
    archived_at     TIMESTAMPTZ  NOT NULL DEFAULT clock_timestamp(),
    PRIMARY KEY (tenant_id, principal_id, route_template, idempotency_key),
    CONSTRAINT command_idempotency_archive_hash CHECK (request_hash ~ '^[0-9a-f]{64}$' AND result_digest ~ '^[0-9a-f]{64}$'),
    CONSTRAINT command_idempotency_archive_age CHECK (archived_at >= completed_at)
);

CREATE INDEX IF NOT EXISTS idx_command_idempotency_archive_archived ON command_idempotency_archive (tenant_id, archived_at);

CREATE TABLE IF NOT EXISTS command_idempotency_legal_holds (
    hold_id        UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id      UUID NOT NULL,
    route_template VARCHAR(255),
    reason         TEXT NOT NULL,
    placed_by      VARCHAR(255) NOT NULL,
    placed_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    released_by    VARCHAR(255),
    released_at    TIMESTAMPTZ,
    CONSTRAINT command_idempotency_hold_reason CHECK (btrim(reason) <> ''),
    CONSTRAINT command_idempotency_hold_release CHECK ((released_by IS NULL) = (released_at IS NULL))
);

CREATE INDEX IF NOT EXISTS idx_command_idempotency_holds_active ON command_idempotency_legal_holds (tenant_id) WHERE released_at IS NULL;

DO $$
DECLARE t text;
BEGIN
    FOREACH t IN ARRAY ARRAY['command_idempotency_archive','command_idempotency_legal_holds'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format('DROP POLICY IF EXISTS tenant_isolation_policy ON %I', t);
        EXECUTE format($p$CREATE POLICY tenant_isolation_policy ON %I FOR ALL
            USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
            WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID)$p$, t);
    END LOOP;
END $$;

-- The archive is append-only evidence; the one permitted change is a lawful expiry of the payload (result_body -> NULL),
-- which keeps the tombstone and the digest.
CREATE OR REPLACE FUNCTION guard_command_idempotency_archive() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'command_idempotency_archive is append-only evidence: DELETE is not permitted' USING ERRCODE = '23514';
    END IF;
    IF NEW.result_body IS NOT NULL AND NEW.result_body IS DISTINCT FROM OLD.result_body THEN
        RAISE EXCEPTION 'command_idempotency_archive: a payload can only be expired, never changed' USING ERRCODE = '23514';
    END IF;
    IF (NEW.tenant_id, NEW.principal_id, NEW.route_template, NEW.idempotency_key, NEW.request_hash, NEW.result_status,
        NEW.result_digest, NEW.authz_checks, NEW.created_at, NEW.completed_at, NEW.archived_at)
       IS DISTINCT FROM
       (OLD.tenant_id, OLD.principal_id, OLD.route_template, OLD.idempotency_key, OLD.request_hash, OLD.result_status,
        OLD.result_digest, OLD.authz_checks, OLD.created_at, OLD.completed_at, OLD.archived_at) THEN
        RAISE EXCEPTION 'command_idempotency_archive: the archived facts are immutable' USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_command_idempotency_archive ON command_idempotency_archive;
CREATE TRIGGER trg_guard_command_idempotency_archive BEFORE UPDATE OR DELETE ON command_idempotency_archive
    FOR EACH ROW EXECUTE FUNCTION guard_command_idempotency_archive();

CREATE OR REPLACE FUNCTION guard_command_idempotency_hold() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'command_idempotency_legal_holds are append-only evidence: DELETE is not permitted' USING ERRCODE = '23514';
    END IF;
    IF OLD.released_at IS NOT NULL
       OR (NEW.hold_id, NEW.tenant_id, NEW.route_template, NEW.reason, NEW.placed_by, NEW.placed_at)
          IS DISTINCT FROM (OLD.hold_id, OLD.tenant_id, OLD.route_template, OLD.reason, OLD.placed_by, OLD.placed_at) THEN
        RAISE EXCEPTION 'command_idempotency_legal_holds: only an active hold can be released, and only by recording the release'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END $$;

DROP TRIGGER IF EXISTS trg_guard_command_idempotency_hold ON command_idempotency_legal_holds;
CREATE TRIGGER trg_guard_command_idempotency_hold BEFORE UPDATE OR DELETE ON command_idempotency_legal_holds
    FOR EACH ROW EXECUTE FUNCTION guard_command_idempotency_hold();

COMMIT;
