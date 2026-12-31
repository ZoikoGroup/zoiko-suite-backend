-- LEG-02: an officer's scheduled end of term can be announced ahead of the date. How far ahead is the tenant's own
-- policy, set per legal entity. It is a notice preference, not a statutory period, and it is opt-in: with no profile
-- no early notice is sent (the lead is NOT_CONFIGURED, not a guessed number of days). The notice after the date has
-- passed (TERM_EXPIRED) does not depend on a profile.
--
-- A profile is append-only: a change is a new version, never an edit, so what lead applied on a given day is
-- recoverable. The notice only reports the scheduled end of term; the office-holder's actual status still changes
-- only on recorded resignation, removal or filing evidence.
BEGIN;

CREATE TABLE IF NOT EXISTS officer_term_lead_profiles (
    profile_id            TEXT        NOT NULL,
    tenant_id             TEXT        NOT NULL,
    legal_entity_id       TEXT        NOT NULL,
    version               INTEGER     NOT NULL,
    term_notice_lead_days INTEGER     NOT NULL,
    reason                TEXT        NOT NULL,
    set_by                TEXT        NOT NULL,
    set_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (profile_id, tenant_id),
    CONSTRAINT uk_officer_term_lead_version UNIQUE (tenant_id, legal_entity_id, version),
    CONSTRAINT ck_officer_term_lead_days CHECK (term_notice_lead_days BETWEEN 1 AND 365),
    CONSTRAINT ck_officer_term_lead_reason CHECK (btrim(reason) <> '')
);
CREATE INDEX IF NOT EXISTS idx_officer_term_lead_lookup ON officer_term_lead_profiles (tenant_id, legal_entity_id, version DESC);

CREATE OR REPLACE FUNCTION officer_term_lead_profiles_guard() RETURNS trigger AS $$
BEGIN
    RAISE EXCEPTION 'officer_term_lead_profiles is append-only: a change is a new version';
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_officer_term_lead_profiles_guard ON officer_term_lead_profiles;
CREATE TRIGGER trg_officer_term_lead_profiles_guard BEFORE UPDATE OR DELETE ON officer_term_lead_profiles
    FOR EACH ROW EXECUTE FUNCTION officer_term_lead_profiles_guard();

ALTER TABLE officer_term_lead_profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE officer_term_lead_profiles FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS officer_term_lead_profiles_tenant_isolation ON officer_term_lead_profiles;
CREATE POLICY officer_term_lead_profiles_tenant_isolation ON officer_term_lead_profiles FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));
-- The sweep reads profiles across tenants only to decide which appointments are due a notice; it never writes one.
DROP POLICY IF EXISTS officer_term_lead_profiles_sweep_scan ON officer_term_lead_profiles;
CREATE POLICY officer_term_lead_profiles_sweep_scan ON officer_term_lead_profiles FOR SELECT
    USING (COALESCE(NULLIF(current_setting('app.officer_sweep', true), ''), 'false') = 'true');

COMMIT;
