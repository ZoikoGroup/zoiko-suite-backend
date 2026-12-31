-- LEG-08 spec closure (Electronic Signature Adapter).
--
--   * envelope lifecycle gains DECLINED, EXPIRED and PENDING_UNKNOWN
--   * signer set is digest-bound at send; the signer set is locked from then on
--   * per-signer authority validation, separate from whoever added the signer
--   * certificate validation records and the profile's failure action (REVIEW|BLOCK)
--   * signed-artifact verifications (append-only)
--   * an append-only audit trail per envelope
-- Nothing here marks a provider fact as true: certificate status, signer progress
-- and provider outcomes still come only from a configured provider or an
-- authorised person citing evidence.
BEGIN;

-- ── Envelope lifecycle ───────────────────────────────────────────────────────
CREATE OR REPLACE FUNCTION reject_signature_envelope_invalid_transition() RETURNS TRIGGER AS $$
BEGIN
    IF OLD.status IN ('SIGNED', 'VOIDED', 'DECLINED', 'EXPIRED') AND NEW.status IS DISTINCT FROM OLD.status THEN
        RAISE EXCEPTION 'signature_envelope % is % and its status is terminal', OLD.envelope_id, OLD.status;
    END IF;
    IF OLD.status <> NEW.status THEN
        CASE OLD.status
            WHEN 'PENDING' THEN
                IF NEW.status NOT IN ('SENT', 'VOIDED', 'PENDING_UNKNOWN') THEN
                    RAISE EXCEPTION 'invalid signature_envelope transition from PENDING to %', NEW.status;
                END IF;
            WHEN 'SENT' THEN
                IF NEW.status NOT IN ('DELIVERED', 'VOIDED', 'DECLINED', 'EXPIRED', 'PENDING_UNKNOWN') THEN
                    RAISE EXCEPTION 'invalid signature_envelope transition from SENT to %', NEW.status;
                END IF;
            WHEN 'DELIVERED' THEN
                IF NEW.status NOT IN ('SIGNED', 'VOIDED', 'DECLINED', 'EXPIRED', 'PENDING_UNKNOWN') THEN
                    RAISE EXCEPTION 'invalid signature_envelope transition from DELIVERED to %', NEW.status;
                END IF;
            WHEN 'PENDING_UNKNOWN' THEN
                IF NEW.status NOT IN ('PENDING', 'SENT', 'DELIVERED', 'SIGNED', 'VOIDED', 'DECLINED', 'EXPIRED') THEN
                    RAISE EXCEPTION 'invalid signature_envelope transition from PENDING_UNKNOWN to %', NEW.status;
                END IF;
            ELSE
                RAISE EXCEPTION 'unknown signature_envelope status %', OLD.status;
        END CASE;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS signer_set_digest VARCHAR(64);
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS signer_set_bound_at TIMESTAMPTZ;
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS approval_check VARCHAR(16) NOT NULL DEFAULT 'NOT_CHECKED';
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS approval_detail TEXT;
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS approved_contract_version INTEGER;
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS invalidated_at TIMESTAMPTZ;
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS invalidation_reason TEXT;
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS void_reason TEXT;
ALTER TABLE signature_envelopes ADD COLUMN IF NOT EXISTS status_before_unknown VARCHAR(32);
ALTER TABLE signature_envelopes DROP CONSTRAINT IF EXISTS signature_envelopes_approval_check_chk;
ALTER TABLE signature_envelopes ADD CONSTRAINT signature_envelopes_approval_check_chk
    CHECK (approval_check IN ('NOT_CHECKED', 'NOT_CONFIGURED', 'VERIFIED', 'REJECTED'));
ALTER TABLE signature_envelopes DROP CONSTRAINT IF EXISTS signature_envelopes_signer_digest_chk;
ALTER TABLE signature_envelopes ADD CONSTRAINT signature_envelopes_signer_digest_chk
    CHECK (signer_set_digest IS NULL OR signer_set_digest ~ '^[0-9a-f]{64}$');

-- ── Participants: signer authority, validated separately ─────────────────────
ALTER TABLE participants ADD COLUMN IF NOT EXISTS authority_status VARCHAR(16) NOT NULL DEFAULT 'NOT_CHECKED';
ALTER TABLE participants ADD COLUMN IF NOT EXISTS authority_evidence_ref VARCHAR(256);
ALTER TABLE participants ADD COLUMN IF NOT EXISTS authority_validated_by VARCHAR(255);
ALTER TABLE participants ADD COLUMN IF NOT EXISTS authority_validated_at TIMESTAMPTZ;
ALTER TABLE participants ADD COLUMN IF NOT EXISTS added_by_principal_id VARCHAR(255);
ALTER TABLE participants DROP CONSTRAINT IF EXISTS participants_authority_status_chk;
ALTER TABLE participants ADD CONSTRAINT participants_authority_status_chk
    CHECK (authority_status IN ('NOT_CHECKED', 'VALIDATED', 'REJECTED'));

-- ── Profile: what an expired/revoked certificate does ────────────────────────
ALTER TABLE signature_profiles ADD COLUMN IF NOT EXISTS certificate_failure_action VARCHAR(8) NOT NULL DEFAULT 'REVIEW';
ALTER TABLE signature_profiles DROP CONSTRAINT IF EXISTS signature_profiles_cert_action_chk;
ALTER TABLE signature_profiles ADD CONSTRAINT signature_profiles_cert_action_chk
    CHECK (certificate_failure_action IN ('REVIEW', 'BLOCK'));

