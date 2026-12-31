-- Round 2 directive Q7: authority sufficiency before verified execution.
--
-- signing_authority_profiles is versioned DATA supplied by Legal: for a legal entity x contract type x currency it
-- says which capacities may sign, up to which value (explicit, in minor units: no implicit unlimited authority), the
-- joint-signature rule and the value above which a board resolution must be stated. This service ships NO profile.
-- DRAFT -> APPROVED (by someone other than the author) -> RETIRED; content is immutable; a change is a new
-- profile_version of the same profile_key; one APPROVED profile per (entity, type, currency).
--
-- contract_execution_submissions also gains the board resolution the submitter states (never verified here) and the
-- authority evaluation made at submission. Both are written on insert; the existing guard keeps them immutable.
BEGIN;

CREATE TABLE IF NOT EXISTS signing_authority_profiles (
    profile_id                 TEXT        NOT NULL,
    tenant_id                  TEXT        NOT NULL,
    profile_key                TEXT        NOT NULL,
    profile_version            INT         NOT NULL,
    contract_type              TEXT        NOT NULL,
    legal_entity_id            TEXT        NOT NULL,
    currency                   TEXT        NOT NULL,
    minor_unit_exponent        INT         NOT NULL,
    allowed_capacities         TEXT[]      NOT NULL,
    single_signer_limit_minor  BIGINT      NOT NULL,
    joint_signer_limit_minor   BIGINT,
    joint_min_signatories      INT,
    board_resolution_above_minor BIGINT,
    legal_source_ref           TEXT        NOT NULL,
    effective_from             DATE        NOT NULL,
    effective_to               DATE,
    status                     TEXT        NOT NULL DEFAULT 'DRAFT',
    authored_by                TEXT        NOT NULL,
    authored_at                TIMESTAMPTZ NOT NULL DEFAULT now(),
    approved_by                TEXT,
    approved_at                TIMESTAMPTZ,
    approval_note              TEXT,
    retired_by                 TEXT,
    retired_at                 TIMESTAMPTZ,
    retirement_reason          TEXT,
    row_version                BIGINT      NOT NULL DEFAULT 1,
    updated_at                 TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (profile_id, tenant_id),
    CONSTRAINT uq_sap_version UNIQUE (tenant_id, profile_key, profile_version),
    CONSTRAINT ck_sap_status CHECK (status IN ('DRAFT','APPROVED','RETIRED')),
    CONSTRAINT ck_sap_currency CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT ck_sap_exponent CHECK (minor_unit_exponent BETWEEN 0 AND 4),
    CONSTRAINT ck_sap_caps CHECK (cardinality(allowed_capacities) > 0),
    CONSTRAINT ck_sap_limit CHECK (single_signer_limit_minor >= 0),
    CONSTRAINT ck_sap_joint CHECK ((joint_signer_limit_minor IS NULL AND joint_min_signatories IS NULL)
        OR (joint_signer_limit_minor >= single_signer_limit_minor AND joint_min_signatories BETWEEN 2 AND 10)),
    CONSTRAINT ck_sap_board CHECK (board_resolution_above_minor IS NULL OR board_resolution_above_minor >= 0),
    CONSTRAINT ck_sap_window CHECK (effective_to IS NULL OR effective_to >= effective_from),
    CONSTRAINT ck_sap_source CHECK (btrim(legal_source_ref) <> ''),
    CONSTRAINT ck_sap_maker_checker CHECK (approved_by IS NULL OR approved_by <> authored_by),
    CONSTRAINT ck_sap_approved CHECK (status <> 'APPROVED' OR (approved_by IS NOT NULL AND approved_at IS NOT NULL)),
    CONSTRAINT ck_sap_retired CHECK (status <> 'RETIRED' OR (retired_by IS NOT NULL AND retired_at IS NOT NULL AND COALESCE(btrim(retirement_reason),'') <> ''))
);
CREATE UNIQUE INDEX IF NOT EXISTS uq_sap_one_approved
    ON signing_authority_profiles (tenant_id, legal_entity_id, contract_type, currency) WHERE status = 'APPROVED';
CREATE INDEX IF NOT EXISTS idx_sap_match ON signing_authority_profiles (tenant_id, legal_entity_id, contract_type, status);

CREATE OR REPLACE FUNCTION signing_authority_profile_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'signing_authority_profiles rows are never deleted';
    END IF;
    IF to_jsonb(NEW) - ARRAY['status','approved_by','approved_at','approval_note','retired_by','retired_at','retirement_reason','row_version','updated_at']
       IS DISTINCT FROM
       to_jsonb(OLD) - ARRAY['status','approved_by','approved_at','approval_note','retired_by','retired_at','retirement_reason','row_version','updated_at'] THEN
        RAISE EXCEPTION 'signing_authority_profiles: profile content is immutable; publish a new profile_version';
    END IF;
    IF NOT ((OLD.status = 'DRAFT' AND NEW.status IN ('APPROVED','RETIRED'))
         OR (OLD.status = 'APPROVED' AND NEW.status = 'RETIRED')) THEN
        RAISE EXCEPTION 'signing_authority_profiles: illegal status change % -> %', OLD.status, NEW.status;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_sap_guard ON signing_authority_profiles;
CREATE TRIGGER trg_sap_guard BEFORE UPDATE OR DELETE ON signing_authority_profiles
    FOR EACH ROW EXECUTE FUNCTION signing_authority_profile_guard();

CREATE OR REPLACE FUNCTION signing_authority_profile_bump_version() RETURNS trigger AS $$
BEGIN
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
DROP TRIGGER IF EXISTS trg_sap_bump ON signing_authority_profiles;
CREATE TRIGGER trg_sap_bump BEFORE UPDATE ON signing_authority_profiles
    FOR EACH ROW EXECUTE FUNCTION signing_authority_profile_bump_version();

ALTER TABLE contract_execution_submissions ADD COLUMN IF NOT EXISTS board_resolution_ref TEXT;
ALTER TABLE contract_execution_submissions ADD COLUMN IF NOT EXISTS authority_evaluation JSONB;

ALTER TABLE signing_authority_profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE signing_authority_profiles FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS signing_authority_profiles_tenant_isolation ON signing_authority_profiles;
CREATE POLICY signing_authority_profiles_tenant_isolation ON signing_authority_profiles FOR ALL
    USING (tenant_id = current_setting('app.tenant_id', true)) WITH CHECK (tenant_id = current_setting('app.tenant_id', true));

COMMIT;
