-- Migration: 000017_exact_reconciliation_evidence.down.sql
--
-- Rolling back drops the exact evidence columns. That is only safe while no row depends on them: a version-2
-- population's hash was computed over the exact amounts, and a row with no cents value (a 3-decimal amount) would be
-- left with no amount at all. So this refuses while any such row exists, rather than destroying evidence.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM reconciliation_populations WHERE hash_version <> 1 OR total_amount_cents IS NULL)
       OR EXISTS (SELECT 1 FROM reconciliation_population_lines WHERE amount_cents IS NULL) THEN
        RAISE EXCEPTION 'refusing to drop exact reconciliation evidence: rows recorded after 000017 depend on it';
    END IF;
END $$;

ALTER TABLE reconciliation_population_lines
    DROP CONSTRAINT IF EXISTS reconciliation_population_lines_money_precision,
    DROP CONSTRAINT IF EXISTS reconciliation_population_lines_has_amount,
    ALTER COLUMN amount_cents SET NOT NULL,
    DROP COLUMN IF EXISTS amount;

ALTER TABLE reconciliation_populations
    DROP CONSTRAINT IF EXISTS reconciliation_populations_total_money_precision,
    DROP CONSTRAINT IF EXISTS reconciliation_populations_exact_total,
    DROP CONSTRAINT IF EXISTS reconciliation_populations_hash_version_known,
    ALTER COLUMN total_amount_cents SET NOT NULL,
    DROP COLUMN IF EXISTS hash_version,
    DROP COLUMN IF EXISTS total_amount;

COMMIT;
