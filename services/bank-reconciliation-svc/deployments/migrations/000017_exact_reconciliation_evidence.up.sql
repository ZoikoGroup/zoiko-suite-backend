-- Migration: 000017_exact_reconciliation_evidence.up.sql
--
-- BR-01 (SPEC_DEVIATIONS A16), evidence side. BNK-05: "freezes bank/book populations with hashes/counts/totals";
-- NFR: "deterministic population reproduction". ZS-DATA-001 D06: exact decimals only.
--
-- Frozen evidence recorded money only as *_cents BIGINT, computed in Go as math.Round(float64 * 100). That can't hold
-- a 3-decimal amount (1.234 BHD has no exact cents value) and, near 1e14, recorded a total one cent away from the
-- rows it froze, so the evidence couldn't be reproduced from the data.
--
-- Evidence is append-only and is never rewritten, so this ADDS exact columns beside the legacy ones:
--
--   * reconciliation_population_lines.amount and reconciliation_populations.total_amount: exact NUMERIC, written for
--     every row from now on. NULL on rows
--     recorded before this migration. Those keep only their cents, which is what their hashes were computed over.
--     Backfilling cents/100 would record the old float-derived figure as if it were exact.
--   * The *_cents columns stay and lose NOT NULL. New rows still get them, but only exactly (amount x 100 when that
--     is an integer that fits); a 3-decimal amount gets NULL rather than a rounded figure.
--   * reconciliation_populations.hash_version names the recipe bank_population_hash (and its lines' row_hash) was
--     computed with, so either can be reproduced: 1 = cents (every row before this migration, via the DEFAULT),
--     2 = exact canonical decimal text. The application writes 2 explicitly.
--
-- CHECKs keep one exact figure on every row: a version-2 population must carry total_amount, and every line must carry
-- at least one of its two amount columns. (Multi-journal allocation evidence is 000018: a separate migration because
-- statement_line_matched_journals is the only table it touches, which its down-guard test relies on.) Adding a column with a constant DEFAULT and dropping
-- NOT NULL are catalog-only changes (no rewrite); CHECKs are added NOT VALID and validated after COMMIT without
-- blocking reads or writes.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE reconciliation_populations
    ADD COLUMN total_amount NUMERIC,
    ADD COLUMN hash_version SMALLINT NOT NULL DEFAULT 1,
    ALTER COLUMN total_amount_cents DROP NOT NULL,
    ADD CONSTRAINT reconciliation_populations_hash_version_known CHECK (hash_version IN (1, 2)) NOT VALID,
    ADD CONSTRAINT reconciliation_populations_exact_total
        CHECK (hash_version = 1 OR total_amount IS NOT NULL) NOT VALID,
    ADD CONSTRAINT reconciliation_populations_total_money_precision
        CHECK (total_amount IS NULL OR (scale(total_amount) <= 12 AND abs(total_amount) < 1e26)) NOT VALID;

ALTER TABLE reconciliation_population_lines
    ADD COLUMN amount NUMERIC,
    ALTER COLUMN amount_cents DROP NOT NULL,
    ADD CONSTRAINT reconciliation_population_lines_has_amount
        CHECK (amount IS NOT NULL OR amount_cents IS NOT NULL) NOT VALID,
    ADD CONSTRAINT reconciliation_population_lines_money_precision
        CHECK (amount IS NULL OR (scale(amount) <= 12 AND abs(amount) < 1e26)) NOT VALID;

COMMIT;

ALTER TABLE reconciliation_populations      VALIDATE CONSTRAINT reconciliation_populations_hash_version_known;
ALTER TABLE reconciliation_populations      VALIDATE CONSTRAINT reconciliation_populations_exact_total;
ALTER TABLE reconciliation_populations      VALIDATE CONSTRAINT reconciliation_populations_total_money_precision;
ALTER TABLE reconciliation_population_lines VALIDATE CONSTRAINT reconciliation_population_lines_has_amount;
ALTER TABLE reconciliation_population_lines VALIDATE CONSTRAINT reconciliation_population_lines_money_precision;
