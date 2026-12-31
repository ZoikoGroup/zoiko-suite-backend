-- Directive ZS-LEG-DEC-083 items C10 and E4 (founder development; production NO-GO until the directive is ratified).
--
-- C10: a certification is approved only on VERIFIED evidence, a population manifest reference and an independent
--      attestation. Stored once at the decision; the guard trigger refuses the PROPOSED -> CERTIFIED move without them.
-- E4:  a protective SUSPENSION of reliance (CERTIFIED -> SUSPENDED, immediate, reason and evidence reference mandatory) and a
--      maker-checker REVOCATION: the maker records a revocation request (revoke_requested_*), a different person approves it
--      (the move to REVOKED). The certification row is never erased; a suspended certification is never reinstated (a new,
--      independent certification is the only way back).
-- C5:  reason code REGISTRY_REJECTION_CONFLICT is carried by the existing INVALIDATE history action and the invalidated event;
--      no schema change is needed for it.
-- Existing rows keep their meaning: legacy CERTIFIED and REVOKED rows carry NULL in every new column and are untouched.
BEGIN;

ALTER TABLE cap_table_certifications
    ADD COLUMN IF NOT EXISTS population_manifest_ref  TEXT,
    ADD COLUMN IF NOT EXISTS attestation_statement    TEXT,
    ADD COLUMN IF NOT EXISTS suspended_by             TEXT,
    ADD COLUMN IF NOT EXISTS suspended_at             TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS suspend_reason           TEXT,
    ADD COLUMN IF NOT EXISTS suspend_evidence_ref     TEXT,
    ADD COLUMN IF NOT EXISTS revoke_requested_by      TEXT,
    ADD COLUMN IF NOT EXISTS revoke_requested_at      TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS revoke_request_reason    TEXT;

ALTER TABLE cap_table_certifications DROP CONSTRAINT IF EXISTS ck_cap_cert_status;
ALTER TABLE cap_table_certifications ADD CONSTRAINT ck_cap_cert_status
    CHECK (status IN ('PROPOSED','CERTIFIED','SUSPENDED','REJECTED','INVALIDATED','REVOKED','SUPERSEDED'));
ALTER TABLE cap_table_certifications DROP CONSTRAINT IF EXISTS ck_cap_cert_suspended;
ALTER TABLE cap_table_certifications ADD CONSTRAINT ck_cap_cert_suspended
    CHECK (status <> 'SUSPENDED' OR (suspended_by IS NOT NULL AND suspended_at IS NOT NULL
        AND btrim(coalesce(suspend_reason,'')) <> '' AND btrim(coalesce(suspend_evidence_ref,'')) <> ''));
ALTER TABLE cap_table_certifications DROP CONSTRAINT IF EXISTS ck_cap_cert_revoke_request;
ALTER TABLE cap_table_certifications ADD CONSTRAINT ck_cap_cert_revoke_request
    CHECK ((revoke_requested_by IS NULL) = (revoke_requested_at IS NULL)
        AND (revoke_requested_by IS NULL OR btrim(coalesce(revoke_request_reason,'')) <> ''));
-- maker-checker on revocation: the approver (revoked_by) differs from the requester, and from whoever suspended it
ALTER TABLE cap_table_certifications DROP CONSTRAINT IF EXISTS ck_cap_cert_revoke_checker;
ALTER TABLE cap_table_certifications ADD CONSTRAINT ck_cap_cert_revoke_checker
    CHECK (revoke_requested_by IS NULL OR revoked_by IS NULL OR (
        lower(btrim(revoked_by)) <> lower(btrim(revoke_requested_by))
        AND (suspended_by IS NULL OR lower(btrim(revoked_by)) <> lower(btrim(suspended_by)))));

ALTER TABLE cap_table_certification_history DROP CONSTRAINT IF EXISTS ck_cap_cert_history_action;
ALTER TABLE cap_table_certification_history ADD CONSTRAINT ck_cap_cert_history_action
    CHECK (action IN ('SUBMIT','APPROVE','REJECT','INVALIDATE','REVOKE','SUPERSEDE','SUSPEND','REVOKE_REQUEST'));

-- An open certification is PROPOSED or CERTIFIED (unchanged): a SUSPENDED one no longer blocks a new, independent proposal.

