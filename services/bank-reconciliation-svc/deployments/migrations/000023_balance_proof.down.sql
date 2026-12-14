-- Migration: 000023_balance_proof.down.sql
--
-- Rolling back drops the balance evidence frozen populations hold and the proof certificates relied on. Once either
-- exists that would destroy evidence, so this refuses.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM reconciliation_populations WHERE statement_closing_balance IS NOT NULL)
       OR EXISTS (SELECT 1 FROM reconciliation_certificates WHERE balance_result IS NOT NULL) THEN
        RAISE EXCEPTION 'refusing to roll back 000023: populations hold balance evidence or certificates hold a balance proof';
    END IF;
END $$;

ALTER TABLE reconciliation_certificates
    DROP CONSTRAINT IF EXISTS reconciliation_certificates_balance_money,
    DROP CONSTRAINT IF EXISTS reconciliation_certificates_balance_proof,
    DROP COLUMN IF EXISTS unexplained_difference,
    DROP COLUMN IF EXISTS open_reconciling_item_amount,
    DROP COLUMN IF EXISTS open_reconciling_item_count,
    DROP COLUMN IF EXISTS book_balance,
    DROP COLUMN IF EXISTS statement_closing_balance,
    DROP COLUMN IF EXISTS balance_currency,
    DROP COLUMN IF EXISTS balance_result;

ALTER TABLE reconciliation_populations
    DROP CONSTRAINT IF EXISTS reconciliation_populations_balance_money,
    DROP CONSTRAINT IF EXISTS reconciliation_populations_balance_evidence,
    DROP COLUMN IF EXISTS book_balance_query,
    DROP COLUMN IF EXISTS book_balance_watermark,
    DROP COLUMN IF EXISTS book_balances,
    DROP COLUMN IF EXISTS statement_closing_balance,
    DROP COLUMN IF EXISTS statement_opening_balance,
    DROP COLUMN IF EXISTS statement_currency;

COMMIT;
