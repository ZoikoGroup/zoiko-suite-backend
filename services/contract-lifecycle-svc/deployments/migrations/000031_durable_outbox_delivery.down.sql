-- Down: put quarantined rows back in the representation the old relay understands (ten attempts, unpublished), so
-- nothing quarantined is silently re-eligible or lost, then drop the durable-delivery columns.
SELECT set_config('app.outbox_relay', 'true', false);
UPDATE outbox_events SET publish_attempts = GREATEST(publish_attempts, 10)
 WHERE published_at IS NULL AND quarantined_at IS NOT NULL;
SELECT set_config('app.outbox_relay', '', false);
DROP INDEX IF EXISTS idx_outbox_events_quarantined;
DROP INDEX IF EXISTS idx_outbox_events_aggregate_open;
DROP INDEX IF EXISTS idx_outbox_events_claimable;
ALTER TABLE outbox_events DROP CONSTRAINT IF EXISTS ck_outbox_quarantine_pair;
ALTER TABLE outbox_events DROP CONSTRAINT IF EXISTS ck_outbox_error_class;
-- outbox_requeues is an audit record: it is kept (never dropped by a down migration).
ALTER TABLE outbox_events
    DROP COLUMN IF EXISTS quarantine_reason,
    DROP COLUMN IF EXISTS quarantined_at,
    DROP COLUMN IF EXISTS last_error_class,
    DROP COLUMN IF EXISTS lease_until,
    DROP COLUMN IF EXISTS lease_owner,
    DROP COLUMN IF EXISTS next_attempt_at;
