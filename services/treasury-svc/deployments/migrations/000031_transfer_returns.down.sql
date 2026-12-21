-- Reverting 000031 would destroy recorded returns of completed transfers, and with them the evidence that a transfer's
-- money came back. Refused once any is recorded; without one, the table is dropped.
ALTER TABLE treasury_transfer_returns NO FORCE ROW LEVEL SECURITY;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM treasury_transfer_returns) THEN
        RAISE EXCEPTION '000031 down refused: treasury transfer returns are recorded';
    END IF;
END $$;

DROP TABLE treasury_transfer_returns;
DROP FUNCTION guard_treasury_transfer_return();
