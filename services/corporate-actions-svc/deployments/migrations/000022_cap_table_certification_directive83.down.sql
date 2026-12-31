-- 000022 down: refused while any certification is SUSPENDED or carries a revocation request, an attestation or a manifest
-- (that record would be lost silently).
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM cap_table_certifications WHERE status = 'SUSPENDED'
               OR revoke_requested_at IS NOT NULL OR suspended_at IS NOT NULL
               OR population_manifest_ref IS NOT NULL OR attestation_statement IS NOT NULL) THEN
        RAISE EXCEPTION '000022 down refused: certifications hold suspension, revocation-request, manifest or attestation records that must not be dropped silently';
    END IF;
    IF EXISTS (SELECT 1 FROM cap_table_certification_history WHERE action IN ('SUSPEND','REVOKE_REQUEST')) THEN
        RAISE EXCEPTION '000022 down refused: history holds SUSPEND or REVOKE_REQUEST rows';
    END IF;
END
$$;
BEGIN;
ALTER TABLE cap_table_certifications DROP CONSTRAINT IF EXISTS ck_cap_cert_revoke_checker;
ALTER TABLE cap_table_certifications DROP CONSTRAINT IF EXISTS ck_cap_cert_revoke_request;
ALTER TABLE cap_table_certifications DROP CONSTRAINT IF EXISTS ck_cap_cert_suspended;
ALTER TABLE cap_table_certifications DROP CONSTRAINT IF EXISTS ck_cap_cert_status;
ALTER TABLE cap_table_certifications ADD CONSTRAINT ck_cap_cert_status
    CHECK (status IN ('PROPOSED','CERTIFIED','REJECTED','INVALIDATED','REVOKED','SUPERSEDED'));
ALTER TABLE cap_table_certification_history DROP CONSTRAINT IF EXISTS ck_cap_cert_history_action;
ALTER TABLE cap_table_certification_history ADD CONSTRAINT ck_cap_cert_history_action
    CHECK (action IN ('SUBMIT','APPROVE','REJECT','INVALIDATE','REVOKE','SUPERSEDE'));

CREATE OR REPLACE FUNCTION cap_table_certification_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'cap table certifications are never deleted' USING ERRCODE = '23000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PROPOSED' OR NEW.decided_by IS NOT NULL OR NEW.row_version <> 1
           OR NEW.invalidated_at IS NOT NULL OR NEW.revoked_at IS NOT NULL THEN
            RAISE EXCEPTION 'a cap table certification starts PROPOSED, undecided, at version 1' USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF NEW.certification_id <> OLD.certification_id OR NEW.tenant_id <> OLD.tenant_id OR NEW.legal_entity_id <> OLD.legal_entity_id
       OR NEW.as_of <> OLD.as_of OR NEW.snapshot_id <> OLD.snapshot_id OR NEW.snapshot_content_hash <> OLD.snapshot_content_hash
       OR NEW.snapshot_certified_by <> OLD.snapshot_certified_by OR NEW.ledger_fingerprint <> OLD.ledger_fingerprint
       OR NEW.scope_statement <> OLD.scope_statement OR NEW.submitted_by <> OLD.submitted_by OR NEW.submitted_at <> OLD.submitted_at THEN
        RAISE EXCEPTION 'cap table certification identity, snapshot, fingerprint, scope and maker are immutable' USING ERRCODE = '23514';
    END IF;
    IF NOT ((OLD.status = 'PROPOSED'  AND NEW.status IN ('CERTIFIED','REJECTED','SUPERSEDED'))
         OR (OLD.status = 'CERTIFIED' AND NEW.status IN ('INVALIDATED','REVOKED','SUPERSEDED'))) THEN
        RAISE EXCEPTION 'cap table certification cannot move from % to %', OLD.status, NEW.status USING ERRCODE = '23514';
    END IF;
    IF OLD.decided_by IS NOT NULL AND (NEW.decided_by IS DISTINCT FROM OLD.decided_by OR NEW.decided_at IS DISTINCT FROM OLD.decided_at
                                       OR NEW.decision_reason IS DISTINCT FROM OLD.decision_reason) THEN
        RAISE EXCEPTION 'the decision on a cap table certification is immutable' USING ERRCODE = '23514';
    END IF;
    IF (OLD.invalidated_at IS NOT NULL AND (NEW.invalidated_at IS DISTINCT FROM OLD.invalidated_at OR NEW.invalidated_by_txn_id IS DISTINCT FROM OLD.invalidated_by_txn_id
                                            OR NEW.invalidation_reason IS DISTINCT FROM OLD.invalidation_reason))
       OR (OLD.revoked_at IS NOT NULL AND (NEW.revoked_at IS DISTINCT FROM OLD.revoked_at OR NEW.revoked_by IS DISTINCT FROM OLD.revoked_by
                                           OR NEW.revoke_reason IS DISTINCT FROM OLD.revoke_reason)) THEN
        RAISE EXCEPTION 'invalidation and revocation details are set once' USING ERRCODE = '23514';
    END IF;
    NEW.row_version := OLD.row_version + 1;
    RETURN NEW;
END
$$ LANGUAGE plpgsql;

ALTER TABLE cap_table_certifications
    DROP COLUMN IF EXISTS population_manifest_ref, DROP COLUMN IF EXISTS attestation_statement,
    DROP COLUMN IF EXISTS suspended_by, DROP COLUMN IF EXISTS suspended_at, DROP COLUMN IF EXISTS suspend_reason,
    DROP COLUMN IF EXISTS suspend_evidence_ref, DROP COLUMN IF EXISTS revoke_requested_by, DROP COLUMN IF EXISTS revoke_requested_at,
    DROP COLUMN IF EXISTS revoke_request_reason;
COMMIT;
