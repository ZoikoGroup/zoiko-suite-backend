-- Migration 000033: indexes for GET /v1/workflows/mine (ZS-MW-TA-001,
-- My Work -> Tasks & Approvals, 30 Nov 2026).
--
-- The caller's own work is found by their part in it: the approver a stage
-- names, a quorum pool member, the initiator, and the actor of a transition.
-- None of those columns led an index, so every view scanned its table.
-- Indexes only: no data or constraint changes.

CREATE INDEX IF NOT EXISTS idx_workflow_stages_approver
    ON workflow_stages (approver_principal_id, workflow_instance_id);

CREATE INDEX IF NOT EXISTS idx_workflow_stage_quorum_approvers_principal
    ON workflow_stage_quorum_approvers (approver_principal_id, workflow_stage_id);

CREATE INDEX IF NOT EXISTS idx_workflow_transitions_actor
    ON workflow_transitions (acted_by, workflow_instance_id, acted_at DESC);

CREATE INDEX IF NOT EXISTS idx_workflow_instances_initiator
    ON workflow_instances (tenant_id, initiated_by, started_at DESC, workflow_instance_id DESC);
