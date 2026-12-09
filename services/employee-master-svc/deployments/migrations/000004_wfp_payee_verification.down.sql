-- Reverses 000004_wfp_payee_verification.
--
-- The guard is restored to its 000003 form first (the 000004 form would refuse
-- the reset below). Rows that were VERIFIED then fall back to UNVERIFIED: the
-- evidence columns are dropped, so the status could no longer be substantiated.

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
       OR NEW.source_fingerprint IS DISTINCT FROM OLD.source_fingerprint THEN
        RAISE EXCEPTION 'worker financial profile content is immutable; supply a new source_version'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    IF OLD.state IN ('SUPERSEDED', 'DEACTIVATED') AND NEW.state IS DISTINCT FROM OLD.state THEN
        RAISE EXCEPTION '% is terminal', OLD.state USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

ALTER TABLE wfp_worker_financial_profiles DROP CONSTRAINT IF EXISTS wfp_wfp_payee_maker_checker;
ALTER TABLE wfp_worker_financial_profiles DROP CONSTRAINT IF EXISTS wfp_wfp_payee_verification_evidence;

UPDATE wfp_worker_financial_profiles SET payee_ref_status = 'UNVERIFIED' WHERE payee_ref_status = 'VERIFIED';

ALTER TABLE wfp_worker_financial_profiles
    DROP COLUMN IF EXISTS payee_verification_evidence_ref,
    DROP COLUMN IF EXISTS payee_verification_method,
    DROP COLUMN IF EXISTS payee_verified_at,
    DROP COLUMN IF EXISTS payee_verified_by;
