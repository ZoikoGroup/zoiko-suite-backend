BEGIN;
DROP TABLE IF EXISTS obligation_dispute_events;
DROP TABLE IF EXISTS obligation_disputes;
DROP FUNCTION IF EXISTS obligation_dispute_events_guard();
DROP FUNCTION IF EXISTS obligation_disputes_guard();
COMMIT;
