-- Migration: 000039_trial_balance_lifecycle.down.sql — drops the trial-balance lifecycle and the generation metadata
-- added by 000039. The datasets themselves (snapshots and net balances) are kept.

BEGIN;

SET LOCAL lock_timeout = '10s';

DROP TABLE IF EXISTS trial_balance_events;
DROP INDEX IF EXISTS idx_tb_snapshots_scope;
ALTER TABLE trial_balance_lines DROP COLUMN IF EXISTS debit_total, DROP COLUMN IF EXISTS credit_total;
ALTER TABLE trial_balance_snapshots
    DROP COLUMN IF EXISTS book_id,
    DROP COLUMN IF EXISTS ledger_entry_watermark,
    DROP COLUMN IF EXISTS total_debit,
    DROP COLUMN IF EXISTS total_credit,
    DROP COLUMN IF EXISTS line_count;

COMMIT;