CREATE OR REPLACE FUNCTION cap_table_certification_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'cap table certifications are never deleted' USING ERRCODE = '23000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'PROPOSED' OR NEW.decided_by IS NOT NULL OR NEW.row_version <> 1
           OR NEW.invalidated_at IS NOT NULL OR NEW.revoked_at IS NOT NULL OR NEW.suspended_at IS NOT NULL
           OR NEW.revoke_requested_at IS NOT NULL THEN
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
    IF OLD.status = NEW.status THEN
        -- the only in-place change: a revocation request on a CERTIFIED or SUSPENDED certification, recorded once
        IF OLD.status IN ('CERTIFIED','SUSPENDED') AND OLD.revoke_requested_at IS NULL AND NEW.revoke_requested_at IS NOT NULL THEN
            NULL;
        ELSE
            RAISE EXCEPTION 'cap table certification cannot move from % to %', OLD.status, NEW.status USING ERRCODE = '23514';
        END IF;
    ELSIF NOT ((OLD.status = 'PROPOSED'  AND NEW.status IN ('CERTIFIED','REJECTED','SUPERSEDED'))
         OR (OLD.status = 'CERTIFIED' AND NEW.status IN ('INVALIDATED','REVOKED','SUPERSEDED','SUSPENDED'))
         OR (OLD.status = 'SUSPENDED' AND NEW.status IN ('INVALIDATED','REVOKED','SUPERSEDED'))) THEN
        RAISE EXCEPTION 'cap table certification cannot move from % to %', OLD.status, NEW.status USING ERRCODE = '23514';
    END IF;
    IF OLD.decided_by IS NOT NULL AND (NEW.decided_by IS DISTINCT FROM OLD.decided_by OR NEW.decided_at IS DISTINCT FROM OLD.decided_at
                                       OR NEW.decision_reason IS DISTINCT FROM OLD.decision_reason
                                       OR NEW.population_manifest_ref IS DISTINCT FROM OLD.population_manifest_ref
                                       OR NEW.attestation_statement IS DISTINCT FROM OLD.attestation_statement) THEN
        RAISE EXCEPTION 'the decision on a cap table certification is immutable' USING ERRCODE = '23514';
    END IF;
    -- C10: certifying needs the manifest, the attestation and at least one VERIFIED evidence reference
    IF OLD.status = 'PROPOSED' AND NEW.status = 'CERTIFIED' THEN
        IF btrim(coalesce(NEW.population_manifest_ref,'')) = '' THEN
            RAISE EXCEPTION 'a certification needs a population manifest reference' USING ERRCODE = '23514';
        END IF;
        IF btrim(coalesce(NEW.attestation_statement,'')) = '' THEN
            RAISE EXCEPTION 'a certification needs an independent attestation' USING ERRCODE = '23514';
        END IF;
        IF NOT EXISTS (SELECT 1 FROM cap_table_certification_evidence e
                       WHERE e.certification_id = NEW.certification_id AND e.tenant_id = NEW.tenant_id AND e.document_check = 'VERIFIED') THEN
            RAISE EXCEPTION 'a certification needs at least one VERIFIED evidence reference' USING ERRCODE = '23514';
        END IF;
    END IF;
    -- E4: permanent revocation only on a prior request (maker-checker); suspension and revocation details are set once
    IF NEW.status = 'REVOKED' AND OLD.status <> 'REVOKED' AND OLD.revoke_requested_by IS NULL THEN
        RAISE EXCEPTION 'a certification is revoked only after a revocation request is approved by a second person' USING ERRCODE = '23514';
    END IF;
    IF (OLD.revoke_requested_at IS NOT NULL AND (NEW.revoke_requested_at IS DISTINCT FROM OLD.revoke_requested_at
            OR NEW.revoke_requested_by IS DISTINCT FROM OLD.revoke_requested_by OR NEW.revoke_request_reason IS DISTINCT FROM OLD.revoke_request_reason))
       OR (OLD.suspended_at IS NOT NULL AND (NEW.suspended_at IS DISTINCT FROM OLD.suspended_at OR NEW.suspended_by IS DISTINCT FROM OLD.suspended_by
            OR NEW.suspend_reason IS DISTINCT FROM OLD.suspend_reason OR NEW.suspend_evidence_ref IS DISTINCT FROM OLD.suspend_evidence_ref)) THEN
        RAISE EXCEPTION 'suspension and revocation-request details are set once' USING ERRCODE = '23514';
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

COMMIT;
