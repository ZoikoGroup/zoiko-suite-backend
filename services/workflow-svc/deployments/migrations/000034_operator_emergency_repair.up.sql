-- Migration 000034: operator repair and emergency approval made usable
-- (28 Dec 2026, tracker D2-6.F30 / F31).
--
-- 000026 created both tables, but neither had a route and neither could work:
--   * emergency_approvals had no legal_entity_id, which the store reads and
--     writes, so every emergency approval failed;
--   * operator_actions required a workflow instance, so a parked outbox event
--     of a case or a work item could never be re-queued;
--   * an operator command had no Idempotency-Key storage, and nothing in the
--     database kept the requester from approving their own high-risk action.
-- Both tables are empty on every environment this ran on (no route ever
-- wrote to them), so the NOT NULL below needs no backfill there; the UPDATE
-- covers any row that does exist.

ALTER TABLE emergency_approvals ADD COLUMN IF NOT EXISTS legal_entity_id uuid;
UPDATE emergency_approvals ea
   SET legal_entity_id = wi.legal_entity_id
  FROM workflow_instances wi
 WHERE wi.workflow_instance_id = ea.workflow_instance_id
   AND ea.legal_entity_id IS NULL;
ALTER TABLE emergency_approvals ALTER COLUMN legal_entity_id SET NOT NULL;

-- Which stage of which review cycle the emergency decided: one emergency
-- decision per stage and cycle.
ALTER TABLE emergency_approvals ADD COLUMN IF NOT EXISTS stage_order integer;
ALTER TABLE emergency_approvals ADD COLUMN IF NOT EXISTS review_cycle integer;
CREATE UNIQUE INDEX IF NOT EXISTS uq_emergency_approvals_stage_cycle
    ON emergency_approvals (workflow_instance_id, stage_order, review_cycle);

ALTER TABLE operator_actions ALTER COLUMN workflow_instance_id DROP NOT NULL;
ALTER TABLE operator_actions ADD COLUMN IF NOT EXISTS outbox_event_id uuid;
ALTER TABLE operator_actions ADD COLUMN IF NOT EXISTS idempotency_key text;
ALTER TABLE operator_actions ADD COLUMN IF NOT EXISTS request_hash text;
ALTER TABLE operator_actions ADD COLUMN IF NOT EXISTS rejected_by text;
ALTER TABLE operator_actions ADD COLUMN IF NOT EXISTS rejected_at timestamptz;
ALTER TABLE operator_actions ADD COLUMN IF NOT EXISTS rejection_reason text;

-- An action targets a workflow instance or one outbox event.
ALTER TABLE operator_actions DROP CONSTRAINT IF EXISTS operator_actions_target;
ALTER TABLE operator_actions ADD CONSTRAINT operator_actions_target
    CHECK (workflow_instance_id IS NOT NULL OR outbox_event_id IS NOT NULL);

-- Four eyes, held by the database as well as the store: whoever approves an
-- action is never the person who asked for it.
ALTER TABLE operator_actions DROP CONSTRAINT IF EXISTS operator_actions_four_eyes;
ALTER TABLE operator_actions ADD CONSTRAINT operator_actions_four_eyes
    CHECK (approved_by IS NULL OR approved_by <> requested_by);

CREATE UNIQUE INDEX IF NOT EXISTS uq_operator_actions_idempotency
    ON operator_actions (tenant_id, requested_by, idempotency_key)
    WHERE idempotency_key IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_operator_actions_tenant_requested
    ON operator_actions (tenant_id, requested_at DESC, operator_action_id DESC);

-- Parked outbox events (delivery gave up: publish_attempts reached the relay's
-- MaxPublishAttempts, 200) are listed for the operator.
CREATE INDEX IF NOT EXISTS idx_outbox_events_parked
    ON outbox_events (tenant_id, created_at DESC)
    WHERE published_at IS NULL AND publish_attempts >= 200;
