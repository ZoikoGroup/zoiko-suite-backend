-- Migration: 000037_money_precision.up.sql
--
-- ZS-DATA-001 §18 "Canonical Field Types & Precision": "Money physical precision: NUMERIC(38,12) for money;
-- currency/business rules determine posting/display rounding." D06: exact decimals only.
--
-- Every money column a journal amount flows into was NUMERIC(18,2) (or (24,2)/(20,2)). Postgres does not refuse a
-- third decimal there: it ROUNDS it on insert, so a KWD/BHD amount (three decimals), including the accounting
-- kernel's own postings, was silently changed.
--
-- This gives those columns the canonical capacity — up to 12 decimal places and 26 integer digits, i.e. what
-- NUMERIC(38,12) holds — as an unconstrained NUMERIC bounded by a CHECK, rather than as the typmod NUMERIC(38,12):
--
--   * A typmod pads every value to its scale on output: 100.00 would read back as "100.000000000000". Signed balance
--     snapshots, content hashes, reconciliations and the API are computed over that text, so every existing signature
--     would stop verifying and every consumer would see a different value. Unconstrained NUMERIC keeps each value's
--     own scale: existing 2-decimal amounts read back byte-identically, and a KWD 1234.125 reads back as 1234.125.
--   * NUMERIC(18,2) also normalised every write to two decimals (80 -> 80.00), and many writers rely on that text.
--     A BEFORE INSERT/UPDATE trigger per table keeps that: a value with fewer than two decimals is padded to two
--     (exact); a value with more keeps them. So text stays byte-identical for every two-decimal amount, whichever
--     writer stored it.
--   * Relaxing NUMERIC(p,s) to unconstrained NUMERIC is a catalog-only change in Postgres: no table rewrite. The
--     CHECKs are added NOT VALID (instant) and validated afterwards under SHARE UPDATE EXCLUSIVE, which does not
--     block reads or writes. Every existing value already satisfies them.
--
-- Columns already at six or more decimals (NUMERIC(24,6), (28,8)) hold every currency's minor unit and are unchanged.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE journal_lines
    ALTER COLUMN debit_amount  TYPE NUMERIC,
    ALTER COLUMN credit_amount TYPE NUMERIC,
    ADD CONSTRAINT journal_lines_money_precision CHECK (
        scale(debit_amount) <= 12 AND abs(debit_amount) < 1e26 AND scale(credit_amount) <= 12 AND abs(credit_amount) < 1e26) NOT VALID;

ALTER TABLE ledger_entries
    ALTER COLUMN debit_amount  TYPE NUMERIC,
    ALTER COLUMN credit_amount TYPE NUMERIC,
    ADD CONSTRAINT ledger_entries_money_precision CHECK (
        scale(debit_amount) <= 12 AND abs(debit_amount) < 1e26 AND scale(credit_amount) <= 12 AND abs(credit_amount) < 1e26) NOT VALID;

ALTER TABLE ledger_balances
    ALTER COLUMN debit_total  TYPE NUMERIC,
    ALTER COLUMN credit_total TYPE NUMERIC,
    ALTER COLUMN net_balance  TYPE NUMERIC,
    ADD CONSTRAINT ledger_balances_money_precision CHECK (
        scale(debit_total) <= 12 AND abs(debit_total) < 1e26 AND scale(credit_total) <= 12 AND abs(credit_total) < 1e26
        AND scale(net_balance) <= 12 AND abs(net_balance) < 1e26) NOT VALID;

ALTER TABLE trial_balance_lines
    ALTER COLUMN net_balance TYPE NUMERIC,
    ADD CONSTRAINT trial_balance_lines_money_precision CHECK (scale(net_balance) <= 12 AND abs(net_balance) < 1e26) NOT VALID;

ALTER TABLE balance_snapshots
    ALTER COLUMN total_debit  TYPE NUMERIC,
    ALTER COLUMN total_credit TYPE NUMERIC,
    ADD CONSTRAINT balance_snapshots_money_precision CHECK (
        scale(total_debit) <= 12 AND abs(total_debit) < 1e26 AND scale(total_credit) <= 12 AND abs(total_credit) < 1e26) NOT VALID;

ALTER TABLE consolidation_groups
    ALTER COLUMN ic_tolerance TYPE NUMERIC,
    ADD CONSTRAINT consolidation_groups_money_precision CHECK (scale(ic_tolerance) <= 12 AND abs(ic_tolerance) < 1e26) NOT VALID;

ALTER TABLE allocation_runs
    ALTER COLUMN pool_amount TYPE NUMERIC,
    ADD CONSTRAINT allocation_runs_money_precision CHECK (scale(pool_amount) <= 12 AND abs(pool_amount) < 1e26) NOT VALID;

ALTER TABLE migration_batches
    ALTER COLUMN total_debit  TYPE NUMERIC,
    ALTER COLUMN total_credit TYPE NUMERIC,
    ADD CONSTRAINT migration_batches_money_precision CHECK (
        scale(total_debit) <= 12 AND abs(total_debit) < 1e26 AND scale(total_credit) <= 12 AND abs(total_credit) < 1e26) NOT VALID;

ALTER TABLE migration_batch_lines
    ALTER COLUMN debit_amount  TYPE NUMERIC,
    ALTER COLUMN credit_amount TYPE NUMERIC,
    ADD CONSTRAINT migration_batch_lines_money_precision CHECK (
        scale(debit_amount) <= 12 AND abs(debit_amount) < 1e26 AND scale(credit_amount) <= 12 AND abs(credit_amount) < 1e26) NOT VALID;

