-- Migration 000033 down: refused once an executor is recorded.
ALTER TABLE treasury_transfers NO FORCE ROW LEVEL SECURITY;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_transfers WHERE submitted_by_principal_id IS NOT NULL) THEN
        RAISE EXCEPTION '000033 down refused: transfer executors are recorded';
    END IF;
END $$;
ALTER TABLE treasury_transfers FORCE ROW LEVEL SECURITY;
DROP TRIGGER trg_guard_treasury_transfer_executor ON treasury_transfers;
DROP FUNCTION guard_treasury_transfer_executor();
ALTER TABLE treasury_transfers DROP COLUMN submitted_by_principal_id;
