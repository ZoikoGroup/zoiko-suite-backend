-- Migration: 000021_bank_account_entity_scope.down.sql
--
-- The registry is derived (from BNK-01 and from the rows themselves) and holds no evidence of its own, so dropping it
-- loses nothing that can't be rebuilt; it does remove the entity-scope guard (A12 reopens). No refusal guard: there
-- is no data here that a rollback would round or destroy.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_reconciliation_runs_entity_scope ON reconciliation_runs;
DROP TRIGGER IF EXISTS trg_statement_lines_entity_scope ON statement_lines;
DROP FUNCTION IF EXISTS enforce_bank_account_entity_scope();
DROP FUNCTION IF EXISTS backfill_bank_account_scopes();
DROP TABLE IF EXISTS bank_account_scopes;

COMMIT;
