-- TR-17b1 (treasury B56): what an FX exposure snapshot is measured against, and what it covers.
-- ZS-SVC-E-001 BNK-10 takes the reporting currency from the caller and resolves "functional currency; monetary/non-
-- monetary classification where relevant; approved spot/forward/reference rates" itself; ZS-FIN-CTO-003: "FX positions
-- show source/age and explicit nonpublishable partial state". Decision request T15 (treasury-open-decisions.md).
--
-- functional_currency keeps its meaning: the currency the figures are translated into, which BNK-10 calls the
-- reporting currency (the API now also names it reporting_currency). The new columns:
--   entity_functional_currency          the legal entity's functional currency, from REF-01 (tenant-entity-registry-svc
--                                       legal_entities.default_currency_code). An exposure in it is not foreign.
--   entity_functional_currency_source   'REF-01'.
--   entity_functional_currency_version  the entity record's version the currency was read from.
--   coverage                            every source class BNK-10 names, COUNTED or NOT_INTEGRATED, and the ACC-10
--                                       classification basis of each counted class.
--   rate_basis                          REF03_SPOT, TREASURY_RECORDED (treasury's own untyped fx_rates) or IDENTITY
--                                       (exposure currency = reporting currency). None is a forward valuation.
-- A snapshot written before this has all five NULL: its functional_currency was whatever the caller sent. Nothing is
-- backfilled: a guessed functional currency would be lineage nobody recorded.
ALTER TABLE fx_exposure_snapshots
    ADD COLUMN entity_functional_currency VARCHAR(3) NULL,
    ADD COLUMN entity_functional_currency_source TEXT NULL,
    ADD COLUMN entity_functional_currency_version BIGINT NULL,
    ADD COLUMN coverage JSONB NULL,
    ADD COLUMN rate_basis TEXT NULL;

-- All five or none, and when present: a REF-01 currency of three capitals that is not the exposure currency, a
-- non-empty coverage array, a known rate basis, and IDENTITY exactly when nothing was translated. The IS NOT NULL
-- terms are needed: a CHECK passes when its expression is NULL, and a comparison with a missing column is NULL.
ALTER TABLE fx_exposure_snapshots
    ADD CONSTRAINT fx_exposure_snapshots_basis CHECK (
        (entity_functional_currency IS NULL
            AND entity_functional_currency_source IS NULL
            AND entity_functional_currency_version IS NULL
            AND coverage IS NULL
            AND rate_basis IS NULL)
        OR (entity_functional_currency IS NOT NULL
            AND entity_functional_currency_source IS NOT NULL
            AND entity_functional_currency_version IS NOT NULL
            AND coverage IS NOT NULL
            AND rate_basis IS NOT NULL
            AND entity_functional_currency ~ '^[A-Z]{3}$'
            AND entity_functional_currency <> exposure_currency
            AND entity_functional_currency_source = 'REF-01'
            AND entity_functional_currency_version >= 0
            AND jsonb_typeof(coverage) = 'array'
            AND jsonb_array_length(coverage) > 0
            AND rate_basis IN ('REF03_SPOT', 'TREASURY_RECORDED', 'IDENTITY')
            AND (rate_basis = 'IDENTITY') = (exposure_currency = functional_currency))
    );

-- Every snapshot written from now on records its basis, whatever path writes it; rows already written are untouched.
CREATE OR REPLACE FUNCTION require_fx_exposure_basis() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.entity_functional_currency IS NULL THEN
        RAISE EXCEPTION 'fx exposure snapshot % has no entity functional currency, coverage or rate basis (TR-17b1)', NEW.snapshot_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_require_fx_exposure_basis
    BEFORE INSERT ON fx_exposure_snapshots
    FOR EACH ROW EXECUTE FUNCTION require_fx_exposure_basis();

-- Like every other calculated figure (migrations 000009, 000023), the basis is immutable once written.
CREATE OR REPLACE FUNCTION reject_fx_exposure_basis_change() RETURNS TRIGGER AS $$
BEGIN
    IF NEW.entity_functional_currency IS DISTINCT FROM OLD.entity_functional_currency
        OR NEW.entity_functional_currency_source IS DISTINCT FROM OLD.entity_functional_currency_source
        OR NEW.entity_functional_currency_version IS DISTINCT FROM OLD.entity_functional_currency_version
        OR NEW.coverage IS DISTINCT FROM OLD.coverage
        OR NEW.rate_basis IS DISTINCT FROM OLD.rate_basis
    THEN
        RAISE EXCEPTION 'fx exposure snapshot % basis is immutable once written', OLD.snapshot_id;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER trg_reject_fx_exposure_basis_change
    BEFORE UPDATE ON fx_exposure_snapshots
    FOR EACH ROW EXECUTE FUNCTION reject_fx_exposure_basis_change();
