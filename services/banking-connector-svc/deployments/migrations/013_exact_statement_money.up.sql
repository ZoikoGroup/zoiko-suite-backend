-- Migration: 013_exact_statement_money.up.sql
--
-- XC-04. BNK-03 owns "Statement/source evidence, balances" and "Reprocessing never changes original source evidence";
-- ZS-DATA-001 D06: exact decimals only; §18: money is NUMERIC(38,12).
--
-- Every BNK-03/04 money column was NUMERIC(18,4). Postgres doesn't refuse a 5th decimal there: it ROUNDS it on write
-- (0.00001 was stored as 0.0000; 12345678901234.5678 and .56781 both as .5680), so the bank's own figures were changed
-- on arrival. This gives them the canonical money capacity, following general-ledger-svc 000037 and
-- bank-reconciliation-svc 000016:
--
--   * unconstrained NUMERIC bounded by a CHECK (scale <= 12, |v| < 1e26), not the typmod NUMERIC(38,12), which would
--     print every value with 12 decimals and change the amount::text the list/population endpoints and the population
--     watermark digest are built from;
--   * a BEFORE INSERT/UPDATE trigger pads a value to at least FOUR decimals, exactly (rounding to a larger scale only
--     adds zeros), which is what NUMERIC(18,4) printed: every existing and future amount with <= 4 decimals reads back
--     byte-identically ("100.5" -> "100.5000"), and only values the old column destroyed now survive;
--   * relaxing NUMERIC(p,s) to NUMERIC is catalog-only (no rewrite); CHECKs are added NOT VALID and validated after
--     COMMIT without blocking reads or writes.
--
-- Values already stored are not touched: if ingestion altered one before this migration, the original is only in the
-- raw statement file (see docs/runbooks/xc04-statement-balance-review.md, report-only).

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE OR REPLACE FUNCTION banking_money_min_scale(v NUMERIC) RETURNS NUMERIC
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT CASE WHEN v IS NULL OR scale(v) >= 4 THEN v ELSE round(v, 4) END $$;

ALTER TABLE bank_statements
    ALTER COLUMN opening_balance TYPE NUMERIC,
    ALTER COLUMN closing_balance TYPE NUMERIC,
    ADD CONSTRAINT bank_statements_money_precision CHECK (
        scale(opening_balance) <= 12 AND abs(opening_balance) < 1e26
        AND scale(closing_balance) <= 12 AND abs(closing_balance) < 1e26) NOT VALID;

ALTER TABLE bank_statement_lines
    ALTER COLUMN amount TYPE NUMERIC,
    ADD CONSTRAINT bank_statement_lines_money_precision CHECK (scale(amount) <= 12 AND abs(amount) < 1e26) NOT VALID;

ALTER TABLE bank_transactions_canonical
    ALTER COLUMN amount TYPE NUMERIC,
    ADD CONSTRAINT bank_transactions_canonical_money_precision CHECK (scale(amount) <= 12 AND abs(amount) < 1e26) NOT VALID;

CREATE OR REPLACE FUNCTION bank_statements_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.opening_balance := banking_money_min_scale(NEW.opening_balance);
    NEW.closing_balance := banking_money_min_scale(NEW.closing_balance);
    RETURN NEW;
END $$;
CREATE TRIGGER aa_bank_statements_money_min_scale BEFORE INSERT OR UPDATE OF opening_balance, closing_balance
    ON bank_statements FOR EACH ROW EXECUTE FUNCTION bank_statements_money_min_scale();

CREATE OR REPLACE FUNCTION bank_amount_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.amount := banking_money_min_scale(NEW.amount);
    RETURN NEW;
END $$;
-- Lines and canonical rows are append-only (their own triggers refuse UPDATE), so INSERT is the only write.
CREATE TRIGGER aa_bank_statement_lines_money_min_scale BEFORE INSERT
    ON bank_statement_lines FOR EACH ROW EXECUTE FUNCTION bank_amount_min_scale();
CREATE TRIGGER aa_bank_transactions_canonical_money_min_scale BEFORE INSERT
    ON bank_transactions_canonical FOR EACH ROW EXECUTE FUNCTION bank_amount_min_scale();

COMMIT;

ALTER TABLE bank_statements             VALIDATE CONSTRAINT bank_statements_money_precision;
ALTER TABLE bank_statement_lines        VALIDATE CONSTRAINT bank_statement_lines_money_precision;
ALTER TABLE bank_transactions_canonical VALIDATE CONSTRAINT bank_transactions_canonical_money_precision;
