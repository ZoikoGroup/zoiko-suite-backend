-- CTO directive Q9: draft-only tolerance for an unknown jurisdiction, and a gate on the protected actions.
--
-- contracts.jurisdiction stays the GOVERNING LAW code. Forum, incorporation jurisdiction, performance location and the
-- applicable regulatory regimes are separate facts and are held, additively, in contract_jurisdiction_profiles (one row
-- per contract). A contract with NO row is a legacy contract: its jurisdiction review reads NOT_CHECKED (never
-- certified) and its gate_mode reads LEGACY, which keeps its existing lifecycle working.
--
-- A new contract gets gate_mode ENFORCED: approval (where policy requires a JURISDICTION review), sending for
-- signature and recording execution are refused until a JURISDICTION review has been APPROVED by someone other than
-- the requester (that approval sets jurisdiction_review = CERTIFIED here). Any later edit of the contract content
-- resets it to NOT_CHECKED.
--
-- provenance IMPORTED_UNVERIFIED records an externally executed instrument as historical evidence only; it is never
-- activated as verified.
BEGIN;

ALTER TABLE contract_review_policies DROP CONSTRAINT IF EXISTS ck_policy_kind;
ALTER TABLE contract_review_policies ADD CONSTRAINT ck_policy_kind CHECK (review_kind IN
    ('COMMERCIAL','FINANCE','TAX','SECURITY','PRIVACY','PROCUREMENT','JURISDICTION'));
ALTER TABLE contract_reviews DROP CONSTRAINT IF EXISTS ck_review_kind;
ALTER TABLE contract_reviews ADD CONSTRAINT ck_review_kind CHECK (review_kind IN
    ('COMMERCIAL','FINANCE','TAX','SECURITY','PRIVACY','PROCUREMENT','JURISDICTION'));

CREATE TABLE IF NOT EXISTS contract_jurisdiction_profiles (
    contract_id                 TEXT        NOT NULL,
    tenant_id                   TEXT        NOT NULL,
    gate_mode                   TEXT        NOT NULL DEFAULT 'ENFORCED',
    provenance                  TEXT        NOT NULL DEFAULT 'NATIVE',
    import_source_reference     TEXT,
    forum_jurisdiction          TEXT,
    incorporation_jurisdiction  TEXT,
    performance_location        TEXT,
    regulatory_regimes          TEXT[]      NOT NULL DEFAULT '{}',
    unresolved_jurisdiction_ref TEXT,
    jurisdiction_review         TEXT        NOT NULL DEFAULT 'NOT_CHECKED',
    certified_review_id         TEXT,
    certified_by                TEXT,
    certified_at                TIMESTAMPTZ,
    created_at                  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at                  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (contract_id, tenant_id),
    CONSTRAINT ck_cjp_gate CHECK (gate_mode IN ('ENFORCED','LEGACY')),
    CONSTRAINT ck_cjp_provenance CHECK (provenance IN ('NATIVE','IMPORTED_UNVERIFIED')),
    CONSTRAINT ck_cjp_review CHECK (jurisdiction_review IN ('NOT_CHECKED','CERTIFIED')),
    CONSTRAINT ck_cjp_import_ref CHECK (provenance = 'NATIVE' OR COALESCE(import_source_reference,'') <> ''),
    CONSTRAINT ck_cjp_certified CHECK (jurisdiction_review <> 'CERTIFIED' OR (certified_by IS NOT NULL AND certified_at IS NOT NULL))
);

CREATE OR REPLACE FUNCTION contract_jurisdiction_profile_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'contract_jurisdiction_profiles rows are never deleted';
    END IF;
    IF NEW.contract_id IS DISTINCT FROM OLD.contract_id OR NEW.provenance IS DISTINCT FROM OLD.provenance
       OR NEW.import_source_reference IS DISTINCT FROM OLD.import_source_reference
       OR NEW.gate_mode IS DISTINCT FROM OLD.gate_mode THEN
        RAISE EXCEPTION 'contract_jurisdiction_profiles: provenance and gate_mode are fixed once recorded';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_contract_jurisdiction_profiles_guard ON contract_jurisdiction_profiles;
CREATE TRIGGER trg_contract_jurisdiction_profiles_guard BEFORE UPDATE OR DELETE ON contract_jurisdiction_profiles
    FOR EACH ROW EXECUTE FUNCTION contract_jurisdiction_profile_guard();

ALTER TABLE contract_jurisdiction_profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE contract_jurisdiction_profiles FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS contract_jurisdiction_profiles_tenant_isolation ON contract_jurisdiction_profiles;
CREATE POLICY contract_jurisdiction_profiles_tenant_isolation ON contract_jurisdiction_profiles FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true))
    WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
