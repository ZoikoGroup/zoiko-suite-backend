-- Migration: 000037_money_precision.down.sql
--
-- Narrowing back to two decimals would ROUND any amount stored with more, silently changing the books. So this
-- refuses while any such amount exists; resolve those rows first (they can only exist because 000037 allowed them).

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
DECLARE
    offending TEXT;
BEGIN
    SELECT string_agg(t, ', ') INTO offending FROM (
        SELECT 'journal_lines' AS t WHERE EXISTS (SELECT 1 FROM journal_lines
            WHERE debit_amount <> round(debit_amount, 2) OR credit_amount <> round(credit_amount, 2))
        UNION ALL SELECT 'ledger_entries' WHERE EXISTS (SELECT 1 FROM ledger_entries
            WHERE debit_amount <> round(debit_amount, 2) OR credit_amount <> round(credit_amount, 2))
        UNION ALL SELECT 'ledger_balances' WHERE EXISTS (SELECT 1 FROM ledger_balances
            WHERE debit_total <> round(debit_total, 2) OR credit_total <> round(credit_total, 2) OR net_balance <> round(net_balance, 2))
        UNION ALL SELECT 'trial_balance_lines' WHERE EXISTS (SELECT 1 FROM trial_balance_lines WHERE net_balance <> round(net_balance, 2))
        UNION ALL SELECT 'balance_snapshots' WHERE EXISTS (SELECT 1 FROM balance_snapshots
            WHERE total_debit <> round(total_debit, 2) OR total_credit <> round(total_credit, 2))
        UNION ALL SELECT 'consolidation_groups' WHERE EXISTS (SELECT 1 FROM consolidation_groups WHERE ic_tolerance <> round(ic_tolerance, 2))
        UNION ALL SELECT 'allocation_runs' WHERE EXISTS (SELECT 1 FROM allocation_runs WHERE pool_amount <> round(pool_amount, 2))
        UNION ALL SELECT 'migration_batches' WHERE EXISTS (SELECT 1 FROM migration_batches
            WHERE total_debit <> round(total_debit, 2) OR total_credit <> round(total_credit, 2))
        UNION ALL SELECT 'migration_batch_lines' WHERE EXISTS (SELECT 1 FROM migration_batch_lines
            WHERE debit_amount <> round(debit_amount, 2) OR credit_amount <> round(credit_amount, 2))
    ) x;
    IF offending IS NOT NULL THEN
        RAISE EXCEPTION 'refusing to narrow money columns to two decimals: amounts with more decimals exist in %; narrowing would round them', offending;
    END IF;
END $$;

DROP TRIGGER IF EXISTS journal_lines_money_min_scale ON journal_lines;
DROP FUNCTION IF EXISTS journal_lines_money_min_scale();
ALTER TABLE journal_lines DROP CONSTRAINT IF EXISTS journal_lines_money_precision;
DROP TRIGGER IF EXISTS ledger_entries_money_min_scale ON ledger_entries;
DROP FUNCTION IF EXISTS ledger_entries_money_min_scale();
ALTER TABLE ledger_entries DROP CONSTRAINT IF EXISTS ledger_entries_money_precision;
DROP TRIGGER IF EXISTS ledger_balances_money_min_scale ON ledger_balances;
DROP FUNCTION IF EXISTS ledger_balances_money_min_scale();
ALTER TABLE ledger_balances DROP CONSTRAINT IF EXISTS ledger_balances_money_precision;
DROP TRIGGER IF EXISTS trial_balance_lines_money_min_scale ON trial_balance_lines;
DROP FUNCTION IF EXISTS trial_balance_lines_money_min_scale();
ALTER TABLE trial_balance_lines DROP CONSTRAINT IF EXISTS trial_balance_lines_money_precision;
DROP TRIGGER IF EXISTS balance_snapshots_money_min_scale ON balance_snapshots;
DROP FUNCTION IF EXISTS balance_snapshots_money_min_scale();
ALTER TABLE balance_snapshots DROP CONSTRAINT IF EXISTS balance_snapshots_money_precision;
DROP TRIGGER IF EXISTS consolidation_groups_money_min_scale ON consolidation_groups;
DROP FUNCTION IF EXISTS consolidation_groups_money_min_scale();
ALTER TABLE consolidation_groups DROP CONSTRAINT IF EXISTS consolidation_groups_money_precision;
DROP TRIGGER IF EXISTS allocation_runs_money_min_scale ON allocation_runs;
DROP FUNCTION IF EXISTS allocation_runs_money_min_scale();
ALTER TABLE allocation_runs DROP CONSTRAINT IF EXISTS allocation_runs_money_precision;
DROP TRIGGER IF EXISTS migration_batches_money_min_scale ON migration_batches;
DROP FUNCTION IF EXISTS migration_batches_money_min_scale();
ALTER TABLE migration_batches DROP CONSTRAINT IF EXISTS migration_batches_money_precision;
DROP TRIGGER IF EXISTS migration_batch_lines_money_min_scale ON migration_batch_lines;
DROP FUNCTION IF EXISTS migration_batch_lines_money_min_scale();
ALTER TABLE migration_batch_lines DROP CONSTRAINT IF EXISTS migration_batch_lines_money_precision;
DROP FUNCTION IF EXISTS gl_money_min_scale(NUMERIC);

ALTER TABLE journal_lines
    ALTER COLUMN debit_amount  TYPE NUMERIC(18,2),
    ALTER COLUMN credit_amount TYPE NUMERIC(18,2);

ALTER TABLE ledger_entries
    ALTER COLUMN debit_amount  TYPE NUMERIC(18,2),
    ALTER COLUMN credit_amount TYPE NUMERIC(18,2);

ALTER TABLE ledger_balances
    ALTER COLUMN debit_total  TYPE NUMERIC(18,2),
    ALTER COLUMN credit_total TYPE NUMERIC(18,2),
    ALTER COLUMN net_balance  TYPE NUMERIC(18,2);

ALTER TABLE trial_balance_lines
    ALTER COLUMN net_balance TYPE NUMERIC(18,2);

ALTER TABLE balance_snapshots
    ALTER COLUMN total_debit  TYPE NUMERIC(24,2),
    ALTER COLUMN total_credit TYPE NUMERIC(24,2);

ALTER TABLE consolidation_groups
    ALTER COLUMN ic_tolerance TYPE NUMERIC(20,2);

ALTER TABLE allocation_runs
    ALTER COLUMN pool_amount TYPE NUMERIC(24,2);

ALTER TABLE migration_batches
    ALTER COLUMN total_debit  TYPE NUMERIC(24,2),
    ALTER COLUMN total_credit TYPE NUMERIC(24,2);

ALTER TABLE migration_batch_lines
    ALTER COLUMN debit_amount  TYPE NUMERIC(24,2),
    ALTER COLUMN credit_amount TYPE NUMERIC(24,2);

COMMIT;
