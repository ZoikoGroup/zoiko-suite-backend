-- 000014: approval-bound delegation (Doc 03 §9.3 "approval-bound"; DA-4, 30 Dec 2026).
--
-- For the action types the deployment names in APPROVAL_BOUND_ACTIONS, a
-- delegation is never ACTIVE on the delegator's or an administrator's word
-- alone: it is created PROPOSED, a workflow-svc approval is opened for it
-- (subject_type delegation_grant, subject_id the grant), and activation
-- verifies that the workflow is APPROVED and was decided by someone who is not
-- its maker, its delegator or its delegate and who holds the action in their
-- own right. The grant records which workflow approved it and who decided it.

-- ── facts ────────────────────────────────────────────────────────────────────
ALTER TABLE delegation_grants
    ADD COLUMN IF NOT EXISTS workflow_bound               BOOLEAN      NOT NULL DEFAULT false,
    ADD COLUMN IF NOT EXISTS approval_workflow_id         UUID,
    ADD COLUMN IF NOT EXISTS approval_workflow_approver_id VARCHAR(255);

-- ── approval method vocabulary ──────────────────────────────────────────────
ALTER TABLE delegation_grants DROP CONSTRAINT IF EXISTS delegation_grants_approval_method_known;
ALTER TABLE delegation_grants
    ADD CONSTRAINT delegation_grants_approval_method_known
    CHECK (approval_method IS NULL OR approval_method IN
        ('DELEGATOR_SELF', 'DELEGATOR_APPROVAL', 'ADMINISTRATOR_APPROVAL', 'WORKFLOW_APPROVAL', 'LEGACY_UNRECORDED')) NOT VALID;

-- A workflow approval names its workflow and a decider independent of the
-- three parties. The handler checks the same before it writes.
ALTER TABLE delegation_grants DROP CONSTRAINT IF EXISTS delegation_grants_workflow_approval_evidence;
ALTER TABLE delegation_grants
    ADD CONSTRAINT delegation_grants_workflow_approval_evidence
    CHECK (approval_method IS DISTINCT FROM 'WORKFLOW_APPROVAL'
           OR (approval_workflow_id IS NOT NULL
               AND approved_by_principal_id <> created_by_principal_id
               AND approved_by_principal_id <> delegator_principal_id
               AND approved_by_principal_id <> delegate_principal_id)) NOT VALID;

-- An approval-bound grant that has ever been ACTIVE was approved through a
-- workflow: no other approval method can stand in for it.
ALTER TABLE delegation_grants DROP CONSTRAINT IF EXISTS delegation_grants_bound_needs_workflow;
ALTER TABLE delegation_grants
    ADD CONSTRAINT delegation_grants_bound_needs_workflow
    CHECK (NOT workflow_bound OR approval_method IS NULL OR approval_method = 'WORKFLOW_APPROVAL') NOT VALID;

-- ── history: the approval request is part of the evidence ───────────────────
ALTER TABLE delegation_history DROP CONSTRAINT IF EXISTS delegation_history_transition_check;
ALTER TABLE delegation_history
    ADD CONSTRAINT delegation_history_transition_check
    CHECK (transition IN ('PROPOSED', 'APPROVAL_REQUESTED', 'ACTIVATED', 'SUSPENDED', 'RESUMED', 'EXTENDED',
                          'REVOKED', 'EXPIRED'));

-- ── refusals: activation without a valid workflow approval ──────────────────
ALTER TABLE refused_escalations DROP CONSTRAINT IF EXISTS refused_escalations_reason_known;
ALTER TABLE refused_escalations
    ADD CONSTRAINT refused_escalations_reason_known
    CHECK (refusal_reason IN ('self_dealing', 'delegator_mismatch', 'delegator_lacks_authority', 'sod_conflict',
                              'overlap_conflict', 'invalid_window', 'no_create_grant', 'delegate_is_delegator',
                              'delegator_exceeds_limit', 'invalid_limit', 'approval_not_segregated',
                              'delegator_authority_delegated', 'workflow_approval_required', 'approval_not_valid'));
