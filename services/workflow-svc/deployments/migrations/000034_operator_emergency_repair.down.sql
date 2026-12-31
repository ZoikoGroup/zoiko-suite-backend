-- Down for 000034. Restoring NOT NULL on operator_actions.workflow_instance_id
-- fails while an outbox-only action exists: that is deliberate, the down never
-- deletes evidence.

DROP INDEX IF EXISTS idx_outbox_events_parked;
DROP INDEX IF EXISTS idx_operator_actions_tenant_requested;
DROP INDEX IF EXISTS uq_operator_actions_idempotency;
ALTER TABLE operator_actions DROP CONSTRAINT IF EXISTS operator_actions_four_eyes;
ALTER TABLE operator_actions DROP CONSTRAINT IF EXISTS operator_actions_target;
ALTER TABLE operator_actions DROP COLUMN IF EXISTS rejection_reason;
ALTER TABLE operator_actions DROP COLUMN IF EXISTS rejected_at;
ALTER TABLE operator_actions DROP COLUMN IF EXISTS rejected_by;
ALTER TABLE operator_actions DROP COLUMN IF EXISTS request_hash;
ALTER TABLE operator_actions DROP COLUMN IF EXISTS idempotency_key;
ALTER TABLE operator_actions DROP COLUMN IF EXISTS outbox_event_id;
ALTER TABLE operator_actions ALTER COLUMN workflow_instance_id SET NOT NULL;

DROP INDEX IF EXISTS uq_emergency_approvals_stage_cycle;
ALTER TABLE emergency_approvals DROP COLUMN IF EXISTS review_cycle;
ALTER TABLE emergency_approvals DROP COLUMN IF EXISTS stage_order;
ALTER TABLE emergency_approvals DROP COLUMN IF EXISTS legal_entity_id;
