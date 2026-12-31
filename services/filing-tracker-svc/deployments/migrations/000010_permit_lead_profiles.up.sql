-- LEG-10: the renewal lead time is tenant policy, not law, so a legal entity can set how many days ahead of a permit's
-- expiry date the renewal notice is sent. Statutory dates and periods are not stored here (jurisdiction-rules-svc owns
-- them); a profile is only how early this tenant wants to be told.
--
-- A profile is append-only: a change is a new version, never an edit, so what lead applied on a given day is always
-- recoverable. jurisdiction_id '*' is the entity-wide default. The lead in force for a permit is the latest version of
-- (entity, the permit's jurisdiction), else of (entity, '*'), else the service default, which the notice names.
--
-- jurisdiction_check records whether the jurisdiction code was verified against jurisdiction-rules-svc. It is
-- NOT_CHECKED until that service has been asked; nothing here claims the code is valid.
BEGIN;

CREATE TABLE IF NOT EXISTS permit_lead_profiles (
    profile_id         TEXT        NOT NULL,
    tenant_id          TEXT        NOT NULL,
    legal_entity_id    TEXT        NOT NULL,
    jurisdiction_id    TEXT        NOT NULL,
    version            INTEGER     NOT NULL,
    renewal_lead_days  INTEGER     NOT NULL,
    reason             TEXT        NOT NULL,
    jurisdiction_check TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    set_by             TEXT        NOT NULL,
    set_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (profile_id, tenant_id),
    CONSTRAINT uk_permit_lead_version UNIQUE (tenant_id, legal_entity_id, jurisdiction_id, version),
    CONSTRAINT ck_permit_lead_days CHECK (renewal_lead_days BETWEEN 1 AND 365),
    CONSTRAINT ck_permit_lead_reason CHECK (btrim(reason) <> ''),
    CONSTRAINT ck_permit_lead_jur CHECK (btrim(jurisdiction_id) <> ''),
    CONSTRAINT ck_permit_lead_check CHECK (jurisdiction_check IN ('NOT_CHECKED','VERIFIED','UNKNOWN_TO_RULES_SERVICE'))
);
CREATE INDEX IF NOT EXISTS idx_permit_lead_lookup ON permit_lead_profiles (tenant_id, legal_entity_id, jurisdiction_id, version DESC);

CREATE OR REPLACE FUNCTION permit_lead_profiles_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'permit_lead_profiles is append-only: a change is a new version';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_permit_lead_profiles_guard ON permit_lead_profiles;
CREATE TRIGGER trg_permit_lead_profiles_guard BEFORE UPDATE OR DELETE ON permit_lead_profiles
    FOR EACH ROW EXECUTE FUNCTION permit_lead_profiles_guard();

ALTER TABLE permit_lead_profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE permit_lead_profiles FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS permit_lead_profiles_tenant_isolation ON permit_lead_profiles;
CREATE POLICY permit_lead_profiles_tenant_isolation ON permit_lead_profiles FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
-- The sweep reads profiles across tenants only to decide which permits are due a notice; it never writes one.
DROP POLICY IF EXISTS permit_lead_profiles_sweep_scan ON permit_lead_profiles;
CREATE POLICY permit_lead_profiles_sweep_scan ON permit_lead_profiles FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.permit_sweep', true), ''), 'false') = 'true');

COMMIT;
