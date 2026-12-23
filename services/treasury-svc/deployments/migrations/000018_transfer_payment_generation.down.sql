-- Refuses once any transfer has been resubmitted as a new payment: without
-- its generation, the transfer's next attempt would reuse an old payment's
-- keys.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_transfers WHERE payment_generation > 1 OR prior_payment_open) THEN
        RAISE EXCEPTION 'treasury_transfers has resubmitted payment generations; refusing to drop them';
    END IF;
END $$;

ALTER TABLE treasury_transfers
    DROP CONSTRAINT IF EXISTS treasury_transfers_return_source_known,
    DROP CONSTRAINT IF EXISTS treasury_transfers_payment_generation_positive;
ALTER TABLE treasury_transfers
    DROP COLUMN IF EXISTS prior_payment_open,
    DROP COLUMN IF EXISTS return_source,
    DROP COLUMN IF EXISTS payment_generation;
