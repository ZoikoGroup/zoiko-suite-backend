DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM command_idempotency) THEN
        RAISE EXCEPTION '000009 down refused: claims exist; dropping them would let a retried CreateRun answer 409 for its own run';
    END IF;
END $$;
DROP TABLE command_idempotency;
DROP FUNCTION IF EXISTS command_idempotency_append_only();
