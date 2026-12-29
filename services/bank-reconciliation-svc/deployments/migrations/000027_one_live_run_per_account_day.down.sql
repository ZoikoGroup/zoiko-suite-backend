-- Migration: 000027_one_live_run_per_account_day.down.sql
--
-- Drops the one-live-run index. No data is touched. Without it a second live run for an account-day is
-- possible again.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP INDEX IF EXISTS uq_reconciliation_runs_live;

COMMIT;
