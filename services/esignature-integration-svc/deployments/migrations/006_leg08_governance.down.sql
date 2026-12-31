-- Reverts 006_leg08_governance.up.sql. Envelopes already in DECLINED / EXPIRED /
-- PENDING_UNKNOWN keep that status; the restored trigger only governs future updates.
BEGIN;
DROP TABLE IF EXISTS envelope_audit_events;
DROP TABLE IF EXISTS artifact_verifications;
DROP TABLE IF EXISTS certificate_validations;
DROP FUNCTION IF EXISTS reject_leg08_append_only_mutation();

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

ALTER TABLE signature_profiles DROP CONSTRAINT IF EXISTS signature_profiles_cert_action_chk;
ALTER TABLE signature_profiles DROP COLUMN IF EXISTS certificate_failure_action;

ALTER TABLE participants DROP CONSTRAINT IF EXISTS participants_authority_status_chk;
ALTER TABLE participants DROP COLUMN IF EXISTS added_by_principal_id;
ALTER TABLE participants DROP COLUMN IF EXISTS authority_validated_at;
ALTER TABLE participants DROP COLUMN IF EXISTS authority_validated_by;
ALTER TABLE participants DROP COLUMN IF EXISTS authority_evidence_ref;
ALTER TABLE participants DROP COLUMN IF EXISTS authority_status;

CREATE OR REPLACE FUNCTION reject_signature_envelope_invalid_transition() RETURNS TRIGGER AS $$
BEGIN
    IF OLD.status IN ('SIGNED', 'VOIDED') AND NEW.status IS DISTINCT FROM OLD.status THEN
        RAISE EXCEPTION 'signature_envelope % is % and its status is terminal', OLD.envelope_id, OLD.status;
    END IF;
    IF OLD.status <> NEW.status THEN
        CASE OLD.status
            WHEN 'PENDING' THEN
                IF NEW.status NOT IN ('SENT', 'VOIDED') THEN
                    RAISE EXCEPTION 'invalid signature_envelope transition from PENDING to %', NEW.status;
                END IF;
            WHEN 'SENT' THEN
                IF NEW.status NOT IN ('DELIVERED', 'VOIDED') THEN
                    RAISE EXCEPTION 'invalid signature_envelope transition from SENT to %', NEW.status;
                END IF;
            WHEN 'DELIVERED' THEN
                IF NEW.status NOT IN ('SIGNED', 'VOIDED') THEN
                    RAISE EXCEPTION 'invalid signature_envelope transition from DELIVERED to %', NEW.status;
                END IF;
            ELSE
                RAISE EXCEPTION 'unknown signature_envelope status %', OLD.status;
        END CASE;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE signature_envelopes DROP CONSTRAINT IF EXISTS signature_envelopes_signer_digest_chk;
ALTER TABLE signature_envelopes DROP CONSTRAINT IF EXISTS signature_envelopes_approval_check_chk;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS status_before_unknown;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS void_reason;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS invalidation_reason;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS invalidated_at;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS approved_contract_version;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS approval_detail;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS approval_check;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS signer_set_bound_at;
ALTER TABLE signature_envelopes DROP COLUMN IF EXISTS signer_set_digest;
COMMIT;
