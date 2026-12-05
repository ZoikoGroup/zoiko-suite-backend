-- Migration: 000016_statement_line_money_precision.up.sql
--
-- BR-01 (SPEC_DEVIATIONS A16). ZS-DATA-001 §18 "Canonical Field Types & Precision": money is NUMERIC(38,12);
-- currency/business rules decide posting and display rounding. D06: exact decimals only.
--
-- statement_lines.amount was NUMERIC(18,2). Postgres does not refuse a third decimal there: it ROUNDS it on write.
-- So a BHD/KWD/OMR bank line (three decimals) was silently changed before reconciliation ever saw it: 1.234 BHD
-- was stored as 1.23. general-ledger-svc already holds those amounts exactly (its 000037), so the bank side of a
-- match was the only side losing the digit.
--
-- This follows general-ledger-svc 000037 exactly:
--
--   * Unconstrained NUMERIC bounded by a CHECK (scale <= 12, |v| < 1e26: the capacity of NUMERIC(38,12)), NOT the
--     typmod NUMERIC(38,12). A typmod pads every value to its scale on output, so 100.00 would read back as
--     "100.000000000000". The API, outbox event payloads and evidence are produced from that value, so every
--     consumer would see a different value for every existing line. Unconstrained NUMERIC keeps each value's own
--     scale: existing amounts read back byte-identically.
--   * NUMERIC(18,2) also normalised every write to two decimals (80 -> 80.00). A BEFORE INSERT/UPDATE trigger keeps
--     that: fewer than two decimals is padded to two (exact; it only adds zeros), more than two is kept.
--   * Relaxing NUMERIC(p,s) to unconstrained NUMERIC is a catalog-only change in Postgres: no table rewrite, so the
--     ACCESS EXCLUSIVE lock is held only for a moment. lock_timeout makes a busy table fail the migration fast
--     instead of queueing every reader behind it.
--   * The CHECK is added NOT VALID (instant) and validated after COMMIT under SHARE UPDATE EXCLUSIVE, which does not
--     block reads or writes. Every existing value already satisfies it (it was NUMERIC(18,2)).
--
-- Not in scope here (later BR-01 steps): the frozen-evidence *_cents BIGINT columns (step 5) and the policy/run
-- max_unresolved_amount NUMERIC(18,4), which is already exact (step 6).

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE statement_lines
    ALTER COLUMN amount TYPE NUMERIC,
    ADD CONSTRAINT statement_lines_amount_money_precision
        CHECK (scale(amount) <= 12 AND abs(amount) < 1e26) NOT VALID;

-- Pads a money value to at least two decimal places, exactly (rounding to a larger scale only adds zeros). A value
-- with more decimals is returned unchanged.
CREATE OR REPLACE FUNCTION bankrec_money_min_scale(v NUMERIC) RETURNS NUMERIC
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT CASE WHEN v IS NULL OR scale(v) >= 2 THEN v ELSE round(v, 2) END $$;

CREATE OR REPLACE FUNCTION statement_lines_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.amount := bankrec_money_min_scale(NEW.amount);
    RETURN NEW;
END $$;

CREATE TRIGGER statement_lines_money_min_scale BEFORE INSERT OR UPDATE OF amount ON statement_lines
    FOR EACH ROW EXECUTE FUNCTION statement_lines_money_min_scale();

COMMIT;

-- Scans the table without blocking reads or writes (SHARE UPDATE EXCLUSIVE). Kept outside the transaction above so
-- the type change isn't held open while a large table is scanned.
ALTER TABLE statement_lines VALIDATE CONSTRAINT statement_lines_amount_money_precision;
