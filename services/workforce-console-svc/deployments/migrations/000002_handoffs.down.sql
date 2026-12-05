-- Reverse of 000002_handoffs. This DESTROYS handoff history, receipts included: the
-- append-only trigger blocks row deletes, not DROP TABLE. Run it only on a database
-- that has no handoffs worth keeping.
ALTER TABLE workforce_console_outbox DROP CONSTRAINT IF EXISTS workforce_console_outbox_event_known;
DELETE FROM workforce_console_outbox WHERE event_type LIKE 'workforce.handoff.%';
ALTER TABLE workforce_console_outbox ADD CONSTRAINT workforce_console_outbox_event_known CHECK (event_type IN
    ('workforce.action.registered', 'workforce.action.assigned', 'workforce.action.transitioned'));
DROP TABLE IF EXISTS workforce_handoff_receipts;
DROP FUNCTION IF EXISTS workforce_handoff_receipts_immutable();
DROP TABLE IF EXISTS workforce_handoffs;
