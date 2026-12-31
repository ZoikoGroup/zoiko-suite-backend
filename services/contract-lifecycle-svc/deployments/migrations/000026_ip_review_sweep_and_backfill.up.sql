-- LEG-11: territory / encumbrance review sweep and the backfill of IP assets that predate the newer model.
--
-- 1. The review sweep reads IP territories, encumbrances and licences across tenants only to FIND what needs a
--    reviewer's attention (SELECT-only policies, named by app.ip_sweep, the same switch the IP date sweep uses). Each
--    flag is then written in a transaction scoped to that asset's tenant. The sweep decides nothing: it announces that
--    register data needs review and never changes a status.
--
-- 2. Assets created before ip_asset_territories / ip_ownership / ip_asset_classes existed carry only the single
--    jurisdiction field. The backfill brings them up to the new shape without inventing anything:
--      * a territory row is derived only from facts the asset itself carries (jurisdiction code, application or
--        registration number and date) and is marked origin = BACKFILL, code_check = NOT_CHECKED;
--      * ownership and classes are never made up: the mark says UNVERIFIED (applicable, nothing recorded);
--      * nothing is checked against an office, a security register or jurisdiction-rules-svc (NOT_CHECKED).
--    ip_backfill_marks is the append-only record of what was done to each asset and under which backfill version. A
--    second run finds the mark and does nothing.
BEGIN;

-- ---- sweep scan access (SELECT only) ----
DROP POLICY IF EXISTS ip_asset_territories_sweep_scan ON ip_asset_territories;
CREATE POLICY ip_asset_territories_sweep_scan ON ip_asset_territories FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.ip_sweep', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS ip_encumbrances_sweep_scan ON ip_encumbrances;
CREATE POLICY ip_encumbrances_sweep_scan ON ip_encumbrances FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.ip_sweep', true), ''), 'false') = 'true');
DROP POLICY IF EXISTS ip_licences_sweep_scan ON ip_licences;
CREATE POLICY ip_licences_sweep_scan ON ip_licences FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.ip_sweep', true), ''), 'false') = 'true');

-- One flag per (asset, event type, review_key): the sweep looks the key up before it writes.
CREATE INDEX IF NOT EXISTS idx_ip_events_review ON ip_events (tenant_id, asset_id, event_type, (detail->>'review_key'))
    WHERE event_type IN ('ip.territory_review_flagged','ip.encumbrance_review_flagged');
CREATE INDEX IF NOT EXISTS idx_ip_encumbrances_active ON ip_encumbrances (tenant_id, asset_id) WHERE status = 'ACTIVE';

-- ---- where a territory row came from ----
ALTER TABLE ip_asset_territories ADD COLUMN IF NOT EXISTS origin TEXT NOT NULL DEFAULT 'RECORDED';
ALTER TABLE ip_asset_territories DROP CONSTRAINT IF EXISTS ck_ip_territory_origin;
ALTER TABLE ip_asset_territories ADD CONSTRAINT ck_ip_territory_origin CHECK (origin IN ('RECORDED','BACKFILL'));

CREATE OR REPLACE FUNCTION ip_territory_origin_guard() RETURNS trigger AS $$
BEGIN
    IF NEW.origin IS DISTINCT FROM OLD.origin THEN
        RAISE EXCEPTION 'ip_asset_territories: the origin of a territory row cannot be changed';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_ip_territory_origin_guard ON ip_asset_territories;
CREATE TRIGGER trg_ip_territory_origin_guard BEFORE UPDATE ON ip_asset_territories
    FOR EACH ROW EXECUTE FUNCTION ip_territory_origin_guard();

-- ---- backfill marks: append-only ----
CREATE TABLE IF NOT EXISTS ip_backfill_marks (
    mark_id                 TEXT        NOT NULL,
    tenant_id               TEXT        NOT NULL,
    asset_id                TEXT        NOT NULL,
    backfill_version        INTEGER     NOT NULL,
    -- How the territory side was brought up to date.
    territory_basis         TEXT        NOT NULL,
    territory_id            TEXT,
    -- Ownership and classes are never invented: UNVERIFIED says "applicable, nothing recorded, not guessed".
    ownership_status        TEXT        NOT NULL,
    classes_status          TEXT        NOT NULL,
    -- Always NOT_CHECKED here: no office, security register or jurisdiction-rules-svc lookup is made by the backfill.
    territory_code_check    TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    office_register_check   TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    reason                  TEXT        NOT NULL,
    backfilled_by           TEXT        NOT NULL,
    backfilled_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (mark_id, tenant_id),
    CONSTRAINT uk_ip_backfill_asset_version UNIQUE (tenant_id, asset_id, backfill_version),
    CONSTRAINT ck_ip_backfill_territory CHECK (territory_basis IN
        ('DERIVED_FROM_JURISDICTION','ALREADY_RECORDED','NO_JURISDICTION','JURISDICTION_NOT_A_TERRITORY_CODE','ASSET_FINAL')),
    CONSTRAINT ck_ip_backfill_territory_id CHECK ((territory_basis = 'DERIVED_FROM_JURISDICTION') = (territory_id IS NOT NULL)),
    CONSTRAINT ck_ip_backfill_ownership CHECK (ownership_status IN ('RECORDED','UNVERIFIED')),
    CONSTRAINT ck_ip_backfill_classes CHECK (classes_status IN ('RECORDED','UNVERIFIED','NOT_APPLICABLE')),
    CONSTRAINT ck_ip_backfill_checks CHECK (territory_code_check = 'NOT_CHECKED' AND office_register_check = 'NOT_CHECKED'),
    CONSTRAINT ck_ip_backfill_reason CHECK (btrim(reason) <> ''),
    CONSTRAINT ck_ip_backfill_version CHECK (backfill_version >= 1)
);
CREATE INDEX IF NOT EXISTS idx_ip_backfill_asset ON ip_backfill_marks (tenant_id, asset_id);

CREATE OR REPLACE FUNCTION ip_backfill_marks_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'ip_backfill_marks is append-only: a backfill is recorded once per asset and version';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_ip_backfill_marks_guard ON ip_backfill_marks;
CREATE TRIGGER trg_ip_backfill_marks_guard BEFORE UPDATE OR DELETE ON ip_backfill_marks
    FOR EACH ROW EXECUTE FUNCTION ip_backfill_marks_guard();

ALTER TABLE ip_backfill_marks ENABLE ROW LEVEL SECURITY;
ALTER TABLE ip_backfill_marks FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS ip_backfill_marks_tenant_isolation ON ip_backfill_marks;
CREATE POLICY ip_backfill_marks_tenant_isolation ON ip_backfill_marks FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
