-- Migration: 000018_exact_allocation_evidence.down.sql
--
-- Dropping net_amount would leave any allocation recorded with no cents value (a 3-decimal amount) with no amount at
-- all, destroying match evidence. So this refuses while such a row exists.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM statement_line_matched_journals WHERE net_amount_cents IS NULL) THEN
        RAISE EXCEPTION 'refusing to drop exact allocation evidence: allocations recorded after 000018 have no cents value';
    END IF;
END $$;

ALTER TABLE statement_line_matched_journals
    DROP CONSTRAINT IF EXISTS statement_line_matched_journals_money_precision,
    DROP CONSTRAINT IF EXISTS statement_line_matched_journals_has_amount,
    ALTER COLUMN net_amount_cents SET NOT NULL,
    DROP COLUMN IF EXISTS net_amount;

COMMIT;
