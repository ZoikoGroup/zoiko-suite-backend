-- Refuses while any transfer carries settlement evidence: dropping the
-- columns would destroy it.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_transfers WHERE settled_at IS NOT NULL OR settlement_payment_id <> '') THEN
        RAISE EXCEPTION 'treasury_transfers holds settlement evidence; refusing to drop it';
    END IF;
END $$;

ALTER TABLE treasury_transfers DROP CONSTRAINT IF EXISTS treasury_transfers_completed_is_settled;
ALTER TABLE treasury_transfers
    DROP COLUMN IF EXISTS settlement_finality_source,
    DROP COLUMN IF EXISTS settlement_payment_id,
    DROP COLUMN IF EXISTS settled_at;
