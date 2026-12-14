-- ZS-SVC-L-001 WFP-01 — governed payee verification (maker-checker).
--
-- A synced payee_ref is stored UNVERIFIED, and payroll-run-svc refuses to pay a
-- payee that is not VERIFIED. This adds the evidence of the verify step:
-- who verified, when, how, and a reference to the evidence they relied on.
--
-- Rules held by the database, not only by Go:
--   * VERIFIED <=> all four evidence columns are present (and non-blank);
--     not VERIFIED <=> all four are NULL.
--   * The verifier is never the principal who created (synced) the row.
--   * Verification is recorded only on an ACTIVE row, and once recorded it is
--     evidence: it cannot be changed or withdrawn by UPDATE. A changed payee_ref
--     is a new source version (a new row), which starts UNVERIFIED.

ALTER TABLE wfp_worker_financial_profiles
    ADD COLUMN IF NOT EXISTS payee_verified_by               TEXT,
    ADD COLUMN IF NOT EXISTS payee_verified_at               TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS payee_verification_method       TEXT,
    ADD COLUMN IF NOT EXISTS payee_verification_evidence_ref TEXT;

ALTER TABLE wfp_worker_financial_profiles DROP CONSTRAINT IF EXISTS wfp_wfp_payee_verification_evidence;
ALTER TABLE wfp_worker_financial_profiles ADD CONSTRAINT wfp_wfp_payee_verification_evidence CHECK (
    (payee_ref_status = 'VERIFIED'
        AND payee_verified_by IS NOT NULL AND btrim(payee_verified_by) <> ''
        AND payee_verified_at IS NOT NULL
        AND payee_verification_method IS NOT NULL AND btrim(payee_verification_method) <> ''
        AND payee_verification_evidence_ref IS NOT NULL AND btrim(payee_verification_evidence_ref) <> '')
    OR
    (payee_ref_status <> 'VERIFIED'
        AND payee_verified_by IS NULL AND payee_verified_at IS NULL
        AND payee_verification_method IS NULL AND payee_verification_evidence_ref IS NULL)
);

-- Maker-checker: the principal that put the payee on the row cannot verify it.
ALTER TABLE wfp_worker_financial_profiles DROP CONSTRAINT IF EXISTS wfp_wfp_payee_maker_checker;
ALTER TABLE wfp_worker_financial_profiles ADD CONSTRAINT wfp_wfp_payee_maker_checker
    CHECK (payee_verified_by IS NULL OR payee_verified_by <> created_by);

-- The content guard from 000003, extended: payee verification is the one
-- governed change to payee status, and once recorded it is immutable.
CREATE OR REPLACE FUNCTION wfp_wfp_guard() RETURNS trigger AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'worker financial profiles are never deleted'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.worker_id IS DISTINCT FROM OLD.worker_id
       OR NEW.assignment_id IS DISTINCT FROM OLD.assignment_id
       OR NEW.legal_entity_id IS DISTINCT FROM OLD.legal_entity_id
       OR NEW.payroll_jurisdiction_id IS DISTINCT FROM OLD.payroll_jurisdiction_id
       OR NEW.pay_currency IS DISTINCT FROM OLD.pay_currency
       OR NEW.employment_classification IS DISTINCT FROM OLD.employment_classification
       OR NEW.cost_center IS DISTINCT FROM OLD.cost_center
       OR NEW.dimensions IS DISTINCT FROM OLD.dimensions
       OR NEW.payee_ref IS DISTINCT FROM OLD.payee_ref
       OR NEW.effective_from IS DISTINCT FROM OLD.effective_from
       OR NEW.source_system_id IS DISTINCT FROM OLD.source_system_id
       OR NEW.source_version IS DISTINCT FROM OLD.source_version
       OR NEW.source_fingerprint IS DISTINCT FROM OLD.source_fingerprint
       OR NEW.created_by IS DISTINCT FROM OLD.created_by THEN
        RAISE EXCEPTION 'worker financial profile content is immutable; supply a new source_version'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state IN ('SUPERSEDED', 'DEACTIVATED') AND NEW.state IS DISTINCT FROM OLD.state THEN
        RAISE EXCEPTION '% is terminal', OLD.state USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    -- A recorded verification is evidence: never altered or withdrawn in place.
    IF OLD.payee_ref_status = 'VERIFIED' AND (
           NEW.payee_ref_status IS DISTINCT FROM OLD.payee_ref_status
        OR NEW.payee_verified_by IS DISTINCT FROM OLD.payee_verified_by
        OR NEW.payee_verified_at IS DISTINCT FROM OLD.payee_verified_at
        OR NEW.payee_verification_method IS DISTINCT FROM OLD.payee_verification_method
        OR NEW.payee_verification_evidence_ref IS DISTINCT FROM OLD.payee_verification_evidence_ref) THEN
        RAISE EXCEPTION 'a recorded payee verification is immutable'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    -- Only an UNVERIFIED payee on a row that is (or is becoming) ACTIVE can be verified.
    IF OLD.payee_ref_status IS DISTINCT FROM 'VERIFIED' AND NEW.payee_ref_status = 'VERIFIED' THEN
        IF OLD.payee_ref_status IS DISTINCT FROM 'UNVERIFIED' OR NEW.state IS DISTINCT FROM 'ACTIVE' THEN
            RAISE EXCEPTION 'only an UNVERIFIED payee on an ACTIVE profile can be verified'
                USING ERRCODE = 'integrity_constraint_violation';
        END IF;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- wfp_wfp_guard_trg (000003) already executes wfp_wfp_guard(); no trigger change.
