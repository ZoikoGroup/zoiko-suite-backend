-- Migration: 000027_period_reperform_grants.down.sql
-- Rolls back the reperform grants WITHOUT deleting records (ZS-QA-001 §18): the table and its rows are kept; only the
-- lifecycle guard goes. Nothing in the rolled-back service writes the table. The up migration restores the guard.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_guard_period_reperform_grant ON period_reperform_grants;
DROP FUNCTION IF EXISTS guard_period_reperform_grant();

COMMIT;