CREATE OR REPLACE FUNCTION reject_signature_profile_mutation() RETURNS TRIGGER AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'signature_profiles rows are never deleted';
    END IF;
    IF OLD.status <> 'DRAFT' THEN
        IF NEW.assurance_level IS DISTINCT FROM OLD.assurance_level
            OR NEW.jurisdiction IS DISTINCT FROM OLD.jurisdiction
            OR NEW.identity_requirement IS DISTINCT FROM OLD.identity_requirement
            OR NEW.witness_required IS DISTINCT FROM OLD.witness_required
            OR NEW.certificate_failure_action IS DISTINCT FROM OLD.certificate_failure_action
        THEN
            RAISE EXCEPTION 'signature_profile % is no longer DRAFT; its terms are immutable', OLD.profile_id;
        END IF;
    END IF;
    IF OLD.status = 'RETIRED' AND NEW.status IS DISTINCT FROM OLD.status THEN
        RAISE EXCEPTION 'signature_profile % is RETIRED and immutable', OLD.profile_id;
    END IF;
    IF OLD.status <> NEW.status THEN
        CASE OLD.status
            WHEN 'DRAFT' THEN
                IF NEW.status <> 'ACTIVE' THEN
                    RAISE EXCEPTION 'invalid signature_profile transition from DRAFT to %', NEW.status;
                END IF;
            WHEN 'ACTIVE' THEN
                IF NEW.status <> 'RETIRED' THEN
                    RAISE EXCEPTION 'invalid signature_profile transition from ACTIVE to %', NEW.status;
                END IF;
            ELSE
                RAISE EXCEPTION 'unknown signature_profile status %', OLD.status;
        END CASE;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

-- ── Certificate validations (append-only) ────────────────────────────────────
CREATE TABLE IF NOT EXISTS certificate_validations (
    validation_id   VARCHAR(64) PRIMARY KEY,
    tenant_id       VARCHAR(64) NOT NULL,
    envelope_id     VARCHAR(64) NOT NULL REFERENCES signature_envelopes(envelope_id),
    status          VARCHAR(16) NOT NULL CHECK (status IN ('VALID', 'EXPIRED', 'REVOKED', 'UNKNOWN')),
    certificate_ref VARCHAR(256) NOT NULL,
    valid_from      TIMESTAMPTZ,
    valid_to        TIMESTAMPTZ,
    evidence_ref    VARCHAR(256) NOT NULL,
    source          VARCHAR(64) NOT NULL,
    recorded_by     VARCHAR(255) NOT NULL,
    recorded_at     TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_certificate_validations_envelope ON certificate_validations(envelope_id, recorded_at DESC);

-- ── Signed artifact verifications (append-only) ──────────────────────────────
CREATE TABLE IF NOT EXISTS artifact_verifications (
    verification_id    VARCHAR(64) PRIMARY KEY,
    tenant_id          VARCHAR(64) NOT NULL,
    envelope_id        VARCHAR(64) NOT NULL REFERENCES signature_envelopes(envelope_id),
    supplied_hash      VARCHAR(64) NOT NULL CHECK (supplied_hash ~ '^[0-9a-f]{64}$'),
    sealed_hash        VARCHAR(64) NOT NULL,
    hash_result        VARCHAR(16) NOT NULL CHECK (hash_result IN ('MATCH', 'MISMATCH')),
    certificate_status VARCHAR(16) NOT NULL DEFAULT 'NOT_CHECKED'
        CHECK (certificate_status IN ('NOT_CHECKED', 'VALID', 'EXPIRED', 'REVOKED', 'UNKNOWN')),
    outcome            VARCHAR(20) NOT NULL CHECK (outcome IN ('VERIFIED', 'HASH_MISMATCH', 'REVIEW_REQUIRED', 'BLOCKED')),
    verified_by        VARCHAR(255) NOT NULL,
    verified_at        TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE INDEX IF NOT EXISTS idx_artifact_verifications_envelope ON artifact_verifications(envelope_id, verified_at DESC);

-- ── Envelope audit trail (append-only) ───────────────────────────────────────
CREATE TABLE IF NOT EXISTS envelope_audit_events (
    audit_id     VARCHAR(64) PRIMARY KEY,
    tenant_id    VARCHAR(64) NOT NULL,
    envelope_id  VARCHAR(64) NOT NULL REFERENCES signature_envelopes(envelope_id),
    event_type   VARCHAR(64) NOT NULL,
    actor_id     VARCHAR(255) NOT NULL,
    detail       JSONB NOT NULL DEFAULT '{}'::jsonb,
    occurred_at  TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX IF NOT EXISTS idx_envelope_audit_envelope ON envelope_audit_events(envelope_id, occurred_at);

CREATE OR REPLACE FUNCTION reject_leg08_append_only_mutation() RETURNS TRIGGER AS $$
BEGIN
    RAISE EXCEPTION '% rows are append-only', TG_TABLE_NAME;
END;
$$ LANGUAGE plpgsql;

DO $$
DECLARE t TEXT;
BEGIN
    FOREACH t IN ARRAY ARRAY['certificate_validations', 'artifact_verifications', 'envelope_audit_events'] LOOP
        EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format('ALTER TABLE %I FORCE ROW LEVEL SECURITY', t);
        EXECUTE format($p$CREATE POLICY tenant_isolation_policy ON %I FOR ALL
            USING (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))
            WITH CHECK (tenant_id = NULLIF(current_setting('app.tenant_id', true), ''))$p$, t);
        EXECUTE format('CREATE TRIGGER trg_%s_append_only BEFORE UPDATE OR DELETE ON %I
            FOR EACH ROW EXECUTE FUNCTION reject_leg08_append_only_mutation()', t, t);
    END LOOP;
END $$;

COMMIT;
