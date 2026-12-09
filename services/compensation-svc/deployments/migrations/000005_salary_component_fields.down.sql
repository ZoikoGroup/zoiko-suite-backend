ALTER TABLE salary_components
    DROP COLUMN IF EXISTS max_value,
    DROP COLUMN IF EXISTS min_value,
    DROP COLUMN IF EXISTS is_flexible,
    DROP COLUMN IF EXISTS pt_applicable,
    DROP COLUMN IF EXISTS esi_coverage,
    DROP COLUMN IF EXISTS pf_contribution_type,
    DROP COLUMN IF EXISTS tax_code,
    DROP COLUMN IF EXISTS statutory_component;
