-- Migration: 000019_book_population.down.sql
--
-- Rolling back drops the frozen BOOK side. A two-sided population's certificate rests on it, so this refuses while
-- any exists rather than destroying reconciliation evidence.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM reconciliation_populations WHERE population_sides <> 1) THEN
        RAISE EXCEPTION 'refusing to drop the frozen book side: two-sided populations recorded after 000019 depend on it';
    END IF;
END $$;

DROP TRIGGER IF EXISTS trg_reject_book_population_line_mutation ON reconciliation_book_population_lines;
DROP FUNCTION IF EXISTS reject_book_population_line_mutation();
DROP TABLE IF EXISTS reconciliation_book_population_lines;

ALTER TABLE reconciliation_populations
    DROP CONSTRAINT IF EXISTS reconciliation_populations_book_total_precision,
    DROP CONSTRAINT IF EXISTS reconciliation_populations_book_side_complete,
    DROP CONSTRAINT IF EXISTS reconciliation_populations_sides_known,
    DROP COLUMN IF EXISTS book_source,
    DROP COLUMN IF EXISTS book_watermark,
    DROP COLUMN IF EXISTS book_population_hash,
    DROP COLUMN IF EXISTS book_total_amount,
    DROP COLUMN IF EXISTS book_line_count,
    DROP COLUMN IF EXISTS book_cash_account_code,
    DROP COLUMN IF EXISTS population_sides;

ALTER TABLE reconciliation_runs
    DROP CONSTRAINT IF EXISTS reconciliation_runs_cash_account_not_blank,
    DROP COLUMN IF EXISTS gl_cash_account_code;

COMMIT;
