-- Migration: 000022_bank_side_from_bnk03.down.sql
--
-- Rolling back drops the link between projected lines and their BNK-03 statements, and narrows bank_reference to
-- VARCHAR(255). Both would lose evidence once BNK-03-sourced data exists (or a reference is longer than 255), so this
-- refuses while either is true.

BEGIN;

SET LOCAL lock_timeout = '10s';

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM statement_lines WHERE source_system <> 'bank-reconciliation-svc' OR length(bank_reference) > 255)
       OR EXISTS (SELECT 1 FROM reconciliation_population_lines WHERE length(bank_reference) > 255)
       OR EXISTS (SELECT 1 FROM reconciliation_populations WHERE bank_source <> 'legacy') THEN
        RAISE EXCEPTION 'refusing to roll back 000022: BNK-03-sourced lines/populations (or references over 255 characters) exist';
    END IF;
END $$;

ALTER TABLE reconciliation_populations
    DROP CONSTRAINT IF EXISTS reconciliation_populations_bnk03_complete,
    DROP CONSTRAINT IF EXISTS reconciliation_populations_bank_source,
    DROP COLUMN IF EXISTS bank_excluded_statements,
    DROP COLUMN IF EXISTS bank_source_query,
    DROP COLUMN IF EXISTS bank_source_watermark,
    DROP COLUMN IF EXISTS bank_statement_id,
    DROP COLUMN IF EXISTS bank_source;

ALTER TABLE reconciliation_population_lines ALTER COLUMN bank_reference TYPE VARCHAR(255);

DROP INDEX IF EXISTS idx_statement_lines_source_statement;
ALTER TABLE statement_lines
    DROP CONSTRAINT IF EXISTS statement_lines_source_statement,
    DROP CONSTRAINT IF EXISTS statement_lines_source_system,
    DROP COLUMN IF EXISTS source_statement_id,
    DROP COLUMN IF EXISTS source_system,
    ALTER COLUMN bank_reference TYPE VARCHAR(255);

COMMIT;
