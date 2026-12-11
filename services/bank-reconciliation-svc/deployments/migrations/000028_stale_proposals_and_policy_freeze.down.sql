-- Migration: 000028_stale_proposals_and_policy_freeze.down.sql
-- Rolls back BR-17g. The up migration rewrote no data, so dropping the triggers and functions restores the
-- previous behaviour exactly.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_guard_run_policy_frozen ON reconciliation_runs;
DROP TRIGGER IF EXISTS trg_guard_stale_automatic_confirm ON bank_match_groups;
DROP FUNCTION IF EXISTS guard_run_policy_frozen();
DROP FUNCTION IF EXISTS guard_stale_automatic_confirm();

COMMIT;
