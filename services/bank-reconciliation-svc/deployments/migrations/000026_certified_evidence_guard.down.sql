-- Migration: 000026_certified_evidence_guard.down.sql
-- Rolls back BR-17a. Nothing was rewritten by the up migration, so dropping the triggers and
-- functions restores the previous behaviour exactly; no data is touched.

BEGIN;

-- CREATE/DROP TRIGGER take a SHARE ROW EXCLUSIVE lock; fail fast rather than queue behind a long transaction.
SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_guard_reconciliation_run_lifecycle ON reconciliation_runs;
DROP TRIGGER IF EXISTS trg_guard_certified_reconciling_item_insert ON reconciling_items;
DROP TRIGGER IF EXISTS trg_guard_certified_allocations_delete ON statement_line_matched_journals;
DROP TRIGGER IF EXISTS trg_guard_certified_allocations_insert ON statement_line_matched_journals;
DROP TRIGGER IF EXISTS trg_guard_certified_match_group_items ON bank_match_group_bank_items;
DROP TRIGGER IF EXISTS trg_guard_certified_match_group ON bank_match_groups;
DROP TRIGGER IF EXISTS trg_guard_certified_statement_lines_delete ON statement_lines;
DROP TRIGGER IF EXISTS trg_guard_certified_statement_lines_update ON statement_lines;
DROP FUNCTION IF EXISTS guard_reconciliation_run_lifecycle();
DROP FUNCTION IF EXISTS guard_certified_reconciling_item_insert();
DROP FUNCTION IF EXISTS guard_certified_allocations_delete();
DROP FUNCTION IF EXISTS guard_certified_allocations_insert();
DROP FUNCTION IF EXISTS guard_certified_match_group_items();
DROP FUNCTION IF EXISTS guard_certified_match_group();
DROP FUNCTION IF EXISTS guard_certified_statement_lines();
DROP FUNCTION IF EXISTS bankrec_certified_evidence_violation(text);

COMMIT;
