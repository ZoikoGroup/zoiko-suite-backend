-- Reverts 008_outbox_events.up.sql. Unpublished events are lost: drain the outbox first.
DROP POLICY IF EXISTS outbox_events_tenant_isolation ON outbox_events;
DROP TABLE IF EXISTS outbox_events;