-- gl_money_min_scale pads a money value to at least two decimal places, exactly (round to a larger scale only adds
-- zeros); a value with more decimals is returned unchanged.
CREATE OR REPLACE FUNCTION gl_money_min_scale(v NUMERIC) RETURNS NUMERIC
    LANGUAGE sql IMMUTABLE PARALLEL SAFE
    AS $$ SELECT CASE WHEN v IS NULL OR scale(v) >= 2 THEN v ELSE round(v, 2) END $$;

CREATE OR REPLACE FUNCTION journal_lines_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.debit_amount := gl_money_min_scale(NEW.debit_amount);
    NEW.credit_amount := gl_money_min_scale(NEW.credit_amount);
    RETURN NEW;
END $$;
CREATE TRIGGER journal_lines_money_min_scale BEFORE INSERT OR UPDATE OF debit_amount, credit_amount ON journal_lines
    FOR EACH ROW EXECUTE FUNCTION journal_lines_money_min_scale();

CREATE OR REPLACE FUNCTION ledger_entries_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.debit_amount := gl_money_min_scale(NEW.debit_amount);
    NEW.credit_amount := gl_money_min_scale(NEW.credit_amount);
    RETURN NEW;
END $$;
CREATE TRIGGER ledger_entries_money_min_scale BEFORE INSERT OR UPDATE OF debit_amount, credit_amount ON ledger_entries
    FOR EACH ROW EXECUTE FUNCTION ledger_entries_money_min_scale();

CREATE OR REPLACE FUNCTION ledger_balances_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.debit_total := gl_money_min_scale(NEW.debit_total);
    NEW.credit_total := gl_money_min_scale(NEW.credit_total);
    NEW.net_balance := gl_money_min_scale(NEW.net_balance);
    RETURN NEW;
END $$;
CREATE TRIGGER ledger_balances_money_min_scale BEFORE INSERT OR UPDATE OF debit_total, credit_total, net_balance ON ledger_balances
    FOR EACH ROW EXECUTE FUNCTION ledger_balances_money_min_scale();

CREATE OR REPLACE FUNCTION trial_balance_lines_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.net_balance := gl_money_min_scale(NEW.net_balance);
    RETURN NEW;
END $$;
CREATE TRIGGER trial_balance_lines_money_min_scale BEFORE INSERT OR UPDATE OF net_balance ON trial_balance_lines
    FOR EACH ROW EXECUTE FUNCTION trial_balance_lines_money_min_scale();

CREATE OR REPLACE FUNCTION balance_snapshots_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.total_debit := gl_money_min_scale(NEW.total_debit);
    NEW.total_credit := gl_money_min_scale(NEW.total_credit);
    RETURN NEW;
END $$;
CREATE TRIGGER balance_snapshots_money_min_scale BEFORE INSERT OR UPDATE OF total_debit, total_credit ON balance_snapshots
    FOR EACH ROW EXECUTE FUNCTION balance_snapshots_money_min_scale();

CREATE OR REPLACE FUNCTION consolidation_groups_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.ic_tolerance := gl_money_min_scale(NEW.ic_tolerance);
    RETURN NEW;
END $$;
CREATE TRIGGER consolidation_groups_money_min_scale BEFORE INSERT OR UPDATE OF ic_tolerance ON consolidation_groups
    FOR EACH ROW EXECUTE FUNCTION consolidation_groups_money_min_scale();

CREATE OR REPLACE FUNCTION allocation_runs_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.pool_amount := gl_money_min_scale(NEW.pool_amount);
    RETURN NEW;
END $$;
CREATE TRIGGER allocation_runs_money_min_scale BEFORE INSERT OR UPDATE OF pool_amount ON allocation_runs
    FOR EACH ROW EXECUTE FUNCTION allocation_runs_money_min_scale();

CREATE OR REPLACE FUNCTION migration_batches_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.total_debit := gl_money_min_scale(NEW.total_debit);
    NEW.total_credit := gl_money_min_scale(NEW.total_credit);
    RETURN NEW;
END $$;
CREATE TRIGGER migration_batches_money_min_scale BEFORE INSERT OR UPDATE OF total_debit, total_credit ON migration_batches
    FOR EACH ROW EXECUTE FUNCTION migration_batches_money_min_scale();

CREATE OR REPLACE FUNCTION migration_batch_lines_money_min_scale() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    NEW.debit_amount := gl_money_min_scale(NEW.debit_amount);
    NEW.credit_amount := gl_money_min_scale(NEW.credit_amount);
    RETURN NEW;
END $$;
CREATE TRIGGER migration_batch_lines_money_min_scale BEFORE INSERT OR UPDATE OF debit_amount, credit_amount ON migration_batch_lines
    FOR EACH ROW EXECUTE FUNCTION migration_batch_lines_money_min_scale();

COMMIT;

-- Validation scans each table without blocking reads or writes (SHARE UPDATE EXCLUSIVE). Kept outside the
-- transaction above so the type change is not held open while large tables are scanned.
ALTER TABLE journal_lines        VALIDATE CONSTRAINT journal_lines_money_precision;
ALTER TABLE ledger_entries       VALIDATE CONSTRAINT ledger_entries_money_precision;
ALTER TABLE ledger_balances      VALIDATE CONSTRAINT ledger_balances_money_precision;
ALTER TABLE trial_balance_lines  VALIDATE CONSTRAINT trial_balance_lines_money_precision;
ALTER TABLE balance_snapshots    VALIDATE CONSTRAINT balance_snapshots_money_precision;
ALTER TABLE consolidation_groups VALIDATE CONSTRAINT consolidation_groups_money_precision;
ALTER TABLE allocation_runs      VALIDATE CONSTRAINT allocation_runs_money_precision;
ALTER TABLE migration_batches    VALIDATE CONSTRAINT migration_batches_money_precision;
ALTER TABLE migration_batch_lines VALIDATE CONSTRAINT migration_batch_lines_money_precision;
