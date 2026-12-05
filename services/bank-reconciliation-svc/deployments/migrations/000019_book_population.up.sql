-- Migration: 000019_book_population.up.sql
--
-- BR-02a (SPEC_DEVIATIONS A1, part a). BNK-05: "Reconcile bank statement activity and balances to authoritative
-- ledger/subledger/payment/receipt populations"; "BNK-05 freezes bank/book populations with hashes/counts/totals";
-- required inputs include "ledger cash entries". Until now only the BANK side was frozen, so an entry that existed
-- only in the books (a duplicate posting, an uncleared cheque) was never seen and a run could certify past it.
--
--   * reconciliation_runs.gl_cash_account_code: the GL cash account this bank account posts to. Optional on start;
--     otherwise derived at freeze from the statement lines, which must agree. A run must know it even on a day with
--     no bank lines, which is exactly the day a books-only error would otherwise go unseen.
--   * reconciliation_populations: the frozen BOOK side's summary beside the bank side's, in the same append-only row:
--     count, exact total, hash, the source's watermark, the cash account and the source query it was read with.
--     population_sides records whether a population is two-sided. Rows frozen before this migration are 1 (bank
--     only) via the DEFAULT; the application writes 2, and a CHECK requires every book field on a 2.
--   * reconciliation_book_population_lines: every frozen GL posting (one per general-ledger-svc journal line on the
--     cash account in the statement window), append-only and tenant-isolated like reconciliation_population_lines.
--
-- Adding nullable columns and a column with a constant DEFAULT are catalog-only changes; CHECKs are added NOT VALID
-- and validated after COMMIT without blocking reads or writes. Every existing population is population_sides = 1.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE reconciliation_runs
    ADD COLUMN gl_cash_account_code VARCHAR(64),
    ADD CONSTRAINT reconciliation_runs_cash_account_not_blank
        CHECK (gl_cash_account_code IS NULL OR btrim(gl_cash_account_code) <> '') NOT VALID;

ALTER TABLE reconciliation_populations
    ADD COLUMN population_sides       SMALLINT NOT NULL DEFAULT 1,
    ADD COLUMN book_cash_account_code VARCHAR(64),
    ADD COLUMN book_line_count        INTEGER,
    ADD COLUMN book_total_amount      NUMERIC,
    ADD COLUMN book_population_hash   VARCHAR(64),
    ADD COLUMN book_watermark         TEXT,
    ADD COLUMN book_source            TEXT,
    ADD CONSTRAINT reconciliation_populations_sides_known CHECK (population_sides IN (1, 2)) NOT VALID,
    ADD CONSTRAINT reconciliation_populations_book_side_complete CHECK (
        population_sides = 1
        OR (book_cash_account_code IS NOT NULL AND book_line_count IS NOT NULL AND book_line_count >= 0
            AND book_total_amount IS NOT NULL AND book_population_hash IS NOT NULL
            AND book_watermark IS NOT NULL AND book_source IS NOT NULL)) NOT VALID,
    ADD CONSTRAINT reconciliation_populations_book_total_precision CHECK (
        book_total_amount IS NULL OR (scale(book_total_amount) <= 12 AND abs(book_total_amount) < 1e26)) NOT VALID;

CREATE TABLE reconciliation_book_population_lines (
    id                BIGSERIAL PRIMARY KEY,
    population_id     UUID NOT NULL REFERENCES reconciliation_populations(population_id),
    tenant_id         UUID NOT NULL,
    record_id         VARCHAR(255) NOT NULL,   -- general-ledger-svc journal_line_id
    journal_id        VARCHAR(255) NOT NULL,
    reference         VARCHAR(255) NOT NULL,
    account_code      VARCHAR(64)  NOT NULL,
    amount            NUMERIC      NOT NULL,   -- signed: positive = money into the account (normal_balance DEBIT)
    currency          VARCHAR(16)  NOT NULL,
    transaction_date  DATE         NOT NULL,
    row_hash          VARCHAR(64)  NOT NULL,
    CONSTRAINT book_population_lines_unique_record UNIQUE (population_id, record_id),
    CONSTRAINT book_population_lines_money_precision CHECK (scale(amount) <= 12 AND abs(amount) < 1e26)
);

CREATE INDEX idx_book_population_lines_journal ON reconciliation_book_population_lines (population_id, journal_id);

ALTER TABLE reconciliation_book_population_lines ENABLE ROW LEVEL SECURITY;
ALTER TABLE reconciliation_book_population_lines FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation_policy ON reconciliation_book_population_lines
    FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)::UUID)
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true)::UUID);

CREATE OR REPLACE FUNCTION reject_book_population_line_mutation() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION 'reconciliation_book_population_lines rows are append-only evidence';
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_reject_book_population_line_mutation
    BEFORE UPDATE OR DELETE ON reconciliation_book_population_lines
    FOR EACH ROW EXECUTE FUNCTION reject_book_population_line_mutation();

COMMIT;

ALTER TABLE reconciliation_runs         VALIDATE CONSTRAINT reconciliation_runs_cash_account_not_blank;
ALTER TABLE reconciliation_populations  VALIDATE CONSTRAINT reconciliation_populations_sides_known;
ALTER TABLE reconciliation_populations  VALIDATE CONSTRAINT reconciliation_populations_book_side_complete;
ALTER TABLE reconciliation_populations  VALIDATE CONSTRAINT reconciliation_populations_book_total_precision;
