-- Migration: 000033_command_idempotency.down.sql
-- Rolls back BR-13 (idempotency) WITHOUT deleting records (ZS-QA-001 §18; ZS-CONTROL-001 inv 13): the table is
-- kept under a retained name and stays append-only; only the live name and the trigger go. The up migration brings
-- it back. While rolled back the service no longer claims keys (callers' retries fall back to the domain-level
-- replay paths).

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_command_idempotency_completed ON command_idempotency;
DROP TRIGGER IF EXISTS trg_guard_command_idempotency ON command_idempotency;
DO $do$
BEGIN
    IF to_regclass('command_idempotency') IS NOT NULL AND to_regclass('command_idempotency_retained') IS NULL THEN
        ALTER TABLE command_idempotency RENAME TO command_idempotency_retained;
    END IF;
END $do$;

CREATE OR REPLACE FUNCTION bankrec_reject_retained_idempotency_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'retained command_idempotency rows are append-only evidence and can never be updated or deleted';
END $$;
DROP TRIGGER IF EXISTS trg_retained_idempotency_immutable ON command_idempotency_retained;
CREATE TRIGGER trg_retained_idempotency_immutable BEFORE UPDATE OR DELETE ON command_idempotency_retained
    FOR EACH ROW EXECUTE FUNCTION bankrec_reject_retained_idempotency_change();
DROP FUNCTION IF EXISTS guard_command_idempotency_completed();
DROP FUNCTION IF EXISTS guard_command_idempotency();

COMMIT;
