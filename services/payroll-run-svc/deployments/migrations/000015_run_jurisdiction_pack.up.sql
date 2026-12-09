-- Run context the Payroll Console needs (spec ZS-PP-PAY-021-R): which
-- jurisdiction a run is for, the currency it pays in, and the statutory
-- country pack it was prepared under. All nullable: runs created before this
-- migration have no recorded value, and the service must not invent one.
ALTER TABLE payroll_runs
    ADD COLUMN jurisdiction_code            VARCHAR(10),
    ADD COLUMN payment_currency             VARCHAR(3),
    ADD COLUMN country_pack_version         VARCHAR(100),
    ADD COLUMN country_pack_effective_date  DATE,
    -- Treasury account payments for this run are drawn from. Not verified here:
    -- treasury-svc verifies it (ACTIVE, ownership-verified, same entity and currency)
    -- when each payment instruction is created.
    ADD COLUMN payer_account_ref            VARCHAR(100);
