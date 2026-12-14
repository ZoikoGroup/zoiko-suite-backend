ALTER TABLE payroll_runs
    DROP COLUMN IF EXISTS jurisdiction_code,
    DROP COLUMN IF EXISTS payment_currency,
    DROP COLUMN IF EXISTS country_pack_version,
    DROP COLUMN IF EXISTS country_pack_effective_date,
    DROP COLUMN IF EXISTS payer_account_ref;
