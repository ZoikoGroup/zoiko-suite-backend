-- Reverting 000039 would destroy the record of which certified rail calendar approved and released each transfer.
-- Refused once any transfer carries one; without one, the guard and the columns are dropped. Row security is lifted for
-- the check so it sees every tenant's rows (the table owner runs migrations), and restored after.

SET LOCAL lock_timeout = '10s';

DO $$
DECLARE n bigint;
BEGIN
    ALTER TABLE treasury_transfers NO FORCE ROW LEVEL SECURITY;
    SELECT count(*) INTO n FROM treasury_transfers
     WHERE approval_rail_profile_id IS NOT NULL OR dispatch_rail_profile_id IS NOT NULL;
    ALTER TABLE treasury_transfers FORCE ROW LEVEL SECURITY;
    IF n > 0 THEN
        RAISE EXCEPTION '000039 down refused: % transfer(s) record the rail calendar they were approved or released against', n;
    END IF;
END $$;

DROP TRIGGER IF EXISTS trg_guard_treasury_transfer_rail ON treasury_transfers;
DROP FUNCTION IF EXISTS guard_treasury_transfer_rail();
ALTER TABLE treasury_transfers
    DROP COLUMN IF EXISTS approval_rail_profile_id,
    DROP COLUMN IF EXISTS approval_rail_profile_digest,
    DROP COLUMN IF EXISTS dispatch_rail_profile_id,
    DROP COLUMN IF EXISTS dispatch_rail_profile_digest;
