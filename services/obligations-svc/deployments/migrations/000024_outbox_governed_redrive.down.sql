-- 000024 down. Refused once any redrive or requeue has been recorded: those records are the audit trail.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM outbox_redrive_requests) OR EXISTS (SELECT 1 FROM outbox_requeues) THEN
        RAISE EXCEPTION 'down refused: outbox_redrive_requests / outbox_requeues hold audit records';
    END IF;
END
$$;
DROP TABLE IF EXISTS outbox_requeues;
DROP TABLE IF EXISTS outbox_redrive_decisions;
DROP TABLE IF EXISTS outbox_redrive_requests;
DROP FUNCTION IF EXISTS outbox_redrive_decision_guard();
DROP FUNCTION IF EXISTS outbox_redrive_immutable();
DROP INDEX IF EXISTS idx_event_outbox_failed_entity;
