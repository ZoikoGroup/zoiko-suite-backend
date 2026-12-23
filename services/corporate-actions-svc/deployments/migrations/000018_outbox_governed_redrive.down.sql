-- Governed outbox redrive down. Refused once any redrive has been recorded: the records are the audit trail.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM outbox_redrive_requests) THEN
        RAISE EXCEPTION 'down refused: outbox_redrive_requests holds audit records';
    END IF;
END
$$;
DROP TABLE IF EXISTS outbox_redrive_decisions;
DROP TABLE IF EXISTS outbox_redrive_requests;
DROP FUNCTION IF EXISTS outbox_redrive_decision_guard();
DROP FUNCTION IF EXISTS outbox_redrive_immutable();
DROP INDEX IF EXISTS idx_outbox_requeues_redrive;
ALTER TABLE outbox_requeues DROP COLUMN IF EXISTS approved_by;
ALTER TABLE outbox_requeues DROP COLUMN IF EXISTS redrive_id;
