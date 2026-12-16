-- Migration: 000032_aggregate_versions.down.sql
-- Rolls back BR-13 (part). The version counters are not evidence, so the columns and triggers are dropped; no
-- other data is touched.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_advance_group_version ON bank_match_groups;
DROP TRIGGER IF EXISTS trg_advance_run_version ON reconciliation_runs;
DROP FUNCTION IF EXISTS bankrec_advance_group_version();
DROP FUNCTION IF EXISTS bankrec_advance_run_version();
ALTER TABLE bank_match_groups DROP COLUMN IF EXISTS version;
ALTER TABLE reconciliation_runs DROP COLUMN IF EXISTS version;

COMMIT;
