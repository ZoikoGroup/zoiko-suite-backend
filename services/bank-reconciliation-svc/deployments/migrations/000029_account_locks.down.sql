-- Migration: 000029_account_locks.down.sql
-- Rolls back BR-17c. The up migration rewrote no data, so dropping the triggers and functions restores the
-- previous behaviour exactly (writers are no longer serialised with certification).

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TRIGGER IF EXISTS trg_acct_lock_reconciling_items_update ON reconciling_items;
DROP TRIGGER IF EXISTS trg_acct_lock_reconciling_items_insert ON reconciling_items;
DROP TRIGGER IF EXISTS trg_acct_lock_statement_lines_delete ON statement_lines;
DROP TRIGGER IF EXISTS trg_acct_lock_statement_lines_update ON statement_lines;
DROP TRIGGER IF EXISTS trg_acct_lock_statement_lines_insert ON statement_lines;
DROP FUNCTION IF EXISTS bankrec_lock_items_new();
DROP FUNCTION IF EXISTS bankrec_lock_lines_old();
DROP FUNCTION IF EXISTS bankrec_lock_lines_update();
DROP FUNCTION IF EXISTS bankrec_lock_lines_new();
DROP FUNCTION IF EXISTS bankrec_try_lock_account_shared(uuid, uuid);
DROP FUNCTION IF EXISTS bankrec_try_lock_day_shared(uuid, uuid, date);
DROP FUNCTION IF EXISTS bankrec_holds_lock(bigint, boolean);
DROP FUNCTION IF EXISTS bankrec_account_day_key(uuid, uuid, date);
DROP FUNCTION IF EXISTS bankrec_account_key(uuid, uuid);

COMMIT;
