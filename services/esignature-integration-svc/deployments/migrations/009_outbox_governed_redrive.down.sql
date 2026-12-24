-- Governed outbox redrive down. Refused once any redrive or requeue has been recorded: the records are the audit trail.
BEGIN;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM outbox_redrive_requests) OR EXISTS (SELECT 1 FROM outbox_requeues) THEN
        RAISE EXCEPTION 'down refused: outbox redrive tables hold audit records';
    END IF;
END
$$;
DROP TABLE IF EXISTS outbox_requeues;
DROP TABLE IF EXISTS outbox_redrive_decisions;
DROP TABLE IF EXISTS outbox_redrive_requests;
DROP FUNCTION IF EXISTS outbox_redrive_decision_guard();
DROP FUNCTION IF EXISTS outbox_redrive_immutable();
COMMIT;
