ALTER TABLE payment_initiation_attempts DROP CONSTRAINT IF EXISTS payment_attempts_resolver_not_creator;
ALTER TABLE payment_initiation_attempts DROP CONSTRAINT IF EXISTS payment_attempts_resolution_has_evidence;
ALTER TABLE payment_initiation_attempts
    DROP COLUMN IF EXISTS resolved_by_principal_id,
    DROP COLUMN IF EXISTS resolution_evidence_ref;
