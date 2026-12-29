-- Refused while any snapshot records its basis: dropping it would erase the functional currency, coverage and rate
-- basis of calculated or published exposure.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM fx_exposure_snapshots WHERE entity_functional_currency IS NOT NULL) THEN
        RAISE EXCEPTION '000040 down refused: fx exposure snapshots record their functional currency, coverage and rate basis';
    END IF;
END
$$;
DROP TRIGGER IF EXISTS trg_reject_fx_exposure_basis_change ON fx_exposure_snapshots;
DROP FUNCTION IF EXISTS reject_fx_exposure_basis_change();
DROP TRIGGER IF EXISTS trg_require_fx_exposure_basis ON fx_exposure_snapshots;
DROP FUNCTION IF EXISTS require_fx_exposure_basis();
ALTER TABLE fx_exposure_snapshots DROP CONSTRAINT IF EXISTS fx_exposure_snapshots_basis;
ALTER TABLE fx_exposure_snapshots
    DROP COLUMN IF EXISTS rate_basis,
    DROP COLUMN IF EXISTS coverage,
    DROP COLUMN IF EXISTS entity_functional_currency_version,
    DROP COLUMN IF EXISTS entity_functional_currency_source,
    DROP COLUMN IF EXISTS entity_functional_currency;
