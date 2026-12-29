-- Migration 000038 down. The queue is operational and is dropped with its triggers. Refused once the resumer has made
-- a return correction attempt: correction_accountable_by is then the only record of the person it acted for, and is not
-- thrown away. NO FORCE first, so the check is not blinded by row security (the table owner runs migrations).
ALTER TABLE treasury_transfer_returns NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_transfer_returns WHERE correction_attempted_by LIKE 'system:%') THEN
        RAISE EXCEPTION '000038 down refused: the posting resumer has attempted return corrections';
    END IF;
END $$;

DROP TRIGGER IF EXISTS trg_sync_return_posting_work ON treasury_transfer_returns;
DROP TRIGGER IF EXISTS trg_nudge_transfer_posting_work ON treasury_transfer_leg_evidence;
DROP TRIGGER IF EXISTS trg_sync_transfer_posting_work ON treasury_transfers;
DROP TABLE IF EXISTS treasury_posting_work;
DROP FUNCTION IF EXISTS sync_return_posting_work();
DROP FUNCTION IF EXISTS nudge_transfer_posting_work();
DROP FUNCTION IF EXISTS sync_transfer_posting_work();
DROP FUNCTION IF EXISTS guard_treasury_posting_work();
DROP FUNCTION IF EXISTS treasury_return_reason_retryable(TEXT);
DROP FUNCTION IF EXISTS treasury_transfer_posting_outstanding(BOOLEAN, TIMESTAMPTZ, TEXT);
ALTER TABLE treasury_transfer_returns
    DROP CONSTRAINT IF EXISTS transfer_return_correction_accountable,
    DROP COLUMN IF EXISTS correction_accountable_by;
ALTER TABLE treasury_transfer_returns FORCE ROW LEVEL SECURITY;
