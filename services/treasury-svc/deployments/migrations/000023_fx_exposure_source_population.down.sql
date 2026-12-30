-- Refused while any snapshot records a source population: dropping it would
-- erase the lineage of calculated or published exposure.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM fx_exposure_snapshots WHERE source_population_hash <> '') THEN
        RAISE EXCEPTION '000023 down refused: fx exposure snapshots record a source population';
    END IF;
END
$$;
DROP TRIGGER IF EXISTS trg_reject_fx_exposure_population_change ON fx_exposure_snapshots;
DROP FUNCTION IF EXISTS reject_fx_exposure_population_change();
ALTER TABLE fx_exposure_snapshots
    DROP COLUMN IF EXISTS bank_balances,
    DROP COLUMN IF EXISTS source_population_count,
    DROP COLUMN IF EXISTS source_population_hash;
