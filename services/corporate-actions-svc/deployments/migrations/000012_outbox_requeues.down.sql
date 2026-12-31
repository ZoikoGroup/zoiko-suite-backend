DROP INDEX IF EXISTS idx_outbox_events_parked;
DROP POLICY IF EXISTS outbox_requeues_tenant_isolation ON outbox_requeues;
DROP TABLE IF EXISTS outbox_requeues;
DROP FUNCTION IF EXISTS corp_outbox_requeue_immutable();
ALTER TABLE outbox_events DROP COLUMN IF EXISTS parked_at;
