-- Refused while any transfer carries a value date or purpose: dropping them
-- would silently change what those transfers' approvals bind.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_transfers WHERE value_date IS NOT NULL OR purpose <> '') THEN
        RAISE EXCEPTION '000022 down refused: transfers carry a value date or purpose';
    END IF;
END
$$;
ALTER TABLE treasury_transfers
    DROP CONSTRAINT IF EXISTS treasury_transfers_purpose_length,
    DROP COLUMN IF EXISTS purpose,
    DROP COLUMN IF EXISTS value_date;
