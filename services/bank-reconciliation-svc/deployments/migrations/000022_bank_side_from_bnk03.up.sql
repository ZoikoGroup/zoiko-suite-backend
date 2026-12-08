-- Migration: 000022_bank_side_from_bnk03.up.sql
--
-- BR-11b (SPEC_DEVIATIONS A12, source scope). BNK-03 (banking-connector-svc) owns "Statement/source evidence,
-- balances, source IDs and import watermark"; BNK-05 consumes it (Banking spec authority table, §9). With
-- BANK_SIDE_SOURCE=bnk03 the BANK side is read from BNK-03's ACCEPTED statement, and statement_lines holds a
-- PROJECTION of its lines (one row per BNK-03 line id) only to carry match state.
--
-- statement_lines:
--   source_system        'bank-reconciliation-svc' for rows from this service's own register (every existing row,
--                        via the DEFAULT) or 'banking-connector-svc' for projected BNK-03 lines;
--   source_statement_id  the BNK-03 statement a projected line belongs to (NULL for register rows; a CHECK keeps
--                        the two columns consistent);
--   bank_reference       widened VARCHAR(255) -> TEXT: BNK-03's raw_reference is TEXT, and truncating a bank's
--                        reference would alter evidence. Catalog-only for Postgres (no rewrite). The same for
--                        reconciliation_population_lines.bank_reference, the frozen copy.
-- reconciliation_populations:
--   bank_source          'legacy' (register) or 'BNK-03';
--   bank_statement_id, bank_source_watermark, bank_source_query  the statement used, BNK-03's statements+lines
--                        watermarks and the exact reads (required for 'BNK-03' by a CHECK);
--   bank_excluded_statements  QUARANTINED/REJECTED statements in the window that were deliberately not used, with
--                        their line counts (ZS-CONTROL-001 §9: exclusions carry count impact).
-- Every existing row is a register row / legacy population. Defaults and NOT VALID checks: catalog-only.

BEGIN;

SET LOCAL lock_timeout = '10s';

ALTER TABLE statement_lines
    ALTER COLUMN bank_reference TYPE TEXT,
    ADD COLUMN source_system VARCHAR(32) NOT NULL DEFAULT 'bank-reconciliation-svc',
    ADD COLUMN source_statement_id VARCHAR(64),
    ADD CONSTRAINT statement_lines_source_system CHECK (source_system IN ('bank-reconciliation-svc', 'banking-connector-svc')) NOT VALID,
    ADD CONSTRAINT statement_lines_source_statement CHECK (
        (source_system = 'banking-connector-svc') = (source_statement_id IS NOT NULL)) NOT VALID;

-- The frozen evidence copy of the reference is widened too: freezing a projected line copies it there.
ALTER TABLE reconciliation_population_lines
    ALTER COLUMN bank_reference TYPE TEXT;

CREATE INDEX idx_statement_lines_source_statement ON statement_lines (tenant_id, source_statement_id)
    WHERE source_statement_id IS NOT NULL;

ALTER TABLE reconciliation_populations
    ADD COLUMN bank_source VARCHAR(16) NOT NULL DEFAULT 'legacy',
    ADD COLUMN bank_statement_id VARCHAR(64),
    ADD COLUMN bank_source_watermark TEXT,
    ADD COLUMN bank_source_query TEXT,
    ADD COLUMN bank_excluded_statements JSONB NOT NULL DEFAULT '[]',
    ADD CONSTRAINT reconciliation_populations_bank_source CHECK (bank_source IN ('legacy', 'BNK-03')) NOT VALID,
    ADD CONSTRAINT reconciliation_populations_bnk03_complete CHECK (
        bank_source = 'legacy'
        OR (bank_statement_id IS NOT NULL AND bank_source_watermark IS NOT NULL AND bank_source_query IS NOT NULL)) NOT VALID;

COMMIT;

ALTER TABLE statement_lines            VALIDATE CONSTRAINT statement_lines_source_system;
ALTER TABLE statement_lines            VALIDATE CONSTRAINT statement_lines_source_statement;
ALTER TABLE reconciliation_populations VALIDATE CONSTRAINT reconciliation_populations_bank_source;
ALTER TABLE reconciliation_populations VALIDATE CONSTRAINT reconciliation_populations_bnk03_complete;
