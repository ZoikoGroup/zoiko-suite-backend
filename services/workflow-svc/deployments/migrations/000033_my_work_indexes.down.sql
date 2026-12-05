-- Reverts 000033: drops the My Work indexes (no data is touched).

DROP INDEX IF EXISTS idx_workflow_instances_initiator;
DROP INDEX IF EXISTS idx_workflow_transitions_actor;
DROP INDEX IF EXISTS idx_workflow_stage_quorum_approvers_principal;
DROP INDEX IF EXISTS idx_workflow_stages_approver;
