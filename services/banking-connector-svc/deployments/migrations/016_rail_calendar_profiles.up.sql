-- Migration: 016_rail_calendar_profiles.up.sql
--
-- Tracker TR-15b4a; CTO directive ZS-FIN-CTO-003 Q4 ("Banking-connector-svc owns timezone, holidays, cut-offs,
-- value-date eligibility, effective dates, DST and update provenance; Operations maintains certified profile");
-- ZS-FIN-CTO-002 T3 ("version, effective dates, timezone, exceptional closures and 24/7 capabilities"). SPEC_DEVIATIONS B19.
--
--   * bank_rail_calendar_profiles: one certified calendar of the payments one bank makes in one currency, over a finite
--     window. Its holidays are a snapshot of one published REF-10 business calendar version (jurisdiction-rules-svc),
--     pinned by code, version and content digest when the profile is proposed. A profile is proposed by one principal
--     and approved by another; its terms never change (a change is a new profile that supersedes it). No row is deleted.
--     At most one ACTIVE profile of a bank and currency covers any date (the service checks it under an advisory lock on
--     approval; an exclusion constraint backs it).
--
-- New table only; nothing existing is rewritten. FORCE RLS. Re-runnable.

BEGIN;

SET LOCAL lock_timeout = '10s';

CREATE EXTENSION IF NOT EXISTS btree_gist;

CREATE TABLE IF NOT EXISTS bank_rail_calendar_profiles (
    profile_id               VARCHAR(64)   PRIMARY KEY DEFAULT gen_random_uuid()::text,
    tenant_id                VARCHAR(64)   NOT NULL,
    bank_identifier          VARCHAR(100)  NOT NULL,
    currency_code            VARCHAR(3)    NOT NULL,
    rail_code                VARCHAR(64)   NOT NULL,
    availability             VARCHAR(16)   NOT NULL,
    timezone                 VARCHAR(64)   NOT NULL,
    cutoff_time              VARCHAR(5),
    value_date_guaranteed    BOOLEAN       NOT NULL,
    holiday_calendar_code    VARCHAR(64),
    holiday_calendar_version INT,
    holiday_calendar_digest  VARCHAR(128),
    holiday_snapshot         JSONB,
    closure_dates            DATE[]        NOT NULL DEFAULT '{}',
    effective_from           DATE          NOT NULL,
    effective_to             DATE          NOT NULL,
    supersedes_profile_id    VARCHAR(64)   REFERENCES bank_rail_calendar_profiles (profile_id),
    evidence_ref             TEXT          NOT NULL,
    reason                   TEXT          NOT NULL,
    content_digest           VARCHAR(128)  NOT NULL,
    status                   VARCHAR(20)   NOT NULL DEFAULT 'PENDING_APPROVAL',
    request_key              VARCHAR(200)  NOT NULL,
    proposed_by              VARCHAR(128)  NOT NULL,
    decided_by               VARCHAR(128),
    decided_at               TIMESTAMPTZ,
    decision_note            TEXT          NOT NULL DEFAULT '',
    revoked_by               VARCHAR(128),
    revoked_at               TIMESTAMPTZ,
    revoke_reason            TEXT          NOT NULL DEFAULT '',
    superseded_by_profile_id VARCHAR(64)   REFERENCES bank_rail_calendar_profiles (profile_id),
    superseded_at            TIMESTAMPTZ,
    created_at               TIMESTAMPTZ   NOT NULL DEFAULT now(),
    CONSTRAINT rail_profile_currency CHECK (currency_code ~ '^[A-Z]{3}$'),
    CONSTRAINT rail_profile_rail_code CHECK (rail_code ~ '^[A-Z0-9][A-Z0-9_]{1,63}$'),
    CONSTRAINT rail_profile_availability CHECK (availability IN ('BUSINESS_DAYS', 'ALWAYS')),
    -- A business-day rail has a cut-off and a pinned holiday calendar with its snapshot; a 24/7 rail has neither.
    -- A CHECK passes when its expression is NULL, so every comparison over a nullable column is COALESCEd to false.
    CONSTRAINT rail_profile_shape CHECK (
        COALESCE(availability = 'BUSINESS_DAYS'
            AND cutoff_time ~ '^([01][0-9]|2[0-3]):[0-5][0-9]$'
            AND btrim(holiday_calendar_code) <> '' AND holiday_calendar_version >= 1 AND btrim(holiday_calendar_digest) <> ''
            AND jsonb_typeof(holiday_snapshot) = 'object', false)
        OR (availability = 'ALWAYS'
            AND cutoff_time IS NULL AND holiday_calendar_code IS NULL AND holiday_calendar_version IS NULL
            AND holiday_calendar_digest IS NULL AND holiday_snapshot IS NULL)),
    CONSTRAINT rail_profile_window CHECK (effective_to >= effective_from),
    CONSTRAINT rail_profile_text CHECK (btrim(bank_identifier) <> '' AND btrim(timezone) <> '' AND btrim(evidence_ref) <> ''
        AND btrim(reason) <> '' AND btrim(request_key) <> '' AND btrim(proposed_by) <> '' AND btrim(content_digest) <> ''),
    CONSTRAINT rail_profile_status CHECK (status IN ('PENDING_APPROVAL', 'ACTIVE', 'REJECTED', 'REVOKED', 'SUPERSEDED')),
    CONSTRAINT rail_profile_decided CHECK (
        (status = 'PENDING_APPROVAL' AND decided_by IS NULL AND decided_at IS NULL)
        OR COALESCE(status <> 'PENDING_APPROVAL' AND btrim(decided_by) <> '' AND decided_at IS NOT NULL, false)),
    CONSTRAINT rail_profile_independent CHECK (decided_by IS NULL OR decided_by <> proposed_by),
    CONSTRAINT rail_profile_revoked CHECK (
        (status = 'REVOKED') = (revoked_at IS NOT NULL)
        AND (revoked_at IS NULL OR COALESCE(btrim(revoked_by) <> '' AND btrim(revoke_reason) <> '', false))),
    CONSTRAINT rail_profile_superseded CHECK (
        (status = 'SUPERSEDED') = (superseded_at IS NOT NULL)
        AND (status = 'SUPERSEDED') = (superseded_by_profile_id IS NOT NULL)),
    CONSTRAINT rail_profile_not_self CHECK (supersedes_profile_id IS DISTINCT FROM profile_id
        AND superseded_by_profile_id IS DISTINCT FROM profile_id),
    CONSTRAINT rail_profile_request_key_unique UNIQUE (tenant_id, request_key),
    -- At most one ACTIVE profile of a bank and currency per date.
    CONSTRAINT rail_profile_no_active_overlap EXCLUDE USING gist (
        tenant_id WITH =, bank_identifier WITH =, currency_code WITH =,
        daterange(effective_from, effective_to, '[]') WITH &&) WHERE (status = 'ACTIVE')
);

CREATE INDEX IF NOT EXISTS idx_rail_profile_lookup
    ON bank_rail_calendar_profiles (tenant_id, bank_identifier, currency_code, effective_from) WHERE status = 'ACTIVE';

-- Terms never change; only the decision, the revocation and the supersession are written, each once, along the
-- lifecycle PENDING_APPROVAL -> ACTIVE | REJECTED, ACTIVE -> REVOKED | SUPERSEDED. Nothing is deleted.
CREATE OR REPLACE FUNCTION guard_bank_rail_calendar_profile() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'bank_rail_calendar_profiles rows are never deleted';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PENDING_APPROVAL' THEN
            RAISE EXCEPTION 'a rail calendar profile starts PENDING_APPROVAL';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.profile_id, NEW.tenant_id, NEW.bank_identifier, NEW.currency_code, NEW.rail_code, NEW.availability, NEW.timezone,
        NEW.cutoff_time, NEW.value_date_guaranteed, NEW.holiday_calendar_code, NEW.holiday_calendar_version,
        NEW.holiday_calendar_digest, NEW.holiday_snapshot, NEW.closure_dates, NEW.effective_from, NEW.effective_to,
        NEW.supersedes_profile_id, NEW.evidence_ref, NEW.reason, NEW.content_digest, NEW.request_key, NEW.proposed_by, NEW.created_at)
       IS DISTINCT FROM
       (OLD.profile_id, OLD.tenant_id, OLD.bank_identifier, OLD.currency_code, OLD.rail_code, OLD.availability, OLD.timezone,
        OLD.cutoff_time, OLD.value_date_guaranteed, OLD.holiday_calendar_code, OLD.holiday_calendar_version,
        OLD.holiday_calendar_digest, OLD.holiday_snapshot, OLD.closure_dates, OLD.effective_from, OLD.effective_to,
        OLD.supersedes_profile_id, OLD.evidence_ref, OLD.reason, OLD.content_digest, OLD.request_key, OLD.proposed_by, OLD.created_at) THEN
        RAISE EXCEPTION 'a rail calendar profile''s terms never change; propose a new one that supersedes it';
    END IF;
    IF NOT ((OLD.status = 'PENDING_APPROVAL' AND NEW.status IN ('ACTIVE', 'REJECTED'))
            OR (OLD.status = 'ACTIVE' AND NEW.status IN ('REVOKED', 'SUPERSEDED'))) THEN
        RAISE EXCEPTION 'a rail calendar profile cannot go from % to %', OLD.status, NEW.status;
    END IF;
    IF OLD.status = 'ACTIVE' AND (NEW.decided_by, NEW.decided_at, NEW.decision_note) IS DISTINCT FROM (OLD.decided_by, OLD.decided_at, OLD.decision_note) THEN
        RAISE EXCEPTION 'a rail calendar profile''s decision never changes';
    END IF;
    RETURN NEW;
END $$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS trg_guard_bank_rail_calendar_profile ON bank_rail_calendar_profiles;
CREATE TRIGGER trg_guard_bank_rail_calendar_profile
    BEFORE INSERT OR UPDATE OR DELETE ON bank_rail_calendar_profiles
    FOR EACH ROW EXECUTE FUNCTION guard_bank_rail_calendar_profile();

ALTER TABLE bank_rail_calendar_profiles ENABLE ROW LEVEL SECURITY;
ALTER TABLE bank_rail_calendar_profiles FORCE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS tenant_isolation_policy ON bank_rail_calendar_profiles;
CREATE POLICY tenant_isolation_policy ON bank_rail_calendar_profiles
    FOR ALL
    USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
    WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''));

COMMIT;
