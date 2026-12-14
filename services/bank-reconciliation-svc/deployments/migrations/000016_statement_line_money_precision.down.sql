-- Migration: 000016_statement_line_money_precision.down.sql
--
-- Narrowing back to NUMERIC(18,2) would ROUND every amount stored with more than two decimals: a BHD bank line of
-- 1.234 would silently become 1.23, changing source evidence. So this refuses while any such amount exists. Those
-- rows can only exist because 000016 allowed them; resolve them deliberately before rolling back.
-- (An amount too large for NUMERIC(18,2) fails the ALTER on its own with "numeric field overflow".)

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM statement_lines WHERE amount <> round(amount, 2)) THEN
        RAISE EXCEPTION 'refusing to narrow statement_lines.amount to two decimals: amounts with more decimals exist; narrowing would round them';
    END IF;
END $$;

DROP TRIGGER IF EXISTS statement_lines_money_min_scale ON statement_lines;
DROP FUNCTION IF EXISTS statement_lines_money_min_scale();
DROP FUNCTION IF EXISTS bankrec_money_min_scale(NUMERIC);
ALTER TABLE statement_lines DROP CONSTRAINT IF EXISTS statement_lines_amount_money_precision;

ALTER TABLE statement_lines
    ALTER COLUMN amount TYPE NUMERIC(18,2);

COMMIT;
