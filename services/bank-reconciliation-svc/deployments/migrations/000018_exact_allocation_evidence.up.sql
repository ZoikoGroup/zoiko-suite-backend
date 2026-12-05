-- Migration: 000018_exact_allocation_evidence.up.sql
--
-- BR-01 (SPEC_DEVIATIONS A16), multi-journal allocation evidence (A2b part 2, ZS-CONTROL-001 section 10 "explicit
-- allocation"). Each journal's verified net movement was recorded only as net_amount_cents BIGINT, which can't hold a
-- 3-decimal amount. Same approach as 000017, for the one table this migration touches:
--
--   * net_amount: exact NUMERIC, written for every allocation from now on; NULL on rows recorded before.
--   * net_amount_cents loses NOT NULL: still written, but only when exact; NULL for a 3-decimal amount.
--   * a CHECK keeps at least one figure on every row; another bounds net_amount to the canonical money capacity.
--
-- Kept to statement_line_matched_journals alone: TestMigration000015DownGuard drops and recreates this table and then
-- re-applies every later migration that touches it, so a migration here must touch nothing else.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE statement_line_matched_journals
    ADD COLUMN net_amount NUMERIC,
    ALTER COLUMN net_amount_cents DROP NOT NULL,
    ADD CONSTRAINT statement_line_matched_journals_has_amount
        CHECK (net_amount IS NOT NULL OR net_amount_cents IS NOT NULL) NOT VALID,
    ADD CONSTRAINT statement_line_matched_journals_money_precision
        CHECK (net_amount IS NULL OR (scale(net_amount) <= 12 AND abs(net_amount) < 1e26)) NOT VALID;

COMMIT;

ALTER TABLE statement_line_matched_journals VALIDATE CONSTRAINT statement_line_matched_journals_has_amount;
ALTER TABLE statement_line_matched_journals VALIDATE CONSTRAINT statement_line_matched_journals_money_precision;
