-- Migration: 000040_idempotency_authz_checks.up.sql
-- CTO directive D7 ("recheck authorization on replay; never expose another principal's data"). A claim records the
-- authorization checks (legal entity and action) the command passed when it first ran, so a replay can ask
-- authorization-svc again before returning the stored result: a principal whose permission has since been withdrawn
-- no longer gets the original response. NULL on claims written before this migration (not re-checkable; replayed as
-- before). Re-runnable; the table stays append-only (the guard compares only the identity columns).

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE command_idempotency ADD COLUMN IF NOT EXISTS authz_checks JSONB;

COMMIT;
