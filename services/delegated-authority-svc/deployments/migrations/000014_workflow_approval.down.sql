-- 000014 down: approval-bound delegation removed. Rows written with the new
-- vocabulary would violate the old constraints, so they are added NOT VALID.
ALTER TABLE refused_escalations DROP CONSTRAINT IF EXISTS refused_escalations_reason_known;
ALTER TABLE refused_escalations
    ADD CONSTRAINT refused_escalations_reason_known
    CHECK (refusal_reason IN ('self_dealing', 'delegator_mismatch', 'delegator_lacks_authority', 'sod_conflict',
                              'overlap_conflict', 'invalid_window', 'no_create_grant', 'delegate_is_delegator',
                              'delegator_exceeds_limit', 'invalid_limit', 'approval_not_segregated',
                              'delegator_authority_delegated')) NOT VALID;

ALTER TABLE delegation_history DROP CONSTRAINT IF EXISTS delegation_history_transition_check;
ALTER TABLE delegation_history
    ADD CONSTRAINT delegation_history_transition_check
    CHECK (transition IN ('PROPOSED', 'ACTIVATED', 'SUSPENDED', 'RESUMED', 'EXTENDED', 'REVOKED', 'EXPIRED')) NOT VALID;

ALTER TABLE delegation_grants DROP CONSTRAINT IF EXISTS delegation_grants_bound_needs_workflow;
ALTER TABLE delegation_grants DROP CONSTRAINT IF EXISTS delegation_grants_workflow_approval_evidence;
ALTER TABLE delegation_grants DROP CONSTRAINT IF EXISTS delegation_grants_approval_method_known;
ALTER TABLE delegation_grants
    ADD CONSTRAINT delegation_grants_approval_method_known
    CHECK (approval_method IS NULL OR approval_method IN
        ('DELEGATOR_SELF', 'DELEGATOR_APPROVAL', 'ADMINISTRATOR_APPROVAL', 'LEGACY_UNRECORDED')) NOT VALID;

ALTER TABLE delegation_grants
    DROP COLUMN IF EXISTS approval_workflow_approver_id,
    DROP COLUMN IF EXISTS approval_workflow_id,
    DROP COLUMN IF EXISTS workflow_bound;
