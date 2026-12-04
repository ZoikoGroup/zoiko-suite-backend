-- Migration 000005: the salary-component fields the store already reads and writes.
--
-- Commit 1aa63da05 (monolith alignment) added these to SalaryComponent and to
-- the store's column list without a migration, so every component read and
-- write failed on a missing column. All are optional and nullable.

ALTER TABLE salary_components ADD COLUMN IF NOT EXISTS statutory_component BOOLEAN;
ALTER TABLE salary_components ADD COLUMN IF NOT EXISTS tax_code VARCHAR(64);
ALTER TABLE salary_components ADD COLUMN IF NOT EXISTS pf_contribution_type VARCHAR(16)
    CHECK (pf_contribution_type IS NULL OR pf_contribution_type IN ('EMPLOYEE', 'EMPLOYER', 'BOTH'));
ALTER TABLE salary_components ADD COLUMN IF NOT EXISTS esi_coverage BOOLEAN;
ALTER TABLE salary_components ADD COLUMN IF NOT EXISTS pt_applicable BOOLEAN;
ALTER TABLE salary_components ADD COLUMN IF NOT EXISTS is_flexible BOOLEAN;
ALTER TABLE salary_components ADD COLUMN IF NOT EXISTS min_value DOUBLE PRECISION;
ALTER TABLE salary_components ADD COLUMN IF NOT EXISTS max_value DOUBLE PRECISION;
