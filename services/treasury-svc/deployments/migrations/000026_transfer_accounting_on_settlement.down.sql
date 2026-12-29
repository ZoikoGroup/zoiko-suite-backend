-- Refuses while any journal is recorded on the SETTLEMENT basis: dropping
-- the column would make it indistinguishable from a journal posted at
-- submission.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_transfers WHERE accounting_basis IS NOT NULL) THEN
        RAISE EXCEPTION '000026 down refused: treasury_transfers records the accounting basis of posted journals';
    END IF;
END $$;

DROP INDEX IF EXISTS idx_treasury_transfers_submission_basis;
ALTER TABLE treasury_transfers DROP CONSTRAINT IF EXISTS treasury_transfers_accounting_after_settlement;
ALTER TABLE treasury_transfers DROP CONSTRAINT IF EXISTS treasury_transfers_accounting_basis_has_journal;
ALTER TABLE treasury_transfers DROP COLUMN IF EXISTS accounting_basis;
