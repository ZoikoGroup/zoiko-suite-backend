DO $$
BEGIN 
  IF EXISTS (SELECT 1 FROM command_idempotency) THEN 
    RAISE EXCEPTION '000005 down refused: claims exist; dropping them would let a retried create run again';
  END IF;
END $$;
DROP TABLE command_idempotency;
DROP FUNCTION IF EXISTS command_idempotency_append_only();